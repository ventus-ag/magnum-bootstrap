# Magnum Bootstrap

[![CI](https://github.com/ventus-ag/magnum-bootstrap/actions/workflows/ci.yaml/badge.svg?branch=main)](https://github.com/ventus-ag/magnum-bootstrap/actions/workflows/ci.yaml?query=branch%3Amain)
[![e2e-openstack](https://github.com/ventus-ag/magnum-bootstrap/actions/workflows/e2e-openstack.yaml/badge.svg?branch=main)](https://github.com/ventus-ag/magnum-bootstrap/actions/workflows/e2e-openstack.yaml?query=branch%3Amain)
[![k8s conformance (full)](https://img.shields.io/endpoint?url=https%3A%2F%2Fraw.githubusercontent.com%2Fventus-ag%2Fmagnum-bootstrap%2Fbadges%2Fconformance.json)](https://github.com/ventus-ag/magnum-bootstrap/actions/workflows/conformance.yaml?query=branch%3Amain)
[![release](https://img.shields.io/github/v/release/ventus-ag/magnum-bootstrap)](https://github.com/ventus-ag/magnum-bootstrap/releases/latest)

Kubernetes node reconciliation engine for OpenStack Magnum. Replaces legacy bash-based Heat scripts with a single Go binary that converges nodes to desired state using Pulumi for declarative tracking.

## Features

- **32 reconcile modules** covering full node lifecycle: create, upgrade, resize, CA rotation
- **Unified phase plan** — same phases for all operations; each module decides internally whether to act
- **Dependency-aware phase parallelism** — independent module phases run concurrently up to `--parallelism`
- **Parallel certificate signing** — cert modules generate keys/CSRs and call Magnum signing concurrently, then write files deterministically
- **Cluster-level addons** via Pulumi Kubernetes/Helm providers (Flannel, CoreDNS, OCCM, Cinder CSI, Manila CSI, metrics-server, autoscaler, auto-healer)
- **Mixed Pulumi model** — host phases use imperative reconciliation plus Pulumi component tracking; cluster addons are native Pulumi Kubernetes/Helm resources
- **Shared hostresource layer** — common host state shapes now live in reusable resource specs (`file`, `copy`, `line`, `download`, `systemd`, `sysctl`, `module-load`, `extract`, `mode`, `ownership`)
- **Provider-ready hostresource core** — core resources now expose observed state and drift reasons during registration, which is the first step toward a real host provider with native `Read`/diff behavior
- **In-repo real provider started** — `cmd/pulumi-resource-magnumhost` and `provider/hostplugin` now provide a real Pulumi provider binary for `File`, `Directory`, `Line`, `Export`, `Copy`, `Download`, `SystemdService`, `Mode`, `Ownership`, `Sysctl`, `ModuleLoad`, and `ExtractTar`
- **Integration path started** — `provider/hostsdk` is a handwritten Go SDK wrapper plus `Register...Spec(...)` bridge layer for the real provider, and the reconciler can source the provider binary either from `MAGNUM_HOST_PROVIDER_PATH` or by downloading `MAGNUM_HOST_PROVIDER_URL` into local Pulumi state
- **Release default** — tagged release builds of `bootstrap` now default to downloading `pulumi-resource-magnumhost` from the same GitHub release, so no provider env vars are required in the normal release path; `MAGNUM_USE_HOST_PROVIDER=false` disables that behavior if needed
- **Dependency model** — use `Parent(...)` for hierarchy, `DependsOn(...)` for real ordering, and explicit sibling dependencies where provider-backed resources must not race under Pulumi parallelism
- **Desired-state reconciliation** — idempotent, drift-detecting, change-driven restarts
- **Crash recovery** — stale Pulumi lock detection, PID verification, auto-cancel
- **Resilient refresh** — 2 retries, non-fatal on failure (K8s API may be down during rotation)
- **Real-time output** — colored Pulumi event streaming with 30s heartbeat
- **Heat-compatible** — result JSON with `deploy_status_code`/`deploy_stdout`/`deploy_stderr`
- **Self-contained** — auto-installs Pulumi CLI, no external dependencies
- **Periodic drift correction** — daily at midnight via systemd timer
- **Log rotation** — auto-trims log file at 100MB

## Quick Start

```bash
# Build
make build

# Preview changes (dry-run)
./dist/bootstrap preview --allow-partial --diff

# Apply changes
./dist/bootstrap up --allow-partial --diff

# Validate heat-params input
./dist/bootstrap validate-input

# Cancel a stuck local update/lock
./dist/bootstrap cancel

# Print last result
./dist/bootstrap print-last-result
```

## Commands

| Command | Description |
|---------|-------------|
| `preview` | Dry-run: show planned changes without applying |
| `up` | Apply changes to reconcile node state |
| `run-once` | Heat-triggered `up` invocation; refresh defaults to false |
| `run-periodic` | Timer-triggered `up` invocation; refresh defaults to true |
| `destroy` | Destroy Pulumi-managed resources and run module cleanup |
| `cancel` | Cancel the current Pulumi update for the local node stack |
| `validate-input` | Parse heat-params and print role/operation |
| `print-last-result` | Print last reconcile result JSON |

## Flags

```
--diff                 Show diff-oriented output
--allow-partial        Skip unimplemented modules, run only implemented ones
--refresh              Pulumi refresh provider-managed resources before preview/up (default: true except run-once)
--target STRING        Run only the specified phase (other phases register-only; Pulumi apply scoped via --target so nothing is pruned)
--parallelism INT      Maximum phase/resource operations to run in parallel (default: 10)
--debug                Enable Pulumi debug logging and verbose event output
--backend-url STRING   Override Pulumi backend URL
--heat-params-file     Override heat-params file path
```

`cancel` also supports:

```
--stack-name STRING    Override the Pulumi stack name to cancel
--backend-url STRING   Override Pulumi backend URL
--heat-params-file     Override heat-params file path
```

`destroy` also supports:

```
--backend-url STRING   Override Pulumi backend URL
--heat-params-file     Override heat-params file path
```

## Phase Catalog

### Master Phases

This is the catalog order. Actual execution follows module dependencies, so
independent phases can overlap.

prereq-validation → ca-rotation → container-runtime → client-tools →
master-certificates → cert-api-manager → etcd → kube-os-config →
admin-kubeconfig → stop-services → kube-master-config → storage → proxy-env →
services → start-services → health → cluster-rbac → cluster-cilium →
cluster-flannel → cluster-coredns → cluster-occm → cluster-cinder-csi →
cluster-manila-csi → cluster-metrics-server → cluster-dashboard →
cluster-auto-healer → cluster-autoscaler → cluster-gpu-operator →
cluster-health → zincati

### Worker Phases

This is the catalog order. Actual execution follows module dependencies, so
independent phases can overlap.

prereq-validation → ca-rotation → container-runtime → client-tools →
kube-os-config → worker-certificates → registry → admin-kubeconfig →
stop-services → kube-worker-config → storage → proxy-env → services →
start-services → health → zincati

All operations (create, upgrade, resize, CA rotation, periodic) use the same
unified phase list per role.  Each module internally decides whether to act.

## Runtime Contract

The launcher exports these environment variables (all have defaults):

| Variable | Default |
|----------|---------|
| `MAGNUM_RECONCILE_HEAT_PARAMS_FILE` | `/etc/sysconfig/heat-params` |
| `MAGNUM_RECONCILE_RESULT_FILE` | `/var/lib/magnum/reconciler-last-run.json` |
| `MAGNUM_RECONCILE_LOG_FILE` | `/var/log/magnum-reconcile.log` |
| `MAGNUM_RECONCILE_STATE_FILE` | `/var/lib/magnum/reconciler-state.json` |
| `MAGNUM_RECONCILE_RUN_STATE_FILE` | `/var/lib/magnum/reconciler-run.json` |
| `MAGNUM_PULUMI_BACKEND_DIR` | `/var/lib/magnum/pulumi` |
| `MAGNUM_PULUMI_BACKEND_URL` | `file:///var/lib/magnum/pulumi` |

## Node Labels

Labels the reconciler reads off Kubernetes nodes to change its behaviour.

| Label | Values | Read when | Effect |
|-------|--------|-----------|--------|
| `magnum.openstack.org/ca-rotation-hold` | `true` holds; absent, `false` or anything else releases | only while a CA rotation is active, and only on control-plane nodes | Parks the rotation at the end of cutover, keeping **old+new** trust live instead of narrowing to new-only |

### Holding a CA rotation

A CA rotation normally runs `prepare → cutover → finalize` in one pass, and
finalize drops the old CA and the old service-account signing key minutes after
cutover. Workloads that need a longer overlap — pods holding a stale mounted CA,
long-lived ServiceAccount tokens, external clients pinned to the old CA — can be
given one by holding the rotation:

```bash
# before triggering the rotation (any control-plane node)
kubectl label node <master> magnum.openstack.org/ca-rotation-hold=true

# ... rotate as usual; the cluster parks after cutover and keeps old+new trust

# when the stragglers have moved over, release it
kubectl label node <master> magnum.openstack.org/ca-rotation-hold-
```

While parked, `ca.crt` holds the new+old CA bundle and `service_account.key`
holds the new+old verification keys; signing has already switched to the new
material. Nothing else about the cluster is in a half-applied state — every node
has cleared the cutover barrier before the hold takes effect.

Releasing the label needs no further action: `ca-rotation` runs on every
reconcile, so the nightly `magnum-reconcile.timer` picks the change up and
finalizes on its own. To finalize immediately, run `bootstrap run-once` (or
`systemctl start magnum-reconcile.service`) on each node.

Notes:

- The label is checked on **any** control-plane node, not a specific one, so a
  hold survives master-0 being replaced by the auto-healer or a resize.
- A worker carrying the label has no effect — withdrawing trust is a
  control-plane decision.
- If the node list cannot be read, the rotation is treated as **held**. Failing
  the other way would withdraw trust against your stated intent on a transient
  API error, and that cannot be undone.
- Rotating again while held accumulates trust, capped at **3 generations**
  (current + 2 previous) for both the CA bundle and the SA verify keys. Evicted
  service-account keys are recorded in
  `/var/lib/magnum/ca-rotation/retired-sa-keys` so they are never re-adopted.
- A hold **never expires and raises no warning**. It is honoured until you
  remove the label — which also means a forgotten label leaves the old CA and
  old signing key trusted indefinitely.

## Cluster Labels: Component Configuration

Magnum cluster labels (`openstack coe cluster update <c> --labels ...`, or the
UI settings switches) re-run the reconciler on the nodes whose input changed —
no master roll. The values survive every later resize, node_count change,
flavor/metadata update and CA rotation.

| Label | Effect |
|-------|--------|
| `kubeapi_options`, `kubecontroller_options`, `kubescheduler_options`, `kubelet_options`, `kubeproxy_options` | Extra component args. Removing the label clears them. |
| `kube_file_<name>` | Any content, written to `/etc/kubernetes/files/<name>` (mode 0600) on every node; reference it from the options, e.g. `kubeapi_options=--oidc-ca-file=/etc/kubernetes/files/oidc_ca` + `kube_file_oidc_ca=<PEM>`. `<name>`: `[A-Za-z0-9_-]{1,64}`; 64 KiB total. |
| `kube_scheduler_scoring_strategy` | `MostAllocated` (bin-packing: also disables NodeResourcesBalancedAllocation scoring and weights NodeResourcesFit 5) or `LeastAllocated`; empty = scheduler default. |
| `cinder_csi_default_storage_class` | Which Cinder StorageClass is default: `auto` (default — only if no other class is default), `delete`, `retain`, `none`. |

An option that names a file missing on the node (`--*-file`, `--*-path`,
`--*-config`, `--config`, `--kubeconfig`) fails the reconcile before anything is
written, so the running args stay. Cinder's `csi-cinder-sc-delete` /
`csi-cinder-sc-retain` StorageClasses are never deleted by the reconciler
(Helm `resource-policy: keep` + every recovery uninstall restores them).
Switching `cinder_csi_enabled` / `cloud_provider_enabled` off is not applied
while Cinder PersistentVolumes / LoadBalancer Services still depend on them.

### Cinder volume attach limit

Each volume Nova hot-attaches as virtio-blk takes one PCI slot (i440fx) or
PCIe root port (q35); the 25th attach on a stock node fails as
`No more available PCI slots`, which cinder-csi only reports as an attach
timeout. The scheduler respects the limit the node plugin advertises in
`CSINode.spec.drivers[].allocatable.count`:

- **Chart ≥ 2.33 (Kubernetes ≥ 1.33)** — `kube-os-config` probes the node
  (root disk bus, used slots/ports, CSI volumes already attached) and writes
  `/etc/kubernetes/cinder-csi/node.conf`; the node plugin reads it as a second
  `--cloud-config`. virtio-blk nodes get their free slots (24 with the
  containerd volume, 25 without); nodes whose root is not virtio-blk attach on
  virtio-scsi and get 64. While the node's CSINode does not publish its value,
  each reconcile restarts the local node plugin (kubelet reads it only at
  plugin registration).
- **Older charts / unknown topology** — the chart secret's
  `[BlockStorage] node-volume-attach-limit` fallback applies (24, 23 with an
  etcd volume); on charts < 2.33 master-0 restarts the stale node plugins on
  the reconcile after the secret carries it. This single value does not see
  per-node extras (GPU passthrough, extra NICs), which cost one slot each.

## Network driver

`NETWORK_DRIVER` selects the CNI master-0 installs: `flannel` (default) or
`cilium` (Kubernetes ≥ 1.30; chart 1.18 for 1.30–1.31, 1.19 for 1.32–1.33,
1.20 from 1.34). Node setup is the same for both: CNI plugins and kernel
modules only. Cilium runs in VXLAN tunnel mode with `ipam.mode=kubernetes`, so
it keeps the per-node pod ranges of the flannel address plan, and kube-proxy
stays.

Changing a flannel cluster to `cilium` is one disruptive reconcile of master-0:

1. `cluster-cilium` checks that flannel runs its `vxlan` backend, that every
   node runs Linux ≥ 5.10, that the chart repository answers and that the
   registry serves the agent and operator images (asked over https and
   directly, without a proxy; the probe follows no redirect off https and
   dials no loopback or link-local address). A cluster that fails a check
   stays on flannel untouched: the run
   goes on, carries the reason as a warning (`reconciler-last-run.json`, the
   log) and every later master-0 run, the nightly one included, tries again.
   `preview` runs the same checks and plans what `up` would do.
2. master-0 commits: it writes `/var/lib/magnum/network-driver`
   (`cilium <generation>`), records the switch in the `magnum-cni-migration`
   ConfigMap, then deletes the flannel DaemonSet. From the commitment on it
   leaves Cilium only for a `NETWORK_DRIVER_GENERATION` newer than the one it
   committed (Heat re-applies a master's older definition while it rolls the
   other masters) and finishes the switch on its next run if this one dies.
3. The Cilium release is installed. An init container of each agent deletes
   `cni0` and `flannel.1` on its node, which frees the VXLAN port. It acts
   only while `flannel.1` is there, so a `cni0` bridge made later by another
   CNI plugin is left alone. An agent does not start over a `flannel.1` that
   could not be deleted.
4. `cluster-cleanup-deprecated` restarts the pods flannel had wired, node by
   node as each agent becomes ready, deletes through that agent a `cni0` a
   pod started in between brought back, and removes the ConfigMap once every
   node is done. It waits for the agents until 10 minutes after the switch,
   or after the Cilium install when that came later; a later run sweeps what
   is ready by then without waiting. A node that is down, or a
   run that dies in between, leaves the ConfigMap: the next reconcile resumes
   from it. If no agent at all is ready by then the cluster has no pod
   network, and the run fails.

Pods lose connectivity between steps 3 and 4. flannel's iptables chains stay
until the node reboots; nothing references them. With `CONTAINER_INFRA_PREFIX`
set the images are pulled as `<prefix>cilium`, `<prefix>operator-generic` and
`<prefix>cilium-envoy` with the chart's tags; a mirror that lacks the first two
refuses the switch in step 1.

### Back to flannel

The fork stamps the `network_driver_generation` label whenever the driver
changes, so setting `network_driver` back to `flannel` reaches master-0 as a
newer generation. That is again one disruptive reconcile of master-0:

1. `cluster-cilium` checks that the flannel chart repository answers and that
   the flannel images are served. A cluster that fails stays on Cilium, with a
   warning, and every later run tries again.
2. It records the switch in the ConfigMap (`from=cilium`), commits
   `flannel <generation>`, deletes the Cilium operator (it would taint every
   node whose agent goes with `node.cilium.io/agent-not-ready`, and nothing
   lifts that taint afterwards), the `cilium` and `cilium-envoy` DaemonSets,
   removes that taint where it is, and starts the `magnum-cilium-retire`
   DaemonSet in `kube-system` (the agent image, host network, privileged).
   Its init container waits for the agent to stop, then deletes on its node the
   Cilium CNI configuration, the `lxc*`, `cilium_host` and `cilium_vxlan`
   devices, the BPF programs (tcx links on the node's own NIC too), the
   policy-routing rules and the `CILIUM_*` iptables chains, whose MASQUERADE
   rule would otherwise rewrite flannel's pod-to-pod traffic. master-0 waits
   up to 3 minutes for every node whose kubelet reports to be cleared.
3. The flannel release is installed; Pulumi uninstalls the Cilium release at
   the end of the run. Cilium's CRDs stay.
4. `cluster-cleanup-deprecated` restarts, on each node whose retire pod and
   flannel pod are ready, the pods made before the node was cleared, then
   deletes the retire DaemonSet and the ConfigMap. Its wait and its failure
   when no flannel pod is ready mirror step 4 above.

Flannel enforces no NetworkPolicy: policies stay in the API and stop
applying. A run whose return fails keeps flannel out, so it never runs next to
Cilium agents nobody stopped; a switch to Cilium while a return is unfinished
deletes the retire DaemonSet first.

## Runtime and GPU Operator updates

Normal bootstrap runs apply the current runtime configuration and version map
to both existing and new nodes, and update GPU Operator through its Helm
release. No separate migration workflow or Magnum parameters are required.

A containerd binary or configuration change requests restarts of containerd
and kubelet so kubelet reads the effective runtime cgroup driver again. Existing
NVIDIA runtime drop-ins use that same driver while retaining their other
settings. Unchanged runtime settings do not request another restart. GPU
Operator updates can roll out new driver and toolkit versions.

## Architecture

```
heat-params (desired state)
    ↓
config.Load() → typed Config (100+ fields)
    ↓
plan.Build() → ordered phase list
    ↓
reconcile.Run() → Pulumi Automation API
    ↓
┌─ Dependency DAG:
│   ready mod.Run() phases execute in parallel up to --parallelism
│   completed phases call mod.Register() on the main goroutine
│   dependencies release downstream phases
└─
    ↓
result.Write() → Heat-compatible JSON
```

Key design:
- **RestartTracker** — config modules signal which services need restart; services module only restarts what changed
- **Drift detection** — `--refresh` syncs Pulumi state for provider-managed resources; host-level drift is detected by each module's own checks and by the services module
- **Pulumi model** — host phases register custom component resources and do imperative convergence in `Run()`; cluster addons are native Pulumi Kubernetes/Helm resources
- **Migration status** — `proxy-env`, `zincati`, `kube-os-config`, `container-runtime`, `client-tools`, `admin-kubeconfig`, `storage`, `docker-registry`, and `cert-api-manager` are partially migrated to the shared `hostresource` layer; master/worker modules now also register kubelet files, kubeconfigs, unit files, Calico/Docker config tails, and kubecommon sysctl/flannel resources through shared host resources
- **Provider bridge status** — all current hostresource-backed `Register()` callsites now go through the provider bridge, so enabling the host provider moves those modules onto real provider-backed resources without more module rewrites
- **Hybrid boundary** — `Register()` is now provider-ready across the hostresource-backed path, but `Run()` and operational workflow phases still remain intentionally imperative where they model runtime orchestration rather than durable resource state
- **Etcd/cert migration status** — `etcd-config` now routes low-risk file state through shared resources (dir/line/file/download) while join/rejoin/mount orchestration remains imperative; `cert-api-manager`, `master-certificates`, and `worker-certificates` now use shared resources for cert file state, and `master-certificates` also routes etcd cert copy plus ownership/permission state through shared resources while signing and user/group flows remain imperative
- **Service migration status** — `services`, `start-services`, and parts of `stop-services` now use shared systemd/file resources for reusable service state, while tiered startup, readiness checks, drain/uncordon, and podman cleanup remain imperative
- **Migration** — `patchForce` annotation adopts existing K8s resources; Helm releases auto-adopted from bash
- **Idempotent** — second run with same config = zero changes
- **Error handling** — critical ops (cert copy, config write) fail hard; expected failures (useradd, etcd quorum) log and continue
- **CA rotation** — staged certs, verified before swap, rotation ID tracking prevents re-runs on periodic timer

## Layout

```
cmd/bootstrap/          CLI entrypoint
internal/
  app/                  Cobra commands, run orchestration
  config/               heat-params parser, Config types, ResolveNodeIP
  display/              Colored terminal output, Pulumi event streaming
  host/                 Idempotent file/command primitives (EnsureFile, Run, etc.)
  hostresource/         Shared host resource specs bridging imperative ops to Pulumi state
  journal/              Run state tracking, crash recovery
  logging/              Structured logger with auto-trim at 100MB
  magnum/               Keystone auth, Magnum CA fetch, parallel CSR signing
  module/               32 reconcile modules (see CLAUDE.md for details)
    kubecommon/          Shared: CNI plugins, sysctl, kubeconfig builders, kubelet config
  moduleapi/            Module interface, RestartTracker, HeatParamsComponent
  paths/                Runtime path resolution from environment
  plan/                 Unified phase catalog for master/worker plans
  pulumi/               Pulumi program builder, RunAccumulator, parallel phase scheduler
  reconcile/            Main orchestration, parallelism, error handling
  result/               Result JSON, Heat signal text
  state/                Reconciler state persistence
```

## License

Proprietary — Ventus AG
