// Command magnum-e2e drives a real OpenStack Magnum cluster through the
// reconciler's full lifecycle, end to end, using the gophercloud SDK (no
// `openstack`/`kubectl` CLIs required — it is a single static binary).
//
// It is the only tier that exercises the OpenStack-integrated pieces the FCoS
// mock cannot fake: the cloud controller manager (LoadBalancer Services via
// Octavia) and Cinder CSI (dynamic PVCs). It walks a real cluster through:
//
//	create -> smoke (nodes Ready) -> cloud-integration (Cinder PVC + OCCM LB)
//	       -> upgrade -> resize -> ca-rotate -> delete
//
// Auth is standard OpenStack environment variables, read by gophercloud's
// openstack.AuthOptionsFromEnv() — either an application credential
// (OS_APPLICATION_CREDENTIAL_ID/SECRET) or user/password
// (OS_USERNAME/OS_PASSWORD/OS_PROJECT_NAME/OS_*_DOMAIN_NAME), plus OS_AUTH_URL
// and OS_REGION_NAME. No clouds.yaml. The Magnum service must already run the
// forked magnum_victoria driver; this tool only drives its API.
//
// Modes:
//
//	magnum-e2e            run the full lifecycle (default)
//	magnum-e2e -preflight authenticate + verify the template/keypair, then exit
//	magnum-e2e -teardown  delete the named cluster and exit (CI safety net)
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// config is the full run configuration, populated from flags that each default
// from the matching environment variable (so CI can drive it purely via env,
// while a human can override any single knob on the command line).
type config struct {
	clusterName       string
	template          string // create-time template (name or UUID)
	upgradeTemplate   string // upgrade target template (defaults to template)
	upgradeLadder     string // ordered comma-separated upgrade-template ladder (version-ladder scenario)
	keypair           string
	kubeTag           string
	kubeTagUpgrade    string
	nodeCount         int
	nodeCountResize   int
	masterCount       int
	masterCountResize int
	reconcilerVersion string
	reconcilerURL     string
	bootstrapBinary   string // local reconciler binary to stage into Swift (current build)
	extraLabels       string
	timeoutMin        int // per-operation timeout (upgrade/resize/ca-rotate/delete)
	createTimeoutMin  int // create-specific timeout: Heat stack create_timeout + create-wait budget
	region            string
	keepCluster       bool
	skipUpgrade       bool
	skipResize        bool
	skipCARotate      bool
	skipPostRotate    bool

	// scenario/ops drive the op-chain engine. Precedence: ops > scenario >
	// legacy skip-flags. nodepool* configure the extra worker nodegroup.
	scenario       string
	ops            string
	nodepoolName   string
	nodepoolFlavor string
	// nodepoolTemplate, when set, is attached to the extra nodepool as a
	// `cluster_template_id` label so the nodepool is provisioned from that
	// template (the fork resolves its kube_tag/image from it). The nodepool
	// still uses the CLUSTER's driver/OS at create time, so this must be a
	// same-OS template within ±1 minor of the cluster (Magnum rejects more).
	nodepoolTemplate string
	// resizeFlavor is the target flavor for the resize-flavor op (in-place
	// Nova resize of the default worker + master nodegroups).
	resizeFlavor string
	// requireWorkerReimage fails an upgrade that brought another template
	// image and left the workers on theirs; off for a cloud whose fork does
	// not re-image on upgrade.
	requireWorkerReimage bool

	// Node SSH for on-host diagnostics (reconciler log, heat-container-agent +
	// kubernetes service journals) when an op fails. sshKeyPath is required only
	// for a named KEYPAIR; the ephemeral keypair's generated key is captured in
	// memory. Empty key + named keypair => node-log collection is skipped.
	sshKeyPath string
	sshUser    string

	// Cluster-autoscaler bounds for the `autoscale` op. The op drives the worker
	// nodegroup up to autoscaleMax (>2) then back down to autoscaleMin.
	autoscaleMin int
	autoscaleMax int
}

// mode flags
var (
	flagPreflight     = flag.Bool("preflight", false, "authenticate + verify template/keypair reachability, then exit")
	flagTeardown      = flag.Bool("teardown", false, "delete the named cluster and exit (no lifecycle run)")
	flagReapStale     = flag.Bool("reap-stale", false, "delete recon-e2e-* clusters older than the job timeout (leaked by cancelled runs), then exit")
	flagList          = flag.Bool("list", false, "list cluster templates + keypairs visible to the project, then exit")
	flagClusters      = flag.Bool("clusters", false, "list all Magnum clusters + their status (diagnostic), then exit")
	flagStageSelftest = flag.Bool("stage-selftest", false, "stage -bootstrap-binary into Swift, fetch it back anonymously, verify, unstage, then exit")
	flagResolveConf   = flag.Int("resolve-conformance-matrix", 0, "resolve the N newest Kubernetes versions into a Sonobuoy conformance matrix (JSON legs) and exit; writes to -conformance-out when set")
	flagConfOut       = flag.String("conformance-out", "", "file to write the -resolve-conformance-matrix JSON to (keeps it off stdout, which carries init logs)")
)

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envIntOr(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envBool(key string) bool {
	v := os.Getenv(key)
	return v == "1" || v == "true" || v == "yes"
}

func loadConfig() config {
	var c config
	// Cluster name default mirrors the old bash: recon-e2e-[<scenario>-]<timestamp>.
	// The scenario tag keeps sequential matrix runs + teardown from colliding.
	// This is a normal binary (not a Workflow script), so time.Now() is fine here.
	ts := time.Now().UTC().Format("20060102-150405")
	defName := "recon-e2e-" + ts
	if sc := envOr("SCENARIO", ""); sc != "" {
		defName = "recon-e2e-" + sc + "-" + ts
	}
	defName = envOr("CLUSTER_NAME", defName)

	flag.StringVar(&c.clusterName, "cluster-name", defName, "cluster name [CLUSTER_NAME]")
	flag.StringVar(&c.template, "template", envOr("CLUSTER_TEMPLATE", ""), "Magnum cluster template name or UUID [CLUSTER_TEMPLATE]")
	flag.StringVar(&c.upgradeTemplate, "upgrade-template", envOr("UPGRADE_TEMPLATE", ""), "upgrade target template (default: same as -template) [UPGRADE_TEMPLATE]")
	flag.StringVar(&c.upgradeLadder, "upgrade-ladder", envOr("UPGRADE_LADDER", ""), "ordered comma-separated upgrade-template ladder for the version-ladder scenario; empty + version-ladder = built-in 1.20→1.36 ladder [UPGRADE_LADDER]")
	flag.StringVar(&c.keypair, "keypair", envOr("KEYPAIR", ""), "nova keypair name [KEYPAIR]")
	flag.StringVar(&c.kubeTag, "kube-tag", envOr("KUBE_TAG", ""), "kube_tag label override; empty = inherit the template's own kube_tag [KUBE_TAG]")
	flag.StringVar(&c.kubeTagUpgrade, "kube-tag-upgrade", envOr("KUBE_TAG_UPGRADE", ""), "upgrade target version label (informational; version comes from -upgrade-template) [KUBE_TAG_UPGRADE]")
	flag.IntVar(&c.nodeCount, "node-count", envIntOr("NODE_COUNT", 1), "initial worker count [NODE_COUNT]")
	flag.IntVar(&c.nodeCountResize, "node-count-resize", envIntOr("NODE_COUNT_RESIZE", 2), "resize target worker count [NODE_COUNT_RESIZE]")
	flag.IntVar(&c.masterCount, "master-count", envIntOr("MASTER_COUNT", 1), "master count [MASTER_COUNT]")
	flag.IntVar(&c.masterCountResize, "master-count-resize", envIntOr("MASTER_COUNT_RESIZE", 0), "post-rotation master target; when > -master-count the post-rotate stage ADDS masters (reproduces rotate→master-resize); 0 = add a worker instead [MASTER_COUNT_RESIZE]")
	flag.StringVar(&c.reconcilerVersion, "reconciler-version", envOr("RECONCILER_VERSION", ""), "reconciler_version label override [RECONCILER_VERSION]")
	flag.StringVar(&c.reconcilerURL, "reconciler-binary-url", envOr("RECONCILER_BINARY_URL", ""), "reconciler_binary_url label override [RECONCILER_BINARY_URL]")
	flag.StringVar(&c.bootstrapBinary, "bootstrap-binary", envOr("BOOTSTRAP_BINARY", ""), "path to a locally-built reconciler binary; staged into Swift (public-read) so nodes fetch this exact build [BOOTSTRAP_BINARY]")
	flag.StringVar(&c.extraLabels, "extra-labels", envOr("EXTRA_LABELS", ""), "extra cluster labels k=v,k2=v2 [EXTRA_LABELS]")
	flag.IntVar(&c.timeoutMin, "timeout-min", envIntOr("TIMEOUT_MIN", 60), "per-operation timeout in minutes [TIMEOUT_MIN]")
	flag.IntVar(&c.createTimeoutMin, "create-timeout-min", envIntOr("CREATE_TIMEOUT_MIN", 20), "cluster-create timeout in minutes: sets Heat's create_timeout and bounds the create-wait (create normally ~5m) [CREATE_TIMEOUT_MIN]")
	flag.StringVar(&c.region, "region", envOr("OS_REGION_NAME", ""), "OpenStack region [OS_REGION_NAME]")
	keep := flag.Bool("keep", envBool("KEEP_CLUSTER"), "do not delete the cluster on exit [KEEP_CLUSTER]")
	skipUp := flag.Bool("skip-upgrade", envBool("SKIP_UPGRADE"), "skip the upgrade step [SKIP_UPGRADE]")
	skipRz := flag.Bool("skip-resize", envBool("SKIP_RESIZE"), "skip the resize step [SKIP_RESIZE]")
	skip := flag.Bool("skip-ca-rotate", envBool("SKIP_CA_ROTATE"), "skip the ca-rotate step [SKIP_CA_ROTATE]")
	skipPR := flag.Bool("skip-post-rotate", envBool("SKIP_POST_ROTATE"), "skip the post-rotation add-node + SA-consistency stage [SKIP_POST_ROTATE]")
	flag.StringVar(&c.scenario, "scenario", envOr("SCENARIO", ""), "scenario preset (smoke|multinode|chained-single|chained-multinode|version-ladder); sets shape + op chain. Use SCENARIO env so the cluster-name tag + shape defaults apply [SCENARIO]")
	flag.StringVar(&c.ops, "ops", envOr("OPS", ""), "explicit comma op chain, overrides scenario, e.g. upgrade,ca-rotate,resize-workers=3,add-nodepool=2 [OPS]")
	flag.StringVar(&c.nodepoolName, "nodepool-name", envOr("NODEPOOL_NAME", "e2e-np"), "name of the extra worker nodepool (nodegroup) [NODEPOOL_NAME]")
	flag.StringVar(&c.nodepoolFlavor, "nodepool-flavor", envOr("NODEPOOL_FLAVOR", ""), "flavor for the extra nodepool (a different node size); empty = template default [NODEPOOL_FLAVOR]")
	flag.StringVar(&c.nodepoolTemplate, "nodepool-template", envOr("NODEPOOL_TEMPLATE", ""), "cluster template (name or UUID) attached to the extra nodepool as a cluster_template_id label; same-OS, within ±1 minor of the cluster [NODEPOOL_TEMPLATE]")
	flag.StringVar(&c.resizeFlavor, "resize-flavor", envOr("RESIZE_FLAVOR", ""), "target flavor for the resize-flavor op (in-place Nova resize of worker + master nodegroups, e.g. VC-8); required when the op chain contains resize-flavor [RESIZE_FLAVOR]")
	flag.BoolVar(&c.requireWorkerReimage, "require-worker-reimage", envBool("REQUIRE_WORKER_REIMAGE"), "fail an upgrade to a template with another image that leaves the default workers on theirs; set once the cloud's fork re-images workers on upgrade [REQUIRE_WORKER_REIMAGE]")
	flag.StringVar(&c.sshKeyPath, "ssh-key", envOr("SSH_PRIVATE_KEY", ""), "path to a private key for node-log SSH on failure; needed only with a named KEYPAIR (ephemeral keypair captures its own key) [SSH_PRIVATE_KEY]")
	flag.StringVar(&c.sshUser, "ssh-user", envOr("SSH_USER", "core"), "SSH login user for node-log collection (Fedora CoreOS = core) [SSH_USER]")
	flag.IntVar(&c.autoscaleMin, "autoscale-min", envIntOr("AUTOSCALE_MIN", 2), "cluster-autoscaler worker floor for the autoscale op (scale-down target). Defaults to autoscale-max-1 so scale-down is a SINGLE node removal (one Magnum resize): a multi-node scale-down issues back-to-back resizes, and the reconciler's autoscaler-Helm re-apply on each resize reverts the fast-timer patch mid-walk, so the 2nd resize preempts the 1st's still-in-flight Heat update (\"Stack UPDATE cancelled\" -> UPDATE_FAILED) [AUTOSCALE_MIN]")
	flag.IntVar(&c.autoscaleMax, "autoscale-max", envIntOr("AUTOSCALE_MAX", 3), "cluster-autoscaler worker ceiling for the autoscale op (scale-up target, must be >2) [AUTOSCALE_MAX]")

	flag.Parse()

	c.keepCluster = *keep
	c.skipUpgrade = *skipUp
	c.skipResize = *skipRz
	c.skipCARotate = *skip
	c.skipPostRotate = *skipPR

	set := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { set[f.Name] = true })

	// Apply the scenario preset (cluster shape + optional template/ssh-user
	// pinning) for any value the user did NOT set explicitly — an explicit flag
	// OR env var always wins. Runs BEFORE the upgradeTemplate fallback below so a
	// scenario's own upgradeTemplate is not clobbered by its create template.
	if sc, ok := scenarios[c.scenario]; ok {
		if !set["master-count"] && !envPresent("MASTER_COUNT") {
			c.masterCount = sc.masters
		}
		if !set["node-count"] && !envPresent("NODE_COUNT") {
			c.nodeCount = sc.workers
		}
		applyScenarioTemplates(&c, sc, set)
	}

	// version-ladder scenario shapes the create template + upgrade ladder:
	//   - UPGRADE_LADDER unset → the built-in 1.20→1.36 walk OWNS both the create
	//     version (ladder[0]) and the upgrade rungs, overriding any generic
	//     CLUSTER_TEMPLATE so SCENARIO=version-ladder is zero-config in CI (where
	//     MAGNUM_CLUSTER_TEMPLATE is pinned to a different version for other
	//     scenarios — otherwise the first "upgrade" would be a downgrade).
	//   - UPGRADE_LADDER set → custom walk; CLUSTER_TEMPLATE is the create version
	//     (required; preflight errors if empty).
	if c.scenario == ladderScenario {
		applyLadderDefaults(&c)
	}

	if c.upgradeTemplate == "" {
		c.upgradeTemplate = c.template
	}
	return c
}

// applyScenarioTemplates fills the create/upgrade/nodepool templates and SSH user
// from a scenario preset for any value the user did not set explicitly (an
// explicit flag or env var always wins). It lets a scenario like ubuntu-upgrade
// be zero-config in CI. Called before the upgradeTemplate fallback in loadConfig.
func applyScenarioTemplates(c *config, sc scenarioDef, set map[string]bool) {
	if sc.template != "" && !set["template"] && !envPresent("CLUSTER_TEMPLATE") {
		c.template = sc.template
	}
	if sc.upgradeTemplate != "" && !set["upgrade-template"] && !envPresent("UPGRADE_TEMPLATE") {
		c.upgradeTemplate = sc.upgradeTemplate
	}
	if sc.sshUser != "" && !set["ssh-user"] && !envPresent("SSH_USER") {
		c.sshUser = sc.sshUser
	}
	if sc.nodepoolTemplate != "" && !set["nodepool-template"] && !envPresent("NODEPOOL_TEMPLATE") {
		c.nodepoolTemplate = sc.nodepoolTemplate
	}
}

// envPresent reports whether an environment variable is set (even if empty).
func envPresent(key string) bool {
	_, ok := os.LookupEnv(key)
	return ok
}

func main() {
	cfg := loadConfig()

	// One signal-cancellable context for the whole run; SIGINT/SIGTERM trigger a
	// graceful teardown via the cleanup path rather than orphaning the cluster.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	r, err := newRunner(ctx, cfg)
	if err != nil {
		die("auth/init: %v", err)
	}

	switch {
	case *flagResolveConf > 0:
		if err := r.resolveConformanceMatrix(ctx, *flagResolveConf, *flagConfOut); err != nil {
			die("resolve-conformance-matrix: %v", err)
		}
		return
	case *flagList:
		if err := r.listResources(ctx); err != nil {
			die("list: %v", err)
		}
		return
	case *flagClusters:
		if err := r.listClusters(ctx); err != nil {
			die("clusters: %v", err)
		}
		return
	case *flagStageSelftest:
		if err := r.stageSelfTest(ctx); err != nil {
			die("stage-selftest: %v", err)
		}
		return
	case *flagReapStale:
		r.reapStale(ctx)
		return
	case *flagTeardown:
		if cfg.scenario == "all" {
			teardownAll(ctx, r)
			return
		}
		if err := r.deleteCluster(ctx); err != nil {
			die("teardown: %v", err)
		}
		r.log("teardown complete")
		return
	case *flagPreflight:
		if cfg.scenario == "all" {
			if err := preflightAll(ctx, r); err != nil {
				die("preflight: %v", err)
			}
			r.log("preflight OK ✅")
			return
		}
		if err := r.preflight(ctx); err != nil {
			die("preflight: %v", err)
		}
		r.log("preflight OK ✅")
		return
	}

	// "all" meta-scenario: run every scenario sequentially, each its own cluster,
	// in this single invocation (one run, one log). runAllScenarios owns per-
	// scenario teardown + the final summary and exits with the right code.
	if cfg.scenario == "all" {
		runAllScenarios(ctx, r)
		return
	}

	if err := r.run(ctx); err != nil {
		// On any failure dump the cluster's last status/faults, then tear down
		// (unless -keep) so a failed run does not leak billed resources.
		r.dumpClusterState(ctx)
		if cfg.keepCluster {
			r.log("KEEP_CLUSTER set — leaving %s in place for debugging", cfg.clusterName)
		} else if derr := r.deleteCluster(ctx); derr != nil {
			r.err("teardown after failure: %v", derr)
		}
		die("FAILED: %v", err)
	}

	if cfg.keepCluster {
		r.log("KEEP_CLUSTER set — leaving %s in place", cfg.clusterName)
	} else if err := r.deleteCluster(ctx); err != nil {
		die("teardown: %v", err)
	}
	r.log("SCENARIO %q PASSED ✅", cfg.scenario)
}

// scenarioRunner clones r for one scenario: same authenticated clients, a fresh
// cfg (scenario + preset shape + tagged name) and reset per-run state.
func scenarioRunner(r *runner, scn string) *runner {
	c := r.cfg
	c.scenario = scn
	c.ops = "" // scenario preset drives the chain
	c.clusterName = perScenarioName(r.cfg.clusterName, scn)
	if def, ok := scenarios[scn]; ok {
		c.masterCount = def.masters
		c.nodeCount = def.workers
		// Each scenario in the "all" sweep owns its own templates / SSH user /
		// nodepool template (a scenario without a template keeps the base cfg's).
		if def.template != "" {
			c.template = def.template
			c.upgradeTemplate = def.template // default; overridden if def pins one
		}
		if def.upgradeTemplate != "" {
			c.upgradeTemplate = def.upgradeTemplate
		}
		if def.sshUser != "" {
			c.sshUser = def.sshUser
		}
		c.nodepoolTemplate = def.nodepoolTemplate
	}
	if scn == ladderScenario {
		// The ladder's chain is generated (not a scenarios-map preset): shape it
		// 1m/1w and let the built-in/UPGRADE_LADDER walk own the create version +
		// rungs.
		c.masterCount = 1
		c.nodeCount = 1
		applyLadderDefaults(&c)
	}
	r2 := *r
	r2.cfg = c
	// Resolve this scenario's upgrade ladder: an explicit UPGRADE_LADDER or the
	// version-ladder walk (both in c.upgradeLadder) wins; else a scenario's own
	// built-in ladder (e.g. smoke's 1.31→1.32→1.33). Scenarios with neither get a
	// nil ladder so their "upgrade" ops target upgradeTemplate.
	r2.ladder = resolveLadder(c)
	r2.ladderPos = 0
	r2.nodepoolActive = false
	r2.componentArgs = false
	r2.steps = nil
	r2.runFailed = false
	r2.runErr = nil
	return &r2
}

// applyLadderDefaults configures the version-ladder create template + upgrade
// ladder. With UPGRADE_LADDER unset the built-in 1.20→1.36 walk owns BOTH the
// create version (ladder[0]) and the upgrade rungs; with it set, CLUSTER_TEMPLATE
// is the create version and UPGRADE_LADDER the rungs. Idempotent.
func applyLadderDefaults(c *config) {
	if c.upgradeLadder == "" {
		c.upgradeLadder = strings.Join(defaultVersionLadder[1:], ",")
		c.template = defaultVersionLadder[0]
	}
}

// perScenarioName derives a per-scenario cluster name from the base name. The
// "all" base (recon-e2e-all-<id>) becomes recon-e2e-<scn>-<id>; otherwise the
// scenario is appended.
func perScenarioName(base, scn string) string {
	if strings.Contains(base, "all") {
		return strings.Replace(base, "all", scn, 1)
	}
	return base + "-" + scn
}

// runAllScenarios runs every scenario in allScenarios sequentially, one cluster
// at a time, tearing each down before the next (unless KEEP_CLUSTER). It does
// NOT stop on the first failure — every scenario runs so one CI pass reports all
// results. Exits non-zero if any scenario failed.
func runAllScenarios(ctx context.Context, r *runner) {
	type result struct {
		scn string
		ok  bool
		dur time.Duration
		err error
	}
	var results []result
	r.log("=== running ALL scenarios sequentially: %s ===", strings.Join(allScenarios, ", "))

	for _, scn := range allScenarios {
		sr := scenarioRunner(r, scn)
		start := time.Now()
		r.log("════════════ scenario %q (cluster %s) ════════════", scn, sr.cfg.clusterName)
		err := sr.run(ctx)
		if err != nil {
			sr.dumpClusterState(ctx)
		}
		// Teardown this scenario's cluster before moving on (unless -keep), so the
		// cloud only ever holds one e2e cluster at a time.
		if r.cfg.keepCluster {
			sr.log("KEEP_CLUSTER set — leaving %s in place", sr.cfg.clusterName)
		} else if derr := sr.deleteCluster(ctx); derr != nil {
			sr.err("teardown of %s: %v", sr.cfg.clusterName, derr)
		}
		results = append(results, result{scn: scn, ok: err == nil, dur: time.Since(start), err: err})
		if err != nil {
			r.err("scenario %q FAILED: %v", scn, err)
		} else {
			r.log("scenario %q PASSED (%s)", scn, time.Since(start).Round(time.Second))
		}
		if ctx.Err() != nil {
			r.err("context cancelled — stopping after %q", scn)
			break
		}
	}

	r.log("════════════ E2E SUMMARY ════════════")
	failed := 0
	var md strings.Builder
	for _, res := range results {
		status := "PASS ✅"
		if !res.ok {
			status = "FAIL ❌"
			failed++
		}
		r.log("  %-18s %s  (%s)", res.scn, status, res.dur.Round(time.Second))
	}
	overall := "✅ PASS"
	if failed > 0 {
		overall = "❌ FAIL"
	}
	fmt.Fprintf(&md, "# e2e roll-up · %s (%d/%d scenarios failed)\n\n| scenario | result | time |\n|----------|:--:|--:|\n",
		overall, failed, len(results))
	for _, res := range results {
		icon := "✅"
		if !res.ok {
			icon = "❌"
		}
		fmt.Fprintf(&md, "| `%s` | %s | %s |\n", res.scn, icon, res.dur.Round(time.Second))
	}
	md.WriteString("\n")
	if p := os.Getenv("GITHUB_STEP_SUMMARY"); p != "" {
		appendFile(p, md.String())
	}
	if failed > 0 {
		die("%d/%d scenario(s) failed", failed, len(results))
	}
	r.log("ALL %d SCENARIOS PASSED ✅", len(results))
}

// preflightAll validates every scenario (op chains parse, shapes sane) and runs
// the shared auth/template/keypair preflight once.
func preflightAll(ctx context.Context, r *runner) error {
	for _, scn := range allScenarios {
		// Build the real per-scenario runner so the generated version-ladder
		// chain (and its shape/ladder) is validated the same way it will run.
		sr := scenarioRunner(r, scn)
		ops, err := sr.resolveOpList()
		if err != nil {
			return fmt.Errorf("scenario %q: %w", scn, err)
		}
		r.log("scenario %q: %dm/%dw, ops: %s", scn, sr.cfg.masterCount, sr.cfg.nodeCount, formatOps(ops))
	}
	// One real auth/template/keypair check (template + creds are scenario-agnostic).
	return scenarioRunner(r, allScenarios[0]).preflight(ctx)
}

// teardownAll deletes every scenario's cluster (best-effort) — the all-mode
// safety net for the workflow's always() teardown step.
func teardownAll(ctx context.Context, r *runner) {
	for _, scn := range allScenarios {
		sr := scenarioRunner(r, scn)
		if err := sr.deleteCluster(ctx); err != nil {
			sr.err("teardown of %s: %v", sr.cfg.clusterName, err)
		}
	}
	r.log("teardown-all complete")
}

func die(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "\033[1;31m[magnum] ERROR:\033[0m "+format+"\n", a...)
	os.Exit(1)
}
