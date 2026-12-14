package clustercleanupdeprecated

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ventus-ag/magnum-bootstrap/internal/config"
	"github.com/ventus-ag/magnum-bootstrap/internal/host"
	clustercilium "github.com/ventus-ag/magnum-bootstrap/internal/module/cluster-cilium"
	"github.com/ventus-ag/magnum-bootstrap/internal/moduleapi"
)

func stamp(at time.Time) string { return at.UTC().Format(time.RFC3339) }

// newReturningCluster is a cluster on its way back to flannel: node-a and
// node-b cleared an hour ago, and pods made before and after that.
func newReturningCluster(t *testing.T) fakeCluster {
	t.Helper()
	c := newFakeCluster(t)
	cleared := time.Now().Add(-time.Hour)
	c.set("marker", stamp(time.Now().Add(time.Second))+"\tcilium\n")
	c.set("retire-ds", "")
	c.set("nodes", "node-a\tTrue\nnode-b\tTrue\n")
	c.set("retired", "node-a\tTrue\t"+stamp(cleared)+"\nnode-b\tTrue\t"+stamp(cleared)+"\n")
	c.set("flannels", "node-a\tTrue\nnode-b\tTrue\n")
	before, after := stamp(cleared.Add(-time.Minute)), stamp(cleared.Add(time.Minute))
	c.set("pods", "default\tnode-a\t\t10.100.0.5\ttrue\t"+before+"\tweb-1\n"+
		"default\tnode-a\t\t10.100.0.6\ttrue\t"+after+"\tweb-2\n"+
		"default\tnode-b\t\t10.100.1.5\ttrue\t"+before+"\tweb-3\n"+
		"default\tnode-b\ttrue\t10.0.0.12\ttrue\t"+before+"\thost-agent\n"+
		"default\tnode-b\t\t10.100.1.9\t\t"+before+"\tbare\n")
	return c
}

func (c fakeCluster) finishReturn() ([]host.Change, []string, error) {
	return finishSwitch(context.Background(), host.NewExecutor(true, nil), config.CiliumDriver, finishFlannelReturn)
}

func TestFinishFlannelReturnSweepsEveryNodeThenClearsUp(t *testing.T) {
	c := newReturningCluster(t)

	changes, warnings, err := c.finishReturn()

	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 1 || !strings.Contains(changes[0].Summary, "restarted 2 pod(s)") {
		t.Errorf("changes = %v, want 2 restarted pods", changes)
	}
	if deletes := c.calls("delete pod"); len(deletes) != 1 || !strings.HasSuffix(deletes[0], " -- web-1 web-3") {
		t.Errorf("pod deletes = %v, want the pods made before their node was cleared", deletes)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "default/bare") {
		t.Errorf("warnings = %v, want the bare pod reported", warnings)
	}
	if c.markerExists() || c.exists("retire-ds") {
		t.Error("marker or retire DaemonSet kept after every node was swept")
	}
}

// A node without a CNI configuration is NotReady until flannel writes one:
// it is waited for, unlike a node whose kubelet does not report.
func TestFinishFlannelReturnWaitsForANodeFlannelIsStillComingTo(t *testing.T) {
	c := newReturningCluster(t)
	c.set("nodes", "node-a\tTrue\nnode-b\tFalse\nnode-c\tUnknown\n")
	c.set("flannels", "node-a\tTrue\nnode-b\tFalse\n")
	go func() {
		time.Sleep(100 * time.Millisecond)
		c.set("flannels", "node-a\tTrue\nnode-b\tTrue\n")
	}()

	_, warnings, err := c.finishReturn()

	if err != nil {
		t.Fatal(err)
	}
	if deletes := c.calls("delete pod"); len(deletes) != 2 || !strings.HasSuffix(deletes[1], " -- web-3") {
		t.Errorf("pod deletes = %v, want node-b swept once flannel ran there", deletes)
	}
	if len(warnings) != 2 || !strings.Contains(warnings[1], "not ready on node-c") || !c.markerExists() {
		t.Errorf("warnings = %v, want node-c reported and the marker kept", warnings)
	}
}

func TestFinishFlannelReturnFailsWhenNoFlannelIsReady(t *testing.T) {
	c := newReturningCluster(t)
	c.set("flannels", "")

	if _, _, err := c.finishReturn(); err == nil || !strings.Contains(err.Error(), "no flannel pod is ready") {
		t.Fatalf("finishFlannelReturn error = %v, want no pod network", err)
	}
	if !c.markerExists() || len(c.calls("delete pod")) != 0 {
		t.Error("marker cleared or pods restarted without a pod network")
	}
}

// Each sweep leaves the other direction's marker alone; markers written
// before the return name no driver and are the way to Cilium.
func TestFinishSwitchFollowsTheMarkerDirection(t *testing.T) {
	for name, tc := range map[string]struct {
		marker string
		from   string
		swept  bool
	}{
		"return, marker to Cilium":      {"\tflannel", config.CiliumDriver, false},
		"return, older marker":          {"", config.CiliumDriver, false},
		"return, marker from Cilium":    {"\tcilium", config.CiliumDriver, true},
		"to Cilium, marker from Cilium": {"\tcilium", config.FlannelDriver, false},
		"to Cilium, older marker":       {"", config.FlannelDriver, true},
	} {
		t.Run(name, func(t *testing.T) {
			c := newReturningCluster(t)
			c.set("marker", stamp(time.Now())+tc.marker+"\n")
			called := false
			finish := func(context.Context, *host.Executor, clustercilium.Marker) ([]host.Change, []string, error) {
				called = true
				return nil, nil, nil
			}

			if _, _, err := finishSwitch(context.Background(), host.NewExecutor(true, nil), tc.from, finish); err != nil {
				t.Fatal(err)
			}
			if called != tc.swept {
				t.Errorf("swept = %v, want %v", called, tc.swept)
			}
		})
	}
}

func TestRunFinishesTheReturnOnlyOnceCiliumLetGo(t *testing.T) {
	for name, tc := range map[string]struct {
		committed string
		want      bool
	}{
		"Cilium stays":      {config.CiliumDriver + "\n", false},
		"returned":          {"flannel 1700000000\n", true},
		"replaced master-0": {"", true},
	} {
		t.Run(name, func(t *testing.T) {
			c := newReturningCluster(t)
			t.Setenv("PATH", c.dir+":"+os.Getenv("PATH"))
			prevAdopted := config.AdoptedDriverFile
			config.AdoptedDriverFile = filepath.Join(c.dir, "network-driver")
			t.Cleanup(func() { config.AdoptedDriverFile = prevAdopted })
			if tc.committed != "" {
				c.set("network-driver", tc.committed)
			}
			cfg := config.Config{
				Shared: config.SharedConfig{NetworkDriver: config.FlannelDriver, InstanceName: "c-master-0"},
				Master: &config.MasterConfig{NumberOfMasters: 1},
			}

			if _, err := (Module{}).Run(context.Background(), cfg, moduleapi.Request{Apply: true}); err != nil {
				t.Fatal(err)
			}
			if swept := len(c.calls("delete pod")) > 0; swept != tc.want {
				t.Errorf("pods restarted = %v, want %v", swept, tc.want)
			}
		})
	}
}

func TestCiliumWiredPods(t *testing.T) {
	cleared := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	pods := "default\tnode-a\t\t10.100.0.5\ttrue\t2026-12-14T09:00:00Z\tweb-1\n" +
		"default\tnode-a\t\t10.100.0.6\ttrue\t2026-12-14T10:00:00Z\tweb-2\n" +
		"default\tnode-a\t\t\ttrue\t2026-12-14T09:00:00Z\tpending\n" +
		"default\tnode-z\t\t10.100.9.5\ttrue\t2026-12-14T09:00:00Z\tother-node\n" +
		"default\tnode-a\t\t10.100.0.7\ttrue\tsoon\tundated\n" +
		"Bad_NS\tnode-a\t\t10.100.0.8\ttrue\t2026-12-14T09:00:00Z\tweb-3\n" +
		"default\tnode-a\t\t10.100.0.9\tfalse\t2026-12-14T09:00:00Z\tbare\n"

	restart, orphans := ciliumWiredPods(pods, map[string]time.Time{"node-a": cleared})

	if len(restart) != 1 || strings.Join(restart["default"], ",") != "web-1" {
		t.Errorf("restart = %v, want default/web-1 only", restart)
	}
	if strings.Join(orphans, ",") != "default/bare" {
		t.Errorf("orphans = %v, want default/bare", orphans)
	}
}

func (c fakeCluster) exists(name string) bool {
	_, err := os.Stat(filepath.Join(c.dir, name))
	return err == nil
}
