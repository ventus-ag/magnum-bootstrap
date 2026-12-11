package clustercleanupdeprecated

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/ventus-ag/magnum-bootstrap/internal/host"
	clustercilium "github.com/ventus-ag/magnum-bootstrap/internal/module/cluster-cilium"
)

const (
	kubeconfig = "--kubeconfig=/etc/kubernetes/admin.conf"

	podDeleteBatch = 50
	readyColumns   = `jsonpath={range .items[*]}{.%s}{"\t"}{.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}`
	// Namespace and name frame each line: RunCapture trims its output, which
	// would eat an empty first or last column. No column is free text: one
	// that is (an owner's kind) lets whoever creates a pod write tabs and
	// newlines into it, and with them rows of their own.
	podColumns = `jsonpath={range .items[*]}{.metadata.namespace}{"\t"}{.spec.nodeName}{"\t"}{.spec.hostNetwork}{"\t"}{.status.podIP}{"\t"}{.metadata.ownerReferences[*].controller}{"\t"}{.metadata.name}{"\n"}{end}`
)

var (
	kubectl              = "/srv/magnum/bin/kubectl"
	ciliumRolloutTimeout = 10 * time.Minute
	ciliumPollInterval   = 5 * time.Second

	// What the API server lets a namespace or a pod be called. Nothing else
	// reaches the kubectl command line.
	objectName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)
)

// finishCiliumMigration restarts the pods a flannel to Cilium switch left
// wired to flannel: Cilium only manages pods whose sandbox it created. It
// waits for Ready nodes only, and only until the rollout deadline.
func finishCiliumMigration(ctx context.Context, executor *host.Executor) ([]host.Change, []string, error) {
	created := func(kind, name string) (string, error) {
		return executor.RunCapture(kubectl, kubeconfig, "-n", clustercilium.Namespace, "get", kind, name,
			"--ignore-not-found=true", "-o", "jsonpath={.metadata.creationTimestamp}")
	}
	switched, err := created("configmap", clustercilium.MigrationConfigMap)
	if err != nil {
		return nil, nil, fmt.Errorf("look up the CNI migration marker: %w", err)
	}
	if switched == "" {
		return nil, nil, nil
	}
	installed, err := created("daemonset", clustercilium.DaemonSet)
	if err != nil {
		return nil, nil, fmt.Errorf("look up the Cilium DaemonSet: %w", err)
	}
	deadline := rolloutDeadline(time.Now(), switched, installed)

	var (
		warnings  []string
		unswept   []string
		restarted int
		agents    int
		failed    bool
		checkErr  error
	)
	swept := map[string]bool{}
	for {
		var state agentState
		if state, checkErr = ciliumAgentReadiness(executor); checkErr == nil {
			agents = len(state.agents)
			if fresh := state.unsweptAgents(swept); len(fresh) > 0 {
				var sweep sweepResult
				if sweep, checkErr = restartFlannelWiredPods(executor, fresh); checkErr == nil {
					retireFlannelBridges(executor, fresh)
					for node := range fresh {
						swept[node] = true
					}
					restarted += sweep.restarted
					failed = failed || sweep.failed
					warnings = append(warnings, sweep.warnings...)
				}
			}
			unswept = state.unswept(swept)
			if checkErr == nil && len(state.agents) > 0 && len(state.waiting) == 0 {
				break
			}
		}
		if !time.Now().Before(deadline) || !pause(ctx, ciliumPollInterval) {
			break
		}
	}

	var changes []host.Change
	if restarted > 0 {
		changes = append(changes, host.Change{
			Action:  host.ActionRestart,
			Summary: fmt.Sprintf("restarted %d pod(s) still wired to flannel", restarted),
		})
	}
	switch {
	case ctx.Err() != nil:
		return changes, warnings, ctx.Err()
	case checkErr != nil:
		warnings = append(warnings, fmt.Sprintf(
			"the Cilium migration could not be checked (%v); it resumes on the next reconcile", checkErr))
	case agents == 0:
		return changes, warnings, fmt.Errorf(
			"flannel is gone and no Cilium agent is ready: the cluster has no pod network; check the %s pods in %s",
			clustercilium.DaemonSet, clustercilium.Namespace)
	case len(unswept) > 0:
		warnings = append(warnings, fmt.Sprintf(
			"Cilium is not ready on %s; pods still wired to flannel there restart on the next reconcile",
			strings.Join(unswept, ", ")))
	}

	if checkErr == nil && len(unswept) == 0 && !failed {
		if err := executor.Run(kubectl, kubeconfig, "-n", clustercilium.Namespace, "delete", "configmap",
			clustercilium.MigrationConfigMap, "--ignore-not-found=true"); err != nil {
			warnings = append(warnings, fmt.Sprintf("failed to clear the CNI migration marker: %v", err))
		}
	}
	return changes, warnings, nil
}

// rolloutDeadline is ciliumRolloutTimeout after the later of the switch and
// the Cilium install: a run that resumes an older switch installs Cilium only
// now. Without an install the rollout has not begun.
func rolloutDeadline(now time.Time, switched, installed string) time.Time {
	start, err := time.Parse(time.RFC3339, installed)
	if err != nil {
		return now.Add(ciliumRolloutTimeout)
	}
	if marker, err := time.Parse(time.RFC3339, switched); err == nil && marker.After(start) {
		start = marker
	}
	return start.Add(ciliumRolloutTimeout)
}

// retireFlannelBridges deletes, through the agent of each node, a cni0 that
// came back there: flannel's CNI configuration outlives the retire-flannel
// init container until the agent replaces it, and a pod sandbox made in
// between rebuilds the bridge. Best effort: only a reboot removes it otherwise.
func retireFlannelBridges(executor *host.Executor, nodes map[string]bool) {
	agents, err := executor.RunCapture(kubectl, kubeconfig, "-n", clustercilium.Namespace, "get", "pods",
		"-l", "k8s-app="+clustercilium.DaemonSet, "-o",
		`jsonpath={range .items[*]}{.spec.nodeName}{"\t"}{.metadata.name}{"\n"}{end}`)
	if err != nil {
		return
	}
	for _, line := range strings.Split(agents, "\n") {
		node, pod, _ := strings.Cut(line, "\t")
		if !nodes[node] || !objectName.MatchString(pod) {
			continue
		}
		if err := executor.Run(kubectl, kubeconfig, "-n", clustercilium.Namespace, "exec", pod, "-c", "cilium-agent", "--",
			"sh", "-c", "! ip link show cni0 >/dev/null 2>&1 || ip link delete cni0"); err != nil && executor.Logger != nil {
			executor.Logger.Warnf("cluster-cleanup-deprecated: a cni0 bridge may be left on %s: %v", node, err)
		}
	}
}

// pause waits out d and reports false when ctx ended first.
func pause(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// agentState is one reading of where the Cilium agents run.
type agentState struct {
	nodes   []string        // every node of the cluster
	agents  map[string]bool // nodes with a ready agent
	waiting []string        // Ready nodes without one: worth waiting for
}

func (s agentState) unsweptAgents(swept map[string]bool) map[string]bool {
	fresh := map[string]bool{}
	for node := range s.agents {
		if !swept[node] {
			fresh[node] = true
		}
	}
	return fresh
}

func (s agentState) unswept(swept map[string]bool) []string {
	var nodes []string
	for _, node := range s.nodes {
		if !swept[node] {
			nodes = append(nodes, node)
		}
	}
	return nodes
}

func ciliumAgentReadiness(executor *host.Executor) (agentState, error) {
	nodesOut, err := executor.RunCapture(kubectl, kubeconfig, "get", "nodes", "-o",
		fmt.Sprintf(readyColumns, "metadata.name"))
	if err != nil {
		return agentState{}, fmt.Errorf("list the nodes: %w", err)
	}
	agentsOut, err := executor.RunCapture(kubectl, kubeconfig, "-n", clustercilium.Namespace, "get", "pods",
		"-l", "k8s-app="+clustercilium.DaemonSet, "-o", fmt.Sprintf(readyColumns, "spec.nodeName"))
	if err != nil {
		return agentState{}, fmt.Errorf("list the Cilium agents: %w", err)
	}
	return newAgentState(nodesOut, agentsOut), nil
}

func newAgentState(nodesOut, agentsOut string) agentState {
	nodes, readyNodes := readiness(nodesOut)
	_, agents := readiness(agentsOut)
	state := agentState{nodes: nodes, agents: agents}
	for _, node := range nodes {
		if readyNodes[node] && !agents[node] {
			state.waiting = append(state.waiting, node)
		}
	}
	return state
}

// readiness parses "name<TAB>status" lines into the sorted names and the
// subset whose Ready condition is True.
func readiness(out string) ([]string, map[string]bool) {
	var names []string
	ready := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		name, status, _ := strings.Cut(line, "\t")
		if name == "" {
			continue
		}
		names = append(names, name)
		if strings.TrimSpace(status) == "True" {
			ready[name] = true
		}
	}
	sort.Strings(names)
	return names, ready
}

type sweepResult struct {
	restarted int
	failed    bool
	warnings  []string
}

// restartFlannelWiredPods deletes the controller-owned pods of nodes that
// Cilium does not manage. An error means nothing was deleted.
func restartFlannelWiredPods(executor *host.Executor, nodes map[string]bool) (sweepResult, error) {
	endpoints, err := executor.RunCapture(kubectl, kubeconfig, "get", "ciliumendpoints.cilium.io", "-A", "-o",
		`jsonpath={range .items[*]}{.metadata.namespace}{"/"}{.metadata.name}{"\n"}{end}`)
	if err != nil {
		return sweepResult{}, fmt.Errorf("list the Cilium endpoints: %w", err)
	}
	pods, err := executor.RunCapture(kubectl, kubeconfig, "get", "pods", "-A",
		"--field-selector=status.phase!=Succeeded,status.phase!=Failed", "-o", podColumns)
	if err != nil {
		return sweepResult{}, fmt.Errorf("list the pods: %w", err)
	}

	var result sweepResult
	restart, orphans := flannelWiredPods(pods, endpoints, nodes)
	for _, pod := range orphans {
		result.warnings = append(result.warnings, fmt.Sprintf(
			"pod %s has no controller and is still wired to flannel; recreate it to reconnect it", pod))
	}
	namespaces := make([]string, 0, len(restart))
	for ns := range restart {
		namespaces = append(namespaces, ns)
	}
	sort.Strings(namespaces)
	for _, ns := range namespaces {
		names := restart[ns]
		for start := 0; start < len(names); start += podDeleteBatch {
			batch := names[start:min(start+podDeleteBatch, len(names))]
			args := append([]string{kubeconfig, "-n", ns, "delete", "pod", "--wait=false", "--ignore-not-found=true", "--"}, batch...)
			if err := executor.Run(kubectl, args...); err != nil {
				result.failed = true
				result.warnings = append(result.warnings, fmt.Sprintf("failed to restart pods of namespace %s: %v", ns, err))
				continue
			}
			result.restarted += len(batch)
		}
	}
	return result, nil
}

// flannelWiredPods picks, on the given nodes, the pods that hold a pod
// network address Cilium does not manage: restart maps a namespace to its
// controller-owned pods, orphans lists the pods nothing would recreate.
// Host-network pods never used the pod network; a pod without an address has
// no sandbox yet.
func flannelWiredPods(pods, endpoints string, nodes map[string]bool) (restart map[string][]string, orphans []string) {
	managed := map[string]bool{}
	for _, line := range strings.Split(endpoints, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			managed[line] = true
		}
	}
	restart = map[string][]string{}
	for _, line := range strings.Split(pods, "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) != 6 {
			continue
		}
		namespace, node, hostNetwork, podIP, controlled, name := fields[0], fields[1], fields[2], fields[3], fields[4], fields[5]
		if !objectName.MatchString(namespace) || !objectName.MatchString(name) {
			continue
		}
		if hostNetwork == "true" || podIP == "" || !nodes[node] || managed[namespace+"/"+name] {
			continue
		}
		if !strings.Contains(controlled, "true") {
			orphans = append(orphans, namespace+"/"+name)
			continue
		}
		restart[namespace] = append(restart[namespace], name)
	}
	return restart, orphans
}
