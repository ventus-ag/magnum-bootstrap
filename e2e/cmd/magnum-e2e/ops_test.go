package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gophercloud/gophercloud/v2"
)

// TestOpStepLabels checks ladder upgrade rows are labelled with their target
// version, in ladder order, while non-upgrade ops keep their plain name.
func TestOpStepLabels(t *testing.T) {
	r := &runner{ladder: []string{"v1.28.4", "v1.29.14"}}
	ops, err := parseOps("upgrade,cloud-smoke,autoscale,upgrade")
	if err != nil {
		t.Fatal(err)
	}
	got := r.opStepLabels(ops)
	want := []string{"upgrade→v1.28.4", "cloud-smoke", "autoscale", "upgrade→v1.29.14"}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("label %d = %q, want %q", i, got[i], want[i])
		}
	}
}

// TestStepSummaryArtifacts checks the GitHub step summary + JUnit emitters write
// the expected pass/fail content without needing a cluster.
func TestStepSummaryArtifacts(t *testing.T) {
	dir := t.TempDir()
	gh := filepath.Join(dir, "summary.md")
	t.Setenv("GITHUB_STEP_SUMMARY", gh)
	t.Setenv("DIAG_DIR", dir)

	r := &runner{cfg: config{scenario: "version-ladder", clusterName: "c1"}}
	r.steps = []stepResult{
		{name: "create", status: stepPass, dur: 2 * time.Minute},
		{name: "upgrade→v1.28.4", status: stepFail, dur: time.Minute, errMsg: "UPDATE_FAILED: master_config_deployment exit 1"},
		{name: "autoscale", status: stepSkip},
	}
	r.writeGitHubStepSummary()
	r.writeJUnit()

	md, err := os.ReadFile(gh)
	if err != nil {
		t.Fatalf("read step summary: %v", err)
	}
	for _, want := range []string{"version-ladder", "❌ FAIL", "upgrade→v1.28.4", "1 passed", "1 failed", "1 skipped"} {
		if !strings.Contains(string(md), want) {
			t.Errorf("step summary missing %q\n%s", want, md)
		}
	}
	xmlBytes, err := os.ReadFile(filepath.Join(dir, "junit-version-ladder.xml"))
	if err != nil {
		t.Fatalf("read junit: %v", err)
	}
	for _, want := range []string{`tests="3"`, `failures="1"`, `skipped="1"`, "<failure", "master_config_deployment"} {
		if !strings.Contains(string(xmlBytes), want) {
			t.Errorf("junit missing %q\n%s", want, xmlBytes)
		}
	}
}

// TestEnableAutoscalerLabels checks the autoscaler labels are injected (lowercase
// Magnum keys) and that user-supplied values are not overwritten.
func TestEnableAutoscalerLabels(t *testing.T) {
	// empty start: all three injected from the min/max config
	r := &runner{cfg: config{autoscaleMin: 1, autoscaleMax: 3}}
	r.enableAutoscalerLabels()
	for _, want := range []string{"auto_scaling_enabled=true", "min_node_count=1", "max_node_count=3"} {
		if !strings.Contains(r.cfg.extraLabels, want) {
			t.Errorf("labels %q missing %q", r.cfg.extraLabels, want)
		}
	}
	// user override preserved: don't clobber an explicit max_node_count
	r2 := &runner{cfg: config{autoscaleMin: 1, autoscaleMax: 3, extraLabels: "max_node_count=9"}}
	r2.enableAutoscalerLabels()
	if strings.Count(r2.cfg.extraLabels, "max_node_count") != 1 || !strings.Contains(r2.cfg.extraLabels, "max_node_count=9") {
		t.Errorf("user max_node_count not preserved: %q", r2.cfg.extraLabels)
	}
}

func TestDisableAutoscalerLabel(t *testing.T) {
	r := &runner{cfg: config{extraLabels: "kube_tag=v1.33.13"}}
	r.disableAutoscalerLabel()
	if r.cfg.extraLabels != "kube_tag=v1.33.13,auto_scaling_enabled=false" {
		t.Errorf("labels = %q", r.cfg.extraLabels)
	}
	user := &runner{cfg: config{extraLabels: "auto_scaling_enabled=true"}}
	user.disableAutoscalerLabel()
	if user.cfg.extraLabels != "auto_scaling_enabled=true" {
		t.Errorf("user label not kept: %q", user.cfg.extraLabels)
	}
}

func TestParseOps(t *testing.T) {
	ops, err := parseOps("upgrade, ca-rotate ,resize-workers=3,add-nodepool=2")
	if err != nil {
		t.Fatalf("parseOps: %v", err)
	}
	want := []op{
		{name: "upgrade"},
		{name: "ca-rotate"},
		{name: "resize-workers", arg: 3, hasArg: true},
		{name: "add-nodepool", arg: 2, hasArg: true},
	}
	if len(ops) != len(want) {
		t.Fatalf("got %d ops, want %d (%v)", len(ops), len(want), ops)
	}
	for i := range want {
		if ops[i] != want[i] {
			t.Errorf("op %d = %+v, want %+v", i, ops[i], want[i])
		}
	}
	// round-trip
	if got := formatOps(ops); got != "upgrade,ca-rotate,resize-workers=3,add-nodepool=2" {
		t.Errorf("formatOps round-trip = %q", got)
	}
}

func TestParseOpsErrors(t *testing.T) {
	for _, s := range []string{
		"upgrade,bogus-op",
		"resize-workers=notint",
		"",
		"   ",
	} {
		if _, err := parseOps(s); err == nil {
			t.Errorf("parseOps(%q) = nil error, want error", s)
		}
	}
}

func TestArgOr(t *testing.T) {
	if got := (op{name: "resize-workers"}).argOr(2); got != 2 {
		t.Errorf("argOr default = %d, want 2", got)
	}
	if got := (op{name: "resize-workers", arg: 5, hasArg: true}).argOr(2); got != 5 {
		t.Errorf("argOr explicit = %d, want 5", got)
	}
}

// TestScenariosParse guards that every built-in scenario's op string is valid —
// a typo in the catalog fails here, not on a billed cloud run.
func TestScenariosParse(t *testing.T) {
	for name, sc := range scenarios {
		if _, err := parseOps(sc.ops); err != nil {
			t.Errorf("scenario %q ops %q: %v", name, sc.ops, err)
		}
		if sc.masters < 1 || sc.workers < 0 {
			t.Errorf("scenario %q bad shape %d/%d", name, sc.masters, sc.workers)
		}
	}
	// Chained/fused Fedora scenarios must contain the repeated-op wedge sequence.
	for _, name := range []string{"chained-single", "chained-multinode", "smoke", "multinode"} {
		ops, err := parseOps(scenarios[name].ops)
		if err != nil {
			t.Fatal(err)
		}
		var rotates, upgrades int
		for _, o := range ops {
			switch o.name {
			case "ca-rotate":
				rotates++
			case "upgrade":
				upgrades++
			}
		}
		if rotates < 3 || upgrades < 3 {
			t.Errorf("scenario %q: want >=3 upgrades and >=3 ca-rotates, got %d/%d", name, upgrades, rotates)
		}
	}
}

func TestAllScenariosDefaultSweep(t *testing.T) {
	want := []string{"smoke", "multinode", "ubuntu-upgrade", "ubuntu-nodepool", ladderScenario}
	if len(allScenarios) != len(want) {
		t.Fatalf("allScenarios has %d entries, want %d (%v)", len(allScenarios), len(want), want)
	}
	for i, scn := range want {
		if allScenarios[i] != scn {
			t.Fatalf("allScenarios[%d] = %q, want %q (full list: %v)", i, allScenarios[i], scn, allScenarios)
		}
	}
	for _, scn := range allScenarios {
		if scn == ladderScenario {
			continue
		}
		if _, ok := scenarios[scn]; !ok {
			t.Errorf("allScenarios entry %q not in scenarios map and is not the ladder scenario", scn)
		}
	}
}

func TestDefaultAllCoverage(t *testing.T) {
	smoke := scenarios["smoke"]
	if smoke.masters != 1 || smoke.workers != 1 {
		t.Fatalf("smoke shape = %dm/%dw, want 1m/1w", smoke.masters, smoke.workers)
	}
	assertOpsContain(t, "smoke", smoke.ops, "disable-autoscaler", "enable-metrics-server", "resize-workers", "cloud-smoke", "post-rotate")
	assertMinOpCount(t, "smoke", smoke.ops, "upgrade", 3)
	assertMinOpCount(t, "smoke", smoke.ops, "ca-rotate", 3)

	multinode := scenarios["multinode"]
	if multinode.masters != 3 || multinode.workers != 2 {
		t.Fatalf("multinode shape = %dm/%dw, want 3m/2w", multinode.masters, multinode.workers)
	}
	assertOpsContain(t, "multinode", multinode.ops, "add-nodepool", "resize-workers", "resize-nodepool", "resize-flavor", "del-nodepool", "post-rotate")
	assertMinOpCount(t, "multinode", multinode.ops, "upgrade", 3)
	assertMinOpCount(t, "multinode", multinode.ops, "ca-rotate", 3)

	assertOpsContain(t, "ubuntu-upgrade", scenarios["ubuntu-upgrade"].ops, "upgrade", "cloud-smoke")
	assertOpsContain(t, "ubuntu-nodepool", scenarios["ubuntu-nodepool"].ops, "add-nodepool", "resize-nodepool", "del-nodepool")
}

func assertOpsContain(t *testing.T, scenario, raw string, names ...string) {
	t.Helper()
	ops, err := parseOps(raw)
	if err != nil {
		t.Fatalf("scenario %q ops %q: %v", scenario, raw, err)
	}
	for _, name := range names {
		if !opsContain(ops, name) {
			t.Errorf("scenario %q missing op %q in %s", scenario, name, raw)
		}
	}
}

func assertMinOpCount(t *testing.T, scenario, raw, name string, want int) {
	t.Helper()
	ops, err := parseOps(raw)
	if err != nil {
		t.Fatalf("scenario %q ops %q: %v", scenario, raw, err)
	}
	got := 0
	for _, o := range ops {
		if o.name == name {
			got++
		}
	}
	if got < want {
		t.Errorf("scenario %q has %d %q ops, want >=%d (%s)", scenario, got, name, want, raw)
	}
}

func TestScenarioRunnerLadder(t *testing.T) {
	base := &runner{cfg: config{scenario: "all", clusterName: "recon-e2e-all-1"}}
	sr := scenarioRunner(base, ladderScenario)
	if sr.cfg.masterCount != 1 || sr.cfg.nodeCount != 1 {
		t.Fatalf("ladder shape = %dm/%dw, want 1m/1w", sr.cfg.masterCount, sr.cfg.nodeCount)
	}
	if sr.cfg.template != defaultVersionLadder[0] {
		t.Fatalf("ladder create template = %q, want %q", sr.cfg.template, defaultVersionLadder[0])
	}
	if len(sr.ladder) != len(defaultVersionLadder)-1 {
		t.Fatalf("ladder rungs = %d, want %d", len(sr.ladder), len(defaultVersionLadder)-1)
	}
	ops, err := sr.resolveOpList()
	if err != nil {
		t.Fatalf("resolveOpList for ladder in all-mode: %v", err)
	}
	if len(ops) == 0 {
		t.Fatal("ladder produced no ops")
	}
	// A scenario with neither UPGRADE_LADDER nor a built-in ladder must not
	// inherit one in all-mode (chained-single has none).
	if other := scenarioRunner(base, "chained-single"); len(other.ladder) != 0 {
		t.Fatalf("non-ladder scenario should have no ladder, got %d rungs", len(other.ladder))
	}

	// A scenario with a built-in upgradeLadder (smoke climbs 1.31→1.32→1.33) must
	// inherit it in all-mode, with at least one rung per `upgrade` op so the ladder
	// never runs off the end mid-run.
	smoke := scenarioRunner(base, "smoke")
	wantRungs := scenarios["smoke"].upgradeLadder
	if len(smoke.ladder) != len(wantRungs) {
		t.Fatalf("smoke ladder = %d rungs, want %d (%v)", len(smoke.ladder), len(wantRungs), wantRungs)
	}
	smokeOps, err := smoke.resolveOpList()
	if err != nil {
		t.Fatalf("resolveOpList for smoke: %v", err)
	}
	nUp := 0
	for _, o := range smokeOps {
		if o.name == "upgrade" {
			nUp++
		}
	}
	if nUp > len(smoke.ladder) {
		t.Fatalf("smoke has %d upgrade ops but only %d ladder rungs", nUp, len(smoke.ladder))
	}
}

func TestPerScenarioName(t *testing.T) {
	cases := []struct {
		base, scn, want string
	}{
		{"recon-e2e-all-12345", "smoke", "recon-e2e-smoke-12345"},
		{"recon-e2e-all-12345", "chained-multinode", "recon-e2e-chained-multinode-12345"},
		{"my-cluster", "multinode", "my-cluster-multinode"},
	}
	for _, c := range cases {
		if got := perScenarioName(c.base, c.scn); got != c.want {
			t.Errorf("perScenarioName(%q,%q) = %q, want %q", c.base, c.scn, got, c.want)
		}
	}
}

// TestSplitTrim covers comma/space trimming and empty-element dropping.
func TestSplitTrim(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"  ", nil},
		{"a", []string{"a"}},
		{" a , b ,, c ", []string{"a", "b", "c"}},
		{"v1.28.4,v1.29.14", []string{"v1.28.4", "v1.29.14"}},
	}
	for _, c := range cases {
		got := splitTrim(c.in)
		if len(got) != len(c.want) {
			t.Errorf("splitTrim(%q) = %v, want %v", c.in, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("splitTrim(%q)[%d] = %q, want %q", c.in, i, got[i], c.want[i])
			}
		}
	}
}

// TestNextLadderTarget pins ladder advancement and overflow: each call returns
// the rung at pos and pos+1, and a pos past the end errors (the op chain asked
// for more upgrades than the ladder has rungs).
func TestNextLadderTarget(t *testing.T) {
	ladder := []string{"v1.28.4", "v1.29.14", "v1.30.10"}
	pos := 0
	for i, want := range ladder {
		got, next, err := nextLadderTarget(ladder, pos)
		if err != nil {
			t.Fatalf("rung %d: unexpected err %v", i, err)
		}
		if got != want {
			t.Errorf("rung %d: got %q, want %q", i, got, want)
		}
		if next != pos+1 {
			t.Errorf("rung %d: next = %d, want %d", i, next, pos+1)
		}
		pos = next
	}
	if _, _, err := nextLadderTarget(ladder, pos); err == nil {
		t.Errorf("nextLadderTarget past end = nil error, want overflow error")
	}
}

// TestLadderOps checks the generated version-ladder chain: an (upgrade,
// cloud-smoke, autoscale) triple per rung, valid op names, in order.
func TestLadderOps(t *testing.T) {
	ladder := []string{"v1.28.4", "v1.29.14", "v1.30.10"}
	ops, err := parseOps(ladderOps(ladder))
	if err != nil {
		t.Fatalf("generated ladder ops do not parse: %v", err)
	}
	want := []string{"upgrade", "cloud-smoke", "autoscale"}
	if len(ops) != len(ladder)*len(want) {
		t.Fatalf("got %d ops, want %d (%s)", len(ops), len(ladder)*len(want), formatOps(ops))
	}
	for i, o := range ops {
		if o.name != want[i%len(want)] {
			t.Errorf("op %d = %q, want %q", i, o.name, want[i%len(want)])
		}
		if !knownOps[o.name] {
			t.Errorf("op %d %q not in knownOps", i, o.name)
		}
	}
	if !opsContain(ops, "autoscale") {
		t.Error("ladder chain missing autoscale op")
	}
}

// TestSetFlags pins the autoscaler flag rewrite: existing scale-down flags are
// replaced (not duplicated), unrelated flags are preserved.
func TestSetFlags(t *testing.T) {
	args := []string{"--cloud-provider=magnum", "--scale-down-unneeded-time=10m", "--v=4"}
	out := setFlags(args, map[string]string{"scale-down-unneeded-time": "20s", "scan-interval": "10s"})
	got := map[string]string{}
	var unneeded int
	for _, a := range out {
		if k, v, ok := strings.Cut(strings.TrimPrefix(a, "--"), "="); ok {
			got[k] = v
			if k == "scale-down-unneeded-time" {
				unneeded++
			}
		}
	}
	if unneeded != 1 {
		t.Errorf("scale-down-unneeded-time appears %d times, want 1 (no dup): %v", unneeded, out)
	}
	if got["scale-down-unneeded-time"] != "20s" {
		t.Errorf("scale-down-unneeded-time = %q, want 20s", got["scale-down-unneeded-time"])
	}
	if got["scan-interval"] != "10s" {
		t.Errorf("scan-interval not added: %v", out)
	}
	if got["cloud-provider"] != "magnum" || got["v"] != "4" {
		t.Errorf("unrelated flags not preserved: %v", out)
	}
	if !hasFlags(out) {
		t.Error("hasFlags = false on a flag slice")
	}
}

// TestDefaultVersionLadder pins the requested 1.28→1.38 walk: 11 version-pinned
// rungs in order (rung[0] is the create template, the rest the upgrade ladder).
func TestDefaultVersionLadder(t *testing.T) {
	want := []string{"v1.28.4", "v1.29.14", "v1.30.10", "v1.31.6", "v1.32.2", "v1.33.13", "v1.34.9", "v1.35.12", "v1.36.8", "v1.37.4", "v1.38.0"}
	if len(defaultVersionLadder) != len(want) {
		t.Fatalf("defaultVersionLadder has %d rungs, want %d", len(defaultVersionLadder), len(want))
	}
	for i := range want {
		if defaultVersionLadder[i] != want[i] {
			t.Errorf("rung %d = %q, want %q", i, defaultVersionLadder[i], want[i])
		}
	}
	// The generated chain for the built-in ladder upgrades through every rung
	// after the create version (len-1 upgrades).
	ops, err := parseOps(ladderOps(defaultVersionLadder[1:]))
	if err != nil {
		t.Fatal(err)
	}
	var upgrades int
	for _, o := range ops {
		if o.name == "upgrade" {
			upgrades++
		}
	}
	if upgrades != len(want)-1 {
		t.Errorf("built-in ladder generates %d upgrades, want %d", upgrades, len(want)-1)
	}
}

// TestRetryableMutationErr pins the exact observed failure as retryable and a
// genuine *_FAILED / 404 as not — this is the core of the chained-op robustness
// fix (settle + retry instead of hard-fail + teardown).
func TestRetryableMutationErr(t *testing.T) {
	// The exact body Magnum returned in the wild.
	busyBody := []byte(`{"errors": [{"request_id": "", "code": "client", "status": 400, "title": "Updating a cluster when status is \"UPDATE_IN_PROGRESS\" is not supported", "detail": "Updating a cluster when status is \"UPDATE_IN_PROGRESS\" is not supported.", "links": []}]}`)
	busy := gophercloud.ErrUnexpectedResponseCode{Actual: 400, Body: busyBody, Expected: []int{202}, Method: "PATCH", URL: "https://example:9511/certificates/x"}

	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"busy-400-direct", busy, true},
		{"busy-400-wrapped", fmt.Errorf("trigger CA rotation: %w", busy), true},
		{"server-500", gophercloud.ErrUnexpectedResponseCode{Actual: 500, Body: []byte("boom")}, true},
		{"conflict-409", gophercloud.ErrUnexpectedResponseCode{Actual: 409, Body: []byte("conflict")}, true},
		{"not-found-404", gophercloud.ErrUnexpectedResponseCode{Actual: 404, Body: []byte("nope")}, false},
		{"update-failed", fmt.Errorf("cluster entered UPDATE_FAILED: stack create failed"), false},
		{"conn-reset", fmt.Errorf("dial tcp: connection reset by peer"), true},
	}
	for _, tc := range cases {
		if got := retryableMutationErr(tc.err); got != tc.want {
			t.Errorf("%s: retryableMutationErr = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestRPCReplyTimedOut(t *testing.T) {
	// Magnum's answer when the conductor outlived rpc_response_timeout.
	noReply := gophercloud.ErrUnexpectedResponseCode{Actual: 500, Expected: []int{202}, Method: "POST",
		URL:  "https://example:9511/clusters/c/actions/upgrade",
		Body: []byte(`{"errors": [{"code": "server", "status": 500, "title": "Timed out waiting for a reply to message ID 7e79b431c7fd49d3b51dd96479899ce1"}]}`)}
	if !rpcReplyTimedOut(fmt.Errorf("upgrade -> v1.31.6: %w", noReply)) {
		t.Error("a 500 without the conductor's reply was not recognised")
	}
	if rpcReplyTimedOut(gophercloud.ErrUnexpectedResponseCode{Actual: 500, Body: []byte("boom")}) {
		t.Error("a plain 500 was taken for a missing reply")
	}
}

func TestParseDfTotalBytes(t *testing.T) {
	// busybox `df -Pk /data` on a ~2Gi ext4 volume (header + one data line; -P
	// guarantees the fs is on a single line).
	out := "Filesystem           1024-blocks      Used Available Capacity Mounted on\n" +
		"/dev/vdb                 2031440      3072   2012984       0% /data"
	got, err := parseDfTotalBytes(out)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if want := int64(2031440) * 1024; got != want {
		t.Fatalf("total = %d, want %d", got, want)
	}
	// A ~2Gi fs must clear the 0.75×2Gi gate; the original ~1Gi must not.
	min := (int64(2) << 30) * 3 / 4
	if got < min {
		t.Fatalf("2Gi fs (%d) should clear gate %d", got, min)
	}
	oneGi, _ := parseDfTotalBytes("hdr\n/dev/vdb 999320 1 999319 1% /data")
	if oneGi >= min {
		t.Fatalf("1Gi fs (%d) must NOT clear gate %d", oneGi, min)
	}

	for _, bad := range []string{"", "only-header-line", "fs\nbadfield notanumber"} {
		if _, err := parseDfTotalBytes(bad); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
}
