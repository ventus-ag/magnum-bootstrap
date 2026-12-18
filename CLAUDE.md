# CLAUDE.md — magnum-bootstrap

## Project Overview

Kubernetes node reconciliation engine for OpenStack Magnum. Replaces legacy
bash-based Heat scripts with a Go binary using Pulumi Automation API for
declarative state tracking and idempotent host operations.

- **Language:** Go 1.22+
- **IaC Engine:** Pulumi SDK v3 (Automation API, inline source programs)
- **K8s Provider:** Pulumi Kubernetes SDK v4 (RBAC, Secrets, Helm releases)
- **Go Module:** `github.com/ventus-ag/magnum-bootstrap`
- **CLI:** Cobra (`github.com/spf13/cobra`)
- **Binary:** `bootstrap` (single static binary, ~105MB with K8s provider)

## Build & Run

```bash
make build    # Build binary → dist/bootstrap (stripped, trimpath)
make fmt      # Format code with gofmt
```

### CLI Commands

```bash
bootstrap preview      # Dry-run: show planned changes
bootstrap up           # Apply changes
bootstrap run-once     # Heat-triggered up invocation, refresh default false
bootstrap run-periodic # Timer-triggered up invocation, refresh default true
bootstrap destroy      # Destroy Pulumi-managed resources + module cleanup
bootstrap cancel       # Cancel the current Pulumi update for the local node stack
bootstrap validate-input   # Parse heat-params, print role/operation
bootstrap print-last-result # Print last result JSON
```

### Common Flags (preview/up/run-once/run-periodic)

```
--diff                 Show diff-oriented output
--allow-partial        Skip unimplemented modules and continue
--refresh              Pulumi refresh before run (default: true except run-once)
--target STRING        Run only the specified phase (other phases register-only; Pulumi apply scoped via --target so nothing is pruned)
--parallelism INT      Maximum phase/resource operations to run in parallel (default: 0 = auto-scale to host RAM/CPU; ≤2 GiB nodes serialize to avoid OOM)
--debug                Enable Pulumi debug logging and verbose event output
--backend-url STRING   Override Pulumi backend URL
--heat-params-file     Override heat-params file path
```

## Architecture

### Reconciliation Flow

1. Parse `heat-params` → typed `config.Config` (100+ typed fields)
2. Load previous state → set `AppliedCARotationID` so completed rotations
   don't re-trigger on periodic runs
3. Detect role (master/worker) and operation. Operation is state-driven and only
   distinguishes `ca-rotate` (active CA_ROTATION_ID token) from `create`; upgrade
   and resize are NOT distinct operations — they are ordinary convergence (version
   delta via KUBE_TAG, node add/remove via count). There are no IS_UPGRADE /
   IS_RESIZE heat-params; drain intent comes from the PreviousKubeTag delta.
4. Build ordered phase plan from unified catalog (same phases for all operations;
   each module decides internally whether to act)
5. Recover interrupted runs (PID-based detection)
6. Select or create Pulumi stack (select-first, upsert on 404):
   - `stack.Refresh()` syncs Pulumi state with Pulumi-managed resources
     (mainly Kubernetes/Helm resources). Host-level drift in files/services is
     still detected by module `Run()` logic on every execution. (run-once: off,
     run-periodic/up: on; 2 retries, non-fatal on failure)
   - `stack.Preview()` (preview mode) or `stack.Up()` (apply mode)
   - Stale lock detection via `runWithAutoCancel()`
7. Stream Pulumi engine events to terminal (colored, real-time)
8. Persist reconciler state + result JSON
9. Exit with code for Heat signal transport

### Desired-State Model

Every module follows the desired-state pattern:
- **Check current state** before acting (file content, service status, mount status)
- **Only change what differs** from desired state
- **Report drift** as changes (e.g. crashed service → restart → reported as update)
- **Second run with same config = zero changes**

### Inter-Module Communication

- **RestartTracker** — shared across modules in a run. Config-writing modules
  (kube-master-config, kube-worker-config, container-runtime) signal which
  services need restart. The `services` module reads the tracker and only
  restarts what actually changed. Periodic runs with no changes = zero restarts.

### Pulumi Integration

- **Automation API**: `auto.SelectStackInlineSource` (fast path) with fallback to
  `auto.UpsertStackInlineSource` (first run)
- **Self-bootstrapping CLI**: `auto.InstallPulumiCommand()` on first run
- **Local file backend**: `file:///var/lib/magnum/pulumi` (no cloud, no secrets)
- **Stack naming**: `node-{sanitized-instance-name}`
- **Pulumi resource model**: node-level phases are custom component resources
  backed by imperative `Run()` logic; cluster-addon phases use native Pulumi
  Kubernetes/Helm resources
- **Host resource migration layer**: `internal/hostresource` centralizes common
  host state shapes (directory, file, copy, export, line, download, systemd
  service, module-load, sysctl, tar extract, mode, ownership). This is a transitional step toward a real
  Pulumi host provider; today these resources improve structure and Pulumi state
  visibility but do not yet provide independent `Read()`-based refresh of node
  state.
- **Provider-ready read/diff step**: core host resources (`directory`, `file`,
  `line`, `systemd`, `mode`, `ownership`) now expose observed state and drift
  reasons during `Register()`. This is still not a real Pulumi provider, but it
  establishes the `Read`/drift contract that a provider plugin would need.
- **DAG dependencies**: Each module declares `Dependencies()`. The program
  builder runs ready module `Run()` phases concurrently up to `--parallelism`
  and wires the same dependencies into Pulumi `DependsOn` edges. Failed modules
  still call `Register()` to keep the DAG intact for downstream phases.
- **Hierarchy vs ordering**: `Parent(...)` is used for resource hierarchy and
  grouping; it is not the primary ordering mechanism. Cross-phase ordering comes
  from `DependsOn(...)`, and provider-ready sibling ordering now uses
  `hostresource.ChildResourceOptionsWithDeps(...)` where intra-module sequence
  matters (for example, unit file before systemd unit state).
- **Stale lock recovery**: `runWithAutoCancel()` detects
  `IsConcurrentUpdateError`, extracts PID, verifies liveness, auto-cancels stale
  locks
- **Kubernetes provider**: Used by cluster-addon modules for RBAC, Secrets, Helm
- **patchForce**: Cluster-addon K8s resources use `pulumi.com/patchForce` annotation
  to adopt pre-existing resources created by legacy kubectl scripts
- **Event buffer**: 5000-capacity channel prevents Pulumi blocking on slow consumers
- **Heartbeat**: 30s ticker logs "still running..." for long operations

### Module System

Each module implements `moduleapi.Module`:

```go
type Module interface {
    PhaseID() string
    Dependencies() []string
    Run(ctx context.Context, cfg config.Config, req Request) (Result, error)
    Register(ctx *pulumi.Context, name string, heat *HeatParamsComponent, opts ...pulumi.ResourceOption) (pulumi.Resource, error)
}
```

- `Run()` — imperative host operations (file writes, downloads, commands)
- `Register()` — declarative Pulumi component for state tracking
- `req.Apply` is set by `!ctx.DryRun()`: preview=false, up=true
- `req.Restarts` — shared RestartTracker for service restart signaling

### Host Operations

`host.Executor` provides idempotent primitives that respect dry-run:

- `EnsureDir`, `EnsureFile`, `EnsureCopy` — file/directory management
- `DownloadFileWithRetry` — HTTP download with SHA256 verification
- `EnsureLine`, `UpsertExport` — idempotent line/export management
- `Run`, `RunCapture` — shell command execution
- `SystemctlIsActive` — service status check for drift detection
- All return `*host.Change` describing what happened

## File Structure

```
cmd/bootstrap/main.go       Entry point
cmd/pulumi-resource-magnumhost/main.go
                          Real Pulumi host provider plugin entrypoint
internal/
  app/app.go                CLI commands, orchestration wrapper
  config/
    config.go               Config types, role/operation detection, ResolveNodeIP
    heatparams.go           Heat-params KEY=VALUE parser
  display/output.go         ANSI colored terminal output, Pulumi event streaming
  host/ops.go               Idempotent host file/command primitives
  hostresource/             Shared host resource specs used by Run()+Register()
  journal/run_state.go      Run lifecycle tracking (running/completed/failed/interrupted)
  logging/logger.go         Structured file + stderr logging
  magnum/client.go          Keystone auth, Magnum CA fetch, parallel CSR signing
  module/
    module.go               Type alias for moduleapi.Module
    registry.go             Module registry (35 modules)
    prereq-validation/      Input validation checks
    container-runtime/      Docker/containerd install, config, drift detection
    client-tools/           kubectl/kubelet binary download & install
    master-certs/           Master cert generation via Magnum API (6 certs, parallel signing)
    worker-certs/           Worker cert generation via Magnum API (2 certs, parallel signing)
    cert-api-manager/       CA key for controller-manager cert signing
    etcd-config/            Etcd: volume, service, etcdctl, learner join/rejoin/scale-down, day-2 (defrag/alarms)
    kube-os-config/         OpenStack cloud-config rendering, per-node cinder-csi attach limit (csilimit.go)
    admin-kubeconfig/       Admin kubeconfig generation (root + core/ubuntu user)
    kubecommon/             Shared helpers: CNI, sysctl, kubeconfig, kubelet config
    kube-master-config/     Master: services, kubeconfigs, Keystone webhook
      module.go             Orchestrator, network, kubelet config, docker sysconfig
      kubeconfigs.go        API server/controller/scheduler args, kubeconfig writes
      services.go           Systemd unit templates (apiserver, controller, etc.)
    kube-worker-config/     Worker: kubelet/kube-proxy, TLS stripping
      module.go             Orchestrator, network, kubelet config, docker sysconfig
      kubeconfigs.go        Worker kubeconfig writes (remote master, TLS-disabled path)
      services.go           Systemd unit templates (kubelet, kube-proxy)
    docker-registry/        Docker registry v2 with Swift backend (worker only)
    storage/                Cinder/ephemeral volume: wait loop, format, mount
    services/               Enable + conditional restart (RestartTracker-driven)
    stop-services/          Drain/cordon, stop services, podman cleanup (upgrade)
    start-services/         Start services, uncordon, reboot resilience (upgrade)
    ca-rotation/            Staged CA rotation: certs, verify, swap, health check
    proxy/                  HTTP proxy systemd drop-ins, bashrc exports
    health/                 Post-reconciliation health checks
    cluster-helm/           Shared Helm release helper for cluster addons
    cluster-rbac/           RBAC roles, admin SA, os-trustee Secret (K8s provider)
    cluster-flannel/        Flannel CNI via Helm
    cluster-cilium/         Cilium CNI via Helm (NETWORK_DRIVER=cilium), flannel retirement
    cluster-coredns/        CoreDNS via Helm
    cluster-occm/           OpenStack Cloud Controller Manager via Helm
    cluster-cinder-csi/     Cinder CSI driver via Helm
    cluster-manila-csi/     Manila CSI + NFS driver via Helm
    cluster-metrics-server/ Metrics Server via Helm
    cluster-dashboard/      Kubernetes Dashboard via Helm
    cluster-auto-healer/    Node Problem Detector via Helm
    cluster-autoscaler/     Cluster Autoscaler via Helm (Magnum provider)
    cluster-gpu-operator/   NVIDIA GPU Operator via Helm (requires GPU nodes)
    cluster-health/         Cluster addon health checks
    zincati/                Fedora CoreOS auto-update settings
  moduleapi/moduleapi.go    Module interface, HeatParams, Request, RestartTracker
  paths/paths.go            Runtime paths from environment variables
  plan/
    plan.go                 Plan type, phase filtering
    catalog.go              Unified phase sequences for each role
  provider/heatparams/      Heat-params Pulumi provider (unused currently)
  pulumi/program.go         Pulumi program builder, RunAccumulator
  pulumi/phase_runner.go    Dependency-aware parallel phase scheduler
  reconcile/reconciler.go   Main reconcile orchestration, parallelism
  result/result.go          Result JSON, Heat signal text rendering
  state/state.go            Reconciler state persistence
provider/
  hostplugin/              In-repo Pulumi host provider package
    provider.go            Provider builder and schema metadata
    file_resource.go       Real custom resource: host file
    directory_resource.go  Real custom resource: host directory
    line_resource.go       Real custom resource: required line in file
    export_resource.go     Real custom resource: shell export in file
    copy_resource.go       Real custom resource: copied file
    download_resource.go   Real custom resource: downloaded file
    systemd_resource.go    Real custom resource: systemd unit state
    mode_resource.go       Real custom resource: filesystem mode enforcement
    ownership_resource.go  Real custom resource: filesystem ownership enforcement
    sysctl_resource.go     Real custom resource: sysctl file + reload
    moduleload_resource.go Real custom resource: module-load file + modprobe
    extract_resource.go    Real custom resource: tar extraction workflow
    common.go              Provider constants and helpers
  hostsdk/                 Handwritten Go SDK wrapper for real host provider resources
```

## Phase Catalog

All operations (create, upgrade, resize, ca-rotate, periodic) use the **same
unified phase list** per role.  Each module internally decides whether to act
based on current vs desired state.

### Master (32 phases; also heat-container-agent after start-services, cluster-cilium before cluster-flannel, cluster-cleanup-deprecated after it)

| # | Phase | Disruptive | Notes |
|---|-------|------------|-------|
| 1 | prereq-validation | no | |
| 2 | ca-rotation | yes | No-op unless rotation ID changed |
| 3 | container-runtime | yes | |
| 4 | client-tools | no | |
| 5 | master-certificates | yes | Errors from useradd non-fatal (may exist) |
| 6 | cert-api-manager | yes | |
| 7 | etcd | yes | LB always checked for join detection (scaling) |
| 8 | kube-os-config | no | |
| 9 | admin-kubeconfig | no | |
| 10 | stop-services | yes | Only drain/uncordon during upgrade/resize |
| 11 | kube-master-config | yes | Signals restart for kube services |
| 12 | storage | yes | Skips if already mounted; mounts specific device |
| 13 | proxy-env | no | Runtime proxy drop-ins before service convergence |
| 14 | services | yes | RestartTracker-driven |
| 15 | start-services | yes | Only drain/uncordon during upgrade/resize |
| 16 | health | no | |
| 17 | cluster-rbac | no | Master-0 only, skip on other masters |
| 18 | cluster-flannel | no | Master-0 only, skip on other masters |
| 19 | cluster-coredns | no | Master-0 only, skip on other masters |
| 20 | cluster-occm | no | Master-0 only, skip on other masters |
| 21 | cluster-cinder-csi | no | Master-0 only, skip on other masters |
| 22 | cluster-manila-csi | no | Master-0 only, skip on other masters |
| 23 | cluster-metrics-server | no | Master-0 only, skip on other masters |
| 24 | cluster-dashboard | no | Master-0 only, skip on other masters |
| 25 | cluster-auto-healer | no | Master-0 only, skip on other masters |
| 26 | cluster-autoscaler | no | Master-0 only, skip on other masters |
| 27 | cluster-gpu-operator | no | Master-0 only, requires GPU nodes |
| 28 | cluster-health | no | Master-0 only, skip on other masters |
| 29 | zincati | no | Fedora CoreOS OS auto-upgrade settings |

### Worker (17 phases; also heat-container-agent after start-services)

| # | Phase | Disruptive | Notes |
|---|-------|------------|-------|
| 1 | prereq-validation | no | |
| 2 | ca-rotation | yes | No-op unless rotation ID changed |
| 3 | container-runtime | yes | |
| 4 | client-tools | no | |
| 5 | kube-os-config | no | |
| 6 | worker-certificates | yes | chmod errors are fatal |
| 7 | registry | no | |
| 8 | admin-kubeconfig | no | |
| 9 | stop-services | yes | Only drain/uncordon during upgrade/resize |
| 10 | kube-worker-config | yes | |
| 11 | storage | yes | |
| 12 | proxy-env | no | Runtime proxy drop-ins before service convergence |
| 13 | services | yes | |
| 14 | start-services | yes | |
| 15 | health | no | |
| 16 | zincati | no | Always turns Zincati off: a worker's OS is its image |

## Key Design Decisions

### Idempotency
- All file writes use `EnsureFile` (content-compare, atomic write)
- Services only restart when config actually changed (RestartTracker)
- Certs skipped if existing material matches desired certificate spec; changed
  certs are signed in parallel and written in deterministic order
- Storage skipped if already mounted (`mountpoint -q`)
- Device wait loops (60 attempts, 30s) for Cinder volume attachment

### Drift Detection
- `--refresh` defaults to true for preview/up/run-periodic and false for run-once
- Pulumi refresh reconciles Pulumi state for provider-managed resources; it does
  not inspect host files or systemd units by itself
- Services module detects crashed services via `SystemctlIsActive`
- File modules detect content drift via content comparison or SHA256 checks

### Hostresource Migration Status
- Migrated modules: `proxy-env`, `zincati`, `kube-os-config`,
  `container-runtime`, `client-tools`, `admin-kubeconfig`, `storage`,
  `docker-registry`, `cert-api-manager`
- Master/worker config modules now register shared host resources for kubelet
  files, kubeconfigs, systemd unit files, Calico/Docker config tails, and
  common network/sysctl helpers
- Shared helpers migrated and registered from parent modules: `kubecommon`
  sysctl and flannel CNI resources now appear in `kube-master-config` and
  `kube-worker-config`
- Service orchestration modules now use shared systemd/file resources for the
  reusable state transitions (enable/start/restart/stop and `uncordon.service`),
  while tiered ordering, readiness waits, drain/uncordon, and cleanup remain
  imperative
- `etcd-config` now routes low-risk file state through shared resources
  (data dir, fstab line, service file, config dir/file, etcdctl download),
  while membership, discovery, mount, and health orchestration remain imperative
- `master-certificates` and `worker-certificates` now use shared resources for
  low-risk certificate file and directory writes; `master-certificates` also
  uses shared ownership and file-copy resources for the etcd cert handoff, while
  user/group creation and signing workflows remain imperative
- Remaining work: move more master/worker file+service operations into
  `hostresource`, then replace the current transition layer with a real Pulumi
  host provider if full native refresh/diff is required
- Provider extraction next step: move the new observed-state/drift logic behind
  provider-style CRUD/Read interfaces and package it as a real Pulumi plugin so
  refresh can query host state directly instead of only via component outputs
- Initial provider status: the in-repo `magnumhost` provider now exists as a
  real plugin binary with custom resources for `File`, `Directory`, `Line`,
  `Export`, `Copy`, `Download`, `SystemdService`, `Mode`, `Ownership`,
  `Sysctl`, `ModuleLoad`, and `ExtractTar`.
- Integration bridge status: `provider/hostsdk` now exposes typed constructors
  plus `Register...Spec(...)` bridge helpers that choose the real provider when
  enabled and fall back to legacy `hostresource.Register(...)` otherwise.
- Provider distribution path: the provider can be supplied either via
  `MAGNUM_HOST_PROVIDER_PATH` (ambient plugin binary) or
  `MAGNUM_HOST_PROVIDER_URL` (downloaded by the reconciler into local Pulumi
  state before preview/up/destroy). This fits publishing the provider binary in
  the same GitHub release flow as the bootstrap binary.
- Release-default behavior: tagged release builds now derive the provider URL
  from the same GitHub release tag as `bootstrap`, so no provider env vars are
  needed in the normal release path. `MAGNUM_USE_HOST_PROVIDER=false` disables
  provider usage even when a default release URL is available.
- Real-provider bridge usage: `cert-api-manager`, `zincati`, `proxy-env`,
  `docker-registry`, `storage`, `services`, `start-services`,
  `admin-kubeconfig`, `kube-os-config`, `client-tools`, `container-runtime`,
  the low-risk registration path of `etcd-config`, plus the cert registration
  paths in `master-certificates` and `worker-certificates`, now register
  through the bridge layer, so enabling the provider flips those modules onto
  real provider resources without additional module-specific wiring.
- Bridge completion status: there are no direct `hostresource.Register(...)`
  callsites left under `internal/`; all current hostresource-backed register
  paths now flow through `provider/hostsdk` and can switch to real provider
  resources via env-based enablement.
- Remaining hybrid surface: `Run()` apply paths are still mostly imperative,
  and operational workflow modules (health, cluster-health, CA rotation,
  membership/join logic, drain/uncordon, storage mount/format, cert signing)
  remain intentionally non-provider-managed.

### Migration from Bash
- Cluster-addon K8s resources use `patchForce` annotation to adopt existing resources
- Helm releases use `ForceUpdate` + `Replace` to adopt existing releases
- Config parser handles both `parseBool` (default false) and `!parseFalse` (default true)
  matching bash semantics for each field
- First run on a bash-era node (no run journal, kubelet unit present) takes the
  upgrade's cordon/drain service cycle: `app.previousKubeTag` reports it as
  `bash-era`, never a KUBE_TAG

### Helm upgrade recovery (reconciler retry loop)
After a failed `pulumi up`, `internal/reconcile/reconciler.go` parses the Helm
error and retries with a targeted recovery (helpers in `cluster-helm/helper.go`):
- **patch failure** → `MarkForceUpdate` → retry as `helm upgrade --force`
- **"has no deployed releases"** (Pulumi state references a release Helm dropped)
  → `ResetDesyncedRelease` (uninstall) + refresh → recreate fresh
- **ownership conflict** → `RepairHelmOwnershipConflicts` (patch live resources) → retry
- **removed-apiVersion manifest** → `ParseHelmRemovedAPIFailures` /
  `ResetRemovedAPIRelease`: when the *deployed* release manifest references an API
  the target Kubernetes no longer serves (canonical case: `policy/v1beta1`
  PodDisruptionBudget, removed in **1.25**), `helm upgrade` can't build the stored
  manifest and wedges every run. Recovery uninstalls the stale release (falling
  back to deleting its `owner=helm,name=<rel>` storage Secrets if `helm uninstall`
  also can't build it), refreshes, and recreates fresh from the new chart (which
  renders the current apiVersion). This is what unblocks an upgrade that crosses
  1.24→1.25 with any addon (autoscaler/metrics-server/npd) carrying a v1beta1 PDB —
  surfaced by the `version-ladder` e2e's 1.23→1.28 jump.

### Node IP Resolution
- `Config.ResolveNodeIP()` falls back to OpenStack metadata service
  (`http://169.254.169.254/latest/meta-data/local-ipv4`) when `KUBE_NODE_IP`
  is empty — used by cert modules, kubelet config, etcd config

### CA Rotation Safety
- Staged cert generation in `/var/lib/magnum/ca-rotation/{id}/`
- All certs verified (exist + non-empty) before replacing
- Cert swap errors (cp, chown) are fatal — prevents silent broken state
- Admin kubeconfig updated with new certs; read errors are fatal
- Service health check after restart (API /healthz, 7.5 min timeout)
- Workload patching (Deployments/DaemonSets) with failure counting in warnings
- Rotation ID tracking prevents duplicate rotation on periodic runs
- Completed rotation detected at operation-detection time → falls back to
  normal create/reconcile plan instead of re-running full ca-rotate phases
- **Hard rotate on a broken cluster** (`ca-rotation/module.go`
  `hardRotateRequested`/`runHardRotate`): the graceful dual-CA protocol
  coordinates every step through the cluster's own K8s API + etcd quorum, so on a
  cluster whose certs already expired (API down) it can only wedge. When a
  rotation is triggered AND the installed CA/leaf material is unusable (expired,
  or a leaf no longer chains to the live CA — `certutil.LeafChainBroken`), each
  node instead rotates **hard**: fetch the new CA + sign new leaves from
  Keystone/Barbican (the OpenStack API, reachable when the cluster's own API is
  not), install the final all-new material in one shot (SA verify kept as a
  new+old bundle so running pods' tokens survive), and restart local services
  **without the restart Lease and without waiting on cross-node quorum**. Nodes
  converge independently; the control plane recovers as more of them convert.
  Trigger is cert-brokenness only (NOT a transient API/etcd probe, which would
  wrongly hard-rotate a healthy proactive rotation). `MAGNUM_CA_ROTATION_HARD=1`
  forces it. It is disruptive (pods may need to restart for new-CA creds) — that
  is acceptable on an already-broken cluster. Safety details: (a) `writeHardFiles`
  vets `CA_KEY` against the new Barbican CA (`certutil.KeyPEMMatchesCertPEM`)
  BEFORE mutating anything and fails fast on mismatch, so it never re-creates the
  split `ca.crt`/`ca.key` pair the pre-rotate guards prevent; (b) a `Hard` state
  breadcrumb is written before the cutover so a crash before the completion
  marker RESUMES on the hard path (`hardRotateInProgress`) instead of falling
  back to the coordinated protocol and waiting on peers again; (c) SA-verify is
  left as a new+old bundle and never narrowed to new-only — hard rotate is
  EXPIRY recovery, not compromise recovery (the old SA key stays a valid token
  issuer so running pods survive; for a compromised key use a normal coordinated
  rotation on a healthy cluster); (d) simultaneous uncoordinated etcd restarts
  are safe — the cert swap leaves the WAL untouched with no `--force-new-cluster`
  and unchanged membership, and `etcd-config cleanupExcessMembers` only evicts
  when `len(members) > NUMBER_OF_MASTERS` (a rotation never creates excess), so a
  peer that is transiently unreachable during the cross-cert window is not culled.
- **Client-changed cert auto-heal** (normal reconcile, no rotation): `master-`/
  `worker-certificates` add a leaf-chains-to-CA check (`certutil.LeafChainBroken`,
  bundle-aware) to `certNeedsReconcile`, gated `!IsPureCARotation()`. A leaf that
  no longer chains to the on-disk CA (client swapped the CA or a leaf) forces a
  CA re-fetch from Barbican + re-sign, so a client-mangled cluster self-heals to
  the canonical CA. Cross-node coordination for a mass-expiry on a **normal**
  reconcile is impossible (the coordinating API is what is down); per-node
  self-heal + emergent etcd-quorum re-form is accepted.
- **Rotation in flight** (`worker-certs` `rotationInFlight`): Magnum swaps the
  CA in Barbican when `ca-rotate` is triggered, minutes before the Heat run
  reaches the nodes. A worker's ordinary run in between (the nightly timer)
  that re-fetches the CA does not install one that ca.crt lacks and none of
  its leaves is signed by while a leaf still chains to ca.crt: it warns and
  leaves trust to the rotation. Masters are covered by the `ca.key` pair check.
  The rotation re-signs every leaf the cert modules keep — on workers
  `kubelet`, `proxy` and `node-manager` (`leafNames`). A `node-manager` left
  on the old CA (before 2026-12-14) broke its chain at finalize; the next
  nightly run, landing between a second trigger and its Heat run, installed
  the next CA new-only and cut the worker off: smoke e2e, repeated ca-rotate,
  hung `UPDATE_IN_PROGRESS` at the prepare barrier. A resumed rotation staged
  without it signs only the missing leaves, refusing any not signed by the
  staged CA.
- **CA-pair guard + fail-fast on an unrecoverable expired cluster**
  (`master-certs`/`worker-certs`): when the live CA is expired, the cert modules
  re-fetch it from Barbican — but on a mass-expiry the cluster's CA can itself be
  unusable, or Barbican's CA can no longer pair with the node's `ca.key`
  (`CA_KEY` drift). Installing such a CA splits the `ca.crt`/`ca.key` pair
  (kube-controller-manager then crashloops `tls: private key does not match
  public key`) and the doomed apiserver restart burns the whole ~7.5 min Heat
  health-wait. So before installing a re-fetched CA the modules vet it:
  `certutil.CertPEMNeedsRefresh` (Barbican still serves an unusable CA) and, for
  masters with an existing key, `certutil.CertPEMMatchesKeyFile` (fetched CA vs
  on-disk `ca.key`). On failure they **preserve the working material and fail
  fast at the cert phase** with an actionable "trigger a CA rotation (ca-rotate)"
  message (logged + carried into `reconciler-last-run.json` — failed-phase
  warnings are now captured via `RunAccumulator.RecordWarnings`). This is the
  pre-rotate half: it turns a mysterious multi-minute timeout wedge into a fast,
  clear signal; the operator's `ca-rotate` then drives the hard-rotate recovery
  above. A ca-rotate supplies fresh, mutually-consistent material via the earlier
  `ca-rotation` phase, so it never reaches these guards with a broken CA.
- **Locally-restored CA fallback (manually-recovered clusters)**: an operator who
  hand-recovers an expired cluster mints a CA locally, so Barbican still serves
  the old (usually expired) CA and the guards above would wedge the adopt run.
  When the fetched Barbican CA is unusable/mismatched — or Keystone/Barbican is
  unreachable — and the node's `ca.crt`/`ca.key` pair is valid and matching
  (`certutil.LocalCAUsable`), `master-`/`worker-certificates` instead **keep the
  local CA and sign leaf certs locally** (`magnum.GenerateLocalSignedCerts`,
  same subject style/EKUs/SANs/5y validity as API-signed material). If
  `certs/ca.crt` itself is stale but the hand-rotated CA lives in the
  kubeconfigs, the fallback adopts the `certificate-authority-data` CA from
  `admin.conf` (workers also probe `kubelet.conf` and legacy
  `kubelet-config.yaml`) when it pairs with `ca.key`. The run records a warning
  telling the operator to trigger `ca-rotate`: rotation mints a new canonical CA
  in Barbican and carries the local CA as the old side of the dual-CA trust
  bundle, reconverging the cluster without downtime. Workers without a local
  `ca.key` (the normal case) keep the fail-fast behavior; on healthy clusters
  Barbican's CA matches `ca.key`, so the fallback never engages.
- **Expired-CA self-renewal (same key)**: when the fallback finds no usable
  local pair because the cluster's own CA simply expired before anyone rotated
  it (Barbican serves the same expired CA — mass-expiry, nothing hand-restored
  yet), `certutil.RenewExpiredCA` re-dates the CA from its own key: same public
  key, same subject, fresh 10-year validity. Every existing leaf still chains
  (same signing key) and SA keys are untouched; expired leaves are then signed
  locally and the control plane resurrects without any manual cert work.
  Strictly gated: the on-disk cert must parse, be actually expired, and pair
  with `ca.key` — it can only re-date the cluster's own CA, never fabricate or
  adopt foreign material, and it never fires while the CA is still valid.
  In-cluster pods holding the old expired CA bytes still need a restart to
  trust the renewed cert (first-adopt replaces flannel and rolls coredns;
  a follow-up `ca-rotate` + `patchWorkloads` heals the rest canonically).

### Network driver (flannel / Cilium)
- `NETWORK_DRIVER=cilium` needs Kubernetes ≥ 1.30 (`prereq-validation`, masters
  only: a nodepool may trail the control plane). Node setup equals flannel's
  (`kubecommon.UsesFlannelCNISetup`); the whole switch is master-0's.
- `cluster-cilium` Run() (`takeOver`): preflight (node kernels ≥ 5.10, chart
  repo reachable, agent + operator image manifests served by the registry —
  `probeImage`, anonymous token challenge followed, 401/403 left to the nodes)
  → commitment file `config.AdoptedDriverFile` → marker ConfigMap
  `magnum-cni-migration` (recreated, so its age dates the switch) → delete
  the flannel DaemonSet. The Helm values keep the flannel address plan
  (`ipam.mode=kubernetes`, VXLAN) and kube-proxy; a `retire-flannel` init
  container deletes `cni0`/`flannel.1` per node (a leftover VXLAN device on
  8472 blocks `cilium_vxlan`), only while `flannel.1` exists: `cni0` is also
  the bridge CNI plugin's default name. A `flannel.1` it cannot delete fails
  the init container. Hence the preflight refuses a flannel on another
  backend than `vxlan`.
- The image probe is led by the registry (token realm, redirects), so
  `registryClient` refuses redirects off https and dials to loopback and
  link-local addresses (metadata service), and uses no proxy: the dial guard
  would see the proxy (the reconciler runs without proxy env anyway). The pod
  sweep parses kubectl jsonpath rows: no free-text column, names matched
  against `objectName`, `--` before the pod names.
- A cluster the preflight finds unfit is **not** a failed phase (that would
  fail every later master-0 run, upgrades included, with no way back in the
  fork): Run() warns and the cluster keeps converging on flannel —
  `cluster-flannel` depends on `cluster-cilium` and keeps its release while
  `clustercilium.FlannelStays`; the legacy kube-system flannel cleanup runs
  too. Every master-0 run retries.
- **The verdict is on disk, not in memory**: `FlannelStays` = Cilium asked
  for and `/var/lib/magnum/network-driver` not saying cilium; `CiliumStays`
  the reverse. A `--target` run skips `Run()` and Pulumi deletes a targeted
  resource the program left out, so an in-memory verdict uninstalled the live
  flannel (`TestTargetedRunRegistersTheNetworkTheClusterIsOn`). A dry run
  cannot write the file: `previewDriver` stands in, set from the same
  read-only checks, so `preview` plans what `up` does.
- **Generation**: the file is `<driver> <generation>` (legacy `cilium` =
  generation 0). The fork stamps label `network_driver_generation`
  (`max(now, old+1)`) on every driver change → heat-params
  `NETWORK_DRIVER_GENERATION` (masters). `config.resolveNetworkDriver` leaves
  the committed driver only for a strictly newer generation: a ResourceGroup
  rolling update replays a master's stored, older definition until its batch
  comes. A commit never lowers the generation.
- The commitment is written **before** the old CNI goes: a run that dies in
  between resumes the switch whatever heat-params says by then. After it no
  preflight runs again. Flannel next to the Cilium DaemonSet on a master-0
  without the file is a switch another master-0 left half done and is
  finished unchecked.
- **Way back** (`handBack`, `handback.go`): preflight (flannel chart repo +
  `kubecommon.FlannelImages`) → marker `from=cilium` (the resume gate, so it
  precedes the commit; a replaced master-0 resumes from it) → commit
  `flannel <gen>` → delete `cilium-operator` (first: it taints every node
  whose agent goes, `node.cilium.io/agent-not-ready:NoSchedule`, and nothing
  lifts it once Cilium is gone — live test1 2026-12-14 left all nodes
  unschedulable) → delete `cilium`/`cilium-envoy` DS → untaint → apply
  `magnum-cilium-retire` DS (agent image, hostNetwork+hostPID, privileged,
  `spc_t`) whose init container waits for `cilium-agent` to exit, then clears
  lxc*/cilium_* links, tc filters, bpffs pins (unpinning tcx links detaches
  them, the NIC's too), rules/tables 2004-2005, `CILIUM_*` chains via
  `iptables-restore --noflush` (legacy only if loaded), CNI conf +
  `*.cilium_bak` → wait ≤3 min for nodes whose kubelet reports (NotReady
  counts: no CNI conf = NotReady). Manifest goes through a file
  (`kubectl apply -f`, no stdin in the Executor). Not `cilium-dbg
  post-uninstall-cleanup --all-state`: it may unmount `/sys/fs/bpf`. A failed
  handBack sets `ciliumInTheWay`: flannel stays out of that run. `takeOver`
  deletes a leftover retire DS (its init would clear a live Cilium node) and
  re-marks `from=flannel`.
- `cmd/bootstrap` sets `HOME=/root` when empty (root): systemd gives a root
  service no HOME, and helm then caches under `./.cache` in the read-only `/`
  of Fedora CoreOS (`looks like ... is not a valid chart repository ... open
  .cache/helm/repository/...`). Heat runs had HOME; timer runs did not.
- The program builder calls `Register()` even after a failed `Run()`, so a
  failed `takeOver` sets `flannelInTheWay`: this run does not install Cilium
  next to a flannel nobody retired. The run fails, so nothing is pruned.
- `cluster-cleanup-deprecated` runs the sweep matching the marker's `from`
  (`finishSwitch`; no `from` = forward). Return sweep (`flannel.go`): per node
  with a Ready retire pod and Ready flannel pod, delete controller-owned
  pod-network pods created before the retire init container's `finishedAt`;
  then delete the retire DS and the marker. Same deadline rule against the
  flannel DS; zero ready flannel pods = failed phase.
- Forward: `cluster-cleanup-deprecated` finishes it while the marker exists: per node,
  as its agent becomes ready, deletes controller-owned pods that hold a pod IP
  and no CiliumEndpoint (bare pods: warning), then deletes through that agent
  (`kubectl exec`, best effort) a `cni0` that came back: flannel's CNI conf
  outlives `retire-flannel` until the agent replaces it, and a sandbox made
  in between rebuilds the bridge. Each node is swept once per run; the marker
  goes when every node was swept, and stays for a node that is down, a failed
  check or a failed delete. The wait ends `ciliumRolloutTimeout` after the
  later of the marker's and the Cilium DaemonSet's creation (no DaemonSet
  yet: from now; a resumed switch installs Cilium long after its marker) and
  with the run's context, so later runs do one pass. Zero ready agents at
  that point is a **failed phase** (flannel is gone: no pod network), not a
  warning.
- `chartVersions` must never move Cilium more than one minor per Kubernetes
  minor (upstream supports adjacent-minor upgrades only; the fork limits a
  Cilium cluster to one Kubernetes minor per upgrade). Unit-tested.
- e2e: FCoS-VM scenarios `cilium` (after `create`) and `flannel-return`
  (after `cilium`: newer generation to every node, `assert-flannel`, then an
  older cilium replay on master-0 must stay on flannel, then zero-change);
  ci.yaml `pinned` leg runs `cilium ca-rotate upgrade flannel-return
  periodic`. Knobs `NETWORK_DRIVER`, `NETWORK_DRIVER_GENERATION`.
- Flannel chart pin + images live in `kubecommon/flannel_chart.go`
  (cluster-flannel imports cluster-cilium, so not there). The chart reads the
  CNI plugin image from `image_cni`; cluster-flannel sets `image_cni_plugin`,
  so that image is never mirrored under `CONTAINER_INFRA_PREFIX` (known,
  left as is: fixing it changes prefixed clusters' image).

### Error Handling Philosophy
- **Must succeed** (cert copy, config write, chmod): return error, halt phase
- **Expected failure** (useradd existing user, etcd during quorum formation,
  kubectl during API restart): log warning, continue
- **Informational** (daemon-reload, docker already stopped): log, don't block

## Systemd Timer

The periodic reconciler runs via `magnum-reconcile.timer`:
- **First tick**: 5 min after timer activation (`OnActiveSec=5min`)
- **Subsequent**: daily at midnight (`OnCalendar=*-*-* 00:00:00`)
- **Jitter**: `RandomizedDelaySec=45min` de-synchronizes the fleet — without it
  every node reconciles at midnight sharp, so any change that triggers a service
  restart (cert heal, containerd config, apiserver arg change) would restart
  etcd/apiserver on all masters simultaneously = brief quorum/API loss. The
  per-node random delay staggers those restarts. Applies to every trigger
  (both the boot tick and the daily tick), so a post-reboot drift run may be
  delayed up to ~45min — fine, the node came up from persisted config.
- **Persistent**: fires on next boot if node was off at midnight

The timer is started AFTER the synchronous Heat-triggered run to avoid racing.
OS auto-upgrades (FCoS/zincati) are staggered by a SEPARATE mechanism — the
`zincati` module derives a per-node reboot window from the node IP
(`last_octet * 10 mod 360` minutes, `strategy = "periodic"`), spreading node
reboots across a 6h range so masters never reboot together.

`OS_AUTOUPGRADE_ENABLED` drives Zincati on **masters only**. Workers are
immutable: the module always disables Zincati there, and their OS changes only
when a cluster upgrade re-images them from the new template's image (fork:
`upgrade_cluster` → `minion_image`). A self-upgrading worker would re-walk the
whole FCoS update graph, rebooting undrained, each time the autoscaler adds one.

Zincati runs **between Heat runs only**: `run-periodic` starts it, every other
run (Heat `run-once`, manual `up`) stops it. Inside its window it reboots the
node within ~90 s of starting; a Heat run cut by that reboot never signals its
SoftwareDeployment (the agent marks it deployed and never re-runs it), so the
stack hangs until the deployment is settled by hand. Seen on test1 (central,
2026-12-11): a healer-replaced master booted inside its window.

## E2E Test Runner

The FCoS-VM e2e tier (`e2e/vm/`) runs on a **self-hosted GitHub Actions runner**.
Read this before testing so you don't rediscover its quirks.

- **Host:** `ssh ubuntu@185.226.43.12` (runner `magnum-actions01`, 8 vCPU / 31 GB).
  Key-based SSH; passwordless sudo. No `gh` CLI; no libguestfs; no `butane`/`docker`
  (only **`podman`** — the harness uses it as the butane renderer).
- **Virtualization — TCG only, SLOW.** The runner is itself a nested AMD-V (Zen1)
  L1 guest; KVM is unusable (AVIC is mutually exclusive with nesting → L2 boots
  freeze after `basic.target`). `run-fcos-e2e.sh` auto-selects **TCG** (pure
  emulation, ~4.5 min FCoS boot; a full `create` reaches the containerd phase
  ~12 min in). Force KVM with `ALLOW_KVM_ON_NESTED_AMD=1` (it will hang). For fast
  e2e use an Intel-nested / AMD-with-AVIC / bare-metal runner instead.
- **Go:** not in the default PATH — at
  `/home/ubuntu/actions-runner/_work/_tool/go/<ver>/x64/bin` (currently 1.25.6).
  Add it to PATH for manual runs.
- **Cached FCoS image:** `~/.cache/fcos-e2e/fcos-stable.qcow2` (currently **FCoS 44**,
  composefs/read-only `/usr` — see the `--keep-directory-symlink` containerd note).
  Prod runs an older pre-composefs FCoS; the reconciler must work on both.

### Run a scenario manually (when the GHA agent is idle)

The harness builds the binary from `$REPO_ROOT` (the script's repo), so sync your
working tree to the runner and run it there — no commit/push required:

```bash
# from a local checkout of both repos:
rsync -az --mkpath -e ssh --delete --exclude=.git --exclude=dist --exclude='*.qcow2' \
  magnum-bootstrap/  ubuntu@185.226.43.12:/home/ubuntu/e2e-validate/magnum-bootstrap/
rsync -az --mkpath -e ssh --delete --exclude=.git \
  magnum_victoria/   ubuntu@185.226.43.12:/home/ubuntu/e2e-validate/magnum_victoria/

ssh ubuntu@185.226.43.12 '
  cd /home/ubuntu/e2e-validate/magnum-bootstrap
  export PATH=/home/ubuntu/actions-runner/_work/_tool/go/1.25.6/x64/bin:$PATH
  setsid env SCENARIOS=create MASTERS=1 KEEP_VM=0 \
    VICTORIA_DIR=/home/ubuntu/e2e-validate/magnum_victoria FCOS_STREAM=stable \
    bash ./e2e/vm/run-fcos-e2e.sh > /home/ubuntu/e2e-validate/run-create.log 2>&1 </dev/null &
'
# then poll /home/ubuntu/e2e-validate/run-create.log
```

Key env knobs: `SCENARIOS` (`create ca-rotate upgrade`; also `periodic`,
`cilium` [after `create`: flannel → Cilium switch, then zero-change re-run],
`scale-masters` [needs MASTERS>=2], `component-args` [kubeapi_options +
kube file + MostAllocated applied, missing-file guard refuses, cleared],
`node-metadata` [needs WORKERS>=1 —
worker0 NODE_LABELS/NODE_TAINTS lifecycle: add-single, add-multiple,
delete-single, delete-all, each re-rendering heat-params → run-once →
`guest-run.sh assert-node-metadata` on the Node object]), `MASTERS` (>=2 →
multi-master + 2 LBs, TCG-slow), `WORKERS`, `KEEP_VM=1` (leave VMs up — SSH the
master via the per-workdir key `<workdir>/id_ed25519` on the hostfwd port
printed in the log), `VICTORIA_DIR` (required). Reconcile output is streamed
into the harness log. The ci.yaml `e2e-fcos` `latest` leg (1 worker) runs
`node-metadata` on every PR.

### CI path

The `e2e-fcos` job (in `.github/workflows/ci.yaml`) runs on **every PR**
(`opened`/`synchronize`/`reopened`) on this runner; pushing to a PR branch
re-triggers it. Requires the runner's GHA agent to be up
(`Runner.Listener`/`Runner.Worker` processes). The `e2e-fcos-multimaster` and
`e2e-openstack` jobs are label-gated. `e2e-openstack` drives real OpenStack via
the prebuilt `e2e/cmd/magnum-e2e` Go binary (gophercloud + client-go, standard
`OS_*` env auth) — no `openstack`/`kubectl` CLIs or `clouds.yaml` on the runner.

#### e2e-openstack: reusable workflow + scenario matrix

`.github/workflows/e2e-openstack.yaml` is a **reusable workflow** with two
entrypoints: `workflow_call` (invoked by `ci.yaml` after `build`, reusing the
`bootstrap-dist` artifact via `use_prebuilt: true`) and `workflow_dispatch`
(standalone — builds its own `bootstrap` + `magnum-e2e`, decoupled from CI).
Concurrency group `e2e-openstack` (`cancel-in-progress: false`) so no two billed
clusters ever run at once.

The driver is an **op-engine**, not a fixed pipeline. `e2e/cmd/magnum-e2e`
creates a cluster of a configured shape, then runs an ordered op chain
(`internal` to the driver, file `e2e/cmd/magnum-e2e/ops.go`): `upgrade`,
`ca-rotate`, `resize-workers=N`, `resize-masters=N`, `add-nodepool=N`,
`resize-nodepool=N`, `del-nodepool`, `nodepool-metadata`, `resize-flavor`,
`post-rotate`, `cloud-smoke`, `verify-sa`, `autoscale`,
`set-component-args` / `clear-component-args` (kubeapi_options + a `kube_file_*`
label; while set, every verify bundle re-asserts them on every apiserver via the
DefaultTolerationSeconds probe, so any later op that reverts them fails),
`patch-node-count=N` (cluster node_count PATCH → parent-stack update),
`scheduler-scoring` (MostAllocated packs probe pods on one worker),
`toggle-settings` (UI switches incl. the Cinder/OCCM in-use guards and
StorageClass survival), `toggle-os-autoupgrade` (zincati follows the label on
masters, stays off on workers, SSH), `private-mode` (private_mode.go: cluster
PATCH `/floating_ip_enabled` off and on; while off the runner reaches neither
API nor nodes, so that half is judged from Nova and from a probe DaemonSet's
logs read afterwards — every node's pods must have left under the router
gateway address; in `multimaster` and `multinode`). Every `upgrade` op also asserts
(`worker_image.go`) that each default worker's Nova server runs the target
template's image (references resolved through Glance: a template may name its
image by ID or by name); it skips when the deployed fork left the nodegroup
`image_id` alone, or when no server could be checked (boot from volume),
unless `REQUIRE_WORKER_REIMAGE=1` and the upgrade brought another template
image.
`resize-flavor` (resize_flavor.go, target from `RESIZE_FLAVOR`, e.g. VC-8)
drives the fork's in-place Nova flavor resize — nodegroup PATCH `/flavor_id` →
params-only Heat update → serial (batch-1) Nova resize of each member — first
on the default worker nodegroup, then the masters (proves etcd survives the
serial member reboots); extra nodepools are untouched. Verification joins each
k8s Node to its Nova server via `spec.providerID` and asserts the server's
actual flavor, then runs a full bundle. Preflight resolves `RESIZE_FLAVOR` in
Nova so a typo fails before a cluster is billed.
`nodepool-metadata` (nodepool_metadata.go, needs an active nodepool) drives the
per-nodegroup node_labels/node_taints lifecycle through four Magnum labels
PATCHes — add-single, add-multiple, delete-single (subset must survive),
delete-all — asserting the Node objects converge after each stage and that the
taint is real (untolerated pod Unschedulable, tolerated pod Runs, untolerated
pod Runs again after delete-all). Stages use `runMutationNoBundle` (the bundle's
untolerated nodepool probe would fail while the pool is tainted); one full
bundle runs at the end. Wired into the `multinode` and `ubuntu-nodepool`
presets right after `add-nodepool`.
Selection precedence: `OPS` > `SCENARIO` > legacy `SKIP_*` flags. Default-sweep
presets (`SCENARIO=all`): `smoke` (1m/1w Fedora: addon toggles, upgrade,
`nodepool-metadata-smoke` [create a nodepool with a label+taint baked in →
prove the taint → PATCH them away → verify removal → delete the pool], worker
resize, repeated CA-rotate/upgrade wedge, post-rotate add), `multinode` (3m/2w
Fedora + extra worker nodepool: `nodepool-metadata` 4-stage add/delete cycle,
nodepool/worker resize up/down, `resize-flavor`, repeated wedge, post-rotate
add), `ubuntu-upgrade`, `ubuntu-nodepool`, and `version-ladder`.
`smoke` runs on **every push/PR** (per-PR e2e-openstack matrix), so nodepool
label/taint create+remove is exercised on a real cluster each MR;
`nodepool-metadata`'s deeper 4-stage cycle runs in `multinode` (nightly `all`
sweep + label-gated).
Focused manual presets remain available: `chained-single`, `chained-multinode`,
and `component-toggle`.

**`sonobuoy` (1m/1w) + the conformance sweep.** The `sonobuoy` scenario creates
a cluster and runs a [Sonobuoy](https://sonobuoy.io) Kubernetes conformance test
against it (`sonobuoy` op → `runSonobuoy`, `e2e/cmd/magnum-e2e/sonobuoy.go`). Mode
is `SONOBUOY_MODE` (default `quick` — a single smoke test, ~10 min; the weekly
sweep uses `certified-conformance` — the full ~400-test suite, hours). The driver
writes an admin kubeconfig from the Magnum-signed client cert, locates the
sonobuoy binary (`SONOBUOY_BIN`, else `$PATH` — the workflow installs it, gated to
this scenario), runs `sonobuoy run --wait`, retrieves the results tarball into
`DIAG_DIR`, extracts the plugin JUnit (CLI-free, via Go `archive/tar`), and fails
the op if any test failed. Sonobuoy auto-selects the conformance image matching
the cluster's Kubernetes version, so one code path covers every version.

The **`.github/workflows/conformance.yaml`** workflow runs this across the newest
Kubernetes versions: a `resolve` job builds `magnum-e2e` and calls
`-resolve-conformance-matrix=N`, which reads the N newest minors' latest patches
from `dl.k8s.io` and lists the cloud's templates, emitting one matrix leg per
version as `{version, template, kubeTag, slug}`. If a template already pins a
version it is used directly; otherwise the newest FCoS template is reused with the
target appended as a `kube_tag` override (`merge_labels`) — so a version newer
than any pinned template is still testable (`resolveConformanceLegs`, unit-tested;
Ubuntu `-uNN` templates are excluded). The `conformance` job is a **parallel
matrix** (one billed cluster + Actions job per version) that calls the reusable
`e2e-openstack.yaml` with `scenario: sonobuoy`, the per-leg
`cluster_template`/`kube_tag`, and `name_suffix=slug` (isolates each leg's
`CLUSTER_NAME`, concurrency group, and diagnostics artifact). Schedules (default
branch): **daily** cron → `quick`, **Saturday** cron → `certified-conformance`;
`workflow_dispatch` picks mode + count. Each leg's result lands in its
`GITHUB_STEP_SUMMARY` (a status table via `writeSonobuoySummary`) plus a
`junit-sonobuoy-<version>.xml` + results tarball in its diagnostics artifact. A
single **`quick`** `sonobuoy` leg also runs on **every PR** (added to `ci.yaml`'s
per-PR `e2e-openstack` matrix), using the default template.

**`version-ladder` (1m/1w).** A long multi-version upgrade walk: create at the
first version, then for every rung `upgrade → cloud-smoke → autoscale`. Its op
chain is **generated** from the upgrade ladder (not a static preset), so it lives
outside the `scenarios` map but is still part of `allScenarios` — `scenarioRunner`
/ `preflightAll` special-case it (shape 1m/1w + `applyLadderDefaults`). It runs
**last** in `SCENARIO=all` (longest scenario; self-hosted job `timeout-minutes:
720`). `e2e-openstack.yaml` runs the full `all` sweep **weekly** (`schedule` cron
`17 2 * * 0`, Sun 02:17 UTC, default branch; scheduled events carry no inputs so
the env falls back to `SCENARIO=all`, build-from-source). Default
ladder (built-in, zero-config on the ventus cloud, all templates version-pinned):
`v1.28.4 → v1.29.14 → v1.30.10 → v1.31.6 → v1.32.2 → v1.33.13 → v1.34.9 →
v1.35.12 → v1.36.8 → v1.37.4 → v1.38.0` (10 upgrades, every minor 1.28–1.38 at
its current patch; v1.35.12+ templates boot FCoS 45, so that rung re-images the
workers).
Override with `UPGRADE_LADDER` (ordered comma list of
template names) + `CLUSTER_TEMPLATE` (the create version). When `UPGRADE_LADDER`
is empty the built-in ladder OWNS the create version too (`v1.28.4`), overriding
a generic `CLUSTER_TEMPLATE`, so the first hop is never a downgrade. The ladder
cursor advances once per `upgrade` op (in `execOp`, not per `runMutation` retry,
so a retried trigger re-fires the same rung). `triggerUpgrade(ctx, target)` and the per-op
`upgradeTarget()` selector live in `cluster.go`; `defaultVersionLadder`,
`nextLadderTarget`, `ladderOps` in `ops.go`.

**cloud-smoke depth (`smokeCloudIntegration`, kube.go).** The `cloud-smoke` op
(also run after every create) proves the OCCM/Cinder datapath, not just
provisioning: an **nginx** Deployment mounts the PVC (`/data`) behind a
LoadBalancer Service; it asserts the PVC **binds**, the LB **serves HTTP 200**
(`waitLBServes`, real GET to the Octavia VIP), then **resizes** the PVC 1Gi→2Gi
and waits for `status.capacity` to converge (`resizePVC`, online expansion —
needs the mount; `ensureExpandableDefaultSC` fails fast if the default
StorageClass forbids expansion). It then **execs `df` inside the nginx pod**
(`verifyPodFilesystemGrew` via SPDY `remotecommand`) and asserts the mounted
`/data` filesystem actually grew (≥0.75× the new size) — hard proof NodeExpand
resized the container filesystem, not just the PVC object's capacity. Runs in
every scenario's create + ladder rung.

**`autoscale` op (`autoscale.go`).** Proves the cluster-autoscaler scales the
worker nodegroup UP past 2 then back DOWN. If the chain contains `autoscale`,
`run()` injects `auto_scaling_enabled=true,min_node_count,max_node_count`
(lowercase Magnum labels, `AUTOSCALE_MIN`/`AUTOSCALE_MAX`, default 1/3) at create
so master-0 deploys `openstack-autoscaler-manager` (`disable-autoscaler` too).
Every other chain pins `auto_scaling_enabled=false`: the public templates turn
the autoscaler on with min 0, and its resizes land mid-op (a resize sent during
an update cancels that update in Heat). The op: wait that Deployment
Ready → **patch its scale-down flags short** (`scale-down-delay-after-add`,
`-unneeded-time`, `scan-interval` → ~20s, via idempotent `ensureFastTiming`: it
patches only if missing, waits the rollout, then **re-reads to verify the flags
stuck**. The k8s upgrade just before each `autoscale` op re-deploys the autoscaler
from its Helm chart with stock ~10m timers, so it is re-applied every rung — and
re-asserted again right before scale-down, in case a periodic reconcile / lagging
Helm apply reverted it mid-op) → a balloon Deployment (pause pods,
required hostname anti-affinity, replicas=max) forces pending pods → workers climb
to **>2** (`countReadyWorkers`) → delete the balloon → the worker **nodegroup**
count falls to the floor (`workerNGCount`, authoritative vs lagging k8s Node
objects) → `ensureSettled`. Without the fast-timer patch a scale-down waits the
~10m chart defaults.

**Robustness (`runMutation` in cluster.go):** every mutating op goes
`ensureSettled` → trigger (retry on busy/transient) → `waitTransition`
→ `waitStatus(UPDATE_COMPLETE)` → `verifyBundle`. This fixes the chained-op race
where `waitStatus` matched a *stale* `*_COMPLETE` and the next op hit a busy
cluster (`400 "...status is UPDATE_IN_PROGRESS is not supported"`).
`waitTransition` waits (3 min) for `*_IN_PROGRESS` only: health polling bumps
`updated_at`, and an accepted cast upgrade showed the old `UPDATE_COMPLETE` for
60–90 s until fork commit c0d2b425 (update claim) made it show at once. A 500
`Timed out waiting for a reply` (a synchronous action — upgrade before fork
commit a8d673c5 — outliving its RPC reply while the conductor still runs it) is
not re-sent: the driver waits up to 4 min for `*_IN_PROGRESS` and takes it as
accepted.
`verifyBundle` = `smokeCore` + `verifyNodeCount` (k8s nodes == sum of nodegroup
counts, control-plane == master ng) + `verifySAConsistency` (disruptive ops) +
`verifyNodepoolSchedulable` (when a nodepool exists). Idempotency re-run stays
FCoS-only (this tier can't re-trigger a node without a Heat op).

**Run summary (per-step PASS/FAIL/SKIP).** Every scenario run tracks each phase
as a step (`do` in report.go): create, create-smoke, create-nodecount,
create-cloud, then each op (upgrade rows show their target version, e.g.
`upgrade→v1.28.4`). The first failure latches `runFailed` so later steps record as
**SKIP** instead of aborting silently, and `printRunSummary` (deferred, always
fires) emits the table three ways: stdout (`STEP SUMMARY`), the **GitHub run page**
via `$GITHUB_STEP_SUMMARY` (markdown table — auto-present in Actions, no YAML
change), and a **JUnit** `junit-<scenario>.xml` in `DIAG_DIR` (uploaded with the
diagnostics artifact; point a Tests-tab reporter action at it if wanted). For
`SCENARIO=all`, `runAllScenarios` also appends a per-scenario roll-up table.

**Failure diagnostics (no-SSH-by-default tier).** On any op failure / cluster
`*_FAILED`, three collectors write to `DIAG_DIR` (default `e2e-diagnostics`,
uploaded as a CI artifact), so a failure is never a black box:
1. `collectDiagnostics` (kube.go) — k8s nodes/events/problem-pod logs (when the
   API is reachable).
2. `collectHeatDiagnostics` (diag.go) — walks the cluster's Heat stack for FAILED
   resources and fetches each failed **SoftwareDeployment's** `deploy_stdout` /
   `deploy_stderr` / `deploy_status_code` via a raw `software_deployments` GET —
   i.e. the node's reconciler **`run-once` output**, the thing Heat shows only as
   "deploy_status_code: ...non-zero".
3. `collectNodeLogs` (nodelogs.go) — SSHes every Nova server for the cluster
   (`core@<floating-ip>`) and pulls `/var/lib/magnum/reconciler-last-run.json`,
   `/var/log/magnum-reconcile.log`, and the `heat-container-agent` / `kubelet` /
   `containerd` / etcd / apiserver / controller journals + service states.
   Needs a key: the **ephemeral** keypair's generated key is captured at create
   (`ensureKeypair` keeps `kp.PrivateKey`); a **named** `KEYPAIR` needs
   `-ssh-key`/`SSH_PRIVATE_KEY`. Host keys are not verified (ephemeral e2e VMs).
   `dumpClusterState` also always writes a `cluster-state` status/faults file.

Known result: the built-in ladder's **multi-minor jumps can fail** — e.g.
`v1.23.17 → v1.28.4` (skip 4 minors) UPDATE_FAILED at `master_config_deployment`
(reconciler `run-once` exit 1). The diagnostics above are how to root-cause it; a
sequential ladder is possible since the cloud carries every intermediate template
(v1.24.15, v1.25.11, v1.26.6, v1.27.3).

`SCENARIO=all` is a meta-scenario: a **single `magnum-e2e` invocation** runs the
curated default sweep in `allScenarios` order (smoke → multinode →
ubuntu-upgrade → ubuntu-nodepool → version-ladder) one-by-one, each its own
cluster created + torn down before the next (one run, one log, `runAllScenarios`
in main.go). It does NOT stop on first failure — all run, a per-scenario
PASS/FAIL summary prints, exit is non-zero if any failed. `-teardown` +
`SCENARIO=all` deletes every default-sweep cluster (the always() safety net).
`ci.yaml` `e2e-openstack` is now a **single job** calling the reusable with
`scenario: all` (schedule/label) or a single scenario via the `os_scenario`
dispatch choice.

Nodepool nodes are ordinary workers to the reconciler, labeled
`magnum.openstack.org/nodegroup=<name>`; master nodegroups are API-blocked so
multi-master is `master_count` at create (gophercloud
`nodegroups.Create/Resize/Delete`, v2.12.0).

## Manual live-cluster test (real OpenStack, curl + SSH)

Direct probe of a **pre-existing** Magnum cluster on the ventus cloud — no e2e
driver, no teardown. Use when the user provisions a cluster and asks to exercise
an op (ca-rotate, master/worker resize, upgrade) and root-cause it from node
logs. Auth + SSH key come from `.env` and `~/.ssh/id_ed25519` (the `ed` keypair).
The user provides the cluster UUID; they own create/recreate, you only mutate +
diagnose. Never delete or "fix" the live cluster without asking.

### Setup (token + endpoints)

```bash
cd magnum-bootstrap; set -a; . ./.env; set +a
# scoped token → /tmp/os_token
printf '{"auth":{"identity":{"methods":["password"],"password":{"user":{"name":"%s","domain":{"name":"%s"},"password":"%s"}}},"scope":{"project":{"id":"%s"}}}}' \
  "$OS_USERNAME" "$OS_USER_DOMAIN_NAME" "$OS_PASSWORD" "$OS_PROJECT_ID" > /tmp/auth.json
curl -s -D - -o /dev/null -X POST "$OS_AUTH_URL/auth/tokens" -H 'Content-Type: application/json' -d @/tmp/auth.json \
  | awk 'BEGIN{IGNORECASE=1}/^x-subject-token:/{print $2}' | tr -d '\r' > /tmp/os_token
TOKEN=$(cat /tmp/os_token)
curl -s "$OS_AUTH_URL/auth/catalog" -H "X-Auth-Token: $TOKEN" -o /tmp/catalog.json   # find container-infra / orchestration / compute public URLs
```

Endpoints (ventus upper-austria-m1): Magnum `:9511/v1`, Heat `:8004/v1/<proj>`,
Nova `:8774/v2.1`. Heat `GET /stacks/{id}` needs `-L` (redirects to
`/stacks/{name}/{id}`). Nodegroup calls need header
`OpenStack-API-Version: container-infra latest`. Token TTL ~1h — re-mint if calls
start returning empty.

### Triggers (mirror the gophercloud ops in `e2e/cmd/magnum-e2e`)

```bash
MAGNUM=https://upper-austria-m1.ventuscloud.eu:9511; CID=<cluster-uuid>
# ca-rotate  (PATCH /certificates/{uuid}, empty body → 202)
curl -s -o /dev/null -w '%{http_code}\n' -X PATCH "$MAGNUM/v1/certificates/$CID" -H "X-Auth-Token: $TOKEN"
# master/worker resize  (POST actions/resize; nodegroup = master/worker ng UUID from /nodegroups)
curl -s -X POST "$MAGNUM/v1/clusters/$CID/actions/resize" -H "X-Auth-Token: $TOKEN" \
  -H 'OpenStack-API-Version: container-infra latest' -H 'Content-Type: application/json' \
  -d '{"node_count":3,"nodegroup":"<master-ng-uuid>"}'
```

Poll `GET /v1/clusters/$CID` `.status` until terminal. **Guard the stale-status
race** (Magnum reports the prior `*_COMPLETE` for seconds after a trigger): only
accept `UPDATE_COMPLETE` *after* first seeing `UPDATE_IN_PROGRESS` (same logic as
`runMutation` in the driver). On `*_FAILED`, read the real reason from Heat:
`GET /stacks/{id}` `.stack_status_reason`, then walk failed nested resources
(`/resources?nested_depth=2`, filter `*FAILED*`). `deploy_status_code: ... non-zero`
on a `*_config_deployment` = the node's reconciler `run-once` exited non-zero.

### SSH into nodes (find IPs via Nova, not just `master_addresses`)

`master_addresses`/`node_addresses` only list *reported* nodes; on a failed
resize the new VM exists but isn't listed. Get every VM + floating IP from Nova:

```bash
NOVA=https://upper-austria-m1.ventuscloud.eu:8774/v2.1
curl -s "$NOVA/servers/detail?name=$STACKNAME-master" -H "X-Auth-Token: $TOKEN"   # parse addresses[].addr where type=floating
ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -i ~/.ssh/id_ed25519 core@<floating-ip>
```

On-node diagnostics (run via `sudo`): `kubectl --kubeconfig=/etc/kubernetes/admin.conf
get nodes -o wide`; reconciler log `/var/log/magnum-reconcile.log` (grep
`ERROR|fail|not match`); last result `/var/lib/magnum/reconciler-last-run.json`;
`crictl pods`; `systemctl is-active containerd kubelet etcd kube-apiserver
kube-controller-manager`; `journalctl -u etcd|kube-controller-manager`. CA-pair
sanity: `openssl x509 -in /etc/kubernetes/certs/ca.crt -noout -modulus | openssl md5`
vs `openssl rsa -in .../ca.key -noout -modulus | openssl md5` (must match);
fingerprint vs Barbican `GET /v1/certificates/$CID .pem`. etcd membership:
`etcdctl --endpoints=https://<ip>:2379 --cacert/--cert/--key=/etc/etcd/certs/...
member list -w table` + `endpoint health`. Compare `NUMBER_OF_MASTERS` in
`/etc/sysconfig/heat-params` across masters (existing master often carries a
**stale** count after resize — see below).

### Known-good vs known-bad outcomes

- **ca-rotate** (validated June 2026): Barbican CA fingerprint changes; every node
  converges to the new `ca.crt` with a matching `ca.key`; workloads not recreated
  (zero-downtime dual-CA). A new master added *after* a rotation must get the
  refreshed `ca_key` (driver `_resize_stack` → `_fetch_ca_key`) or
  kube-controller-manager crashes on `tls: private key does not match public key`.
- **master resize 1→N**: existing master-0's `/etc/sysconfig/heat-params` stays at
  the OLD `NUMBER_OF_MASTERS` (the params-only `existing:True` resize doesn't
  re-fire its `CREATE,UPDATE` deployment when the update aborts on a failed new
  member). The reconciler must therefore never trust that count destructively —
  `etcd-config`'s `cleanupExcessMembers` only evicts **unreachable** members, never
  a healthy one (else it nukes a freshly-joined master → "rejected stream … because
  it was removed" wedge), and never a **learner** (a join-in-progress is
  client-unhealthy by nature). See `[[project_etcd_bootstrap_stateful]]`.
- **multi-master join uses etcd LEARNERS** (etcd 3.6+). A joining/rejoining master
  adds itself as a non-voting learner (`member add --learner`), starts etcd
  `state=existing` (no endpoint-health wait — a learner can't serve linearizable
  reads), then `ensurePromoted` promotes it to a voter once in sync. Adding a
  learner never changes quorum, so concurrent masters on a 3-master create can't
  demote the seed; etcd's `max-learners:1` serialises them (second join retries on
  `too many learner members` until the first is promoted). `startWithExistingData`
  also runs `ensurePromoted` so a learner stranded by a died-before-promote run is
  finished on the next reconcile. Replaces the old voting-add, which wedged
  3-master creates under etcd 3.6's slower join. See `[[project_etcd_learner_join]]`.
- **etcd day-2 maintenance** (`etcd-config/day2.go`, `etcdDay2Maintenance`): the
  reconciler runs periodically (systemd `magnum-reconcile-periodic.service` →
  `run-periodic`), so steady-state etcd housekeeping is folded into the etcd
  module's `walPresent` path. Gated to `moduleapi.Request.Periodic` (set ONLY by
  the `run-periodic` command, never a Heat `run-once`), a non-upgrade window
  (`PreviousKubeTag == KubeTag`), a healthy **started voter** (self), and **other
  voters healthy** (so masters never defrag at once and drop quorum). Ops, all
  best-effort (never fail the reconcile): `alarm list` → log NOSPACE/CORRUPT
  (read-only, every cluster size); **defrag self only** (never the LB) — **HA-only
  (≥3 voters** so quorum absorbs the blocking member; single/2-master skip it) —
  via `endpoint status -w json` when `dbSize ≥ 128 MiB` AND free-fraction `≥ 0.45`;
  disarm NOSPACE only after a successful defrag. Compaction is left to etcd's own
  `auto-compaction` config.
  See `[[project_etcd_day2_maintenance]]`.

## Remaining Work

- [ ] Add `make test` and `make lint` targets to Makefile
- [ ] Add unit tests for config parsing edge cases
- [x] Add unit tests for certificate generation/signing concurrency (magnum client)
- [ ] Add golden tests for rendered files (cloud-config, kubeconfig, kubelet-config, etcd.conf)
- [ ] Add state backup before disruptive apply steps
- [ ] Add Pulumi state backup before apply steps
- [ ] Reduce binary size (K8s provider adds ~80MB)
- [ ] Implement dual-CA trust model for zero-downtime CA rotation (see caimprove.md)
- [ ] Make cluster-addon chart versions configurable (currently hardcoded in some modules)
