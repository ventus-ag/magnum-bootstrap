package clustercilium

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ventus-ag/magnum-bootstrap/internal/config"
	"github.com/ventus-ag/magnum-bootstrap/internal/host"
	"github.com/ventus-ag/magnum-bootstrap/internal/moduleapi"
)

const (
	agentImage   = "quay.io/cilium/cilium:v1.20.5@sha256:aa72"
	ciliumEnvoy  = "ds-kube-system-cilium-envoy"
	retireDS     = "ds-kube-system-" + RetireDaemonSet
	returnMarker = "2026-12-14T10:00:00Z\tcilium\n"
)

var returningMaster = config.Config{
	Shared: config.SharedConfig{
		NetworkDriver: config.FlannelDriver, NetworkDriverGeneration: 1700000000,
		KubeTag: "v1.34.9", InstanceName: "c-master-0",
	},
	Master: &config.MasterConfig{NumberOfMasters: 1},
}

// newCiliumCluster is a cluster master-0 committed to Cilium, with its
// agents running and every node cleared once the retire pods run.
func newCiliumCluster(t *testing.T) fakeCluster {
	t.Helper()
	c := newFakeCluster(t, "node-a\tTrue\nnode-b\tFalse\nnode-c\tUnknown\n")
	c.touch("network-driver", config.CiliumDriver+"\n")
	c.touch(ciliumAgent, agentImage)
	c.touch(ciliumEnvoy, "")
	c.touch("retired", "node-a\tTrue\nnode-b\tTrue\n")
	return c
}

func (c fakeCluster) handBack() ([]host.Change, error) {
	changes, _, err := handBack(context.Background(), returningMaster, host.NewExecutor(true, nil))
	return changes, err
}

func (c fakeCluster) read(name string) string {
	c.t.Helper()
	raw, _ := os.ReadFile(filepath.Join(c.dir, name))
	return string(raw)
}

func TestHandBackStopsCiliumAndClearsTheNodes(t *testing.T) {
	c := newCiliumCluster(t)

	if _, err := c.handBack(); err != nil {
		t.Fatal(err)
	}

	if got := c.read("network-driver"); got != "flannel 1700000000\n" {
		t.Errorf("commitment = %q, want flannel at the generation asked for", got)
	}
	if got := ParseMarker(c.read("marker")); got.From != config.CiliumDriver {
		t.Errorf("marker = %+v, want a switch from Cilium", got)
	}
	if c.exists(ciliumAgent) || c.exists(ciliumEnvoy) {
		t.Error("Cilium agents left running")
	}
	var ds struct {
		Spec struct {
			Template struct {
				Spec struct {
					HostNetwork    bool `json:"hostNetwork"`
					InitContainers []struct {
						Image   string   `json:"image"`
						Command []string `json:"command"`
					} `json:"initContainers"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	if err := json.Unmarshal([]byte(c.read("applied")), &ds); err != nil {
		t.Fatalf("applied manifest: %v", err)
	}
	pod := ds.Spec.Template.Spec
	if !pod.HostNetwork || len(pod.InitContainers) != 1 || pod.InitContainers[0].Image != agentImage ||
		pod.InitContainers[0].Command[2] != retireScript {
		t.Errorf("retire DaemonSet = %+v, want the agent image clearing the host network", pod)
	}
}

// The operator taints every node whose agent is gone, and nothing lifts the
// taint once it is gone too: no pod would schedule any more.
func TestHandBackStopsTheOperatorFirstAndLiftsItsTaint(t *testing.T) {
	c := newCiliumCluster(t)
	c.touch("taints", "node-a\tnode-role.kubernetes.io/control-plane node.cilium.io/agent-not-ready\n"+
		"node-b\tnode.cilium.io/agent-not-ready\nnode-c\t\nBad_Node\tnode.cilium.io/agent-not-ready\n")

	if _, err := c.handBack(); err != nil {
		t.Fatal(err)
	}

	calls := c.read("calls")
	operator := strings.Index(calls, "delete deployment cilium-operator")
	agents := strings.Index(calls, "delete daemonset cilium ")
	if operator < 0 || agents < 0 || operator > agents {
		t.Errorf("operator deleted at %d, agents at %d: want the operator first", operator, agents)
	}
	for _, want := range []string{"taint nodes node-a node.cilium.io/agent-not-ready-", "taint nodes node-b node.cilium.io/agent-not-ready-"} {
		if !strings.Contains(calls, want) {
			t.Errorf("missing %q in:\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "taint nodes node-c") || strings.Contains(calls, "Bad_Node") {
		t.Errorf("untainted a node without the taint or with an invalid name:\n%s", calls)
	}
}

// The marker is what resumes a return once the commitment says flannel: it
// must exist before the commitment does.
func TestHandBackRecordsTheMarkerBeforeTheCommitment(t *testing.T) {
	c := newCiliumCluster(t)
	c.touch("fail-create", "")

	if _, err := c.handBack(); err == nil {
		t.Fatal("handBack succeeded without its marker")
	}
	if !config.CiliumAdopted() || !c.exists(ciliumAgent) {
		t.Error("committed to flannel or stopped Cilium without a marker")
	}
}

func TestHandBackRefusesAnUnfitClusterUntouched(t *testing.T) {
	c := newCiliumCluster(t)
	probeImage = func(context.Context, string) error { return errors.New("manifest unknown") }

	res, err := (Module{}).Run(context.Background(), returningMaster, moduleapi.Request{Apply: true})

	if err != nil || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "stays on Cilium") {
		t.Fatalf("Run = %+v, %v, want one warning and no failure", res, err)
	}
	if !CiliumStays(returningMaster) || c.called("delete") || c.called("create") || c.called("apply") {
		t.Error("a refused return changed the cluster")
	}
	if got := registeredReleasesFor(t, returningMaster); got != 1 {
		t.Errorf("Register installed %d release(s), want Cilium kept", got)
	}
}

// A return another run began is finished unchecked, even on a master-0 that
// never committed (a replaced one), and never lowers the generation.
func TestHandBackResumesAReturnUnchecked(t *testing.T) {
	for name, committed := range map[string]string{
		"committed":      "flannel 1800000000\n",
		"replaced node":  "",
		"before the cut": config.CiliumDriver + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			c := newCiliumCluster(t)
			c.touch("marker", returnMarker)
			if committed == "" {
				if err := os.Remove(config.AdoptedDriverFile); err != nil {
					t.Fatal(err)
				}
			} else {
				c.touch("network-driver", committed)
			}
			probeChartRepo = func(context.Context, string) error { return errors.New("unreachable") }

			if _, err := c.handBack(); err != nil {
				t.Fatal(err)
			}
			if c.called("delete configmap") || c.exists(ciliumAgent) || !c.exists("applied") {
				t.Error("the resumed return re-dated its marker or left Cilium running")
			}
			want := "flannel 1700000000\n"
			if committed == "flannel 1800000000\n" {
				want = committed
			}
			if got := c.read("network-driver"); got != want {
				t.Errorf("commitment = %q, want %q", got, want)
			}
		})
	}
}

func TestHandBackLeavesAFlannelClusterAlone(t *testing.T) {
	c := newFakeCluster(t, "node-a\tTrue\n")

	changes, err := c.handBack()

	if err != nil || len(changes) != 0 || c.exists("network-driver") {
		t.Fatalf("handBack = %v, %v, want nothing done", changes, err)
	}
	if c.called("delete") || c.called("apply") {
		t.Error("a flannel cluster was changed")
	}
}

func TestPreviewPlansTheReturnWithoutMakingIt(t *testing.T) {
	c := newCiliumCluster(t)

	res, err := (Module{}).Run(context.Background(), returningMaster, moduleapi.Request{Apply: false})

	if err != nil || len(res.Changes) == 0 {
		t.Fatalf("preview Run = %+v, %v, want the planned changes", res, err)
	}
	if CiliumStays(returningMaster) {
		t.Error("the preview of a fit cluster plans to keep Cilium")
	}
	if !config.CiliumAdopted() || !c.exists(ciliumAgent) || c.exists("marker") || c.exists("applied") {
		t.Error("a preview committed the cluster or changed it")
	}
}

// Flannel next to Cilium agents nobody stopped would fight them for the
// VXLAN port and the CNI configuration. Cilium stays registered until the
// commitment moves.
func TestFailedReturnKeepsFlannelOut(t *testing.T) {
	for verb, ciliumReleases := range map[string]int32{"fail-delete": 1, "fail-apply": 0} {
		t.Run(verb, func(t *testing.T) {
			c := newCiliumCluster(t)
			c.touch(verb, "")

			if _, err := (Module{}).Run(context.Background(), returningMaster, moduleapi.Request{Apply: true}); err == nil {
				t.Fatal("Run succeeded although Cilium could not be retired")
			}
			if !CiliumInTheWay() {
				t.Error("flannel let in next to Cilium nobody retired")
			}
			if got := registeredReleasesFor(t, returningMaster); got != ciliumReleases {
				t.Errorf("Register installed %d Cilium release(s), want %d", got, ciliumReleases)
			}
		})
	}
}

// Once Cilium runs again, a retire pod restarted on a node must not clear it.
func TestTakeOverStopsAnUnfinishedReturn(t *testing.T) {
	c := newFakeCluster(t, newKernels)
	c.touch("network-driver", "flannel 1700000000\n")
	c.touch(helmFlannel, "")
	c.touch(retireDS, "")
	c.touch("marker", returnMarker)

	if _, err := c.takeOver(); err != nil {
		t.Fatal(err)
	}
	if c.exists(retireDS) {
		t.Error("the retire DaemonSet outlived the way back to Cilium")
	}
	if got := ParseMarker(c.read("marker")); got.From != config.FlannelDriver {
		t.Errorf("marker = %+v, want a switch from flannel", got)
	}
	if !config.CiliumAdopted() {
		t.Error("the switch was not committed")
	}
}

func TestUnclearedWaitsForEveryReportingNode(t *testing.T) {
	nodes := "node-a\tTrue\nnode-b\tFalse\nnode-c\tUnknown\nnode-d\tTrue\n"
	pods := "node-a\tTrue\nnode-d\tFalse\n"

	got := uncleared(nodes, pods)

	if strings.Join(got, ",") != "node-b,node-d" {
		t.Errorf("uncleared = %v, want node-b and node-d", got)
	}
}

// retireScript runs against stub commands that log what they are asked.
func runRetireScript(t *testing.T, root string, links string) string {
	t.Helper()
	bin := t.TempDir()
	log := filepath.Join(bin, "log")
	stub := func(name, body string) {
		script := "#!/bin/sh\necho \"" + name + " $*\" >> " + log + "\n" + body + "\n"
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stub("ip", `case "$*" in
  "-o link show") printf '`+links+`' ;;
  "link show "*) case "`+links+`" in *": $3:"*|*": $3@"*) exit 0 ;; esac; exit 1 ;;
  "rule del table 2004") [ ! -e `+bin+`/rule-gone ] && touch `+bin+`/rule-gone ;;
  "rule del"*) exit 1 ;;
esac`)
	stub("tc", `[ "$1 $2 $4" = "filter show ens3" ] && echo "filter protocol all pref 1 bpf chain 0 handle 0x1 cil_from_netdev-ens3 direct-action"; exit 0`)
	stub("iptables-nft-save", `case "$2" in
  nat) printf '%s\n' '*nat' ':POSTROUTING ACCEPT [0:0]' ':CILIUM_POST_nat - [0:0]' \
    '-A POSTROUTING -m comment --comment "cilium-feeder: CILIUM_POST_nat" -j CILIUM_POST_nat' \
    '-A POSTROUTING -j KUBE-POSTROUTING' \
    '-A CILIUM_POST_nat -s 10.100.1.0/24 ! -d 10.100.1.0/24 ! -o cilium_+ -j MASQUERADE' COMMIT ;;
  *) printf '%s\n' "*$2" COMMIT ;;
esac`)
	stub("iptables-nft-restore", `cat >> `+bin+`/restored`)
	for _, tool := range []string{"sed", "grep", "rm", "cat", "touch"} {
		path, err := exec.LookPath(tool)
		if err != nil {
			t.Skip(tool + " not found")
		}
		if err := os.Symlink(path, filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("/bin/sh", "-c", retireScript)
	cmd.Env = []string{"PATH=" + bin, "RETIRE_ROOT=" + root}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("retire script: %v\n%s", err, out)
	}
	raw, _ := os.ReadFile(log)
	restored, _ := os.ReadFile(filepath.Join(bin, "restored"))
	return string(raw) + "---\n" + string(restored)
}

func TestRetireScriptClearsWhatCiliumLeft(t *testing.T) {
	root := t.TempDir()
	cni := filepath.Join(root, "host/etc/cni/net.d")
	bpf := filepath.Join(root, "sys/fs/bpf/cilium/devices/ens3/links")
	for _, dir := range []string{cni, bpf, filepath.Join(root, "sys/fs/bpf/tc/globals")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{
		filepath.Join(cni, "05-cilium.conflist"), filepath.Join(cni, "10-flannel.conflist.cilium_bak"),
		filepath.Join(cni, "99-loopback.conf"), filepath.Join(bpf, "cil_from_netdev"),
		filepath.Join(root, "sys/fs/bpf/tc/globals/cilium_lxc"), filepath.Join(root, "sys/fs/bpf/tc/globals/other"),
	} {
		if err := os.WriteFile(file, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	links := `1: lo: <LOOPBACK>\n2: ens3: <BROADCAST>\n3: cilium_host@cilium_net: <UP>\n4: cilium_vxlan: <UP>\n9: lxc1a2b@if8: <UP>\n`

	log := runRetireScript(t, root, links)

	for _, want := range []string{
		"ip link delete lxc1a2b", "ip link delete cilium_host", "ip link delete cilium_vxlan",
		"tc filter del dev ens3 ingress", "ip route flush table 2004",
		"*nat\n-D POSTROUTING -m comment --comment \"cilium-feeder: CILIUM_POST_nat\" -j CILIUM_POST_nat\n-F CILIUM_POST_nat\n-X CILIUM_POST_nat\nCOMMIT\n",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("retire script did not run %q:\n%s", want, log)
		}
	}
	for _, unwanted := range []string{"delete ens3", "delete lo", "KUBE-POSTROUTING", "ip link delete cilium_geneve"} {
		if strings.Contains(log, unwanted) {
			t.Errorf("retire script ran %q:\n%s", unwanted, log)
		}
	}
	for path, kept := range map[string]bool{
		filepath.Join(cni, "05-cilium.conflist"):                false,
		filepath.Join(cni, "10-flannel.conflist.cilium_bak"):    false,
		filepath.Join(cni, "99-loopback.conf"):                  true,
		filepath.Join(root, "sys/fs/bpf/cilium"):                false,
		filepath.Join(root, "sys/fs/bpf/tc/globals/cilium_lxc"): false,
		filepath.Join(root, "sys/fs/bpf/tc/globals/other"):      true,
	} {
		if _, err := os.Stat(path); (err == nil) != kept {
			t.Errorf("%s kept = %v, want %v", path, err == nil, kept)
		}
	}
}

// A node with nothing of Cilium on it is not touched: lxc is not a name
// only Cilium gives a link.
func TestRetireScriptLeavesAClearNodeAlone(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "host/etc/cni/net.d"), 0o755); err != nil {
		t.Fatal(err)
	}

	log := runRetireScript(t, root, `1: lo: <LOOPBACK>\n5: lxcbr0: <UP>\n6: flannel.1: <UP>\n`)

	if strings.Contains(log, "delete") || strings.Contains(log, "restore") || strings.Contains(log, "flush") {
		t.Errorf("retire script changed a clear node:\n%s", log)
	}
}
