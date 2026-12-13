package clustercleanupdeprecated

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ventus-ag/magnum-bootstrap/internal/host"
	clustercilium "github.com/ventus-ag/magnum-bootstrap/internal/module/cluster-cilium"
	"github.com/ventus-ag/magnum-bootstrap/internal/module/kubecommon"
)

const (
	flannelLabel = "app=flannel"

	// Like podColumns, with the creation time before the name.
	datedPodColumns = `jsonpath={range .items[*]}{.metadata.namespace}{"\t"}{.spec.nodeName}{"\t"}{.spec.hostNetwork}{"\t"}{.status.podIP}{"\t"}{.metadata.ownerReferences[*].controller}{"\t"}{.metadata.creationTimestamp}{"\t"}{.metadata.name}{"\n"}{end}`
	retiredColumns  = `jsonpath={range .items[*]}{.spec.nodeName}{"\t"}{.status.conditions[?(@.type=="Ready")].status}{"\t"}{.status.initContainerStatuses[0].state.terminated.finishedAt}{"\n"}{end}`
)

// finishFlannelReturn restarts the pods a Cilium to flannel return left on
// the Cilium devices the retire DaemonSet deleted. A node is swept once its
// retire pod and its flannel pod are Ready; the pods made before the node
// was cleared are the ones to restart. Nodes whose kubelet reports are waited
// for, Ready or not: a node without a CNI configuration is NotReady until
// flannel writes one.
func finishFlannelReturn(ctx context.Context, executor *host.Executor, marker clustercilium.Marker) ([]host.Change, []string, error) {
	installed, err := executor.RunCapture(kubectl, kubeconfig, "-n", kubecommon.FlannelNamespace, "get", "daemonset",
		kubecommon.FlannelDaemonSet, "--ignore-not-found=true", "-o", "jsonpath={.metadata.creationTimestamp}")
	if err != nil {
		return nil, nil, fmt.Errorf("look up the flannel DaemonSet: %w", err)
	}
	deadline := rolloutDeadline(time.Now(), marker.Created, installed)

	var (
		warnings  []string
		unswept   []string
		restarted int
		flannels  int
		failed    bool
		checkErr  error
	)
	swept := map[string]bool{}
	for {
		var state returnState
		if state, checkErr = flannelReturnState(executor); checkErr == nil {
			flannels = state.flannels
			if fresh := state.unswept(swept); len(fresh) > 0 {
				var sweep sweepResult
				if sweep, checkErr = restartCiliumWiredPods(executor, fresh); checkErr == nil {
					for node := range fresh {
						swept[node] = true
					}
					restarted += sweep.restarted
					failed = failed || sweep.failed
					warnings = append(warnings, sweep.warnings...)
				}
			}
			unswept = nil
			for _, node := range state.nodes {
				if !swept[node] {
					unswept = append(unswept, node)
				}
			}
			if checkErr == nil && flannels > 0 && len(state.waiting(swept)) == 0 {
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
			Summary: fmt.Sprintf("restarted %d pod(s) left on the Cilium network", restarted),
		})
	}
	switch {
	case ctx.Err() != nil:
		return changes, warnings, ctx.Err()
	case checkErr != nil:
		warnings = append(warnings, fmt.Sprintf(
			"the return to flannel could not be checked (%v); it resumes on the next reconcile", checkErr))
	case flannels == 0:
		return changes, warnings, fmt.Errorf(
			"Cilium is gone and no flannel pod is ready: the cluster has no pod network; check the pods in %s",
			kubecommon.FlannelNamespace)
	case len(unswept) > 0:
		warnings = append(warnings, fmt.Sprintf(
			"flannel is not ready on %s; pods left on the Cilium network there restart on the next reconcile",
			strings.Join(unswept, ", ")))
	}

	if checkErr == nil && len(unswept) == 0 && !failed {
		for _, kind := range []string{"daemonset/" + clustercilium.RetireDaemonSet, "configmap/" + clustercilium.MigrationConfigMap} {
			if err := executor.Run(kubectl, kubeconfig, "-n", clustercilium.Namespace, "delete", kind,
				"--ignore-not-found=true"); err != nil {
				warnings = append(warnings, fmt.Sprintf("failed to delete %s: %v", kind, err))
				return changes, warnings, nil
			}
		}
	}
	return changes, warnings, nil
}

// returnState is one reading of a return to flannel.
type returnState struct {
	nodes    []string             // every node of the cluster
	alive    map[string]bool      // nodes whose kubelet reports
	cleared  map[string]time.Time // nodes with a Ready retire pod: when they were cleared
	flannel  map[string]bool      // nodes with a Ready flannel pod
	flannels int
}

// unswept maps the nodes ready to sweep to when they were cleared.
func (s returnState) unswept(swept map[string]bool) map[string]time.Time {
	fresh := map[string]time.Time{}
	for node, at := range s.cleared {
		if s.flannel[node] && !swept[node] {
			fresh[node] = at
		}
	}
	return fresh
}

func (s returnState) waiting(swept map[string]bool) []string {
	var nodes []string
	for _, node := range s.nodes {
		if s.alive[node] && !swept[node] {
			nodes = append(nodes, node)
		}
	}
	return nodes
}

func flannelReturnState(executor *host.Executor) (returnState, error) {
	nodesOut, err := executor.RunCapture(kubectl, kubeconfig, "get", "nodes", "-o",
		fmt.Sprintf(readyColumns, "metadata.name"))
	if err != nil {
		return returnState{}, fmt.Errorf("list the nodes: %w", err)
	}
	retiredOut, err := executor.RunCapture(kubectl, kubeconfig, "-n", clustercilium.Namespace, "get", "pods",
		"-l", clustercilium.RetireLabel, "-o", retiredColumns)
	if err != nil {
		return returnState{}, fmt.Errorf("list the Cilium retire pods: %w", err)
	}
	flannelOut, err := executor.RunCapture(kubectl, kubeconfig, "-n", kubecommon.FlannelNamespace, "get", "pods",
		"-l", flannelLabel, "-o", fmt.Sprintf(readyColumns, "spec.nodeName"))
	if err != nil {
		return returnState{}, fmt.Errorf("list the flannel pods: %w", err)
	}
	return newReturnState(nodesOut, retiredOut, flannelOut), nil
}

func newReturnState(nodesOut, retiredOut, flannelOut string) returnState {
	state := returnState{alive: map[string]bool{}, cleared: map[string]time.Time{}}
	for line := range strings.SplitSeq(nodesOut, "\n") {
		name, status, _ := strings.Cut(line, "\t")
		if name == "" {
			continue
		}
		state.nodes = append(state.nodes, name)
		if status = strings.TrimSpace(status); status == "True" || status == "False" {
			state.alive[name] = true
		}
	}
	sort.Strings(state.nodes)
	for line := range strings.SplitSeq(retiredOut, "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) != 3 || strings.TrimSpace(fields[1]) != "True" {
			continue
		}
		if at, err := time.Parse(time.RFC3339, strings.TrimSpace(fields[2])); err == nil {
			state.cleared[fields[0]] = at
		}
	}
	_, state.flannel = readiness(flannelOut)
	state.flannels = len(state.flannel)
	return state
}

// restartCiliumWiredPods deletes the controller-owned pods of the given nodes
// made before the node was cleared. An error means nothing was deleted.
func restartCiliumWiredPods(executor *host.Executor, cleared map[string]time.Time) (sweepResult, error) {
	pods, err := executor.RunCapture(kubectl, kubeconfig, "get", "pods", "-A",
		"--field-selector=status.phase!=Succeeded,status.phase!=Failed", "-o", datedPodColumns)
	if err != nil {
		return sweepResult{}, fmt.Errorf("list the pods: %w", err)
	}
	restart, orphans := ciliumWiredPods(pods, cleared)
	result := deletePods(executor, restart)
	for _, pod := range orphans {
		result.warnings = append(result.warnings, fmt.Sprintf(
			"pod %s has no controller and is still on the Cilium network; recreate it to reconnect it", pod))
	}
	return result, nil
}

// ciliumWiredPods picks, on the cleared nodes, the pod-network pods made
// before their node was cleared: restart maps a namespace to the
// controller-owned ones, orphans lists the pods nothing would recreate.
func ciliumWiredPods(pods string, cleared map[string]time.Time) (restart map[string][]string, orphans []string) {
	restart = map[string][]string{}
	for line := range strings.SplitSeq(pods, "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) != 7 {
			continue
		}
		namespace, node, hostNetwork, podIP, controlled, created, name := fields[0], fields[1], fields[2], fields[3], fields[4], fields[5], fields[6]
		if !objectName.MatchString(namespace) || !objectName.MatchString(name) {
			continue
		}
		at, onCleared := cleared[node]
		if hostNetwork == "true" || podIP == "" || !onCleared {
			continue
		}
		if made, err := time.Parse(time.RFC3339, created); err != nil || !made.Before(at) {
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
