package clustercleanupdeprecated

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ventus-ag/magnum-bootstrap/internal/config"
	"github.com/ventus-ag/magnum-bootstrap/internal/host"
	"github.com/ventus-ag/magnum-bootstrap/internal/moduleapi"
)

func TestNewAgentState(t *testing.T) {
	nodes := "node-b\tTrue\nnode-a\tTrue\nnode-c\tFalse\nnode-d\tUnknown\n"
	agents := "node-a\tTrue\nnode-b\tFalse\n\t\n"

	state := newAgentState(nodes, agents)

	if want := []string{"node-a", "node-b", "node-c", "node-d"}; !reflect.DeepEqual(state.nodes, want) {
		t.Errorf("nodes = %v, want %v", state.nodes, want)
	}
	if want := map[string]bool{"node-a": true}; !reflect.DeepEqual(state.agents, want) {
		t.Errorf("agents = %v, want %v", state.agents, want)
	}
	if want := []string{"node-b"}; !reflect.DeepEqual(state.waiting, want) {
		t.Errorf("waiting = %v, want only the Ready node without an agent (%v)", state.waiting, want)
	}
	swept := map[string]bool{"node-a": true}
	if want := []string{"node-b", "node-c", "node-d"}; !reflect.DeepEqual(state.unswept(swept), want) {
		t.Errorf("unswept = %v, want %v", state.unswept(swept), want)
	}
	if fresh := state.unsweptAgents(swept); len(fresh) != 0 {
		t.Errorf("unsweptAgents = %v, want none", fresh)
	}
}

func TestFlannelWiredPods(t *testing.T) {
	pods := strings.Join([]string{
		"default\tnode-a\t\t10.100.0.5\ttrue\tweb-1",               // flannel pod: restart
		"default\tnode-a\t\t10.100.0.6\ttrue\tweb-2",               // already on Cilium
		"default\tnode-b\t\t10.100.1.5\ttrue\tdb-0",                // agent not ready there yet
		"default\tnode-a\t\t10.100.0.7\t\tdebug",                   // nothing would recreate it
		"default\tnode-a\t\t10.100.0.9\tfalse\tadopted",            // owned, by no controller
		"kube-system\tnode-a\ttrue\t10.0.0.4\ttrue\tkube-proxy-x",  // host network
		"kube-system\tnode-a\t\t10.100.0.8\tfalse true\tcoredns-1", // restart
		"default\tnode-a\t\t\ttrue\tattaching",                     // no sandbox yet
		"default\t\t\t\ttrue\tpending",                             // not scheduled
		// Rows only a forged column could produce never reach kubectl.
		"default\tnode-a\t\t10.100.0.10\ttrue\t--all",
		"--namespace=kube-system\tnode-a\t\t10.100.0.11\ttrue\tvictim",
		"default\tnode-a\t\t10.100.0.12\ttrue\tUpper",
		"malformed line",
		"",
	}, "\n")
	endpoints := "default/web-2\n\n"

	restart, orphans := flannelWiredPods(pods, endpoints, map[string]bool{"node-a": true})

	for _, names := range restart {
		sort.Strings(names)
	}
	wantRestart := map[string][]string{
		"default":     {"web-1"},
		"kube-system": {"coredns-1"},
	}
	if !reflect.DeepEqual(restart, wantRestart) {
		t.Errorf("restart = %v, want %v", restart, wantRestart)
	}
	if want := []string{"default/debug", "default/adopted"}; !reflect.DeepEqual(orphans, want) {
		t.Errorf("orphans = %v, want %v", orphans, want)
	}
}

func TestFlannelWiredPodsLeavesAManagedClusterAlone(t *testing.T) {
	pods := "default\tnode-a\t\t10.100.0.5\ttrue\tweb-1\ndefault\tnode-b\t\t10.100.1.5\ttrue\tweb-2\n"
	endpoints := "default/web-1\ndefault/web-2\n"

	restart, orphans := flannelWiredPods(pods, endpoints, map[string]bool{"node-a": true, "node-b": true})

	if len(restart) != 0 || len(orphans) != 0 {
		t.Fatalf("restart = %v, orphans = %v, want none", restart, orphans)
	}
}

// fakeCluster answers the kubectl calls of finishCiliumMigration from files
// in a directory; a missing file fails the call.
type fakeCluster struct {
	t   *testing.T
	dir string
}

func newFakeCluster(t *testing.T) fakeCluster {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
dir="` + dir + `"
echo "$*" >> "$dir/calls"
case "$*" in
  *"get configmap"*) cat "$dir/marker" 2>/dev/null; exit 0 ;;
  *"get daemonset"*) cat "$dir/installed" 2>/dev/null; exit 0 ;;
  *"get nodes"*) cat "$dir/nodes" ;;
  *"app=magnum-cilium-retire"*) cat "$dir/retired" ;;
  *"app=flannel"*) cat "$dir/flannels" ;;
  *"k8s-app=cilium"*"metadata.name"*) cat "$dir/agent-pods" ;;
  *" exec "*) ;;
  *"k8s-app=cilium"*) cat "$dir/agents" ;;
  *"get ciliumendpoints"*) cat "$dir/endpoints" ;;
  *"get pods -A"*) cat "$dir/pods" ;;
  *"delete pod"*) [ ! -e "$dir/fail-delete" ] ;;
  *"delete configmap magnum-cni-migration"*|*"delete configmap/magnum-cni-migration"*) rm -f "$dir/marker" ;;
  *"delete daemonset/magnum-cilium-retire"*) rm -f "$dir/retire-ds" ;;
esac
`
	path := filepath.Join(dir, "kubectl")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	prevKubectl, prevTimeout, prevPoll := kubectl, ciliumRolloutTimeout, ciliumPollInterval
	kubectl, ciliumRolloutTimeout, ciliumPollInterval = path, 300*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { kubectl, ciliumRolloutTimeout, ciliumPollInterval = prevKubectl, prevTimeout, prevPoll })

	c := fakeCluster{t: t, dir: dir}
	c.switchedAt(time.Now().Add(time.Second))
	c.installedAt(time.Now().Add(-time.Hour))
	c.set("agent-pods", "node-a\tcilium-a\nnode-b\tcilium-b\nnode-b\t--all\n")
	c.set("endpoints", "default/web-2\n")
	c.set("pods", "default\tnode-a\t\t10.100.0.5\ttrue\tweb-1\n"+
		"default\tnode-a\t\t10.100.0.6\ttrue\tweb-2\n"+
		"default\tnode-b\t\t10.100.1.5\ttrue\tweb-3\n")
	return c
}

func (c fakeCluster) set(name, content string) {
	c.t.Helper()
	if err := os.WriteFile(filepath.Join(c.dir, name), []byte(content), 0o644); err != nil {
		c.t.Fatal(err)
	}
}

func (c fakeCluster) markerExists() bool {
	_, err := os.Stat(filepath.Join(c.dir, "marker"))
	return err == nil
}

func (c fakeCluster) calls(substr string) []string {
	raw, _ := os.ReadFile(filepath.Join(c.dir, "calls"))
	var matched []string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.Contains(line, substr) {
			matched = append(matched, line)
		}
	}
	return matched
}

// switchedAt stamps the marker. The stamp has whole seconds, so the default
// one lies a second ahead to leave the test timeout whole.
func (c fakeCluster) switchedAt(at time.Time) {
	c.set("marker", at.UTC().Format(time.RFC3339)+"\n")
}

// installedAt stamps the Cilium DaemonSet.
func (c fakeCluster) installedAt(at time.Time) {
	c.set("installed", at.UTC().Format(time.RFC3339)+"\n")
}

func (c fakeCluster) finish() ([]host.Change, []string) {
	c.t.Helper()
	changes, warnings, err := finishSwitch(context.Background(), host.NewExecutor(true, nil),
		config.FlannelDriver, finishCiliumMigration)
	if err != nil {
		c.t.Fatalf("finishCiliumMigration: %v", err)
	}
	return changes, warnings
}

func TestFinishCiliumMigrationSweepsEveryNodeThenClearsTheMarker(t *testing.T) {
	c := newFakeCluster(t)
	c.set("nodes", "node-a\tTrue\nnode-b\tTrue\n")
	c.set("agents", "node-a\tTrue\nnode-b\tTrue\n")

	changes, warnings := c.finish()

	if len(warnings) != 0 {
		t.Errorf("warnings = %v, want none", warnings)
	}
	if len(changes) != 1 || !strings.Contains(changes[0].Summary, "restarted 2 pod(s)") {
		t.Errorf("changes = %v, want 2 restarted pods", changes)
	}
	deletes := c.calls("delete pod")
	if len(deletes) != 1 || !strings.HasSuffix(deletes[0], " -- web-1 web-3") {
		t.Errorf("pod deletes = %v, want web-1 and web-3 only, after the end of the flags", deletes)
	}
	bridges := c.calls(" exec ")
	if len(bridges) != 2 || !strings.Contains(bridges[0], " exec cilium-a ") || !strings.Contains(bridges[1], " exec cilium-b ") ||
		!strings.HasSuffix(bridges[0], "ip link delete cni0") {
		t.Errorf("bridge cleanups = %v, want one through the agent of each swept node", bridges)
	}
	if c.markerExists() {
		t.Error("marker kept after every node was swept")
	}
}

func TestFinishCiliumMigrationDoesNothingWithoutTheMarker(t *testing.T) {
	c := newFakeCluster(t)
	if err := os.Remove(filepath.Join(c.dir, "marker")); err != nil {
		t.Fatal(err)
	}

	changes, warnings := c.finish()

	if len(changes) != 0 || len(warnings) != 0 {
		t.Errorf("changes = %v, warnings = %v, want none", changes, warnings)
	}
	if calls := c.calls("get nodes"); len(calls) != 0 {
		t.Errorf("cluster queried without a migration: %v", calls)
	}
}

// A node that is down is not waited for, and keeps the marker: its pods are
// restarted by the reconcile that finds its agent ready.
func TestFinishCiliumMigrationKeepsTheMarkerForANodeThatIsDown(t *testing.T) {
	c := newFakeCluster(t)
	c.set("nodes", "node-a\tTrue\nnode-b\tFalse\n")
	c.set("agents", "node-a\tTrue\n")

	started := time.Now()
	_, warnings := c.finish()

	if waited := time.Since(started); waited >= ciliumRolloutTimeout {
		t.Errorf("waited %s for a node that is down", waited)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "not ready on node-b") {
		t.Errorf("warnings = %v, want node-b reported", warnings)
	}
	if deletes := c.calls("delete pod"); len(deletes) != 1 || !strings.HasSuffix(deletes[0], "web-1") {
		t.Errorf("pod deletes = %v, want web-1 only", deletes)
	}
	if bridges := c.calls(" exec "); len(bridges) != 1 || !strings.Contains(bridges[0], " exec cilium-a ") {
		t.Errorf("bridge cleanups = %v, want the swept node only", bridges)
	}
	if !c.markerExists() {
		t.Error("marker cleared with node-b still on flannel")
	}
}

func TestFinishCiliumMigrationWaitsForAReadyNodeAndSweepsEachNodeOnce(t *testing.T) {
	c := newFakeCluster(t)
	c.set("nodes", "node-a\tTrue\nnode-b\tTrue\n")
	c.set("agents", "node-a\tTrue\nnode-b\tFalse\n")

	started := time.Now()
	_, warnings := c.finish()

	if waited := time.Since(started); waited < ciliumRolloutTimeout {
		t.Errorf("gave up on a Ready node after %s", waited)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "not ready on node-b") {
		t.Errorf("warnings = %v, want node-b reported", warnings)
	}
	if deletes := c.calls("delete pod"); len(deletes) != 1 {
		t.Errorf("node-a swept %d times, want once: %v", len(deletes), deletes)
	}
	if !c.markerExists() {
		t.Error("marker cleared with node-b still on flannel")
	}
}

// The rollout gets its time once: a run after it sweeps what is ready and
// does not hold the reconcile for a node that still is not.
func TestFinishCiliumMigrationDoesNotWaitAgainOnALaterRun(t *testing.T) {
	c := newFakeCluster(t)
	c.switchedAt(time.Now().Add(-time.Hour))
	c.set("nodes", "node-a\tTrue\nnode-b\tTrue\n")
	c.set("agents", "node-a\tTrue\nnode-b\tFalse\n")

	_, warnings := c.finish()

	if reads := c.calls("get nodes"); len(reads) != 1 {
		t.Errorf("the cluster was read %d times, want one pass", len(reads))
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "not ready on node-b") {
		t.Errorf("warnings = %v, want node-b reported", warnings)
	}
	if deletes := c.calls("delete pod"); len(deletes) != 1 || !strings.HasSuffix(deletes[0], "web-1") {
		t.Errorf("pod deletes = %v, want web-1 only", deletes)
	}
	if !c.markerExists() {
		t.Error("marker cleared with node-b still on flannel")
	}
}

// A run that resumes a switch an earlier one left without Cilium installs it
// only now: the old marker must not cut its rollout short.
func TestFinishCiliumMigrationGivesAResumedSwitchItsRollout(t *testing.T) {
	for name, install := range map[string]func(fakeCluster){
		"installed in this run": func(c fakeCluster) { c.installedAt(time.Now().Add(time.Second)) },
		"not installed yet":     func(c fakeCluster) { c.set("installed", "") },
	} {
		t.Run(name, func(t *testing.T) {
			c := newFakeCluster(t)
			c.switchedAt(time.Now().Add(-time.Hour))
			install(c)
			c.set("nodes", "node-a\tTrue\n")
			c.set("agents", "node-a\tFalse\n")

			started := time.Now()
			_, _, err := finishSwitch(context.Background(), host.NewExecutor(true, nil), config.FlannelDriver, finishCiliumMigration)

			if err == nil || !strings.Contains(err.Error(), "no pod network") {
				t.Fatalf("finishCiliumMigration error = %v, want the missing pod network reported in the end", err)
			}
			if waited := time.Since(started); waited < ciliumRolloutTimeout {
				t.Errorf("gave the rollout %s, want the whole %s", waited, ciliumRolloutTimeout)
			}
		})
	}
}

// flannel is gone by now: without a single agent the cluster has no pod
// network, which must not pass for a rollout that is merely slow.
func TestFinishCiliumMigrationFailsWhenNoAgentIsReady(t *testing.T) {
	for name, switched := range map[string]time.Duration{
		"in this run":   time.Second,
		"in an earlier": -time.Hour,
	} {
		t.Run(name, func(t *testing.T) {
			c := newFakeCluster(t)
			c.switchedAt(time.Now().Add(switched))
			c.set("nodes", "node-a\tTrue\nnode-b\tTrue\n")
			c.set("agents", "node-a\tFalse\n")

			_, _, err := finishSwitch(context.Background(), host.NewExecutor(true, nil), config.FlannelDriver, finishCiliumMigration)

			if err == nil || !strings.Contains(err.Error(), "no pod network") {
				t.Fatalf("finishCiliumMigration error = %v, want the missing pod network reported", err)
			}
			if waited := len(c.calls("get nodes")) > 1; waited != (switched > 0) {
				t.Errorf("waited for the rollout = %v, want %v", waited, switched > 0)
			}
			if !c.markerExists() || len(c.calls("delete pod")) != 0 {
				t.Error("a migration without agents cleared its marker or restarted pods")
			}
		})
	}
}

func TestFinishCiliumMigrationStopsWithTheRun(t *testing.T) {
	c := newFakeCluster(t)
	c.set("nodes", "node-a\tTrue\nnode-b\tTrue\n")
	c.set("agents", "node-a\tTrue\nnode-b\tFalse\n")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	changes, _, err := finishSwitch(ctx, host.NewExecutor(true, nil), config.FlannelDriver, finishCiliumMigration)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("finishCiliumMigration error = %v, want the cancelled run", err)
	}
	if reads := c.calls("get nodes"); len(reads) != 1 {
		t.Errorf("a cancelled run read the cluster %d times, want once", len(reads))
	}
	if len(changes) != 1 || !c.markerExists() {
		t.Errorf("changes = %v, want the one sweep reported and the marker kept", changes)
	}
}

func TestFinishCiliumMigrationKeepsTheMarkerWhenItCannotCheck(t *testing.T) {
	for name, missing := range map[string]string{
		"node list fails":     "nodes",
		"endpoint list fails": "endpoints",
	} {
		t.Run(name, func(t *testing.T) {
			c := newFakeCluster(t)
			c.set("nodes", "node-a\tTrue\n")
			c.set("agents", "node-a\tTrue\n")
			if err := os.Remove(filepath.Join(c.dir, missing)); err != nil {
				t.Fatal(err)
			}

			_, warnings := c.finish()

			if len(warnings) != 1 || !strings.Contains(warnings[0], "could not be checked") {
				t.Errorf("warnings = %v, want the failed check reported", warnings)
			}
			if deletes := c.calls("delete pod"); len(deletes) != 0 {
				t.Errorf("pods deleted on a failed check: %v", deletes)
			}
			if !c.markerExists() {
				t.Error("marker cleared without a completed check")
			}
		})
	}
}

// A cluster Cilium has not taken over is a flannel cluster: its pods are not
// to be restarted, whatever marker an abandoned switch left.
func TestRunFinishesTheSwitchOnlyOnAClusterCiliumTookOver(t *testing.T) {
	for name, tc := range map[string]struct {
		driver    string
		committed bool
		want      bool
	}{
		"flannel cluster":             {"flannel", false, false},
		"Cilium asked, flannel stays": {config.CiliumDriver, false, false},
		"Cilium cluster":              {config.CiliumDriver, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			c := newFakeCluster(t)
			c.set("nodes", "node-a\tTrue\n")
			c.set("agents", "node-a\tTrue\n")
			// The legacy flannel cleanup runs kubectl from PATH.
			t.Setenv("PATH", c.dir+":"+os.Getenv("PATH"))
			prevAdopted := config.AdoptedDriverFile
			config.AdoptedDriverFile = filepath.Join(c.dir, "network-driver")
			t.Cleanup(func() { config.AdoptedDriverFile = prevAdopted })
			if tc.committed {
				c.set("network-driver", config.CiliumDriver+"\n")
			}
			cfg := config.Config{
				Shared: config.SharedConfig{NetworkDriver: tc.driver, InstanceName: "c-master-0"},
				Master: &config.MasterConfig{NumberOfMasters: 1},
			}

			if _, err := (Module{}).Run(context.Background(), cfg, moduleapi.Request{Apply: true}); err != nil {
				t.Fatal(err)
			}

			if finished := len(c.calls("delete pod")) > 0; finished != tc.want {
				t.Errorf("pods restarted = %v, want %v", finished, tc.want)
			}
		})
	}
}

func TestFinishCiliumMigrationKeepsTheMarkerWhenARestartFails(t *testing.T) {
	c := newFakeCluster(t)
	c.set("nodes", "node-a\tTrue\nnode-b\tTrue\n")
	c.set("agents", "node-a\tTrue\nnode-b\tTrue\n")
	c.set("fail-delete", "")

	changes, warnings := c.finish()

	if len(changes) != 0 {
		t.Errorf("changes = %v, want none", changes)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "failed to restart pods of namespace default") {
		t.Errorf("warnings = %v, want the failed restart reported", warnings)
	}
	if !c.markerExists() {
		t.Error("marker cleared after a failed restart")
	}
}
