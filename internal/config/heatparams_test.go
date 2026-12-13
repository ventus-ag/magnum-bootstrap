package config

import (
	"os"
	"strings"
	"testing"
)

func writeTestFile(path, content string) error {
	return os.WriteFile(path, []byte(content), 0o600)
}

func TestParseHeatParamsBasics(t *testing.T) {
	raw, err := parseHeatParams(`
# comment
INSTANCE_NAME="c1-master-0"
KUBE_TAG=v1.31.4
EMPTY=""
SINGLE='quoted value'
SPACED = padded
`)
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"INSTANCE_NAME": "c1-master-0",
		"KUBE_TAG":      "v1.31.4",
		"EMPTY":         "",
		"SINGLE":        "quoted value",
		"SPACED":        "padded",
	} {
		if got := raw[key]; got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}

func TestParseHeatParamsEscapedNewlineRoundTrip(t *testing.T) {
	// The fork escapes newlines before Heat writes the file
	// (k8s_fedora_template_def.py replace("\n","\\n")); Unquote must restore
	// them so PEM keys survive the round trip.
	raw, err := parseHeatParams(`CA_KEY="-----BEGIN RSA PRIVATE KEY-----\nabc\ndef\n-----END RSA PRIVATE KEY-----\n"`)
	if err != nil {
		t.Fatal(err)
	}
	want := "-----BEGIN RSA PRIVATE KEY-----\nabc\ndef\n-----END RSA PRIVATE KEY-----\n"
	if raw["CA_KEY"] != want {
		t.Fatalf("CA_KEY = %q", raw["CA_KEY"])
	}
}

func TestParseHeatParamsToleratesStrayLines(t *testing.T) {
	// A hand-edited stray line must not brick every future reconcile.
	raw, err := parseHeatParams(`
KUBE_TAG=v1.31.4
this line has no equals sign
=novalue-key
NODEGROUP_ROLE=worker
`)
	if err != nil {
		t.Fatalf("stray lines must be tolerated, got: %v", err)
	}
	if raw["KUBE_TAG"] != "v1.31.4" || raw["NODEGROUP_ROLE"] != "worker" {
		t.Fatalf("valid keys lost: %+v", raw)
	}
}

func TestParseHeatParamsLongValue(t *testing.T) {
	// Values beyond bufio.Scanner's default 64KiB token limit must parse.
	long := strings.Repeat("x", 300*1024)
	raw, err := parseHeatParams("BIG=" + long + "\nKUBE_TAG=v1.31.4\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(raw["BIG"]) != 300*1024 {
		t.Fatalf("BIG length %d", len(raw["BIG"]))
	}
	if raw["KUBE_TAG"] != "v1.31.4" {
		t.Fatal("key after long value lost")
	}
}

func TestParseHeatParamsCRLF(t *testing.T) {
	raw, err := parseHeatParams("KUBE_TAG=v1.31.4\r\nNODEGROUP_ROLE=master\r\n")
	if err != nil {
		t.Fatal(err)
	}
	if raw["KUBE_TAG"] != "v1.31.4" || raw["NODEGROUP_ROLE"] != "master" {
		t.Fatalf("CRLF parse: %+v", raw)
	}
}

func TestDecodeValueMalformedQuotesKeepRaw(t *testing.T) {
	// A value strconv.Unquote rejects (inner quote, non-Go escape) falls back
	// to the raw string; documenting current behavior so a change is loud.
	got := decodeValue(`"--foo=\d"`)
	if got != `"--foo=\d"` {
		t.Fatalf("got %q", got)
	}
}

func TestUnknownRoleDefaultsToWorker(t *testing.T) {
	raw, err := parseHeatParams(`
NODEGROUP_ROLE=gpu-pool
KUBE_MASTER_IP=10.0.0.5
`)
	if err != nil {
		t.Fatal(err)
	}
	_ = raw // parse-level check above; full Load role check below

	dir := t.TempDir()
	path := dir + "/heat-params"
	if err := writeTestFile(path, "NODEGROUP_ROLE=gpu-pool\nKUBE_MASTER_IP=10.0.0.5\nINSTANCE_NAME=c1-gpu-0\nKUBE_TAG=v1.31.4\n"); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Role() != RoleWorker {
		t.Fatalf("custom role must default to worker, got %s", cfg.Role())
	}
	if cfg.Worker == nil || cfg.Worker.KubeMasterIP != "10.0.0.5" {
		t.Fatalf("worker config not populated: %+v", cfg.Worker)
	}
}

func TestLoadComponentConfigKeys(t *testing.T) {
	path := t.TempDir() + "/heat-params"
	if err := writeTestFile(path, `NODEGROUP_ROLE=master
INSTANCE_NAME=c1-master-0
KUBE_TAG=v1.33.1
KUBESCHEDULER_OPTIONS="--v=4"
KUBE_SCHEDULER_SCORING_STRATEGY="MostAllocated"
KUBE_FILES="eyJvaWRjX2NhIjoieCJ9"
CINDER_CSI_DEFAULT_STORAGE_CLASS="retain"
`); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]string{
		"KubeSchedulerOptions":         cfg.Shared.KubeSchedulerOptions,
		"KubeSchedulerScoringStrategy": cfg.Shared.KubeSchedulerScoringStrategy,
		"KubeFiles":                    cfg.Shared.KubeFiles,
		"CinderCSIDefaultStorageClass": cfg.Shared.CinderCSIDefaultStorageClass,
	} {
		want := map[string]string{
			"KubeSchedulerOptions":         "--v=4",
			"KubeSchedulerScoringStrategy": "MostAllocated",
			"KubeFiles":                    "eyJvaWRjX2NhIjoieCJ9",
			"CinderCSIDefaultStorageClass": "retain",
		}[name]
		if got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

// Heat replays NETWORK_DRIVER=flannel to a master whose stored definition
// predates the switch; the cluster must not swing back.
func TestLoadKeepsACommittedClusterOnCilium(t *testing.T) {
	dir := t.TempDir()
	prev := AdoptedDriverFile
	AdoptedDriverFile = dir + "/network-driver"
	t.Cleanup(func() { AdoptedDriverFile = prev })

	path := dir + "/heat-params"
	if err := writeTestFile(path, "NODEGROUP_ROLE=master\nINSTANCE_NAME=c1-master-0\nNETWORK_DRIVER=flannel\n"); err != nil {
		t.Fatal(err)
	}
	driver := func() string {
		cfg, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		return cfg.Shared.NetworkDriver
	}

	if got := driver(); got != "flannel" {
		t.Fatalf("NetworkDriver = %q on a flannel cluster", got)
	}
	if err := writeTestFile(AdoptedDriverFile, "cilium\n"); err != nil {
		t.Fatal(err)
	}
	if got := driver(); got != "cilium" {
		t.Errorf("NetworkDriver = %q after the cluster moved to Cilium", got)
	}
}

// Only a newer request leaves the committed driver: Heat replays the older
// definition of a member outside its batch.
func TestLoadTakesAnotherDriverOnlyForANewerGeneration(t *testing.T) {
	dir := t.TempDir()
	prev := AdoptedDriverFile
	AdoptedDriverFile = dir + "/network-driver"
	t.Cleanup(func() { AdoptedDriverFile = prev })
	path := dir + "/heat-params"

	load := func(driver, generation string) Config {
		t.Helper()
		params := "NODEGROUP_ROLE=master\nINSTANCE_NAME=c1-master-0\nNETWORK_DRIVER=" + driver + "\n"
		if generation != "" {
			params += "NETWORK_DRIVER_GENERATION=" + generation + "\n"
		}
		if err := writeTestFile(path, params); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}

	cases := []struct {
		committed, driver, generation, want string
	}{
		{"cilium\n", "flannel", "", "cilium"},
		{"cilium\n", "flannel", "1700000000", "flannel"},
		{"flannel 1700000000\n", "cilium", "0", "flannel"},
		{"flannel 1700000000\n", "cilium", "1700000000", "flannel"},
		{"flannel 1700000000\n", "cilium", "1800000000", "cilium"},
		{"flannel 1700000000\n", "flannel", "", "flannel"},
		{"calico\n", "flannel", "", "flannel"},
	}
	for _, tc := range cases {
		if err := writeTestFile(AdoptedDriverFile, tc.committed); err != nil {
			t.Fatal(err)
		}
		cfg := load(tc.driver, tc.generation)
		if got := cfg.Shared.NetworkDriver; got != tc.want {
			t.Errorf("committed %q, asked %s at %q: NetworkDriver = %q, want %q",
				tc.committed, tc.driver, tc.generation, got, tc.want)
		}
	}
	if got := load("flannel", "42").Shared.NetworkDriverGeneration; got != 42 {
		t.Errorf("NetworkDriverGeneration = %d, want 42", got)
	}
}

func TestDriverCommitmentRoundTrips(t *testing.T) {
	dir := t.TempDir()
	prev := AdoptedDriverFile
	AdoptedDriverFile = dir + "/network-driver"
	t.Cleanup(func() { AdoptedDriverFile = prev })

	if _, ok := CommittedNetworkDriver(); ok {
		t.Fatal("a commitment without the file")
	}
	want := DriverCommitment{Driver: FlannelDriver, Generation: 1700000000}
	if err := writeTestFile(AdoptedDriverFile, want.String()); err != nil {
		t.Fatal(err)
	}
	if got, ok := CommittedNetworkDriver(); !ok || got != want {
		t.Errorf("CommittedNetworkDriver() = %+v, %v; want %+v", got, ok, want)
	}
	if CiliumAdopted() {
		t.Error("CiliumAdopted() on a cluster committed to flannel")
	}
}
