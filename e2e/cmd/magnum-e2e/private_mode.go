package main

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack"
	"github.com/gophercloud/gophercloud/v2/openstack/containerinfra/v1/clusters"
	"github.com/gophercloud/gophercloud/v2/openstack/networking/v2/extensions/layer3/routers"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	egressNS    = "e2e-egress"
	egressProbe = "egress-probe"
	// The probes log every 10 s.
	privateHold = 2 * time.Minute
)

// egressLoop prints "<unix time> <address the pod leaves under>" every 10 s.
const egressLoop = `while true; do
  echo "$(date +%s) $(curl -fsS --max-time 4 https://ifconfig.me/ip || curl -fsS --max-time 4 https://api.ipify.org || echo none)"
  sleep 10
done`

// privateModeCycle takes the cluster off its floating IPs and back (cluster
// PATCH /floating_ip_enabled, sent on its own). Without them the runner reaches
// neither the Kubernetes API nor a node, so the private half is judged from
// OpenStack and from what a probe pod on every node logged meanwhile, read once
// the addresses are back:
//
//   - private: no server holds a floating address, api_address is a private one;
//   - while private: the pods of every node reached the internet, all of them
//     under the gateway address of the cluster router;
//   - public again: every server has a floating address and the bundle passes
//     through the new API address (the masters re-sign for their new addresses
//     and restart the control plane).
func (r *runner) privateModeCycle(ctx context.Context) error {
	c, err := r.getCluster(ctx)
	if err != nil {
		return err
	}
	if !c.FloatingIPEnabled {
		return fmt.Errorf("private-mode: needs a cluster created with floating IPs")
	}
	gateway, err := r.routerGateway(ctx, c.StackID)
	if err != nil {
		return err
	}
	if err := r.deployEgressProbe(ctx); err != nil {
		return err
	}
	if err := r.switchFloatingIPs(ctx, false); err != nil {
		return err
	}
	from := time.Now()
	r.log("private-mode: %s without floating IPs", privateHold)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(privateHold):
	}
	until := time.Now()
	if err := r.switchFloatingIPs(ctx, true); err != nil {
		return err
	}
	if err := r.verifyBundle(ctx, "private-mode", true); err != nil {
		return err
	}
	return r.verifyEgress(ctx, from, until, gateway)
}

// switchFloatingIPs sends the switch, waits it out and checks what OpenStack
// shows of it.
func (r *runner) switchFloatingIPs(ctx context.Context, enabled bool) error {
	if err := r.runMutationNoBundle(ctx, fmt.Sprintf("floating_ip_enabled=%v", enabled), func() error {
		return r.patchFloatingIPs(ctx, enabled)
	}); err != nil {
		return err
	}
	c, err := r.getCluster(ctx)
	if err != nil {
		return err
	}
	if privateAddress(c.APIAddress) == enabled {
		return fmt.Errorf("private-mode: api_address is %s with floating_ip_enabled=%v", c.APIAddress, enabled)
	}
	servers, err := r.clusterServers(ctx)
	if err != nil {
		return err
	}
	for _, s := range servers {
		if floating, _ := serverAddrs(s.Addresses); (floating != "") != enabled {
			return fmt.Errorf("private-mode: server %s has floating address %q with floating_ip_enabled=%v", s.Name, floating, enabled)
		}
	}
	r.log("private-mode: floating_ip_enabled=%v on %d servers, api_address %s ✅", enabled, len(servers), c.APIAddress)
	return nil
}

// patchFloatingIPs returns once the cluster record carries the switch: the
// conductor saves it, with UPDATE_IN_PROGRESS, when the cluster stack took the
// update. Until then status and updated_at (bumped by health polling) still
// show the previous op.
func (r *runner) patchFloatingIPs(ctx context.Context, enabled bool) error {
	opts := []clusters.UpdateOpts{{Op: clusters.ReplaceOp, Path: "/floating_ip_enabled", Value: enabled}}
	if _, err := clusters.Update(ctx, r.magnum, r.cfg.clusterName, opts).Extract(); err != nil {
		return fmt.Errorf("patch floating_ip_enabled=%v: %w", enabled, err)
	}
	return waitFor(ctx, labelsSavedTimeout, fmt.Sprintf("floating_ip_enabled=%v saved by the Magnum conductor", enabled), func() (bool, error) {
		c, err := r.getCluster(ctx)
		if err != nil {
			return false, nil
		}
		if strings.HasSuffix(c.Status, "_FAILED") {
			return false, fmt.Errorf("cluster entered %s: %s", c.Status, c.StatusReason)
		}
		return c.FloatingIPEnabled == enabled, nil
	})
}

func privateAddress(apiAddress string) bool {
	u, err := url.Parse(apiAddress)
	if err != nil {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	return ip != nil && ip.IsPrivate()
}

// routerGateway returns the address the cluster router leaves under.
func (r *runner) routerGateway(ctx context.Context, stackID string) (string, error) {
	stack, err := r.resolveStackName(ctx, stackID)
	if err != nil {
		return "", err
	}
	neutron, err := openstack.NewNetworkV2(r.provider, gophercloud.EndpointOpts{Region: r.cfg.region})
	if err != nil {
		return "", fmt.Errorf("locating Neutron (network) endpoint: %w", err)
	}
	pages, err := routers.List(neutron, routers.ListOpts{}).AllPages(ctx)
	if err != nil {
		return "", fmt.Errorf("list routers: %w", err)
	}
	all, err := routers.ExtractRouters(pages)
	if err != nil {
		return "", err
	}
	for _, router := range all {
		if strings.HasPrefix(router.Name, stack+"-") && len(router.GatewayInfo.ExternalFixedIPs) > 0 {
			return router.GatewayInfo.ExternalFixedIPs[0].IPAddress, nil
		}
	}
	return "", fmt.Errorf("private-mode: no router with a gateway found for stack %s", stack)
}

func (r *runner) deployEgressProbe(ctx context.Context) error {
	kc, err := r.k8sClient(ctx)
	if err != nil {
		return err
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: egressNS}}
	if _, err := kc.CoreV1().Namespaces().Create(ctx, ns, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("private-mode: create namespace %s: %w", egressNS, err)
	}
	labels := map[string]string{"app": egressProbe}
	ds := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: egressProbe, Namespace: egressNS},
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					Tolerations: []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
					Containers: []corev1.Container{{
						Name: "probe",
						// The cloud-smoke image: it ships curl.
						Image:   "nginx:1.27-alpine",
						Command: []string{"sh", "-c", egressLoop},
					}},
				},
			},
		},
	}
	if _, err := kc.AppsV1().DaemonSets(egressNS).Create(ctx, ds, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("private-mode: create egress probe: %w", err)
	}
	return waitFor(ctx, 5*time.Minute, "egress probe running on every node", func() (bool, error) {
		got, err := kc.AppsV1().DaemonSets(egressNS).Get(ctx, egressProbe, metav1.GetOptions{})
		if err != nil {
			return false, nil
		}
		return got.Status.DesiredNumberScheduled > 0 && got.Status.NumberReady == got.Status.DesiredNumberScheduled, nil
	})
}

// verifyEgress reads what the probes logged between from and until, when the
// cluster had no floating IPs.
func (r *runner) verifyEgress(ctx context.Context, from, until time.Time, gateway string) error {
	kc, err := r.k8sClient(ctx)
	if err != nil {
		return err
	}
	pods, err := kc.CoreV1().Pods(egressNS).List(ctx, metav1.ListOptions{LabelSelector: "app=" + egressProbe})
	if err != nil {
		return fmt.Errorf("private-mode: list egress probes: %w", err)
	}
	if len(pods.Items) == 0 {
		return fmt.Errorf("private-mode: no egress probe pod left")
	}
	misses := 0
	for _, pod := range pods.Items {
		raw, err := kc.CoreV1().Pods(egressNS).GetLogs(pod.Name, &corev1.PodLogOptions{}).DoRaw(ctx)
		if err != nil {
			return fmt.Errorf("private-mode: logs of the probe on %s: %w", pod.Spec.NodeName, err)
		}
		addrs, missed := egressReadings(string(raw), from, until)
		if len(addrs) != 1 || addrs[0] != gateway {
			return fmt.Errorf("private-mode: pods on %s left under %v while private (%d failed readings), want the router gateway %s",
				pod.Spec.NodeName, addrs, missed, gateway)
		}
		misses += missed
	}
	r.log("private-mode: pods on %d nodes reached the internet under %s while private (%d failed readings) ✅", len(pods.Items), gateway, misses)
	return kc.CoreV1().Namespaces().Delete(ctx, egressNS, metav1.DeleteOptions{})
}

// egressReadings returns the distinct addresses a probe logged between from and
// until, and how many of its readings there failed.
func egressReadings(log string, from, until time.Time) (addrs []string, misses int) {
	seen := map[string]bool{}
	for _, line := range strings.Split(log, "\n") {
		stamp, addr, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			continue
		}
		sec, err := strconv.ParseInt(stamp, 10, 64)
		if err != nil {
			continue
		}
		if at := time.Unix(sec, 0); at.Before(from) || at.After(until) {
			continue
		}
		if net.ParseIP(addr) == nil {
			misses++
			continue
		}
		if !seen[addr] {
			seen[addr] = true
			addrs = append(addrs, addr)
		}
	}
	return addrs, misses
}
