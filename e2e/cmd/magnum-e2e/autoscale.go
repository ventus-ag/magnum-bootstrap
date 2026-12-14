package main

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	autoscalerNS     = "kube-system"
	autoscalerDeploy = "openstack-autoscaler-manager" // Helm release "openstack-autoscaler" + nameOverride "manager"
	balloonDeploy    = "e2e-autoscale"
	balloonApp       = "e2e-autoscale"
)

// controlPlaneLabels mark a control-plane node. Both keys are checked because the
// label was renamed master→control-plane at k8s 1.25 (the ladder spans 1.20→1.36),
// and Magnum control-plane nodes are frequently schedulable (untainted), so a
// worker-only workload must explicitly exclude them — otherwise a balloon pod
// lands on a master and the autoscaler under-scales the worker nodegroup.
var controlPlaneLabels = []string{
	"node-role.kubernetes.io/control-plane",
	"node-role.kubernetes.io/master",
}

func isControlPlane(node *corev1.Node) bool {
	for _, l := range controlPlaneLabels {
		if _, ok := node.Labels[l]; ok {
			return true
		}
	}
	return false
}

// enableAutoscalerLabels injects the cluster labels that turn the
// cluster-autoscaler on at create (master-0 deploys it from AUTO_SCALING_ENABLED;
// the worker nodegroup's min/max come from MIN_NODE_COUNT/MAX_NODE_COUNT). Magnum
// cluster labels are lowercase. Existing user-supplied labels win.
func (r *runner) enableAutoscalerLabels() {
	add := func(k, v string) {
		if r.hasCreateLabel(k) {
			return
		}
		if r.cfg.extraLabels != "" {
			r.cfg.extraLabels += ","
		}
		r.cfg.extraLabels += k + "=" + v
	}
	add("auto_scaling_enabled", "true")
	add("min_node_count", strconv.Itoa(r.cfg.autoscaleMin))
	add("max_node_count", strconv.Itoa(r.cfg.autoscaleMax))
	// Create with at least the autoscaler floor of workers. Otherwise the autoscaler
	// scales the nodegroup up to min_node_count right after create, racing the
	// create-nodecount verify (k8s nodes == nodegroup count).
	if r.cfg.nodeCount < r.cfg.autoscaleMin {
		r.cfg.nodeCount = r.cfg.autoscaleMin
	}
	r.log("autoscale: enabling cluster-autoscaler at create (min=%d max=%d, workers=%d) — labels: %s",
		r.cfg.autoscaleMin, r.cfg.autoscaleMax, r.cfg.nodeCount, r.cfg.extraLabels)
}

// disableAutoscalerLabel turns off the cluster-autoscaler a template may
// enable: it resizes the worker nodegroup on its own (down to min_node_count,
// 0 on the public templates), and a resize sent while another update runs
// makes Heat cancel that update. An explicit user label wins.
func (r *runner) disableAutoscalerLabel() {
	if r.hasCreateLabel("auto_scaling_enabled") {
		return
	}
	r.setCreateLabel("auto_scaling_enabled", "false")
}

func (r *runner) hasCreateLabel(key string) bool {
	for kv := range strings.SplitSeq(r.cfg.extraLabels, ",") {
		if k, _, ok := strings.Cut(strings.TrimSpace(kv), "="); ok && strings.TrimSpace(k) == key {
			return true
		}
	}
	return false
}

// autoscaleCycle proves the cluster-autoscaler scales the worker nodegroup UP
// (pending pods → add workers, past 2) and back DOWN (idle → remove workers, to
// the floor). It first patches the deployed autoscaler with short scale-down
// timers so the down phase completes in minutes (the reconciler re-deploys the
// autoscaler with stock timers on the next upgrade, so each rung re-patches).
func (r *runner) autoscaleCycle(ctx context.Context) error {
	r.log("=== autoscale: cluster-autoscaler up >2 then back to %d ===", r.cfg.autoscaleMin)
	if r.cfg.autoscaleMax <= 2 {
		return fmt.Errorf("autoscale-max=%d must be >2 to prove scale-up past 2", r.cfg.autoscaleMax)
	}
	kc, err := r.k8sClient(ctx)
	if err != nil {
		return err
	}
	if err := r.waitAutoscalerReady(ctx, kc); err != nil {
		return err
	}
	// The k8s upgrade just before this op re-deploys the autoscaler from its Helm
	// chart (stock ~10m scale-down timers), overwriting any prior patch — so apply
	// fast timers fresh here, every rung.
	if err := r.ensureFastTiming(ctx, kc, "pre-scale-up"); err != nil {
		return err
	}

	base, err := r.countReadyWorkers(ctx, kc)
	if err != nil {
		return err
	}
	r.log("autoscale: baseline %d ready worker(s); driving UP to %d", base, r.cfg.autoscaleMax)

	// Scale UP: a balloon Deployment with hostname anti-affinity forces one pod
	// per node; more replicas than nodes ⇒ pending pods ⇒ autoscaler adds workers.
	if err := r.createBalloon(ctx, kc, r.cfg.autoscaleMax); err != nil {
		return err
	}
	upErr := r.waitCount(ctx, "scale-up", 25*time.Minute,
		func(c context.Context) (int, error) { return r.countReadyWorkers(c, kc) },
		func(n int) bool { return n > 2 && n >= r.cfg.autoscaleMax })
	if upErr != nil {
		r.deleteBalloon(ctx, kc)
		return upErr
	}
	r.log("autoscale: scaled UP to >2 workers ✅")

	// Settle the scale-up's Heat update BEFORE removing the load. countReadyWorkers
	// keys off k8s Node-Ready, which goes true while the autoscaler's scale-up Magnum
	// resize is still UPDATE_IN_PROGRESS in Heat. If we delete the balloon now, the
	// autoscaler's scale-down resize fires a NEW Heat update that preempts the
	// in-flight one ("Stack UPDATE cancelled" → UPDATE_FAILED). The balloon still
	// pins every worker, so nodes stay needed and the autoscaler can't scale down
	// while we wait — settling here is safe and closes the overlap window.
	if err := r.ensureSettled(ctx); err != nil {
		r.deleteBalloon(ctx, kc)
		return fmt.Errorf("settle after scale-up: %w", err)
	}

	// Scale DOWN: remove the load; idle workers are reclaimed. Count the worker
	// nodegroup's desired size (authoritative) rather than k8s nodes, which lag on
	// scaledown until the cloud-node-lifecycle controller deletes the Node object.
	r.deleteBalloon(ctx, kc)
	// Re-assert fast timers: a periodic reconcile (or a lagging Helm apply) could
	// have reverted them since scale-up, which would stall this scale-down on the
	// stock ~10m timers. Idempotent — a no-op if they are still in place.
	if err := r.ensureFastTiming(ctx, kc, "pre-scale-down"); err != nil {
		return err
	}
	if err := r.waitCount(ctx, "scale-down", 25*time.Minute,
		func(c context.Context) (int, error) { return r.workerNGCount(c) },
		func(n int) bool { return n <= r.cfg.autoscaleMin }); err != nil {
		return err
	}
	r.log("autoscale: scaled DOWN to %d worker(s) ✅", r.cfg.autoscaleMin)

	// The autoscaler resizes via Magnum, so the cluster goes UPDATE_*; settle
	// before the next op (else the following upgrade hits a busy cluster).
	return r.ensureSettled(ctx)
}

// autoscalerDeployment resolves the deployed cluster-autoscaler Deployment by its
// expected name, falling back to any kube-system deployment whose name contains
// "autoscaler" (chart naming can vary across versions).
func (r *runner) autoscalerDeployment(ctx context.Context, kc *kubernetes.Clientset) (*appsv1.Deployment, error) {
	d, err := kc.AppsV1().Deployments(autoscalerNS).Get(ctx, autoscalerDeploy, metav1.GetOptions{})
	if err == nil {
		return d, nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, err
	}
	list, lerr := kc.AppsV1().Deployments(autoscalerNS).List(ctx, metav1.ListOptions{})
	if lerr != nil {
		return nil, lerr
	}
	for i := range list.Items {
		if strings.Contains(list.Items[i].Name, "autoscaler") {
			return &list.Items[i], nil
		}
	}
	return nil, fmt.Errorf("cluster-autoscaler deployment not found in %s — was AUTO_SCALING_ENABLED set at create?", autoscalerNS)
}

func (r *runner) waitAutoscalerReady(ctx context.Context, kc *kubernetes.Clientset) error {
	deadline := time.Now().Add(8 * time.Minute)
	for {
		d, err := r.autoscalerDeployment(ctx, kc)
		if err == nil && d.Status.AvailableReplicas >= 1 {
			r.log("autoscale: %s Ready (%d replica)", d.Name, d.Status.AvailableReplicas)
			return nil
		}
		if time.Now().After(deadline) {
			if err != nil {
				return err
			}
			return fmt.Errorf("cluster-autoscaler not Ready within timeout")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Second):
		}
	}
}

// fastTimers are the short scale-down flags injected into the deployed autoscaler
// so the scale-down phase completes in minutes instead of the ~10m chart defaults.
//
// NOTE on overlapping resizes: each autoscaler scale-down is a full Magnum cluster
// stack-update, and this autoscaler's Magnum provider does NOT gate on the cluster
// being UPDATE_IN_PROGRESS. So two back-to-back scale-down resizes (a multi-node
// floor walk) can collide — the 2nd preempts the 1st's in-flight Heat update
// ("Stack UPDATE cancelled" → UPDATE_FAILED). scale-down-delay-after-delete is a
// global cooldown that would space them, BUT the reconciler re-applies the
// autoscaler Helm release on every Heat resize, reverting this patch back to chart
// defaults mid-walk — so the cooldown is only best-effort and cannot be relied on.
// The actual guarantee that there is never a 2nd overlapping resize comes from the
// op driving a SINGLE-NODE scale-down (autoscaleMin == autoscaleMax-1); see
// autoscale-min. These timers just keep the single scale-down prompt.
var fastTimers = map[string]string{
	"scale-down-delay-after-add":     "20s",
	"scale-down-delay-after-delete":  "20s",
	"scale-down-delay-after-failure": "20s",
	"scale-down-unneeded-time":       "20s",
	"scan-interval":                  "10s",
}

// autoscalerContainerIndex picks the container running the autoscaler binary.
func autoscalerContainerIndex(cs []corev1.Container) int {
	for i := range cs {
		if strings.Contains(cs[i].Image, "cluster-autoscaler") {
			return i
		}
	}
	return 0
}

// autoscalerFlagSlice returns the container's CLI-flag slice (Args, or Command if
// the flags live there) and whether they are in Command.
func autoscalerFlagSlice(c *corev1.Container) (flags []string, inCommand bool) {
	if hasFlags(c.Args) {
		return c.Args, false
	}
	return c.Command, true
}

// flagsHaveTimers reports whether every fast timer is already set to its value.
func flagsHaveTimers(flags []string) bool {
	for k, v := range fastTimers {
		if !slices.Contains(flags, "--"+k+"="+v) {
			return false
		}
	}
	return true
}

// ensureFastTiming guarantees the deployed autoscaler carries the fast scale-down
// timers, patching + waiting for rollout only if they are missing (so it is safe
// to call repeatedly — e.g. again right before scale-down in case a reconcile
// reverted them). After a patch it re-reads the Deployment to VERIFY the flags
// actually stuck, catching a redeploy that raced our update.
func (r *runner) ensureFastTiming(ctx context.Context, kc *kubernetes.Clientset, when string) error {
	d, err := r.autoscalerDeployment(ctx, kc)
	if err != nil {
		return err
	}
	cs := d.Spec.Template.Spec.Containers
	if len(cs) == 0 {
		return fmt.Errorf("autoscaler deployment %s has no containers", d.Name)
	}
	ci := autoscalerContainerIndex(cs)
	cur, _ := autoscalerFlagSlice(&cs[ci])
	if flagsHaveTimers(cur) {
		r.log("autoscale: fast scale-down timers already present (%s)", when)
		return nil
	}

	flags, inCmd := autoscalerFlagSlice(&cs[ci])
	flags = setFlags(flags, fastTimers)
	if inCmd {
		cs[ci].Command = flags
	} else {
		cs[ci].Args = flags
	}
	updated, err := kc.AppsV1().Deployments(autoscalerNS).Update(ctx, d, metav1.UpdateOptions{})
	if err != nil {
		return fmt.Errorf("patch autoscaler timing (%s): %w", when, err)
	}
	r.log("autoscale: patched %s with fast scale-down timers (%s); waiting for rollout", updated.Name, when)

	gen := updated.Generation
	deadline := time.Now().Add(5 * time.Minute)
	for {
		got, gerr := kc.AppsV1().Deployments(autoscalerNS).Get(ctx, updated.Name, metav1.GetOptions{})
		if gerr == nil && got.Status.ObservedGeneration >= gen && got.Status.UpdatedReplicas >= 1 && got.Status.AvailableReplicas >= 1 {
			// Verify the rolled-out spec actually carries our flags (not reverted
			// by a racing redeploy).
			gcs := got.Spec.Template.Spec.Containers
			rolled, _ := autoscalerFlagSlice(&gcs[autoscalerContainerIndex(gcs)])
			if flagsHaveTimers(rolled) {
				return nil
			}
			return fmt.Errorf("autoscaler timing patch (%s) did not stick — flags reverted (likely a racing reconcile/redeploy)", when)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("autoscaler rollout after timing patch (%s) did not complete in time", when)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

// hasFlags reports whether a command/args slice carries CLI flags ("--...").
func hasFlags(args []string) bool {
	for _, a := range args {
		if strings.HasPrefix(a, "--") {
			return true
		}
	}
	return false
}

// setFlags drops any existing occurrences of the given flags from args and
// appends them with the desired values, preserving all other args in order.
func setFlags(args []string, flags map[string]string) []string {
	out := make([]string, 0, len(args)+len(flags))
	for _, a := range args {
		drop := false
		for k := range flags {
			if a == "--"+k || strings.HasPrefix(a, "--"+k+"=") {
				drop = true
				break
			}
		}
		if !drop {
			out = append(out, a)
		}
	}
	for k, v := range flags {
		out = append(out, "--"+k+"="+v)
	}
	return out
}

// createBalloon deploys `replicas` pause pods with required hostname anti-affinity
// (one pod per node). With more replicas than current nodes the surplus pods stay
// Pending, which is what drives the autoscaler to add workers — flavor-independent
// (no reliance on per-node CPU/memory sizing).
func (r *runner) createBalloon(ctx context.Context, kc *kubernetes.Clientset, replicas int) error {
	reps := int32(replicas)
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: balloonDeploy, Namespace: "default"},
		Spec: appsv1.DeploymentSpec{
			Replicas: &reps,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": balloonApp}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": balloonApp}},
				Spec: corev1.PodSpec{
					Affinity: &corev1.Affinity{
						// Worker-only: exclude control-plane nodes (which are often
						// schedulable here) so each replica forces a *worker* — and
						// one pod per node, so replicas>workers ⇒ pending ⇒ scale-up.
						NodeAffinity: &corev1.NodeAffinity{
							RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
								NodeSelectorTerms: []corev1.NodeSelectorTerm{{
									MatchExpressions: workerOnlyNodeSelector(),
								}},
							},
						},
						PodAntiAffinity: &corev1.PodAntiAffinity{
							RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
								LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": balloonApp}},
								TopologyKey:   "kubernetes.io/hostname",
							}},
						},
					},
					Containers: []corev1.Container{{
						Name:  "pause",
						Image: "registry.k8s.io/pause:3.9",
					}},
				},
			},
		},
	}
	if _, err := kc.AppsV1().Deployments("default").Create(ctx, dep, metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("create balloon deployment: %w", err)
	}
	return nil
}

// workerOnlyNodeSelector requires a node to carry NEITHER control-plane label
// (both requirements in one term are AND-ed), pinning balloon pods to workers.
func workerOnlyNodeSelector() []corev1.NodeSelectorRequirement {
	reqs := make([]corev1.NodeSelectorRequirement, 0, len(controlPlaneLabels))
	for _, l := range controlPlaneLabels {
		reqs = append(reqs, corev1.NodeSelectorRequirement{
			Key:      l,
			Operator: corev1.NodeSelectorOpDoesNotExist,
		})
	}
	return reqs
}

func (r *runner) deleteBalloon(ctx context.Context, kc *kubernetes.Clientset) {
	_ = kc.AppsV1().Deployments("default").Delete(ctx, balloonDeploy, metav1.DeleteOptions{})
}

// countReadyWorkers returns the number of Ready worker nodes (no control-plane
// label) — the live count that proves added workers actually joined.
func (r *runner) countReadyWorkers(ctx context.Context, kc *kubernetes.Clientset) (int, error) {
	nodes, err := kc.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return 0, err
	}
	n := 0
	for i := range nodes.Items {
		node := &nodes.Items[i]
		if isControlPlane(node) {
			continue
		}
		for _, cond := range node.Status.Conditions {
			if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue {
				n++
				break
			}
		}
	}
	return n, nil
}

// workerNGCount returns the worker nodegroup's desired node count from Magnum —
// authoritative for scale-down (k8s Node objects linger after the VM is gone).
func (r *runner) workerNGCount(ctx context.Context) (int, error) {
	ng, err := r.resolveNodeGroup(ctx, "worker")
	if err != nil {
		return 0, err
	}
	return ng.NodeCount, nil
}

// waitCount polls get() until pred(count) holds or the timeout elapses, logging
// progress. Transient get() errors are logged and retried (the cluster is in
// UPDATE_* while the autoscaler resizes, so reads can blip).
func (r *runner) waitCount(ctx context.Context, phase string, timeout time.Duration, get func(context.Context) (int, error), pred func(int) bool) error {
	deadline := time.Now().Add(timeout)
	for {
		n, err := get(ctx)
		switch {
		case err != nil:
			r.log("autoscale: %s — count error (ignored): %v", phase, err)
		case pred(n):
			return nil
		default:
			r.log("autoscale: %s — count=%d (waiting)", phase, n)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("autoscale %s did not converge within %s", phase, timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Second):
		}
	}
}
