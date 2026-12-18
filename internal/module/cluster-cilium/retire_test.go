package clustercilium

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"

	"github.com/ventus-ag/magnum-bootstrap/internal/config"
	"github.com/ventus-ag/magnum-bootstrap/internal/host"
	"github.com/ventus-ag/magnum-bootstrap/internal/moduleapi"
)

// fakeCluster answers kubectl from files in a directory: a DaemonSet exists
// when its "ds-<namespace>-<name>" file does, a file named "fail-<verb>"
// fails that verb.
type fakeCluster struct {
	t   *testing.T
	dir string
}

func newFakeCluster(t *testing.T, kernels string) fakeCluster {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
dir="` + dir + `"
echo "$*" >> "$dir/calls"
verb="$4"; [ "$1" = "--kubeconfig=/etc/kubernetes/admin.conf" ] && [ "$2" != "-n" ] && verb="$2"
[ -e "$dir/fail-$verb" ] && exit 1
case "$*" in
  *"get daemonset"*"-o name") [ -e "$dir/ds-$3-$6" ] && echo "daemonset.apps/$6"; exit 0 ;;
  *"get daemonset"*) cat "$dir/ds-$3-$6" 2>/dev/null; exit 0 ;;
  *"get configmap"*) cat "$dir/marker" 2>/dev/null; exit 0 ;;
  *"get nodes"*"spec.taints"*) cat "$dir/taints" 2>/dev/null; exit 0 ;;
  *"get nodes"*) cat "$dir/nodes" ;;
  *"get pods"*) cat "$dir/retired" 2>/dev/null; exit 0 ;;
  *"delete configmap magnum-cni-migration"*) rm -f "$dir/marker" ;;
  *"create configmap"*) printf '2026-12-14T10:00:00Z\t%s\n' "${7#--from-literal=from=}" > "$dir/marker" ;;
  *"delete daemonset"*) rm -f "$dir/ds-$3-$6" ;;
  *" apply -f "*) cp "$4" "$dir/applied" ;;
esac
`
	path := filepath.Join(dir, "kubectl")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	prevKubectl, prevChart, prevImage, prevAdopted := kubectl, probeChartRepo, probeImage, config.AdoptedDriverFile
	prevManifest, prevWait, prevPoll := retireManifestFile, retireWait, retirePoll
	retireManifestFile, retireWait, retirePoll = filepath.Join(dir, "cilium-retire.json"), 300*time.Millisecond, 10*time.Millisecond
	kubectl = path
	probeChartRepo = func(context.Context, string) error { return nil }
	probeImage = func(context.Context, string) error { return nil }
	config.AdoptedDriverFile = filepath.Join(dir, "network-driver")
	t.Cleanup(func() {
		kubectl, probeChartRepo, probeImage, config.AdoptedDriverFile = prevKubectl, prevChart, prevImage, prevAdopted
		retireManifestFile, retireWait, retirePoll = prevManifest, prevWait, prevPoll
		flannelInTheWay.Store(false)
		ciliumInTheWay.Store(false)
		previewDriver.Store("")
	})

	c := fakeCluster{t: t, dir: dir}
	c.touch("nodes", kernels)
	return c
}

func (c fakeCluster) touch(name, content string) {
	c.t.Helper()
	if err := os.WriteFile(filepath.Join(c.dir, name), []byte(content), 0o644); err != nil {
		c.t.Fatal(err)
	}
}

func (c fakeCluster) exists(name string) bool {
	_, err := os.Stat(filepath.Join(c.dir, name))
	return err == nil
}

func (c fakeCluster) called(substr string) bool {
	raw, _ := os.ReadFile(filepath.Join(c.dir, "calls"))
	return strings.Contains(string(raw), substr)
}

func (c fakeCluster) takeOver() (retired bool, err error) {
	changes, err := takeOver(context.Background(), firstMaster, host.NewExecutor(true, nil))
	for _, change := range changes {
		retired = retired || change.Action == host.ActionDelete
	}
	return retired, err
}

const (
	helmFlannel   = "ds-kube-flannel-kube-flannel-ds"
	legacyFlannel = "ds-kube-system-kube-flannel-ds"
	ciliumAgent   = "ds-kube-system-cilium"
	newKernels    = "master-0\t6.8.5-301.fc40.x86_64\nworker-0\t5.15.0-91-generic\n"
	oldKernels    = "master-0\t5.4.0-150-generic\n"
)

func TestTakeOverRemovesEveryFlannelAndRecordsTheSwitch(t *testing.T) {
	c := newFakeCluster(t, newKernels)
	c.touch(helmFlannel, "")
	c.touch(legacyFlannel, "")

	retired, err := c.takeOver()

	if err != nil || !retired {
		t.Fatalf("takeOver = %v, %v, want retired", retired, err)
	}
	if c.exists(helmFlannel) || c.exists(legacyFlannel) {
		t.Error("a flannel DaemonSet survived")
	}
	if !c.exists("marker") || !config.CiliumAdopted() {
		t.Error("the switch was not recorded in the cluster and on the node")
	}
}

func TestTakeOverLeavesACiliumClusterAlone(t *testing.T) {
	c := newFakeCluster(t, newKernels)
	c.touch(ciliumAgent, "")

	retired, err := c.takeOver()

	if err != nil || retired {
		t.Fatalf("takeOver = %v, %v, want nothing to retire", retired, err)
	}
	if c.called("get nodes") || c.called("configmap") {
		t.Error("a settled cluster was preflighted or marked")
	}
	if !config.CiliumAdopted() {
		t.Error("a master-0 new to a Cilium cluster did not commit to it")
	}
}

func TestTakeOverRefusesAnUnfitClusterUntouched(t *testing.T) {
	for name, unfit := range map[string]func(fakeCluster){
		"old kernel": func(c fakeCluster) {
			c.touch("nodes", "master-0\t6.8.5\nworker-0\t5.4.0-150-generic\n")
		},
		"chart repository unreachable": func(fakeCluster) {
			probeChartRepo = func(context.Context, string) error { return errors.New("dial tcp: i/o timeout") }
		},
		"operator image missing": func(fakeCluster) {
			probeImage = func(_ context.Context, image string) error {
				if image == "quay.io/cilium/operator-generic:v1.20.6" {
					return errors.New("the registry does not have it")
				}
				return nil
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newFakeCluster(t, newKernels)
			c.touch(helmFlannel, "")
			unfit(c)

			retired, err := c.takeOver()

			if retired || !errors.Is(err, errSwitchRefused) {
				t.Fatalf("takeOver = %v, %v, want errSwitchRefused", retired, err)
			}
			if !c.exists(helmFlannel) || c.exists("marker") || config.CiliumAdopted() {
				t.Error("a refused switch removed flannel or recorded a migration")
			}
		})
	}
}

// A check that could not run says nothing about the cluster: the run fails
// and is retried, where a refusal lets it go on.
func TestTakeOverFailsWhenItCannotJudge(t *testing.T) {
	c := newFakeCluster(t, newKernels)
	c.touch(helmFlannel, "")
	c.touch("fail-get", "")

	if _, err := c.takeOver(); err == nil || errors.Is(err, errSwitchRefused) {
		t.Fatalf("takeOver error = %v, want a failure that is no refusal", err)
	}
	if !c.exists(helmFlannel) || config.CiliumAdopted() {
		t.Error("a cluster nobody could read lost flannel or was committed")
	}
}

// The commitment is on disk before flannel goes, so a run that dies in
// between is resumed whatever heat-params says by then, and by nothing a
// preflight could refuse.
func TestTakeOverCommitsBeforeItRemovesFlannel(t *testing.T) {
	for _, verb := range []string{"fail-create", "fail-delete"} {
		t.Run(verb, func(t *testing.T) {
			c := newFakeCluster(t, newKernels)
			c.touch(helmFlannel, "")
			c.touch(verb, "")

			if _, err := c.takeOver(); err == nil || errors.Is(err, errSwitchRefused) {
				t.Fatalf("takeOver error = %v, want a failure that is no refusal", err)
			}
			if !c.exists(helmFlannel) || !config.CiliumAdopted() {
				t.Fatal("flannel removed without a marker, or the switch not committed first")
			}

			if err := os.Remove(filepath.Join(c.dir, verb)); err != nil {
				t.Fatal(err)
			}
			c.touch("nodes", oldKernels)
			if retired, err := c.takeOver(); err != nil || !retired {
				t.Fatalf("resumed takeOver = %v, %v, want retired", retired, err)
			}
			if c.exists(helmFlannel) || !c.exists("marker") {
				t.Error("the resumed switch kept flannel or left no marker")
			}
		})
	}
}

// With Cilium in, flannel next to it is a switch another master-0 left half
// done: no preflight can refuse it any more.
func TestTakeOverFinishesAHalfDoneSwitch(t *testing.T) {
	c := newFakeCluster(t, oldKernels)
	c.touch(helmFlannel, "")
	c.touch(ciliumAgent, "")
	c.touch("marker", "stale")

	retired, err := c.takeOver()

	if err != nil || !retired {
		t.Fatalf("takeOver = %v, %v, want retired", retired, err)
	}
	if c.exists(helmFlannel) || !c.exists("marker") {
		t.Error("flannel kept or the switch not recorded")
	}
	if !c.called("delete configmap magnum-cni-migration") {
		t.Error("the marker of the earlier attempt was kept, with its age")
	}
}

func TestTakeOverDoesNotWaitOutPodsOfADeadNode(t *testing.T) {
	c := newFakeCluster(t, newKernels)
	c.touch(helmFlannel, "")
	c.touch("fail-wait", "")

	if retired, err := c.takeOver(); err != nil || !retired {
		t.Fatalf("takeOver = %v, %v, want retired despite the wait", retired, err)
	}
}

var firstMaster = config.Config{
	Shared: config.SharedConfig{NetworkDriver: config.CiliumDriver, KubeTag: "v1.34.9", InstanceName: "c-master-0"},
	Master: &config.MasterConfig{NumberOfMasters: 1},
}

func run(t *testing.T, apply bool) (moduleapi.Result, error) {
	t.Helper()
	return (Module{}).Run(context.Background(), firstMaster, moduleapi.Request{Apply: apply})
}

// The verdict is on disk: a run that never calls Run() (--target) must not
// read a cluster still on flannel as moved.
func TestFlannelStaysUntilTheCommitmentWhateverRan(t *testing.T) {
	c := newFakeCluster(t, newKernels)

	if !FlannelStays(firstMaster) {
		t.Error("a cluster nobody committed counts as moved to Cilium")
	}
	c.touch("network-driver", config.CiliumDriver+"\n")
	if FlannelStays(firstMaster) {
		t.Error("a committed cluster counts as still on flannel")
	}
}

// A cluster that cannot move keeps reconciling on flannel: failing the phase
// would fail every later run of master-0, upgrades included.
func TestRunKeepsARefusedClusterOnFlannel(t *testing.T) {
	c := newFakeCluster(t, oldKernels)
	c.touch(helmFlannel, "")

	for _, apply := range []bool{true, false} {
		res, err := run(t, apply)

		if err != nil || len(res.Warnings) != 1 {
			t.Fatalf("Run(apply=%v) = %+v, %v, want success with one warning", apply, res, err)
		}
		if !FlannelStays(firstMaster) || config.CiliumAdopted() || flannelInTheWay.Load() {
			t.Errorf("Run(apply=%v): a refused switch released Cilium or committed the cluster to it", apply)
		}
	}
	if c.called("delete") || c.called("create") {
		t.Error("a refused switch changed the cluster")
	}
}

func TestRunCommitsTheClusterOnceFlannelIsGone(t *testing.T) {
	c := newFakeCluster(t, newKernels)
	c.touch(helmFlannel, "")

	if _, err := run(t, true); err != nil {
		t.Fatal(err)
	}
	if !config.CiliumAdopted() || FlannelStays(firstMaster) || flannelInTheWay.Load() || c.exists(helmFlannel) {
		t.Error("the switch left flannel, a veto or no commitment behind")
	}
}

// A preview reads the cluster and plans what the apply would do, touching
// nothing.
func TestPreviewPlansTheSwitchWithoutMakingIt(t *testing.T) {
	c := newFakeCluster(t, newKernels)
	c.touch(helmFlannel, "")

	res, err := run(t, false)

	if err != nil || len(res.Changes) == 0 {
		t.Fatalf("preview Run = %+v, %v, want the planned changes", res, err)
	}
	if FlannelStays(firstMaster) {
		t.Error("the preview of a fit cluster plans to keep flannel")
	}
	if config.CiliumAdopted() || !c.exists(helmFlannel) || c.exists("marker") {
		t.Error("a preview committed the cluster or changed it")
	}
}

// A node that cannot read the cluster yet has nothing to compare against: its
// preview plans what was asked for.
func TestPreviewOfAnUnreadableClusterPlansWhatWasAsked(t *testing.T) {
	c := newFakeCluster(t, newKernels)
	c.touch("fail-get", "")

	if _, err := run(t, false); err != nil {
		t.Fatalf("preview Run: %v", err)
	}
	if FlannelStays(firstMaster) || flannelInTheWay.Load() {
		t.Error("the preview of an unreadable cluster plans flannel")
	}
}

// Cilium installed next to a flannel nobody retired would tear the flannel
// devices down under it. The failed run prunes nothing, so skipping the
// registration is safe on a committed cluster too.
func TestRunKeepsCiliumOutWhileFlannelIsInTheWay(t *testing.T) {
	c := newFakeCluster(t, newKernels)
	c.touch(helmFlannel, "")
	c.touch("fail-get", "")

	if _, err := run(t, true); err == nil {
		t.Fatal("Run succeeded although the cluster could not be read")
	}
	if !FlannelStays(firstMaster) || !flannelInTheWay.Load() {
		t.Error("Cilium not kept out of a cluster it never took over")
	}

	c.touch("network-driver", config.CiliumDriver+"\n")
	if _, err := run(t, true); err == nil {
		t.Fatal("Run succeeded although the cluster could not be read")
	}
	if FlannelStays(firstMaster) || !flannelInTheWay.Load() {
		t.Error("a committed cluster fell back to flannel, or Cilium was let in next to it")
	}
	if got := registeredReleases(t); got != 0 {
		t.Errorf("Register installed %d release(s) next to a flannel nobody retired", got)
	}

	if err := os.Remove(filepath.Join(c.dir, "fail-get")); err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, true); err != nil || flannelInTheWay.Load() || c.exists(helmFlannel) {
		t.Errorf("the next run did not finish the switch: %v", err)
	}
	if got := registeredReleases(t); got != 1 {
		t.Errorf("Register installed %d release(s) after the switch, want Cilium", got)
	}
}

type releaseCounter struct{ releases atomic.Int32 }

func (m *releaseCounter) NewResource(args pulumi.MockResourceArgs) (string, resource.PropertyMap, error) {
	if strings.Contains(args.TypeToken, "helm.sh/v3:Release") {
		m.releases.Add(1)
	}
	return args.Name + "_id", args.Inputs, nil
}

func (m *releaseCounter) Call(args pulumi.MockCallArgs) (resource.PropertyMap, error) {
	return args.Args, nil
}

func registeredReleases(t *testing.T) int32 {
	t.Helper()
	return registeredReleasesFor(t, firstMaster)
}

func registeredReleasesFor(t *testing.T, cfg config.Config) int32 {
	t.Helper()
	mocks := &releaseCounter{}
	err := pulumi.RunErr(func(ctx *pulumi.Context) error {
		_, err := (Module{}).Register(ctx, "cluster-cilium", &moduleapi.HeatParamsComponent{Cfg: cfg})
		return err
	}, pulumi.WithMocks("magnum-bootstrap", "node-c-master-0", mocks))
	if err != nil {
		t.Fatal(err)
	}
	return mocks.releases.Load()
}
