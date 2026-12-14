package carotation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"

	coord "github.com/ventus-ag/magnum-bootstrap/internal/carotation"
	"github.com/ventus-ag/magnum-bootstrap/internal/certutil"
	"github.com/ventus-ag/magnum-bootstrap/internal/config"
	"github.com/ventus-ag/magnum-bootstrap/internal/host"
	magnumapi "github.com/ventus-ag/magnum-bootstrap/internal/magnum"
	adminkubeconfig "github.com/ventus-ag/magnum-bootstrap/internal/module/admin-kubeconfig"
	"github.com/ventus-ag/magnum-bootstrap/internal/module/kubecommon"
	"github.com/ventus-ag/magnum-bootstrap/internal/moduleapi"
)

type Module struct{}

type Resource struct {
	pulumi.ResourceState
}

const (
	adminConf   = "/etc/kubernetes/admin.conf"
	rootKube    = "/root/.kube/config"
	etcdctlPath = "/usr/local/bin/etcdctl"

	// phaseOverrideEnv forces a single phase without coordination, for manual
	// recovery of a wedged rotation.
	phaseOverrideEnv = "MAGNUM_CA_ROTATION_PHASE"

	// hardRotateEnv forces the uncoordinated hard-rotate path even when the
	// installed certs still look usable, for manual recovery.
	hardRotateEnv = "MAGNUM_CA_ROTATION_HARD"
)

// Cert directory roots. Vars so tests can redirect them away from /etc.
var (
	certDir     = "/etc/kubernetes/certs"
	etcdCertDir = "/etc/etcd/certs"
)

func (Module) PhaseID() string        { return "ca-rotation" }
func (Module) Dependencies() []string { return []string{"prereq-validation"} }

// RetryPolicy opts CA rotation out of the default per-module retry: a rotation
// failure is usually deterministic (cert/Barbican/keypair mismatch) rather than
// transient, and its slow path is a 7.5min API health wait — retrying would
// double that before failing without improving the odds of success.
func (Module) RetryPolicy() moduleapi.RetryPolicy { return moduleapi.RetryPolicy{MaxAttempts: 1} }

func (Module) Run(ctx context.Context, cfg config.Config, req moduleapi.Request) (moduleapi.Result, error) {
	rotationID, lastAppliedRotationID, err := resolveCARotationIDs(cfg, req, coord.MarkerPath)
	if err != nil {
		return moduleapi.Result{}, err
	}

	// The token only lives in heat-params, and any unrelated cluster stack update
	// re-renders heat-params without it (flavour change, node_count, upgrade).
	// Losing it mid-rotation used to abandon the protocol silently: this node
	// stopped, the desired phase never advanced, and every peer waiting at the
	// barrier burned its Heat timeout. Local state outlives heat-params, so it is
	// what decides whether a rotation is still owed.
	resumed := false
	if rotationID == "" && !cfg.Shared.TLSDisabled {
		if id, why := resumableRotationID(lastAppliedRotationID); id != "" {
			rotationID, resumed = id, true
			logf(req, "ca-rotation: resuming rotationId=%s (%s) — heat-params no longer carries the token; an unrelated cluster stack update cleared it", id, why)
		}
	}

	// Skip conditions: no rotation, TLS disabled, mixed operation, or already
	// finalized (marker matches).
	if rotationID == "" || cfg.Shared.TLSDisabled {
		return moduleapi.Result{}, nil
	}
	if !resumed && !cfg.IsPureCARotation() {
		logf(req, "skipping ca rotation rotationId=%s operation=%s (not a pure CA rotation)", rotationID, cfg.Operation())
		return moduleapi.Result{}, nil
	}
	if lastAppliedRotationID == rotationID || coord.Finalized(rotationID) {
		logf(req, "skipping ca rotation rotationId=%s (already finalized)", rotationID)
		return moduleapi.Result{}, nil
	}

	// A brand-new node has nothing to rotate FROM. The ca-rotation phase runs
	// before the certificates phase, so on first boot there is no live ca.crt
	// yet. This is reached when a node is ADDED (resize, autoscale,
	// replacement) while the cluster stack still carries a current
	// ca_rotation_id: the new node inherits that id but must NOT run the
	// rotation protocol — it has no old material to stage, and no etcd
	// quorum / API access yet. It provisions fresh certs against the
	// already-current CA via the certificates phase. Record the rotation as
	// applied so it is not retried on later runs.
	if !nonEmpty(filepath.Join(certDir, "ca.crt")) {
		logf(req, "skipping ca rotation rotationId=%s: fresh node with no live CA (provisioning against current CA)", rotationID)
		if req.Apply {
			if err := coord.WriteMarker(rotationID); err != nil {
				return moduleapi.Result{}, fmt.Errorf("ca-rotation: mark rotation applied on fresh node: %w", err)
			}
		}
		return moduleapi.Result{}, nil
	}

	// Dry-run: report the rotation as a planned replace and stop.
	if !req.Apply {
		return moduleapi.Result{Changes: []host.Change{{
			Action:  host.ActionReplace,
			Path:    certDir,
			Summary: fmt.Sprintf("dual-CA rotate certificates (rotation_id=%s)", rotationID),
		}}}, nil
	}

	if cfg.Role() == config.RoleMaster &&
		(cfg.Shared.KubeServiceAccountKey == "" || cfg.Shared.KubeServiceAccountPrivateKey == "") {
		return moduleapi.Result{}, fmt.Errorf("ca-rotation: service account keys must be provided")
	}

	// A new rotation was triggered but the installed certs are already
	// unusable (expired, or no longer chaining to the live CA). The graceful
	// dual-CA protocol coordinates every step through the cluster's own K8s API
	// and etcd quorum — both of which are down when the certs are broken — so it
	// would only wedge. There is no zero-downtime left to protect on a broken
	// cluster, so rotate hard: install the new material locally and restart,
	// WITHOUT waiting on any other node. Each node that reaches this path
	// converges independently; the control plane recovers as more of them do.
	hard, why := hardRotateRequested(cfg)
	// Once a hard rotation has begun for this id, keep resuming on the hard path
	// even if the certs already look healthy (the cutover may have landed before
	// a crash). Otherwise the node would fall back to the coordinated protocol
	// and wait on peers again — the exact cross-node blocking the hard path
	// exists to avoid — and a coordinated finalize would drop the old SA verify
	// key and 401 still-running pods.
	if !hard {
		if inProgress, herr := hardRotateInProgress(rotationID); herr == nil && inProgress {
			hard, why = true, "resuming in-progress hard rotation"
		}
	}
	if hard {
		logf(req, "ca-rotation: %s — performing uncoordinated HARD rotation rotationId=%s (no barrier, independent per-node recovery)", why, rotationID)
		return runHardRotate(cfg, req, rotationID)
	}

	return runProtocol(ctx, cfg, req, rotationID, resumed)
}

// resumableRotationID returns the rotation this node still owes, and why it is
// considered unfinished, or "" when there is none.
//
// Two signals, in order of strength:
//  1. persisted state with a phase below `done` — the node completed at least one
//     phase and was interrupted afterwards;
//  2. staged material whose CA bundle is what the node is currently serving —
//     prepare landed but the run died before the phase was recorded, which is
//     exactly what an interrupting stack update produces on the node that was
//     driving the rotation.
//
// Both ignore the ID already recorded as applied, so the window between finalize
// and staging cleanup never re-triggers. Signal 1 additionally requires the live
// CA to still trust that rotation's new CA: finalize only removes its own staging
// dir, so an abandoned rotation later superseded by a completed one keeps an
// unfinished state forever and must not be revived.
func resumableRotationID(applied string) (string, string) {
	live, err := os.ReadFile(filepath.Join(certDir, "ca.crt"))
	if err != nil {
		return "", ""
	}
	if st, err := coord.InProgressRotation(applied); err == nil && st.RotationID != "" {
		newCA, err := os.ReadFile(filepath.Join(coord.NewDir(st.RotationID), "ca.crt"))
		if err == nil && certutil.BundleContainsCertPEM(live, newCA) {
			return st.RotationID, "local state records phase " + string(st.Phase)
		}
	}
	for _, id := range coord.StagedRotationIDs() {
		if id == applied {
			continue
		}
		bundle, err := os.ReadFile(filepath.Join(coord.BundleDir(id), "ca.crt"))
		if err != nil || len(bundle) == 0 || !bytes.Equal(bundle, live) {
			continue
		}
		return id, "the live CA is this rotation's staged dual-CA bundle"
	}
	return "", ""
}

// hardRotateInProgress reports whether a hard rotation was started for
// rotationID but not yet finalized (marker not written). The breadcrumb is the
// Hard flag persisted in local state before the hard cutover.
func hardRotateInProgress(rotationID string) (bool, error) {
	st, err := coord.LoadState(rotationID)
	if err != nil {
		return false, err
	}
	return st.RotationID == rotationID && st.Hard && st.Phase != coord.PhaseDone, nil
}

// hardRotateRequested reports whether the node should skip the coordinated
// dual-CA protocol and rotate hard. It triggers on an explicit env force, or
// when the live CA or any live leaf is expired or no longer chains to the live
// CA — a local, deterministic "the installed cert has a problem" signal. It
// deliberately does NOT probe API/etcd reachability: those are transient on a
// healthy cluster (a peer mid-restart) and would wrongly turn an ordinary
// proactive rotation into a disruptive one.
func hardRotateRequested(cfg config.Config) (bool, string) {
	if truthyEnv(os.Getenv(hardRotateEnv)) {
		return true, "forced by " + hardRotateEnv
	}
	var reasons []string
	caPath := certDir + "/ca.crt"
	if broken, why := certutil.CertFileNeedsRefresh(caPath); broken {
		reasons = append(reasons, "ca.crt "+why)
	}
	for _, name := range leafNames(cfg.Role()) {
		leaf := certDir + "/" + name + ".crt"
		if name == nodeManagerLeaf && !nonEmpty(leaf) {
			continue // nodes from before the node-manager identity have none yet
		}
		if broken, why := certutil.CertFileNeedsRefresh(leaf); broken {
			reasons = append(reasons, name+".crt "+why)
			continue
		}
		if certutil.LeafChainBroken(leaf, caPath) {
			reasons = append(reasons, name+".crt no longer chains to CA")
		}
	}
	if len(reasons) == 0 {
		return false, ""
	}
	return true, strings.Join(reasons, "; ")
}

func truthyEnv(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// runHardRotate installs the new CA and freshly-signed leaves in a single shot
// with no coordinator, no barriers and no restart Lease, then restarts local
// services. The new material is fetched from Keystone/Barbican (the OpenStack
// API), which is reachable even when the cluster's own control plane is down.
func runHardRotate(cfg config.Config, req moduleapi.Request, rotationID string) (moduleapi.Result, error) {
	role := cfg.Role()
	isMaster := role == config.RoleMaster
	executor := host.NewExecutor(req.Apply, req.Logger)
	r := &runner{cfg: cfg, req: req, rotationID: rotationID, role: role, isMaster: isMaster, nodeName: cfg.Shared.InstanceName, executor: executor}

	// Breadcrumb: record that a hard rotation has begun BEFORE mutating any live
	// material, so a crash before the completion marker resumes on the hard path
	// (see hardRotateInProgress) rather than reverting to the coordinated
	// protocol once the certs look healthy.
	if err := coord.SaveState(coord.State{RotationID: rotationID, Role: role.String(), Instance: r.nodeName, Hard: true}); err != nil {
		return moduleapi.Result{}, fmt.Errorf("ca-rotation: record hard-rotation breadcrumb: %w", err)
	}

	// Snapshot old material, fetch the new CA and sign new leaves (OpenStack API).
	if err := r.ensureStaged(); err != nil {
		return moduleapi.Result{}, err
	}
	if err := r.writeHardFiles(); err != nil {
		return moduleapi.Result{}, err
	}
	if isMaster {
		cs, err := updateAdminKubeconfig(cfg, executor)
		if err != nil {
			return moduleapi.Result{}, err
		}
		r.changes = append(r.changes, cs...)
		if err := r.chownCerts(); err != nil {
			return moduleapi.Result{}, err
		}
	}

	// Restart local services without the cluster-wide restart Lease and without
	// waiting on cross-node quorum: each node converts independently.
	r.restartAndWaitBestEffort()

	// Best-effort workload rollout so pods re-read the new trust anchor. It only
	// lands once the API recovers; while it is down the bounded retries fail and
	// are downgraded to warnings (a later periodic reconcile does not re-run this
	// module once the marker is written, so this is the disruptive-but-necessary
	// emergency rollout).
	if isMaster {
		pc, pw := patchWorkloads(executor, rotationID)
		r.changes = append(r.changes, pc...)
		r.warnings = append(r.warnings, pw...)
	}

	if err := coord.WriteMarker(rotationID); err != nil {
		return moduleapi.Result{}, fmt.Errorf("ca-rotation: write completion marker: %w", err)
	}
	_ = coord.SaveState(coord.State{RotationID: rotationID, Role: role.String(), Instance: r.nodeName,
		Phase: coord.PhaseDone, CAMode: coord.CAModeNew, LeafMode: coord.LeafModeNew,
		SAVerifyMode: coord.CAModeBundle, SASignMode: coord.LeafModeNew, Hard: true})
	_ = os.RemoveAll(coord.StagingDir(rotationID))

	r.warnings = append(r.warnings, "performed uncoordinated HARD CA rotation (installed certs were unusable); running pods may need to restart to obtain new-CA credentials")
	return moduleapi.Result{Changes: r.changes, Warnings: r.warnings, Outputs: r.outputs()}, nil
}

// writeHardFiles installs the final all-new material in one shot: new CA (kube +
// etcd), new leaves + new SA signing key, and — for masters — a new+old SA
// verify bundle (so tokens held by already-running pods keep validating until
// they cycle) plus the new CA signing key.
func (r *runner) writeHardFiles() error {
	newCA, err := os.ReadFile(filepath.Join(coord.NewDir(r.rotationID), "ca.crt"))
	if err != nil {
		return fmt.Errorf("ca-rotation: read new CA: %w", err)
	}
	// Fail fast BEFORE mutating any live material if the new CA signing key
	// (CA_KEY heat-param) does not pair with the new CA cert fetched from
	// Barbican. Installing a split ca.crt/ca.key pair crashloops
	// kube-controller-manager on "tls: private key does not match public key" —
	// the very failure the pre-rotate cert-module guards exist to prevent. The
	// hard path is the one place that trusts Heat-supplied material on an
	// already-broken cluster, so it must verify the pair explicitly rather than
	// assume Magnum kept CA_KEY and the Barbican CA in sync. The leaves are not
	// at risk (both leaves and this CA come from Barbican, so they are mutually
	// consistent by construction).
	if r.isMaster && r.cfg.Shared.CAKey != "" &&
		!certutil.KeyPEMMatchesCertPEM([]byte(r.cfg.Shared.CAKey+"\n"), newCA) {
		return fmt.Errorf("ca-rotation: hard rotate: CA_KEY does not pair with the new CA cert from Barbican — refusing to install a split CA cert/key pair; rotation material is inconsistent, re-run the CA rotation")
	}

	if err := r.writeLiveCA(newCA); err != nil {
		return err
	}
	if err := r.writeCutoverFiles(); err != nil { // new leaves (+ new SA signing key for masters)
		return err
	}
	if r.isMaster {
		verify, err := concatPEM(
			filepath.Join(coord.NewDir(r.rotationID), "service_account.key"),
			filepath.Join(coord.OldDir(r.rotationID), "service_account.key"),
		)
		if err != nil {
			return err
		}
		if err := r.writeLive(certDir+"/service_account.key", r.capSAVerify(verify), 0o440); err != nil {
			return err
		}
		if r.cfg.Shared.CAKey != "" {
			if err := r.writeLive(certDir+"/ca.key", []byte(r.cfg.Shared.CAKey+"\n"), 0o400); err != nil {
				return err
			}
		}
	}
	return r.syncSigningCA()
}

// restartAndWaitBestEffort daemon-reloads and restarts the rotation services,
// waiting only for each service's OWN process to come up — never for cross-node
// etcd quorum or API health. All failures are recorded as warnings so a
// still-broken peer never fails this node's reconcile.
func (r *runner) restartAndWaitBestEffort() {
	if err := r.executor.Run("systemctl", "daemon-reload"); err != nil {
		r.warnings = append(r.warnings, fmt.Sprintf("hard-rotate: daemon-reload: %v", err))
	}
	for _, svc := range rotationServices(r.role) {
		if err := r.executor.Run("systemctl", "restart", svc); err != nil {
			r.warnings = append(r.warnings, fmt.Sprintf("hard-rotate: restart %s: %v", svc, err))
			continue
		}
		r.changes = append(r.changes, host.Change{Action: host.ActionRestart, Summary: fmt.Sprintf("restart %s (hard CA rotation)", svc)})
		if !r.executor.WaitForSystemctlActive(svc, serviceStartTimeout(svc), 2*time.Second) {
			r.warnings = append(r.warnings, fmt.Sprintf("hard-rotate: service %s did not become active after restart", svc))
		}
	}
}

// runProtocol drives the dual-CA prepare/cutover/finalize protocol with
// Kubernetes-API coordination, resuming from persisted state when present.
func runProtocol(ctx context.Context, cfg config.Config, req moduleapi.Request, rotationID string, resumed bool) (moduleapi.Result, error) {
	role := cfg.Role()
	isMaster := role == config.RoleMaster
	nodeName := cfg.Shared.InstanceName
	executor := host.NewExecutor(req.Apply, req.Logger)
	r := &runner{cfg: cfg, req: req, rotationID: rotationID, role: role, isMaster: isMaster, nodeName: nodeName, executor: executor}

	// Manual single-phase override (no coordination), for recovery.
	if override := strings.TrimSpace(os.Getenv(phaseOverrideEnv)); override != "" {
		phase := coord.Phase(override)
		if !phase.Valid() || phase == coord.PhaseDone {
			return moduleapi.Result{}, fmt.Errorf("ca-rotation: invalid %s=%q", phaseOverrideEnv, override)
		}
		logf(req, "ca-rotation: manual override running phase %s only (no coordination)", phase)
		if err := r.ensureStaged(); err != nil {
			return moduleapi.Result{}, err
		}
		if err := r.runPhase(ctx, phase, nil); err != nil {
			return moduleapi.Result{}, err
		}
		return moduleapi.Result{Changes: r.changes, Warnings: r.warnings, Outputs: r.outputs()}, nil
	}

	st, err := coord.LoadState(rotationID)
	if err != nil {
		return moduleapi.Result{}, err
	}
	completed := st.Phase

	// Build the coordinator client. It follows the live ca.crt so it always
	// trusts whatever CA material is currently active (old, then bundle).
	c, err := coord.NewCoordinator(adminConf, certDir+"/ca.crt")
	if err != nil {
		return moduleapi.Result{}, fmt.Errorf("ca-rotation: build coordinator: %w", err)
	}
	r.coord = c

	// A resumed rotation must still be the one the cluster is coordinating: a
	// master would otherwise reset the ConfigMap to it (EnsureRotation), and a
	// worker would wait out its whole budget on a barrier nobody drives.
	if resumed {
		owner, err := resumeOwner(ctx, c)
		if err != nil {
			return moduleapi.Result{}, fmt.Errorf("ca-rotation: verify cluster coordination before resuming rotationId=%s: %w", rotationID, err)
		}
		if owner != rotationID {
			warning := fmt.Sprintf("ca-rotation: not resuming rotationId=%s: cluster coordination is on rotationId=%q; staged material left in %s", rotationID, owner, coord.StagingDir(rotationID))
			logf(req, "%s", warning)
			return moduleapi.Result{Warnings: []string{warning}}, nil
		}
	}

	// Masters own coordination setup: fail fast (before mutating anything) if
	// the API is unreachable.
	if isMaster {
		// Pre-flight: refuse to begin a fresh rotation on a master whose etcd
		// is not in a healthy quorum. Starting a CA rotation on an already
		// degraded control plane risks a state from which it cannot converge.
		// Skipped on resume (completed != "") so an in-progress rotation, where
		// etcd may be momentarily re-forming, is not aborted.
		if completed == "" {
			if err := waitForEtcdQuorum(executor); err != nil {
				return moduleapi.Result{}, fmt.Errorf("ca-rotation: pre-flight etcd quorum check failed; refusing to start rotation: %w", err)
			}
		}
		if err := c.EnsureNodeReadRBAC(ctx); err != nil {
			return moduleapi.Result{}, fmt.Errorf("ca-rotation: ensure coordination RBAC: %w", err)
		}
		if err := c.EnsureRotation(ctx, rotationID); err != nil {
			return moduleapi.Result{}, fmt.Errorf("ca-rotation: ensure rotation state: %w", err)
		}
		// Publish liveness for the whole run, phase work included: workers read
		// this to tell a slow rotation from an abandoned one, and the longest
		// silences are the control-plane restarts inside a phase, not the waits.
		stopBeat := startHeartbeat(ctx, c, rotationID)
		defer stopBeat()
	}

	if err := r.ensureStaged(); err != nil {
		return moduleapi.Result{}, err
	}

	// Refresh our reported status so a resumed run re-asserts progress.
	if completed.Valid() && completed != "" {
		_ = c.ReportStatus(ctx, nodeName, completed, rotationID)
	}

	barrierOpts := coord.BarrierOptions{Logf: func(f string, a ...any) { logf(req, f, a...) }}

	// Stage 1: prepare → barrier → Stage 2: cutover → barrier → Stage 3: finalize.
	for _, step := range []coord.Phase{coord.PhasePrepare, coord.PhaseCutover, coord.PhaseFinalize} {
		// The operator can park the rotation at the end of cutover, keeping
		// old+new trust live instead of narrowing to new-only. Checked only
		// here, so it costs nothing outside an active rotation, and only for
		// the finalize step, so prepare and cutover always complete: parking
		// mid-protocol would leave the cluster genuinely half-rotated, whereas
		// parking after cutover is a converged, cluster-consistent state that
		// every node has already barriered into.
		if step == coord.PhaseFinalize && !completed.AtLeast(step) {
			held, holder, herr := c.RotationHoldActive(ctx)
			if herr != nil {
				logf(req, "ca-rotation: could not read the %s label (%v); holding old+new trust this run rather than withdrawing it on a transient error", coord.HoldLabel, herr)
			}
			if held {
				return r.park(rotationID, role, nodeName, holder)
			}
		}
		if !completed.AtLeast(step) {
			if err := r.runPhase(ctx, step, c); err != nil {
				return moduleapi.Result{}, err
			}
			completed = step
		}
		if step != coord.PhaseFinalize {
			if err := c.Barrier(ctx, rotationID, step, isMaster, barrierOpts); err != nil {
				return moduleapi.Result{}, err
			}
		}
		// Once every node has cut over to the new serving cert, roll the
		// CA-consuming workloads immediately so running pods (OCCM, Cinder-CSI, …)
		// remount the new+old trust bundle and re-establish apiserver TLS right
		// away, instead of spending the whole prepare→finalize window failing
		// x509 verification (`certificate signed by unknown authority`) against a
		// cert their stale mounted CA cannot verify. patchWorkloads is keyed on
		// the new CA fingerprint, so the finalize rollout below is then a no-op —
		// pods roll exactly once, but as early as it is safe to.
		if step == coord.PhaseCutover && isMaster {
			pc, pw := patchWorkloads(executor, rotationID)
			r.changes = append(r.changes, pc...)
			r.warnings = append(r.warnings, pw...)
		}
	}

	// Finalize bookkeeping (idempotent): workload rollout backstop (a no-op when
	// the cutover rollout above already stamped the same fingerprint), completion
	// marker.
	if isMaster {
		pc, pw := patchWorkloads(executor, rotationID)
		r.changes = append(r.changes, pc...)
		r.warnings = append(r.warnings, pw...)
	}
	if err := coord.WriteMarker(rotationID); err != nil {
		return moduleapi.Result{}, fmt.Errorf("ca-rotation: write completion marker: %w", err)
	}
	_ = coord.SaveState(coord.State{RotationID: rotationID, Role: role.String(), Instance: nodeName,
		Phase: coord.PhaseDone, CAMode: coord.CAModeNew, LeafMode: coord.LeafModeNew,
		SAVerifyMode: coord.CAModeNew, SASignMode: coord.LeafModeNew})
	_ = os.RemoveAll(coord.StagingDir(rotationID))

	return moduleapi.Result{Changes: r.changes, Warnings: r.warnings, Outputs: r.outputs()}, nil
}

// The resume ownership read rides out a peer master's apiserver restart, which
// is likely: the interrupting update re-runs every node at once.
var (
	resumeOwnerWait = 5 * time.Minute
	resumeOwnerPoll = 5 * time.Second
)

func resumeOwner(ctx context.Context, c *coord.Coordinator) (string, error) {
	deadline := time.Now().Add(resumeOwnerWait)
	for {
		owner, err := c.RotationOwner(ctx)
		if err == nil || time.Now().After(deadline) {
			return owner, err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(resumeOwnerPoll):
		}
	}
}

// heartbeatInterval is short relative to BarrierOptions.AbandonTimeout so that a
// control-plane restart, or a couple of failed patches while the API is coming
// back, never reads as an abandoned rotation.
const heartbeatInterval = 30 * time.Second

// startHeartbeat publishes coordinator liveness until the returned stop is
// called. Errors are ignored: the heartbeat is a hint for peers, never a reason
// to fail a rotation that is otherwise progressing.
func startHeartbeat(ctx context.Context, c *coord.Coordinator, rotationID string) func() {
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(heartbeatInterval)
		defer ticker.Stop()
		for {
			beatCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			_ = c.Heartbeat(beatCtx, rotationID)
			cancel()
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return func() { close(done) }
}

// runner carries shared state across the protocol phases.
type runner struct {
	cfg        config.Config
	req        moduleapi.Request
	rotationID string
	role       config.Role
	isMaster   bool
	nodeName   string
	executor   *host.Executor
	coord      *coord.Coordinator

	changes  []host.Change
	warnings []string
}

func (r *runner) outputs() map[string]string {
	return map[string]string{"caRotationId": r.rotationID, "role": r.role.String()}
}

// park records the rotation as deliberately held at the end of cutover and
// returns success without finalizing.
//
// Three things make the hold resumable, and all three matter:
//   - the completion marker is NOT written, so Run() does not short-circuit on
//     the next reconcile and the nightly run-periodic re-evaluates the label
//   - the staging directory is NOT removed, since finalize later reads
//     new/ca.crt and new/service_account.key from it
//   - local state records cutover as completed, so the resumed run skips
//     prepare and cutover and lands straight on the finalize decision
//
// It returns success immediately rather than waiting, so the Heat-triggered
// run-once exits cleanly instead of burning its timeout.
//
// The hold is deliberately silent: no warning is raised, however long it lasts.
// The single log line below is ordinary phase logging -- without it a parked
// rotation would be undiagnosable.
func (r *runner) park(rotationID string, role config.Role, nodeName, holder string) (moduleapi.Result, error) {
	via := holder
	if via == "" {
		via = "unreadable node list"
	}
	logf(r.req, "ca-rotation: rotationId=%s parked after cutover by %s=%s on %s — keeping old+new trust (CA bundle + service-account verify keys); remove the label to finalize",
		rotationID, coord.HoldLabel, coord.HoldLabelValue, via)

	if err := coord.SaveState(coord.State{
		RotationID: rotationID, Role: role.String(), Instance: nodeName,
		Phase: coord.PhaseCutover, CAMode: coord.CAModeBundle, LeafMode: coord.LeafModeNew,
		SAVerifyMode: coord.CAModeBundle, SASignMode: coord.LeafModeNew, Held: true,
	}); err != nil {
		return moduleapi.Result{}, fmt.Errorf("ca-rotation: persist held state: %w", err)
	}

	return moduleapi.Result{Changes: r.changes, Warnings: r.warnings, Outputs: r.outputs()}, nil
}

// ensureStaged makes sure the old snapshot, new material and CA bundle exist in
// the staging directory. It is idempotent and safe to call on every run.
func (r *runner) ensureStaged() error {
	if err := snapshotOldMaterial(r.rotationID, r.role); err != nil {
		return err
	}
	if err := generateNewMaterial(r.cfg, r.rotationID, r.role); err != nil {
		return err
	}
	return buildBundle(r.rotationID)
}

// runPhase converges the node to `phase` (file writes + restart + health),
// reports status and persists state. When c is nil (manual override) status is
// not reported.
func (r *runner) runPhase(ctx context.Context, phase coord.Phase, c *coord.Coordinator) error {
	logf(r.req, "ca-rotation: entering phase %s rotationId=%s role=%s", phase, r.rotationID, r.role)

	switch phase {
	case coord.PhasePrepare:
		if err := r.writePrepareFiles(); err != nil {
			return err
		}
	case coord.PhaseCutover:
		if err := r.writeCutoverFiles(); err != nil {
			return err
		}
	case coord.PhaseFinalize:
		if err := r.writeFinalizeFiles(); err != nil {
			return err
		}
	default:
		return fmt.Errorf("ca-rotation: unknown phase %q", phase)
	}

	if r.isMaster {
		cs, err := updateAdminKubeconfig(r.cfg, r.executor)
		if err != nil {
			return err
		}
		r.changes = append(r.changes, cs...)
		if err := r.chownCerts(); err != nil {
			return err
		}
	}

	// Restart services to load the new material, serialized cluster-wide via the
	// restart Lease so quorum and API availability are preserved. The Lease is
	// taken for ANY master count, not just >1: trusting NUMBER_OF_MASTERS to
	// decide whether to serialize is fragile (a stale/zero/incorrect value on a
	// real multi-master cluster would let every apiserver restart at once and
	// break quorum). On a genuine single-master cluster the Lease is
	// uncontended — acquire and release are effectively instant — so it is a
	// no-op cost there while making 2/3/4+ master clusters safe by construction.
	restart := func() error { return r.restartAndWait() }
	if c != nil && r.isMaster {
		release, err := c.AcquireRestartLock(ctx, r.nodeName, coord.LockOptions{
			Logf: func(f string, a ...any) { logf(r.req, f, a...) },
		})
		if err != nil {
			return err
		}
		err = restart()
		release()
		if err != nil {
			return err
		}
	} else if err := restart(); err != nil {
		return err
	}

	// Rebuild the coordinator client so it reflects the post-restart trust.
	if c != nil {
		if err := c.Reload(); err != nil {
			return err
		}
		if err := c.ReportStatusRetrying(ctx, r.nodeName, phase, r.rotationID); err != nil {
			return fmt.Errorf("ca-rotation: report %s status: %w", phase, err)
		}
	}

	return coord.SaveState(r.stateFor(phase))
}

func (r *runner) stateFor(phase coord.Phase) coord.State {
	s := coord.State{RotationID: r.rotationID, Role: r.role.String(), Instance: r.nodeName, Phase: phase}
	switch phase {
	case coord.PhasePrepare:
		s.CAMode, s.LeafMode, s.SAVerifyMode, s.SASignMode = coord.CAModeBundle, coord.LeafModeOld, coord.CAModeBundle, coord.LeafModeOld
	case coord.PhaseCutover:
		s.CAMode, s.LeafMode, s.SAVerifyMode, s.SASignMode = coord.CAModeBundle, coord.LeafModeNew, coord.CAModeBundle, coord.LeafModeNew
	case coord.PhaseFinalize:
		s.CAMode, s.LeafMode, s.SAVerifyMode, s.SASignMode = coord.CAModeNew, coord.LeafModeNew, coord.CAModeNew, coord.LeafModeNew
	}
	return s
}

// --- phase file writes -----------------------------------------------------

// maxTrustGenerations bounds how many CA certificates and service-account
// verification keys a node trusts at once: the current generation plus two
// previous ones.
//
// Without a bound the bundles grow without limit while a rotation is held:
// snapshotOldMaterial copies the LIVE bundle into old/, and every bundle is
// built as concat(new, old), so a second held rotation yields three entries, a
// third yields four. Each rotation prepends its new material, so position zero
// is always the newest and keeping the first N is keeping the newest N -- which
// is the only ordering available for service-account keys, since public keys
// carry no timestamps.
const maxTrustGenerations = 3

// capSAVerify bounds the service-account verify bundle and records every
// evicted key as retired, so the verify-key convergence in master-certificates
// cannot re-adopt it from a peer that still publishes it. Best-effort recording
// matches the finalize path: a disk hiccup must not fail an otherwise healthy
// rotation.
func (r *runner) capSAVerify(verify []byte) []byte {
	capped, dropped := certutil.CapPublicKeyBundle(verify, maxTrustGenerations)
	if len(dropped) == 0 || len(capped) == 0 {
		// Nothing to evict, or nothing we could make sense of. Either way the
		// bundle stays exactly as built: shipping a shorter service_account.key
		// than intended invalidates live tokens.
		return verify
	}
	logf(r.req, "ca-rotation: trust generation cap (%d) evicted %d service-account verification key(s)", maxTrustGenerations, len(dropped))
	if err := coord.RecordRetiredSAKeys(dropped); err != nil && r.req.Logger != nil {
		r.req.Logger.Warnf("ca-rotation: could not record evicted service-account keys as retired: %v", err)
	}
	return capped
}

func (r *runner) writePrepareFiles() error {
	bundle, err := os.ReadFile(filepath.Join(coord.BundleDir(r.rotationID), "ca.crt"))
	if err != nil {
		return fmt.Errorf("ca-rotation: read bundle: %w", err)
	}
	if err := r.writeLiveCA(bundle); err != nil {
		return err
	}
	if r.isMaster {
		// SA verify set = new + old; signing key stays old until cutover.
		verify, err := concatPEM(
			filepath.Join(coord.NewDir(r.rotationID), "service_account.key"),
			filepath.Join(coord.OldDir(r.rotationID), "service_account.key"),
		)
		if err != nil {
			return err
		}
		if err := r.writeLive(certDir+"/service_account.key", r.capSAVerify(verify), 0o440); err != nil {
			return err
		}
		// New CA signing key for the controller-manager (cert_manager_api).
		// Vetted against the staged NEW CA rather than written blindly: a
		// rotation that gets resumed after an unrelated cluster update carries
		// that update's CA_KEY, which is the OLD key (only the rotation itself
		// pushes the new one to a node). Writing it here would split the
		// signing pair and leave kube-controller-manager unable to sign CSRs.
		if err := r.writeRotatedCAKey(); err != nil {
			return err
		}
	}
	return r.syncSigningCA()
}

// writeRotatedCAKey installs the CA private key from heat-params only when it
// pairs with the new CA this rotation is installing.
func (r *runner) writeRotatedCAKey() error {
	if r.cfg.Shared.CAKey == "" {
		return nil
	}
	newCA, err := os.ReadFile(filepath.Join(coord.NewDir(r.rotationID), "ca.crt"))
	if err != nil {
		return fmt.Errorf("ca-rotation: read new CA: %w", err)
	}
	if !certutil.KeyPEMMatchesCertPEM([]byte(r.cfg.Shared.CAKey+"\n"), newCA) {
		logf(r.req, "ca-rotation: not writing ca.key from heat-params (CA_KEY does not pair with the rotation's new CA); keeping the installed key")
		return nil
	}
	return r.writeLive(certDir+"/ca.key", []byte(r.cfg.Shared.CAKey+"\n"), 0o400)
}

// syncSigningCA keeps the single-certificate signing anchor in step with the
// trust bundle and the CA key. Every phase moves one or both, and the services
// are restarted at the end of the same phase — so it must be refreshed here and
// not left to the cert-api-manager phase later in the run.
func (r *runner) syncSigningCA() error {
	if !r.isMaster || !r.cfg.Shared.CertManagerAPI {
		return nil
	}
	changes, warning, err := kubecommon.EnsureSigningCA(r.executor, certDir+"/ca.crt", certDir+"/ca.key")
	if err != nil {
		return err
	}
	r.changes = append(r.changes, changes...)
	if warning != "" {
		r.warnings = append(r.warnings, "ca-rotation: "+warning)
	}
	return nil
}

func (r *runner) writeCutoverFiles() error {
	leaves := leafNames(r.role)
	for _, name := range leaves {
		for _, ext := range []string{".crt", ".key"} {
			data, err := os.ReadFile(filepath.Join(coord.NewDir(r.rotationID), name+ext))
			if err != nil {
				return fmt.Errorf("ca-rotation: read new %s%s: %w", name, ext, err)
			}
			mode := os.FileMode(0o444)
			if ext == ".key" {
				mode = 0o440
			}
			if err := r.writeLeaf(name+ext, data, mode); err != nil {
				return err
			}
		}
	}
	if r.isMaster {
		// Switch SA signing key to new now that everyone verifies new+old.
		sign, err := os.ReadFile(filepath.Join(coord.NewDir(r.rotationID), "service_account_private.key"))
		if err != nil {
			return fmt.Errorf("ca-rotation: read new SA signing key: %w", err)
		}
		if err := r.writeLive(certDir+"/service_account_private.key", sign, 0o440); err != nil {
			return err
		}
	}
	return r.syncSigningCA()
}

func (r *runner) writeFinalizeFiles() error {
	newCA, err := os.ReadFile(filepath.Join(coord.NewDir(r.rotationID), "ca.crt"))
	if err != nil {
		return fmt.Errorf("ca-rotation: read new CA: %w", err)
	}
	if err := r.writeLiveCA(newCA); err != nil {
		return err
	}
	if r.isMaster {
		newVerify, err := os.ReadFile(filepath.Join(coord.NewDir(r.rotationID), "service_account.key"))
		if err != nil {
			return fmt.Errorf("ca-rotation: read new SA verify key: %w", err)
		}
		// Narrowing to the new key is how this barrier withdraws trust from
		// the old signing key. Record what is being dropped first, so
		// verify-key convergence in master-certificates cannot re-adopt it
		// from a peer that has not finalized yet. Best-effort: failing to
		// record must not fail a rotation that is otherwise complete.
		if err := recordRetiredSAKeys(certDir+"/service_account.key", newVerify); err != nil && r.req.Logger != nil {
			r.req.Logger.Warnf("ca-rotation: could not record retired service-account keys: %v", err)
		}
		if err := r.writeLive(certDir+"/service_account.key", newVerify, 0o440); err != nil {
			return err
		}
	}
	return r.syncSigningCA()
}

// recordRetiredSAKeys registers every key present in the live verify bundle
// but absent from the bundle replacing it.
func recordRetiredSAKeys(livePath string, replacement []byte) error {
	live, err := certutil.PublicKeyPEMFile(livePath)
	if err != nil {
		return err
	}
	keeping := map[string]bool{}
	for _, key := range certutil.ParsePublicKeyPEMs(replacement) {
		if id, err := certutil.PublicKeyID(key); err == nil {
			keeping[id] = true
		}
	}
	var retired []string
	for _, key := range live {
		id, err := certutil.PublicKeyID(key)
		if err != nil || keeping[id] {
			continue
		}
		retired = append(retired, id)
	}
	return coord.RecordRetiredSAKeys(retired)
}

// writeLiveCA writes ca.crt to the kube cert dir and, for masters, the etcd
// cert dir (etcd trusts the same CA material).
func (r *runner) writeLiveCA(content []byte) error {
	if err := r.writeLive(certDir+"/ca.crt", content, 0o444); err != nil {
		return err
	}
	if r.isMaster {
		if err := r.writeLive(etcdCertDir+"/ca.crt", content, 0o444); err != nil {
			return err
		}
	}
	return nil
}

// writeLeaf writes a leaf cert/key to the kube cert dir and mirrors it into the
// etcd cert dir for masters (matches the legacy etcd cert handoff).
func (r *runner) writeLeaf(name string, content []byte, mode os.FileMode) error {
	if err := r.writeLive(certDir+"/"+name, content, mode); err != nil {
		return err
	}
	if r.isMaster {
		if err := r.writeLive(etcdCertDir+"/"+name, content, mode); err != nil {
			return err
		}
	}
	return nil
}

func (r *runner) writeLive(path string, content []byte, mode os.FileMode) error {
	change, err := atomicWrite(path, content, mode)
	if err != nil {
		return fmt.Errorf("ca-rotation: write %s: %w", path, err)
	}
	if change != nil {
		r.changes = append(r.changes, *change)
	}
	return nil
}

func (r *runner) chownCerts() error {
	if err := r.executor.Run("chown", "-R", "kube:kube_etcd", certDir); err != nil {
		return fmt.Errorf("ca-rotation: chown %s: %w", certDir, err)
	}
	// kube:kube_etcd, same as master-certificates and the legacy rotate
	// script (etcd reads via the kube_etcd group). An etcd: owner here made
	// master-certificates re-chown three phases later, report a change, and
	// signal a second, unserialized full control-plane restart on every
	// rotation — right after the Lease-serialized one.
	if err := r.executor.Run("chown", "-R", "kube:kube_etcd", etcdCertDir); err != nil {
		return fmt.Errorf("ca-rotation: chown %s: %w", etcdCertDir, err)
	}
	return nil
}

// --- service restart + health ----------------------------------------------

func (r *runner) restartAndWait() error {
	if err := r.executor.Run("systemctl", "daemon-reload"); err != nil {
		return fmt.Errorf("ca-rotation: systemctl daemon-reload: %w", err)
	}
	for _, svc := range rotationServices(r.role) {
		if err := r.executor.Run("systemctl", "restart", svc); err != nil {
			return fmt.Errorf("ca-rotation: restart %s: %w", svc, err)
		}
		r.changes = append(r.changes, host.Change{Action: host.ActionRestart, Summary: fmt.Sprintf("restart %s (CA rotation)", svc)})
		if !r.executor.WaitForSystemctlActive(svc, serviceStartTimeout(svc), 2*time.Second) {
			return fmt.Errorf("ca-rotation: service %s did not become active after restart", svc)
		}
	}
	return waitForHealthy(r.cfg, r.executor)
}

func rotationServices(role config.Role) []string {
	if role == config.RoleMaster {
		return []string{"etcd", "kube-apiserver", "kube-controller-manager", "kube-scheduler", "kubelet", "kube-proxy"}
	}
	return []string{"kubelet", "kube-proxy"}
}

func serviceStartTimeout(svc string) time.Duration {
	switch svc {
	case "etcd":
		return 120 * time.Second
	case "kube-apiserver":
		return 90 * time.Second
	default:
		return 60 * time.Second
	}
}

func waitForHealthy(cfg config.Config, executor *host.Executor) error {
	if cfg.Role() != config.RoleMaster {
		for i := 0; i < 30; i++ {
			if executor.SystemctlIsActive("kubelet") {
				return nil
			}
			time.Sleep(2 * time.Second)
		}
		return fmt.Errorf("ca-rotation: kubelet did not become active")
	}
	for _, svc := range []string{"etcd", "kube-apiserver", "kube-controller-manager", "kube-scheduler", "kubelet"} {
		healthy := false
		for i := 0; i < 30; i++ {
			if executor.SystemctlIsActive(svc) {
				healthy = true
				break
			}
			time.Sleep(2 * time.Second)
		}
		if !healthy {
			return fmt.Errorf("ca-rotation: service %s did not become active", svc)
		}
		// As soon as etcd is active, confirm it has rejoined a healthy quorum
		// before declaring the node healthy. This is what makes serialized
		// restarts safe even for a 2-master cluster: the cluster-wide lease is
		// not released (and so the next master does not restart its etcd) until
		// this etcd is back in quorum.
		if svc == "etcd" {
			if err := waitForEtcdQuorum(executor); err != nil {
				return err
			}
		}
	}
	// Require /healthz to answer on several CONSECUTIVE probes before declaring
	// the node healthy. A single transient "ok" is not enough: during finalize
	// the apiserver can answer briefly and then restart again as the remaining
	// cert/kubeconfig swaps land. Returning on the first ok lets run-once (and
	// therefore Heat) report success while the API is still bouncing — an
	// external client (e.g. the driver's post-rotate smoke) then hits the next
	// restart window and gets EOF/connection-refused. Insisting on a stable
	// streak gates completion on a durably-serving API.
	const wantStreak = 3
	streak := 0
	for i := 0; i < 90; i++ { // up to ~7.5 minutes for durable API readiness
		if err := executor.Run("kubectl", "--kubeconfig="+adminConf, "get", "--raw=/healthz"); err == nil {
			if streak++; streak >= wantStreak {
				return nil
			}
		} else {
			streak = 0
		}
		time.Sleep(5 * time.Second)
	}
	return fmt.Errorf("ca-rotation: API server did not stay healthy for %d consecutive probes after restart", wantStreak)
}

// waitForEtcdQuorum blocks until the local etcd endpoint reports healthy, which
// requires a working quorum (etcdctl endpoint health performs a linearizable
// read). It uses etcd's always-present local plaintext listener so it works
// regardless of TLS state mid-rotation. If etcdctl is not installed it skips the
// check (best-effort) rather than failing.
func waitForEtcdQuorum(executor *host.Executor) error {
	if _, err := os.Stat(etcdctlPath); err != nil {
		return nil
	}
	for i := 0; i < 90; i++ { // up to ~3 minutes for quorum to re-form
		if etcdLocalHealthy(executor) {
			return nil
		}
		time.Sleep(2 * time.Second)
	}
	return fmt.Errorf("ca-rotation: etcd did not reach quorum health after restart")
}

func etcdLocalHealthy(executor *host.Executor) bool {
	return executor.Run(etcdctlPath,
		"--endpoints=http://127.0.0.1:2379", "--command-timeout=5s",
		"endpoint", "health") == nil
}

// --- staging ---------------------------------------------------------------

// snapshotOldMaterial copies the currently live CA/leaf/SA material into the
// staging old/ directory exactly once. The snapshot is atomic (temp dir +
// rename) so a crash mid-copy never leaves a partial, mistaken "old" set.
func snapshotOldMaterial(rotationID string, role config.Role) error {
	oldDir := coord.OldDir(rotationID)
	if _, err := os.Stat(filepath.Join(oldDir, "ca.crt")); err == nil {
		return nil // already snapshotted
	}
	tmp := oldDir + ".partial"
	_ = os.RemoveAll(tmp)
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return fmt.Errorf("ca-rotation: create old staging: %w", err)
	}
	for _, name := range append([]string{"ca.crt"}, leafFiles(role)...) {
		if err := copyIfPresent(filepath.Join(certDir, name), filepath.Join(tmp, name)); err != nil {
			return err
		}
	}
	if role == config.RoleMaster {
		for _, name := range []string{"service_account.key", "service_account_private.key"} {
			if err := copyIfPresent(filepath.Join(certDir, name), filepath.Join(tmp, name)); err != nil {
				return err
			}
		}
	}
	if _, err := os.Stat(filepath.Join(tmp, "ca.crt")); err != nil {
		return fmt.Errorf("ca-rotation: live ca.crt missing, cannot snapshot old material")
	}
	return os.Rename(tmp, oldDir)
}

// generateNewMaterial fetches the new CA and signs new leaf certificates into
// the staging new/ directory. It skips work already present so resumed runs do
// not re-sign.
func generateNewMaterial(cfg config.Config, rotationID string, role config.Role) error {
	newDir := coord.NewDir(rotationID)
	if err := os.MkdirAll(newDir, 0o700); err != nil {
		return err
	}

	specs := masterCertSpecs(cfg)
	if role != config.RoleMaster {
		specs = workerCertSpecs(cfg)
	}

	if newMaterialComplete(newDir, role, specs, cfg) {
		return nil
	}
	newCAPath := filepath.Join(newDir, "ca.crt")
	missing := missingLeafSpecs(newDir, specs)

	client := magnumapi.NewClient(cfg.Shared.AuthURL, cfg.Shared.MagnumURL,
		cfg.Shared.TrusteeUserID, cfg.Shared.TrusteePassword,
		cfg.Shared.TrustID, cfg.Shared.ClusterUUID, cfg.Shared.VerifyCA)
	token, err := client.GetToken()
	if err != nil {
		return fmt.Errorf("ca-rotation: keystone auth: %w", err)
	}

	if !nonEmpty(newCAPath) {
		caPEM, err := client.FetchCACert(token)
		if err != nil {
			return fmt.Errorf("ca-rotation: fetch CA: %w", err)
		}
		if err := os.WriteFile(newCAPath, []byte(caPEM), 0o444); err != nil {
			return err
		}
	}

	// Only the leaves the staging lacks: a resumed rotation staged by an older
	// binary keeps the leaves it already installed or is about to.
	signed, err := magnumapi.GenerateAndSignCerts(client, token, missing)
	if err != nil {
		return fmt.Errorf("ca-rotation: sign certs: %w", err)
	}
	for _, s := range signed {
		if !certutil.LeafPEMSignedByCAFile([]byte(s.CertPEM), newCAPath) {
			return fmt.Errorf("ca-rotation: Magnum signed %s with another CA than this rotation staged; the cluster CA changed again since — re-run the CA rotation", s.Spec.Name)
		}
	}
	for _, s := range signed {
		if err := os.WriteFile(filepath.Join(newDir, s.Spec.Name+".key"), []byte(s.KeyPEM), 0o440); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(newDir, s.Spec.Name+".crt"), []byte(s.CertPEM), 0o444); err != nil {
			return err
		}
	}

	if role == config.RoleMaster {
		if err := os.WriteFile(filepath.Join(newDir, "service_account.key"), []byte(cfg.Shared.KubeServiceAccountKey+"\n"), 0o440); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(newDir, "service_account_private.key"), []byte(cfg.Shared.KubeServiceAccountPrivateKey+"\n"), 0o440); err != nil {
			return err
		}
	}
	return nil
}

// missingLeafSpecs returns the specs whose staged certificate or key is absent.
func missingLeafSpecs(newDir string, specs []magnumapi.CertSpec) []magnumapi.CertSpec {
	var missing []magnumapi.CertSpec
	for _, s := range specs {
		if !nonEmpty(filepath.Join(newDir, s.Name+".crt")) || !nonEmpty(filepath.Join(newDir, s.Name+".key")) {
			missing = append(missing, s)
		}
	}
	return missing
}

func newMaterialComplete(newDir string, role config.Role, specs []magnumapi.CertSpec, cfg config.Config) bool {
	if !nonEmpty(filepath.Join(newDir, "ca.crt")) {
		return false
	}
	for _, s := range specs {
		if !nonEmpty(filepath.Join(newDir, s.Name+".crt")) || !nonEmpty(filepath.Join(newDir, s.Name+".key")) {
			return false
		}
	}
	if role == config.RoleMaster {
		if !nonEmpty(filepath.Join(newDir, "service_account.key")) || !nonEmpty(filepath.Join(newDir, "service_account_private.key")) {
			return false
		}
	}
	return true
}

// buildBundle writes bundle/ca.crt = new CA followed by old CA. New is first so
// single-cert readers (cluster-signing-cert-file, certutil) pick the new CA.
func buildBundle(rotationID string) error {
	bundleDir := coord.BundleDir(rotationID)
	if err := os.MkdirAll(bundleDir, 0o700); err != nil {
		return err
	}
	bundle, err := concatPEM(
		filepath.Join(coord.NewDir(rotationID), "ca.crt"),
		filepath.Join(coord.OldDir(rotationID), "ca.crt"),
	)
	if err != nil {
		return err
	}
	// Bound the trust chain: a held rotation stacks generations, since the old
	// snapshot is the live bundle from the previous round.
	capped, dropped := certutil.CapCertBundle(bundle, maxTrustGenerations)
	if dropped > 0 {
		bundle = capped
	}
	return os.WriteFile(filepath.Join(bundleDir, "ca.crt"), bundle, 0o444)
}

// --- cert specs ------------------------------------------------------------

func masterCertSpecs(cfg config.Config) []magnumapi.CertSpec {
	var sanIPs []string
	addIP := func(ip string) {
		if ip == "" {
			return
		}
		for _, e := range sanIPs {
			if e == ip {
				return
			}
		}
		sanIPs = append(sanIPs, ip)
	}
	addIP(cfg.ResolveNodeIP())
	addIP(cfg.Shared.KubeNodePublicIP)
	if cfg.Master != nil {
		addIP(cfg.Master.KubeAPIPublicAddress)
		addIP(cfg.Master.KubeAPIPrivateAddress)
		addIP(cfg.Master.EtcdLBVIP)
	}
	addIP("127.0.0.1")
	if cfg.Shared.PortalNetworkCIDR != "" {
		if serviceIP := computeServiceIP(cfg.Shared.PortalNetworkCIDR); serviceIP != "" {
			addIP(serviceIP)
		}
	}

	sanDNSs := []string{"kubernetes", "kubernetes.default", "kubernetes.default.svc", "kubernetes.default.svc.cluster.local"}
	if cfg.Master != nil && cfg.Master.MasterHostname != "" {
		sanDNSs = append(sanDNSs, cfg.Master.MasterHostname)
	}

	return []magnumapi.CertSpec{
		{Name: "server", CN: "kubernetes", SANIPs: sanIPs, SANDNSs: sanDNSs,
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth}},
		{Name: "kubelet", CN: fmt.Sprintf("system:node:%s", cfg.Shared.InstanceName), O: "system:nodes", SANIPs: sanIPs, SANDNSs: sanDNSs,
			KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth}},
		{Name: "admin", CN: "admin", O: "system:masters", ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}},
		{Name: "proxy", CN: "system:kube-proxy", O: "system:node-proxier",
			KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}},
		{Name: "controller", CN: "system:kube-controller-manager", O: "system:kube-controller-manager",
			KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth}},
		{Name: "scheduler", CN: "system:kube-scheduler", O: "system:kube-scheduler",
			KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth}},
	}
}

func workerCertSpecs(cfg config.Config) []magnumapi.CertSpec {
	var sanIPs []string
	if ip := cfg.ResolveNodeIP(); ip != "" {
		sanIPs = append(sanIPs, ip)
	}
	sanDNSs := []string{cfg.Shared.InstanceName}
	return []magnumapi.CertSpec{
		{Name: "kubelet", CN: fmt.Sprintf("system:node:%s", cfg.Shared.InstanceName), O: "system:nodes", SANIPs: sanIPs, SANDNSs: sanDNSs,
			KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth}},
		{Name: "proxy", CN: "system:kube-proxy", O: "system:node-proxier",
			KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}},
		{Name: nodeManagerLeaf, CN: "magnum:node-manager:" + cfg.Shared.InstanceName, O: "magnum:node-manager",
			KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}},
	}
}

// nodeManagerLeaf is the worker's own identity for node metadata. The rotation
// must re-sign it like every leaf worker-certificates keeps: one left on the old
// CA stops chaining once finalize narrows ca.crt, and the next ordinary run
// then re-fetches the CA from Barbican — already the next CA when another
// rotation was triggered meanwhile, which cut the node off the cluster.
const nodeManagerLeaf = "node-manager"

// leafNames returns the leaf cert base names (no extension) for a role.
func leafNames(role config.Role) []string {
	if role == config.RoleMaster {
		return []string{"server", "kubelet", "admin", "proxy", "controller", "scheduler"}
	}
	return []string{"kubelet", "proxy", nodeManagerLeaf}
}

// leafFiles returns the leaf cert/key file names for a role.
func leafFiles(role config.Role) []string {
	var files []string
	for _, n := range leafNames(role) {
		files = append(files, n+".crt", n+".key")
	}
	return files
}

// --- admin kubeconfig ------------------------------------------------------

func updateAdminKubeconfig(cfg config.Config, executor *host.Executor) ([]host.Change, error) {
	// Single source of admin.conf content: the admin-kubeconfig module's
	// builder. A private variant here (different fields/port fallback) meant
	// every rotation was followed by a spurious admin-kubeconfig rewrite —
	// and a blanket control-plane restart signal — on the next reconcile.
	content, err := adminkubeconfig.BuildContent(cfg)
	if err != nil {
		return nil, fmt.Errorf("ca-rotation: build admin kubeconfig: %w", err)
	}

	var changes []host.Change
	change, err := executor.EnsureFile(adminConf, []byte(content), 0o600)
	if err != nil {
		return nil, err
	}
	if change != nil {
		changes = append(changes, *change)
	}
	change, err = executor.EnsureCopy(adminConf, rootKube, 0o600)
	if err != nil {
		return nil, err
	}
	if change != nil {
		changes = append(changes, *change)
	}
	return changes, nil
}

// --- workload rollout ------------------------------------------------------

func patchWorkloads(executor *host.Executor, rotationID string) ([]host.Change, []string) {
	var changes []host.Change
	var warnings []string
	// Key the rollout annotation on the new CA's content fingerprint, NOT the
	// rotation id. The roll exists so pods re-read the new trust anchor; if a
	// rotation re-runs (resume, periodic, or a repeat that mints the same CA)
	// the fingerprint is unchanged, the `kubectl patch` is a true no-op, and no
	// rollout is triggered. Only a genuine CA change rolls workloads, exactly
	// once. This stops every CA-rotate operation from churning the whole
	// cluster, which is what dragged control-plane health waits toward their
	// ceilings across repeated operations.
	stamp := caRolloutStamp(rotationID)
	annotation := fmt.Sprintf(`{"spec":{"template":{"metadata":{"annotations":{"magnum.openstack.org/ca-rotation":"%s"}}}}}`, stamp)

	for _, kind := range []string{"deployment", "daemonset"} {
		var out string
		var err error
		for attempt := 0; attempt < 6; attempt++ {
			out, err = executor.RunCapture("kubectl", "--kubeconfig="+adminConf,
				"get", "namespaces", "-o", "jsonpath={.items[*].metadata.name}")
			if err == nil {
				break
			}
			time.Sleep(10 * time.Second)
		}
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("failed to list namespaces for %s patching: %v", kind, err))
			continue
		}
		var patchFailures int
		for _, ns := range splitFields(out) {
			resources, err := executor.RunCapture("kubectl", "--kubeconfig="+adminConf,
				"get", kind, "-n", ns, "-o", "jsonpath={.items[*].metadata.name}")
			if err != nil || resources == "" {
				continue
			}
			for _, name := range splitFields(resources) {
				if err := executor.Run("kubectl", "--kubeconfig="+adminConf,
					"patch", kind, name, "-n", ns, "-p", annotation); err != nil {
					patchFailures++
				}
			}
		}
		if patchFailures > 0 {
			warnings = append(warnings, fmt.Sprintf("failed to patch %d %s(s) during CA rotation rollout", patchFailures, kind))
		}
		changes = append(changes, host.Change{Action: host.ActionUpdate, Summary: fmt.Sprintf("patch %ss with ca-rotation annotation", kind)})
	}
	return changes, warnings
}

// caRolloutStamp returns a stable identifier for the trust anchor installed by
// this rotation: the SHA-256 fingerprint of the new CA certificate. Workloads
// are re-rolled only when this value changes, so re-running the same rotation
// (or one that produced an identical CA) does not churn the cluster. If the new
// CA cannot be read it falls back to the rotation id, preserving the previous
// always-roll behaviour rather than silently skipping a needed rollout.
func caRolloutStamp(rotationID string) string {
	data, err := os.ReadFile(filepath.Join(coord.NewDir(rotationID), "ca.crt"))
	if err != nil || len(data) == 0 {
		return rotationID
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:16])
}

// --- small helpers ---------------------------------------------------------

func resolveCARotationIDs(cfg config.Config, req moduleapi.Request, markerPath string) (string, string, error) {
	rotationID := strings.TrimSpace(cfg.Trigger.CARotationID)
	latest, err := latestAppliedCARotationID(markerPath, req.PreviousCARotationID)
	if err != nil {
		return "", "", fmt.Errorf("ca-rotation: load latest applied rotation id: %w", err)
	}
	return rotationID, latest, nil
}

func latestAppliedCARotationID(markerPath, previousRotationID string) (string, error) {
	previousRotationID = strings.TrimSpace(previousRotationID)
	if markerPath == "" {
		return previousRotationID, nil
	}
	data, err := os.ReadFile(markerPath)
	if err != nil {
		if os.IsNotExist(err) {
			return previousRotationID, nil
		}
		return "", err
	}
	if marker := strings.TrimSpace(string(data)); marker != "" {
		return marker, nil
	}
	return previousRotationID, nil
}

func logf(req moduleapi.Request, format string, args ...any) {
	if req.Logger != nil {
		req.Logger.Infof(format, args...)
	}
}

// atomicWrite writes content to path via a temp file + rename, returning a
// Change when the content differs from what is already on disk.
func atomicWrite(path string, content []byte, mode os.FileMode) (*host.Change, error) {
	if existing, err := os.ReadFile(path); err == nil && string(existing) == string(content) {
		return nil, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	tmp := path + ".carot.tmp"
	if err := os.WriteFile(tmp, content, mode); err != nil {
		return nil, err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		_ = os.Remove(tmp)
		return nil, err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return nil, err
	}
	return &host.Change{Action: host.ActionReplace, Path: path, Summary: "rotate " + filepath.Base(path)}, nil
}

func copyIfPresent(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("ca-rotation: snapshot %s: %w", src, err)
	}
	return os.WriteFile(dst, data, 0o440)
}

// concatPEM joins two PEM files, ensuring a single newline separates the
// blocks. Missing files are treated as empty.
func concatPEM(first, second string) ([]byte, error) {
	a, err := os.ReadFile(first)
	if err != nil {
		return nil, fmt.Errorf("ca-rotation: read %s: %w", first, err)
	}
	b, err := os.ReadFile(second)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("ca-rotation: read %s: %w", second, err)
		}
		b = nil
	}
	out := strings.TrimRight(string(a), "\n") + "\n"
	if len(b) > 0 {
		out += strings.TrimRight(string(b), "\n") + "\n"
	}
	return []byte(out), nil
}

func nonEmpty(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Size() > 0
}

func computeServiceIP(cidr string) string {
	ip, _, err := net.ParseCIDR(cidr)
	if err != nil {
		return ""
	}
	ip = ip.To4()
	if ip == nil {
		return ""
	}
	ip[3]++
	return ip.String()
}

func splitFields(s string) []string {
	var result []string
	start := 0
	for i := 0; i <= len(s); i++ {
		if i == len(s) || s[i] == ' ' || s[i] == '\n' || s[i] == '\t' {
			if i > start {
				result = append(result, s[start:i])
			}
			start = i + 1
		}
	}
	return result
}

func (Module) Register(ctx *pulumi.Context, name string, heat *moduleapi.HeatParamsComponent, opts ...pulumi.ResourceOption) (pulumi.Resource, error) {
	cfg := heat.Cfg
	res := &Resource{}
	if err := ctx.RegisterComponentResource("magnum:module:CARotation", name, res, opts...); err != nil {
		return nil, err
	}
	if err := ctx.RegisterResourceOutputs(res, pulumi.Map{
		"caRotationId": pulumi.String(cfg.Trigger.CARotationID),
		"role":         pulumi.String(cfg.Role().String()),
	}); err != nil {
		return nil, err
	}
	return res, nil
}
