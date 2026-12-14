package clustercilium

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ventus-ag/magnum-bootstrap/internal/config"
	"github.com/ventus-ag/magnum-bootstrap/internal/host"
	"github.com/ventus-ag/magnum-bootstrap/internal/module/kubecommon"
	"github.com/ventus-ag/magnum-bootstrap/internal/moduleapi"
)

const (
	// RetireDaemonSet clears, node by node, what the Cilium agent left on the
	// host. Its pod is Ready once a node is clear; cluster-cleanup-deprecated
	// removes it when every node is.
	RetireDaemonSet = "magnum-cilium-retire"
	RetireLabel     = "app=" + RetireDaemonSet

	AgentLabel     = "k8s-app=" + DaemonSet
	envoyDaemonSet = "cilium-envoy"

	operatorDeployment = "cilium-operator"
	operatorLabel      = "io.cilium/app=operator"
	// The operator taints every node whose agent is not ready; nothing
	// removes the taint once Cilium is gone.
	agentNotReadyTaint = "node.cilium.io/agent-not-ready"

	// MarkerColumns reads MigrationConfigMap as "created<TAB>from".
	MarkerColumns = `jsonpath={.metadata.creationTimestamp}{"\t"}{.data.from}`
)

// nodeName is what the API server lets a node be called.
var nodeName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)

var (
	// ciliumInTheWay keeps flannel out of a run whose handBack failed: it
	// would come up next to Cilium agents nobody stopped.
	ciliumInTheWay atomic.Bool

	retireManifestFile = "/var/lib/magnum/cilium-retire.json"
	retireWait         = 3 * time.Minute
	retirePoll         = 5 * time.Second
)

// CiliumInTheWay reports whether this run failed to retire Cilium.
func CiliumInTheWay() bool {
	return ciliumInTheWay.Load()
}

// errReturnRefused marks a cluster the preflight found unfit for flannel.
// Nothing was touched: it stays on Cilium and the run goes on.
var errReturnRefused = errors.New("the cluster cannot move back to flannel yet")

// Marker is MigrationConfigMap: when a switch began and the driver its pods
// are still wired to. A zero Marker is no switch.
type Marker struct {
	Created string
	From    string
}

// ParseMarker reads the MarkerColumns output.
func ParseMarker(out string) Marker {
	created, from, _ := strings.Cut(strings.TrimSpace(out), "\t")
	return Marker{Created: created, From: from}
}

func runHandBack(ctx context.Context, cfg config.Config, req moduleapi.Request) (moduleapi.Result, error) {
	changes, warnings, err := handBack(ctx, cfg, host.NewExecutor(req.Apply, req.Logger))
	switch {
	case errors.Is(err, errReturnRefused):
		if req.Logger != nil {
			req.Logger.Warnf("cluster-cilium: %v", err)
		}
		return moduleapi.Result{Warnings: append(warnings, err.Error())}, nil
	case err != nil && req.Apply:
		ciliumInTheWay.Store(true)
		return moduleapi.Result{Changes: changes, Warnings: warnings}, err
	case err != nil:
		if req.Logger != nil {
			req.Logger.Warnf("cluster-cilium: the return to flannel could not be checked: %v", err)
		}
	}
	if !req.Apply {
		previewDriver.Store(config.FlannelDriver)
	}
	return moduleapi.Result{Changes: changes, Warnings: warnings}, nil
}

// handBack commits master-0 to flannel, then stops Cilium and clears the
// nodes itself: Pulumi uninstalls the Cilium release only at the end of the
// run, after flannel is installed, and flannel cannot set up next to the
// devices and CNI configuration Cilium leaves behind.
func handBack(ctx context.Context, cfg config.Config, executor *host.Executor) ([]host.Change, []string, error) {
	committed, _ := config.CommittedNetworkDriver()
	pending := committed.Driver == config.CiliumDriver
	out, err := executor.RunCapture(kubectl, kubeconfig, "-n", Namespace, "get", "configmap", MigrationConfigMap,
		"--ignore-not-found=true", "-o", MarkerColumns)
	if err != nil {
		if pending {
			return nil, nil, fmt.Errorf("look up the CNI migration marker: %w", err)
		}
		return nil, []string{fmt.Sprintf("a return to flannel left half done could not be checked: %v", err)}, nil
	}
	// A marker from Cilium is a return a run began, maybe on a master-0
	// since replaced: past refusing.
	resuming := ParseMarker(out).From == config.CiliumDriver
	if !pending && !resuming {
		return nil, nil, nil
	}

	var changes []host.Change
	if !resuming {
		unfit, err := preflightReturn(ctx, cfg)
		if err != nil {
			return nil, nil, err
		}
		if unfit != "" {
			return nil, nil, fmt.Errorf("%w, it stays on Cilium: %s", errReturnRefused, unfit)
		}
		// The marker goes first: it is what resumes the return once the
		// commitment says flannel.
		if err := recordMigration(executor, config.CiliumDriver); err != nil {
			return nil, nil, err
		}
	}
	commitment, err := commit(executor, cfg, config.FlannelDriver)
	if err != nil {
		return nil, nil, fmt.Errorf("record the return to flannel: %w", err)
	}
	if commitment != nil {
		changes = append(changes, *commitment)
	}
	retired, err := retireCilium(ctx, cfg, executor)
	return append(changes, retired...), nil, err
}

// commit records driver in AdoptedDriverFile. The generation never goes
// down: a replayed definition may carry an older one.
func commit(executor *host.Executor, cfg config.Config, driver string) (*host.Change, error) {
	committed, _ := config.CommittedNetworkDriver()
	return executor.EnsureFile(config.AdoptedDriverFile, []byte(config.DriverCommitment{
		Driver: driver, Generation: max(committed.Generation, cfg.Shared.NetworkDriverGeneration),
	}.String()), 0o644)
}

// recordMigration recreates the marker: the wait for the rollout is dated
// from it, also when this resumes an older switch.
func recordMigration(executor *host.Executor, from string) error {
	if err := executor.Run(kubectl, kubeconfig, "-n", Namespace, "delete", "configmap", MigrationConfigMap,
		"--ignore-not-found=true"); err != nil {
		return fmt.Errorf("reset the CNI migration marker: %w", err)
	}
	if err := executor.Run(kubectl, kubeconfig, "-n", Namespace, "create", "configmap", MigrationConfigMap,
		"--from-literal=from="+from); err != nil {
		return fmt.Errorf("record the CNI migration: %w", err)
	}
	return nil
}

// preflightReturn returns what makes the cluster unfit for flannel, or "".
func preflightReturn(ctx context.Context, cfg config.Config) (string, error) {
	if err := probeChartRepo(ctx, kubecommon.FlannelChartRepo); err != nil {
		return fmt.Sprintf("the flannel chart repository %s is unreachable: %v", kubecommon.FlannelChartRepo, err), nil
	}
	// Without them no flannel pod ever starts, and Cilium is gone by then.
	for _, image := range kubecommon.FlannelImages(cfg.Shared.ContainerInfraPrefix) {
		if err := probeImage(ctx, image); err != nil {
			return fmt.Sprintf("the image %s cannot be pulled: %v", image, err), nil
		}
	}
	return "", nil
}

// retireCilium stops the agents, then starts RetireDaemonSet and waits,
// bounded, for it to clear the Ready nodes.
func retireCilium(ctx context.Context, cfg config.Config, executor *host.Executor) ([]host.Change, error) {
	image, err := retireImage(executor, cfg)
	if err != nil {
		return nil, err
	}
	var changes []host.Change
	agents, err := daemonSetExists(executor, Namespace, DaemonSet)
	if err != nil {
		return nil, fmt.Errorf("look up Cilium: %w", err)
	}
	if agents {
		// The operator first: it would taint each node its agent leaves.
		if err := executor.Run(kubectl, kubeconfig, "-n", Namespace, "delete", "deployment", operatorDeployment,
			"--ignore-not-found=true", deleteTimeout); err != nil {
			return nil, fmt.Errorf("remove the Cilium operator: %w", err)
		}
		if err := executor.Run(kubectl, kubeconfig, "-n", Namespace, "wait", "--for=delete", "pod", "-l", operatorLabel,
			deleteTimeout); err != nil && executor.Logger != nil {
			executor.Logger.Warnf("cluster-cilium: Cilium operator still terminating: %v", err)
		}
		for _, ds := range []string{DaemonSet, envoyDaemonSet} {
			if err := executor.Run(kubectl, kubeconfig, "-n", Namespace, "delete", "daemonset", ds,
				"--ignore-not-found=true", deleteTimeout); err != nil {
				return nil, fmt.Errorf("remove the %s DaemonSet: %w", ds, err)
			}
		}
		// An agent on a node that is down never finishes terminating; the
		// retire pod waits there for it to stop.
		if err := executor.Run(kubectl, kubeconfig, "-n", Namespace, "wait", "--for=delete", "pod", "-l", AgentLabel,
			deleteTimeout); err != nil && executor.Logger != nil {
			executor.Logger.Warnf("cluster-cilium: Cilium agents still terminating: %v", err)
		}
		changes = append(changes, host.Change{
			Action:  host.ActionDelete,
			Summary: "removed the Cilium agents ahead of the flannel install",
		})
	}

	untainted, err := clearAgentTaint(executor)
	if err != nil {
		return changes, err
	}
	changes = append(changes, untainted...)

	manifest, err := json.Marshal(retireDaemonSet(image))
	if err != nil {
		return changes, err
	}
	written, err := executor.EnsureFile(retireManifestFile, manifest, 0o644)
	if err != nil {
		return changes, fmt.Errorf("write the Cilium retire manifest: %w", err)
	}
	if err := executor.Run(kubectl, kubeconfig, "apply", "-f", retireManifestFile); err != nil {
		return changes, fmt.Errorf("start clearing Cilium from the nodes: %w", err)
	}
	if written != nil {
		changes = append(changes, host.Change{
			Action:  host.ActionCreate,
			Summary: "started clearing what Cilium left on the nodes",
		})
	}
	if executor.Apply {
		waitRetired(ctx, executor)
	}
	return changes, nil
}

// clearAgentTaint removes the operator's agent-not-ready taint from every
// node that carries it.
func clearAgentTaint(executor *host.Executor) ([]host.Change, error) {
	out, err := executor.RunCapture(kubectl, kubeconfig, "get", "nodes", "-o",
		`jsonpath={range .items[*]}{.metadata.name}{"\t"}{.spec.taints[*].key}{"\n"}{end}`)
	if err != nil {
		return nil, fmt.Errorf("list the node taints: %w", err)
	}
	var changes []host.Change
	for line := range strings.SplitSeq(out, "\n") {
		node, keys, _ := strings.Cut(line, "\t")
		if !nodeName.MatchString(node) || !slices.Contains(strings.Fields(keys), agentNotReadyTaint) {
			continue
		}
		if err := executor.Run(kubectl, kubeconfig, "taint", "nodes", node, agentNotReadyTaint+"-"); err != nil {
			return changes, fmt.Errorf("remove the Cilium taint from %s: %w", node, err)
		}
		changes = append(changes, host.Change{Action: host.ActionUpdate, Summary: "removed the Cilium agent taint from " + node})
	}
	return changes, nil
}

// retireImage is the agent image, which every node that ran Cilium holds.
func retireImage(executor *host.Executor, cfg config.Config) (string, error) {
	for _, lookup := range [][]string{
		{DaemonSet, `jsonpath={.spec.template.spec.containers[?(@.name=="cilium-agent")].image}`},
		{RetireDaemonSet, `jsonpath={.spec.template.spec.containers[0].image}`},
	} {
		out, err := executor.RunCapture(kubectl, kubeconfig, "-n", Namespace, "get", "daemonset", lookup[0],
			"--ignore-not-found=true", "-o", lookup[1])
		if err != nil {
			return "", fmt.Errorf("look up the Cilium image: %w", err)
		}
		if image := strings.TrimSpace(out); image != "" && !strings.ContainsAny(image, " \t\n") {
			return image, nil
		}
	}
	return requiredImages(cfg, chartVersion(cfg.Shared.KubeTag))[0], nil
}

// waitRetired waits until every node whose kubelet reports has a Ready
// retire pod, so flannel starts on clear nodes. A node turns NotReady once its
// CNI configuration is gone, and is waited for still. A node it does not wait
// for is cleared later and swept by cluster-cleanup-deprecated.
func waitRetired(ctx context.Context, executor *host.Executor) {
	deadline := time.Now().Add(retireWait)
	for {
		nodes, err := executor.RunCapture(kubectl, kubeconfig, "get", "nodes", "-o", readyColumns("metadata.name"))
		if err == nil {
			var pods string
			pods, err = executor.RunCapture(kubectl, kubeconfig, "-n", Namespace, "get", "pods", "-l", RetireLabel,
				"-o", readyColumns("spec.nodeName"))
			if err == nil && len(uncleared(nodes, pods)) == 0 {
				return
			}
		}
		if !time.Now().Before(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(retirePoll):
		}
	}
}

func readyColumns(name string) string {
	return fmt.Sprintf(`jsonpath={range .items[*]}{.%s}{"\t"}{.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}`, name)
}

// uncleared lists the nodes whose kubelet reports (Ready True or False)
// without a Ready retire pod, from "name<TAB>Ready" lines.
func uncleared(nodes, pods string) []string {
	cleared := map[string]bool{}
	for line := range strings.SplitSeq(pods, "\n") {
		if node, status, _ := strings.Cut(line, "\t"); node != "" && strings.TrimSpace(status) == "True" {
			cleared[node] = true
		}
	}
	var waiting []string
	for line := range strings.SplitSeq(nodes, "\n") {
		node, status, _ := strings.Cut(line, "\t")
		status = strings.TrimSpace(status)
		if node != "" && (status == "True" || status == "False") && !cleared[node] {
			waiting = append(waiting, node)
		}
	}
	return waiting
}

// retireScript clears a node once its agent is gone. The CNI configuration
// and the VXLAN device must go: containerd takes the first configuration by
// name, and cilium_vxlan holds the port flannel.1 binds. tcx programs, on the
// node's own NIC too, are detached by unpinning their links. iptables rules go
// by iptables-restore, which parses their quoting itself; legacy tables only
// when loaded, as reading them loads them. What the leftover check looks at
// goes last, so a node cleared half way is cleared again. RETIRE_ROOT only
// moves the paths for the tests.
const retireScript = `r=${RETIRE_ROOT:-}
while grep -qx cilium-agent $r/proc/[0-9]*/comm 2>/dev/null; do sleep 2; done
cni=$r/host/etc/cni/net.d
if [ ! -e $cni/05-cilium.conflist ] && [ ! -d $r/sys/fs/bpf/cilium ] &&
   ! ip link show cilium_host >/dev/null 2>&1 && ! ip link show cilium_vxlan >/dev/null 2>&1; then
  exit 0
fi
links=$(ip -o link show | sed -n 's/^[0-9]*: \([^:@]*\)[:@].*/\1/p')
for l in $links; do
  case "$l" in lxc*) ip link delete "$l" ;; esac
done
for l in $links; do
  for h in ingress egress; do
    if tc filter show dev "$l" "$h" 2>/dev/null | grep -q cil_; then tc filter del dev "$l" "$h"; fi
  done
done
for t in 2004 2005; do
  while ip rule del table $t 2>/dev/null; do :; done
  ip route flush table $t 2>/dev/null
done
for f in iptables ip6tables; do
  for m in nft legacy; do
    command -v $f-$m-save >/dev/null 2>&1 || continue
    if [ $m = legacy ]; then
      names=$r/proc/net/ip_tables_names
      [ $f = ip6tables ] && names=$r/proc/net/ip6_tables_names
      [ -s $names ] || continue
    fi
    for t in raw mangle nat filter; do
      rules=$($f-$m-save -t $t 2>/dev/null) || continue
      chains=$(printf '%s\n' "$rules" | sed -n 's/^:\(CILIUM_[^ ]*\) .*/\1/p')
      [ -n "$chains" ] || continue
      {
        echo "*$t"
        printf '%s\n' "$rules" | grep '^-A ' | grep -v '^-A CILIUM_' | grep -e '-j CILIUM_' | sed 's/^-A /-D /'
        for c in $chains; do echo "-F $c"; done
        for c in $chains; do echo "-X $c"; done
        echo COMMIT
      } | $f-$m-restore --noflush || exit 1
    done
  done
done
rm -f $r/sys/fs/bpf/tc/globals/cilium_*
for l in cilium_host cilium_vxlan cilium_geneve; do
  if ip link show "$l" >/dev/null 2>&1; then ip link delete "$l" || exit 1; fi
done
rm -rf $r/sys/fs/bpf/cilium || exit 1
rm -f $cni/05-cilium.conflist $cni/05-cilium.conf $cni/*.cilium_bak || exit 1
`

func retireDaemonSet(image string) map[string]any {
	labels := map[string]any{"app": RetireDaemonSet}
	hostPath := func(name, path, kind string) map[string]any {
		return map[string]any{"name": name, "hostPath": map[string]any{"path": path, "type": kind}}
	}
	return map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "DaemonSet",
		"metadata":   map[string]any{"name": RetireDaemonSet, "namespace": Namespace, "labels": labels},
		"spec": map[string]any{
			"selector": map[string]any{"matchLabels": labels},
			"template": map[string]any{
				"metadata": map[string]any{"labels": labels},
				"spec": map[string]any{
					// The host's network, and its processes to see the agent.
					"hostNetwork":                   true,
					"hostPID":                       true,
					"priorityClassName":             "system-node-critical",
					"terminationGracePeriodSeconds": 1,
					"tolerations":                   []any{map[string]any{"operator": "Exists"}},
					"initContainers": []any{map[string]any{
						"name":    "retire-cilium",
						"image":   image,
						"command": []any{"sh", "-c", retireScript},
						"securityContext": map[string]any{
							"privileged":     true,
							"seLinuxOptions": map[string]any{"level": "s0", "type": "spc_t"},
						},
						"volumeMounts": []any{
							map[string]any{"name": "cni-conf", "mountPath": "/host/etc/cni/net.d"},
							map[string]any{"name": "bpf", "mountPath": "/sys/fs/bpf", "mountPropagation": "HostToContainer"},
							map[string]any{"name": "xtables-lock", "mountPath": "/run/xtables.lock"},
						},
					}},
					"containers": []any{map[string]any{
						"name":    "cleared",
						"image":   image,
						"command": []any{"sleep", "2147483647"},
						"resources": map[string]any{
							"requests": map[string]any{"cpu": "1m", "memory": "8Mi"},
						},
					}},
					"volumes": []any{
						hostPath("cni-conf", "/etc/cni/net.d", "DirectoryOrCreate"),
						hostPath("bpf", "/sys/fs/bpf", "DirectoryOrCreate"),
						hostPath("xtables-lock", "/run/xtables.lock", "FileOrCreate"),
					},
				},
			},
		},
	}
}
