<div align="center">
  <img src="docs/logo.png" alt="KangalPatch Logo" width="250"/>

  <h1>KangalPatch</h1>

  <p><strong>A Kubernetes operator for safe, rolling upgrades of Talos Linux clusters.</strong></p>

  <p>
    <a href="LICENSE">MIT License</a> ·
    <a href="#quick-start">Quick Start</a> ·
    <a href="#configuration-reference">Configuration Reference</a> ·
    <a href="#troubleshooting">Troubleshooting</a>
  </p>
</div>

---

## Table of Contents

- [Overview](#overview)
- [Features](#features)
- [Concepts](#concepts)
- [Quick Start](#quick-start)
- [Usage](#usage)
- [Operations Guide](#operations-guide)
- [Configuration Reference](#configuration-reference)
- [Examples](#examples)
- [Troubleshooting](#troubleshooting)
- [Uninstalling](#uninstalling)
- [Development](#development)
- [Contributing](#contributing)
- [License](#license)

## Overview

KangalPatch automates rolling upgrades of Talos Linux nodes and the Kubernetes components running
on them. For every node it handles draining, the OS upgrade, the reboot and the readiness checks,
while respecting PodDisruptionBudgets and the failure thresholds you configure.

You describe the desired state in a `PatchPlan`; the operator works out which nodes are affected,
runs preflight checks, and rolls the change out group by group.

## Features

- **Rolling Talos OS upgrades** with per-group concurrency limits
- **Kubernetes version upgrades** (kubelet, control plane static pods, kube-proxy) without reboots
- **Rollout groups and ordering** to patch databases, GPU nodes, workers and control plane in the order you choose
- **Safe draining** with PodDisruptionBudget enforcement
- **Preflight checks** that block a rollout before any node is touched
- **Health gate** before drain and after reboot: Node and Talos ready, etcd membership complete, control plane one at a time
- **Custom health checks** in CEL that hold the rollout until anything in the cluster is healthy
- **Volume detach wait** after drain, so no PersistentVolume is still attached when a node reboots
- **Image pre-pull** of the installer image before any node is cordoned
- **Karpenter nodes on AWS** replaced from a freshly published Talos AMI, one by one, under the same rollout rules
- **Pre and post hooks** that run your Jobs around the rollout, around each group and around each node (backups, pausing CI, muting monitoring for one host)
- **Failure budgets** that halt or pause the rollout when a threshold is reached
- **Maintenance windows** with date exclusions
- **Auto-update** that follows upstream Talos releases, with a minimum release age, optionally approved in Slack
- **Pause, resume and cancel** for manual intervention
- **Live status tracking** per plan, group and node
- **Automatic cleanup** of finished `PatchJobs` after a retention period

## Concepts

| Resource | Scope | Description |
|----------|-------|-------------|
| `PatchPlan` | Cluster | Declares the target versions, node selection, rollout order, safety settings and schedule. This is the only resource you create. |
| `PatchJob` | Cluster | Created by the operator, one per node. Tracks that node through its upgrade. |

A `PatchPlan` is the rollout definition and its orchestration state. It creates a `PatchJob` for each
node it schedules, and each `PatchJob` moves that single node through the upgrade state machine.

```
PatchPlan
  +-- PatchJob / node-1
  +-- PatchJob / node-2
  +-- PatchJob / node-3
  +-- PatchJob / node-4
```

### How it works

1. The operator selects the nodes named by `nodeSelector` and assigns each to the first matching
   group in `strategy.order`.
2. Preflight checks run once. Nothing is scheduled until they all pass.
3. The installer image is pre-pulled onto the nodes.
4. For each node: cordon and drain → wait for volumes to detach → Talos upgrade → reboot → verify
   (and, if requested, patch the Kubernetes components and validate them).
5. Per-group concurrency, timing and failure settings are enforced throughout.
6. If failures exceed the threshold, the plan halts or pauses according to `failurePolicy`.

#### PatchPlan phases

| Phase | Meaning |
|-------|---------|
| `Pending` | Created, waiting to start |
| `Preflighting` | Running preflight checks |
| `PrePulling` | Pulling the installer image onto the nodes, see [Image pre-pull](#image-pre-pull) |
| `PreHooks` | Running the plan's pre hooks, see [Hooks](#hooks) |
| `InProgress` | Nodes are being patched |
| `Paused` | Paused by `spec.paused` or by the `Pause` failure policy |
| `Cancelled` | Scheduling stopped by `spec.cancelled`. Not requeued; setting `cancelled` back to `false` resumes the plan |
| `Completed` | All nodes processed |
| `Failed` | Either preflight failed (not terminal: retried every minute, recovers once fixed) or the `Halt` failure threshold was reached (terminal) |
| `Watching` | Auto-update template that spawns child plans |

#### PatchJob phases

`HealthGate` → (`PreNodeHooks`) → `Pending` → `Draining` → (`WaitingForVolumeDetach`) → `Upgrading` → `Rebooting` → `PostRebootHealth` → `UpgradingKubernetes` → `ValidatingKubernetes` → (`PostNodeHooks`) → `Completed` (or `Failed`).
Kubernetes phases only apply when `target.kubernetesVersion` is set; a Kubernetes-only upgrade
starts at `PreNodeHooks` or `UpgradingKubernetes`. See [Health gate](#health-gate) for the two
health phases, [Volume detach](#volume-detach) for `WaitingForVolumeDetach`, which only appears
when the drained node still has volumes attached, and [Hooks](#hooks) for `PreNodeHooks` and
`PostNodeHooks`, which only appear when the plan has `preNode` or `postNode` hooks.
Nodes of a Karpenter group are replaced instead: `HealthGate` → (`PreNodeHooks`) → `Releasing` →
`WaitingForReplacement` → (`PostNodeHooks`) → `Completed`, see [Karpenter nodes](#karpenter-nodes).

## Quick Start

### Prerequisites

- A Kubernetes cluster running Talos Linux
- `kubectl` configured for the cluster
- Helm 3.x (for Helm installation)
- Client credentials for the Talos API (CA certificate, client certificate and key)

### Install with Helm

```bash
helm install kangal-patch oci://ghcr.io/uozalp/helm/kangal-patch \
  --version 0.4.0 \
  --namespace kangal-patch \
  --create-namespace
```

Chart settings (replicas, resources, leader election, RBAC) are documented in
[helm/kangal-patch/values.yaml](helm/kangal-patch/values.yaml). Two replicas with leader election are the default.

The chart installs the CRDs from its `crds/` directory on first install. Helm never upgrades or deletes them, so on
chart upgrades apply the CRDs from the GitHub Release (or `kubectl apply -k config/crd`) first.

### Install with kubectl

```bash
# CRDs
kubectl apply -k config/crd

# RBAC and operator
kubectl apply -k config/manager
```

### Verify the installation

```bash
kubectl -n kangal-patch get pods
kubectl get crd patchplans.kangalpatch.ozalp.dk patchjobs.kangalpatch.ozalp.dk
```

## Usage

### 1. Provide Talos credentials

Pick one source. A plan without `talosConfig.secretRef` uses the in-cluster one.

#### In-cluster (Talos API access from Kubernetes)

Talos can issue credentials to a namespace through a `talos.dev` `ServiceAccount`, so no Secret has
to be created by hand. Control plane nodes must allow the operator namespace and the role
(this needs `machine.features.rbac: true`):

```yaml
# Talos v1.14 and above
apiVersion: v1alpha1
kind: KubeTalosAPIAccessConfig
allowedRoles:
  - os:admin
allowedKubernetesNamespaces:
  - kangal-patch
```

```yaml
# Talos before v1.14: machine config patch
machine:
  features:
    rbac: true
    kubernetesTalosAPIAccess:
      enabled: true
      allowedRoles:
        - os:admin
      allowedKubernetesNamespaces:
        - kangal-patch
```

```bash
# Apply to every existing control plane node (patch.yaml holds the machine config patch above)
talosctl -n <cp1>,<cp2>,<cp3> patch machineconfig --patch @patch.yaml
```

Then let the Helm chart request the credential. Talos creates the Secret `kangal-patch-talos` with a
talosconfig under the key `config`:

```bash
helm upgrade --install kangal-patch ./helm/kangal-patch -n kangal-patch --set talos.serviceAccount.create=true
```

Without Helm, apply [config/samples/talos-serviceaccount.yaml](config/samples/talos-serviceaccount.yaml)
in the operator namespace instead. The role must be `os:admin`: tested on Talos v1.14, `os:operator` and `os:reader` are denied the
Talos upgrade call and reading the machine config (needed to patch Kubernetes components), and
`os:operator` can only read nodes and pull images. Preflight fails with `TalosPermissionDenied` when
the role is too weak.

#### Secret created by hand

The operator reads the Talos API credentials from a Secret in the operator namespace. Each key
holds the PEM value, either raw (as stored by `kubectl create secret generic --from-file`) or
**base64-encoded** (the encoding used in a `talosconfig` file, so the values can be copied from it).

```bash
CA_CERT=$(base64 -w0 < /path/to/ca.crt)
CLIENT_CERT=$(base64 -w0 < /path/to/client.crt)
CLIENT_KEY=$(base64 -w0 < /path/to/client.key)

kubectl create secret generic talos-credentials \
  --namespace kangal-patch \
  --from-literal=ca.crt="$CA_CERT" \
  --from-literal=tls.crt="$CLIENT_CERT" \
  --from-literal=tls.key="$CLIENT_KEY"
```

A manifest example is available in [config/samples/talos-secret-example.yaml](config/samples/talos-secret-example.yaml).

> [!WARNING]
> These credentials grant full administrative access to the Talos API. Restrict access to the
> Secret with RBAC and consider an external secret manager.

Reference it from the plan with `talosConfig.secretRef`. A Secret holding a talosconfig under the key
`config` (like the in-cluster one) is accepted there too.

#### Endpoints

List several control plane endpoints in `talosConfig.endpoints` so rebooting one does not break the
run; the Talos client fails over between them. If `endpoints` is omitted, the ones in the Secret's
talosconfig are used; for the in-cluster credential that is the `talos.default` Service, which Talos
keeps pointed at all control plane nodes, so no `endpoints` are needed there. Preflight warns about a single endpoint and, if the client certificate expires
within `talosConfig.certExpiryWarningDays` (default 14, `0` disables), about that too. The in-cluster
credential is exempt: Talos issues it for 6 hours and reissues it when less than an hour is left, and
the operator reads the Secret on every connection.

### 2. Create a PatchPlan

```yaml
apiVersion: kangalpatch.ozalp.dk/v1alpha1
kind: PatchPlan
metadata:
  name: simple-upgrade
spec:
  target:
    talosVersion: v1.11.6
    source: factory
    installer: nocloud

  # Control plane first, then workers (this is the default order)
  strategy:
    order: [controlPlane, workers]

  # How many nodes of a group are patched at once
  groups:
    controlPlane:
      concurrency: 1
    workers:
      concurrency: 1

  # Timing
  delayBetweenNodes: 300s

  # Safety
  respectPDBs: true
  drainTimeout: 5m
  rebootTimeout: 10m
  failurePolicy:
    type: Halt
    maxFailures: 1

  # Talos API
  talosConfig:
    endpoints:
      - 10.0.0.10:50000
    secretRef:
      name: talos-credentials
      namespace: kangal-patch
```

```bash
kubectl apply -f patchplan.yaml
```

#### Talos installer source

`target.source` controls how the installer image is resolved.

| `source` | Installer image | Use for |
|----------|-----------------|---------|
| `factory` | `factory.talos.dev/{installer}-installer[-secureboot]/{schematicID}:{talosVersion}` | Recommended. Required for Talos 1.14 and later. Supports schematics and secure boot |
| `ghcr` (default) | `ghcr.io/siderolabs/installer:{talosVersion}` | Legacy: Talos releases before 1.14 that do not need a custom schematic |

> [!NOTE]
> Since Talos 1.14.0 the default installer image is served by Image Factory and
> `ghcr.io/siderolabs/installer` is no longer published with releases. `ghcr` is retained for older
> Talos versions; for Talos 1.14 and later set `source: factory`. The preflight registry check fails
> a plan whose installer image does not exist.

With `source: factory`, `installer` is required (`aws`, `azure`, `nocloud`, ...).

**Without `schematicID`: keep each node's schematic.** The operator detects the schematic each node
is currently running and uses it for that node's installer image, so a version upgrade does not
lose the node's system extensions or kernel arguments.

```yaml
spec:
  target:
    talosVersion: v1.12.1
    source: factory
    installer: nocloud
```

**With `schematicID`: set the target schematic.** The given schematic is used for every node. This
can intentionally change the extensions and customization of the Talos image.

```yaml
spec:
  target:
    talosVersion: v1.12.1
    source: factory
    installer: aws
    schematicID: 376567988ad370138ad8b2698212367b8edcb69b5fd68c80be1f2ec7d603b4ba
    secureBoot: true                  # adds the -secureboot suffix
  groups:
    workers:
      concurrency: 2
  talosConfig:
    endpoints:
      - 10.0.0.10:50000
    secretRef:
      name: talos-credentials
      namespace: kangal-patch
```

### 3. Monitor progress

```console
$ kubectl get patchplan -w
NAME             PHASE       TALOSTARGET   K8STARGET   TOTAL   RUNNING   COMPLETED   FAILED   AGE
simple-upgrade   Completed   v1.11.6                   6       0         6           0        79m

$ kubectl get patchjob
$ kubectl get patchplan simple-upgrade -o jsonpath='{.status}' | jq
{
  "completedNodes": 6,
  "completionTime": "2025-12-28T20:54:03Z",
  "failedNodes": 0,
  "lastNodeScheduledAt": "2025-12-28T20:54:03Z",
  "message": "all nodes processed",
  "phase": "Completed",
  "startTime": "2025-12-28T19:32:29Z",
  "targetTalosVersion": "v1.11.6",
  "totalNodes": 6
}
```

### 4. Pause, resume and cancel

Pause and resume:

```bash
kubectl patch patchplan simple-upgrade --type merge -p '{"spec":{"paused":true}}'
kubectl patch patchplan simple-upgrade --type merge -p '{"spec":{"paused":false}}'
```

Cancel:

```bash
kubectl patch patchplan simple-upgrade --type merge -p '{"spec":{"cancelled":true}}'
```

A cancelled plan moves to the `Cancelled` phase and the controller stops scheduling new nodes.
Unlike pause, the plan is not requeued, and `PatchJobs` already in progress are not interrupted and
run to completion. Cancelling is not enforced as irreversible: setting `cancelled` back to `false`
resumes scheduling. To stop for good, delete the plan.

## Operations Guide

### Maintenance windows

Restrict patching to specific time windows and exclude certain dates:

```yaml
spec:
  maintenance:
    timeZone: Europe/Copenhagen  # IANA zone name, DST-aware (default: UTC)
    excludeDates:             # holidays, blackout periods (YYYY-MM-DD)
      - "2026-12-24"
      - "2026-12-25"
      - "2026-12-31"

    windows:                  # when patching is allowed (in timeZone)
      - days: ["Monday", "Friday"]
        startTime: "01:00"
        endTime: "05:00"

      - days: ["Wed"]
        startTime: "22:00"
        endTime: "02:00"      # spans midnight

      - startTime: "03:00"    # every day
        endTime: "04:00"
```

- Times and dates are evaluated in `timeZone`, an IANA name such as `Europe/Copenhagen` or `America/New_York`. Omit it for UTC. An unknown zone blocks patching and is reported in the status message.
- Daylight saving is followed automatically. A start or end time that does not exist on the spring-forward day (e.g. `02:30` when clocks jump from 02:00 to 03:00) is shifted forward by the gap; on the fall-back day a window covering the repeated hour stays open through both occurrences.
- Day names accept full names or 3-letter abbreviations, case-insensitive.
- Omit `days` or use `["Any"]` to match every day.
- Windows may span midnight.
- Patching pauses outside the windows and on excluded dates.

### Rollout groups, strategy and concurrency

A group is a logical **rollout group**: a named label selector that decides when its nodes are
patched. It is not a Kubernetes node group or node pool, and exists only inside the `PatchPlan`.

`nodeSelector` defines the complete population of a plan. `groups` are label filters over that
population and never add nodes; they may overlap. `strategy.order` lists the groups from first to
last and resolves overlaps: **the first listed group a node matches schedules it, and a node is
patched at most once per plan**. Groups that are not listed in `strategy.order` do not take part in
the rollout. `workers` (non-control-plane nodes) and `controlPlane` are built in and need not be
declared.

```yaml
spec:
  nodeSelector:
    matchLabels:
      environment: production
  groups:
    database:
      selector:
        matchLabels: {workload: database}
      concurrency: 1
    kafka:
      selector:
        matchLabels: {workload: kafka}
      concurrency: 1
    gpu:
      selector:
        matchLabels: {accelerator: nvidia}
      concurrency: 2
    workers:        # built in, declared only to set its concurrency
      concurrency: 3
  strategy:
    order: [database, kafka, gpu, workers, controlPlane]
  failurePolicy:
    type: Halt
    maxFailures: 1
  retention:
    history: 4320h
```

- Groups run strictly in `strategy.order`: a group starts once every earlier group has finished.
  Without `strategy.order` the order is `[controlPlane, workers]`.
- Selected nodes that no listed group claims are not patched. Omit `workers` (or `controlPlane`) to
  leave those nodes alone.
- `concurrency` is per group and enforced with Leases. Every active `PatchJob` holds one Lease in
  the operator namespace, labelled `kangalpatch.ozalp.dk/patchplan` and `kangalpatch.ozalp.dk/group`,
  from creation until the job is `Completed` or `Failed`. The live concurrency of a group is its
  number of Leases:
  ```bash
  kubectl -n kangal-patch get lease \
    -l kangalpatch.ozalp.dk/patchplan=<plan>,kangalpatch.ozalp.dk/group=<group>
  ```
- `delayBetweenNodes` is the minimum time between two scheduling rounds; a round fills all free
  slots of the current group.
- `failurePolicy` is independent of concurrency and triggers once `maxFailures` (default `1`) nodes
  have failed.
  - `Halt` (default) marks the plan `Failed`.
  - `Pause` sets `spec.paused: true` so you can inspect the failed `PatchJobs`, delete one to have
    its node retried, then set `paused: false` to resume. Resuming accepts the failures seen so far
    (`status.failuresAcknowledged`); the plan pauses again after `maxFailures` further failures.
  - Running nodes are never interrupted.
- `retention.history` (default `4320h`, 180 days): once the plan has completed, failed or been cancelled, its
  finished `PatchJobs` are removed after this time, provided none is still running. The plan is
  frozen afterwards (`status.historyPurged`); create a new `PatchPlan` to roll out again. To keep
  history effectively forever, set a very long duration such as `876000h` (100 years).
- Status reports `totalNodes`, `pendingNodes`, `runningNodes`, `completedNodes`, `failedNodes` and a
  `status.groups` breakdown in schedule order.
- A plan only patches nodes that existed when its preflight passed (`status.nodeCutoffTime`): nodes
  created later skipped preflight and hooks that may already have run, so they are never adopted and
  not counted, even while the plan is still rolling out. Deleting a failed `PatchJob` still retries
  that node. To cover nodes that joined later, create a new plan or use [auto-update](#auto-update),
  which catches them up. A node that existed before and is relabelled into the selector is not new.
- A node never has more than one unfinished `PatchJob` across all plans: a plan skips a node another
  plan is patching (Warning Event `NodeBusy`) and moves on to its next node.

### Preflight checks

Before the first `PatchJob` of a plan is created, the controller runs these checks once (phase
`Preflighting`) and schedules nothing until all pass:

- The node selection resolves to at least one node, and `strategy.order` is valid and claims at least one of them.
- When `target.kubernetesVersion` is set, `strategy.order` schedules every control plane node before any worker (the order is never changed for you).
- No other `InProgress` or `Paused` PatchPlan targets any of the same nodes (auto-update templates are ignored).
- The Kubernetes API reports ready (`/readyz`).
- The Talos credentials work against the configured endpoints and have the `os:admin` role (checked with an empty dry-run `ApplyConfiguration`, which changes nothing), and every selected node answers on the Talos API.
- The Talos installer image exists in the registry for nodes that still need the upgrade.
- Every hook runs in an allowed [hook namespace](#hook-namespaces) and sets no `env` name starting with `KANGAL_` (`ReservedHookEnv`).
- The Talos/Kubernetes support matrix accepts the combination every node ends up with (the target
  versions, or the version a node keeps if only the other one changes). The current combination is reported.

The resulting rollout plan (nodes and concurrency per group) is part of the `PreflightPassed`
condition message.

On failure the plan moves to `Failed`, the `PreflightPassed` condition carries the reason and
message, and the checks are retried every minute, so fixing the cause (for example a Secret)
recovers the plan without recreating it. There is no retry limit: a plan with a permanent
problem stays `Failed` and keeps retrying until you fix it, cancel it or delete it. Checks are
not repeated once `PatchJobs` exist.

```bash
kubectl get patchplan simple-upgrade -o jsonpath='{.status.conditions}' | jq
```

### Health checks

Health checks gate the rollout on anything in the cluster: a database operator, storage, ingress,
GitOps objects. Before each scheduling round the plan-wide `healthChecks` and those of the group
about to be scheduled are evaluated; no node is started until all of them pass. They are also
evaluated after each node's reboot, in the [health gate](#health-gate).

```yaml
spec:
  healthChecks:                  # plan-wide
    - description: postgres healthy
      apiVersion: postgresql.cnpg.io/v1
      kind: Cluster
      namespace: databases
      name: main-db
      expr: "has(status.phase) && status.phase == 'Cluster in healthy state'"
      stableFor: 2m
  groups:
    workers:
      healthChecks:              # only while scheduling workers
        - description: critical deployments rolled out
          apiVersion: apps/v1
          kind: Deployment
          namespace: production
          labelSelector: {matchLabels: {tier: critical}}
          expr: "status.readyReplicas == spec.replicas"
      healthGate:
        timeout: 30m             # how long workers may wait for their checks
```

- Set exactly one of `name` (a single object) or `labelSelector` (all matching objects must pass and
  at least one must exist). Omit `namespace` for cluster-scoped kinds or to select across namespaces.
- `expr` is [CEL](https://cel.dev) returning a bool. The variables `metadata`, `spec` and `status`
  hold those fields of the object (an empty map when missing, so `has(status.x)` works) and
  `object` holds the whole object.
- Expressions are compiled in preflight; a compile error fails the plan with reason `InvalidHealthCheck`.
- An object that is missing, an API error or an evaluation error (such as a missing field) counts
  as failing, never as passing.
- `stableFor` requires the check to pass continuously for that long.
- `skipAfterPreHooks` stops evaluating the check once a pre hook has started, see [Hooks](#hooks).
- A failing check holds the run: the message starts with `HealthChecking:` and the checks are
  re-evaluated with backoff from 15s up to 5m. Each time checks keep failing longer than the
  group's [`healthGate.timeout`](#health-gate) (default `10m`), it counts as one failure towards
  `failurePolicy.maxFailures` (`status.healthCheckFailures`) and the wait starts over. The plan
  message reports these as "health check timeout(s)", separate from failed nodes.
- Results are in `status.healthChecks`; Events `HealthChecksFailed` and `HealthChecksPassed` are
  recorded in the `default` namespace.
- The operator needs `get` and `list` on every kind you check. Add them with the Helm value
  `rbac.extraRules` (or a ClusterRole bound to the operator's ServiceAccount):

```yaml
rbac:
  extraRules:
    - apiGroups: ["postgresql.cnpg.io"]
      resources: ["clusters"]
      verbs: ["get", "list"]
```

### Health gate

Every node that gets a Talos upgrade passes a built-in health gate twice: in phase `HealthGate`
before it is drained, and in phase `PostRebootHealth` after it rebooted and was uncordoned. The
gate requires:

- The node is `Ready`, and every control plane node in the cluster is `Ready`.
- Talos reports the node in stage `running` and ready.
- For control plane nodes: etcd answers on every control plane node with a known leader, no errors
  and no learners, and has exactly one voting member per control plane node.
- After the reboot only: the plan's and the node's group [health checks](#health-checks) pass
  (`stableFor` is applied by the scheduler before the next node, not here).

While the gate fails the job waits, re-checking every 30s and backing off to 5m. Its message, and
the plan's message, name the failing check. Events `HealthGateFailing` and `HealthGatePassed` are
recorded on the PatchJob. Once `healthGate.timeout` (default `10m`, counted from entering the
phase) passes, the job fails and counts towards `failurePolicy`.

`healthGate.timeout` is the one limit for every health wait: the [health checks](#health-checks)
before a node is scheduled, `HealthGate` before drain and `PostRebootHealth` after reboot. It must
be greater than `0`.

```yaml
spec:
  healthGate:
    timeout: 15m
  groups:
    controlPlane:
      healthGate:
        timeout: 20m       # group fields override the plan's
```

`healthGate.etcd: false` skips the etcd check. **This is dangerous**: a control plane node can then
be taken down while etcd has already lost a member, which loses quorum and the Kubernetes API. Use
it only in emergencies, for example to recover a cluster whose etcd is permanently degraded.

Control plane nodes are always patched one at a time across the whole cluster, regardless of group
`concurrency` and even across different PatchPlans. If the cluster has exactly two control plane
nodes, preflight warns that etcd loses quorum while one of them reboots.

### Volume detach

After the drain and before the Talos upgrade, a node waits until no `storage.k8s.io/v1`
`VolumeAttachment` points at it any more, so a CSI volume is never still attached to a node that
reboots (stale attachments, multi-attach errors on the node the pod moved to). A node without
attachments goes straight to `Upgrading`; one with attachments waits in phase
`WaitingForVolumeDetach`, its message listing the remaining attachments. Single-node clusters
never wait, since the pods had nowhere to go.

Once `volumeDetach.timeout` (default `5m`) passes, `onTimeout: Fail` (default) fails the PatchJob,
releases the cordon and counts towards `failurePolicy`; `onTimeout: Continue` upgrades anyway and
records a warning Event. Use `Continue` for attachments that never detach on drain, for example
volumes used by DaemonSet pods.

`onTimeout: ContinueIfOrphaned` is the safer middle: at the timeout it checks the pods still on the
node (DaemonSet, static and terminating pods). If none of them mounts a remaining volume, the
attachments are orphaned, for example a stale attachment of a deleted PVC, and the node is upgraded
anyway with a warning Event, since the reboot clears them. If a pod on the node still uses one, the
PatchJob fails like `Fail`, naming the attachment and PVC. An attachment whose PV is gone or unbound
counts as orphaned. Events: `VolumeDetachWaiting`, `VolumeDetachTimeout`.

```yaml
spec:
  volumeDetach:
    timeout: 5m
  groups:
    database:
      selector: {matchLabels: {workload: database}}
      volumeDetach:
        timeout: 10m       # group fields override the plan's
    gpu:
      selector: {matchLabels: {gpu: "true"}}
      volumeDetach:
        enabled: false
```

Needs `get`, `list` and `watch` on `volumeattachments.storage.k8s.io`, and `get` on
`persistentvolumes` for `ContinueIfOrphaned`, included in the Helm chart
and `config/rbac`.

### Image pre-pull

Before the first node is cordoned, the operator pulls each node's installer image onto that node
through the Talos image API (Talos 1.13 and newer), into the `system` containerd namespace the
upgrade reads from. Registry, schematic or tag problems then show up before any node is touched,
and the cordoned window no longer includes the download. The image is resolved exactly like the
upgrade does (`source`, `schematicID` or the node's current schematic, `secureBoot`).

The plan is in phase `PrePulling` while it waits, its message counting the nodes done and the
last error of each node waiting for a retry. A pull without progress for 90s is aborted and
retried with backoff (1m doubling to 5m). A node failing for longer than `prePull.timeout`
(default `10m`) is given up: it counts towards `failurePolicy` and is later upgraded without a
pre-pulled image. Nodes already at the target and nodes on Talos older than 1.13 are skipped with
an Event. Results are kept in `status.prePulledNodes` by node and UID, so a node that joins later or
is recreated is pulled before its turn; a pull interrupted by an operator restart starts again.

```yaml
spec:
  prePull:
    enabled: true          # default true; set false for air-gapped clusters or slow links
    mode: all              # default all: every node before the first one; perGroup: each group right before it starts
    concurrency: 2         # default 2; nodes downloading at the same time (not how many are upgraded at once)
    timeout: 10m           # default 10m; how long a node may keep failing before it counts as a failure
```

Events: `PrePullStarted`, `PrePullSkipped`, `PrePullFailed`, `PrePullCompleted`. No extra Kubernetes
RBAC; the Talos credentials must allow the image pull (`os:operator` or higher).

### Hooks

Hooks run your own containers as Kubernetes Jobs, for example to take a backup, pause CI or mute
monitoring for the node being upgraded. They run only in the [hook namespaces](#hook-namespaces)
the admin allows.

| Stage | Runs |
|-------|------|
| `pre` | once before the plan, or before the group's first node |
| `post` | once after the plan or group finished, also when it failed or was cancelled |
| `preNode` | before each node, after its health gate and before it is cordoned |
| `postNode` | after each node, after the post-reboot health gate (and Kubernetes upgrade), also when the node failed |

All four stages can be set on the plan (`spec.hooks`), on a group (`spec.groups.<name>.hooks`), or
both. `preNode` and `postNode` on the plan run for every node, also without declared groups; on a
group they run only for that group's nodes. A group cannot turn off the plan's hooks; set the hooks
only on the groups that need them instead.

When both levels are set, they nest: plan `pre`/`preNode` before group `pre`/`preNode`, and group
`post`/`postNode` before plan `post`/`postNode`. Each list runs in order, one hook at a time.

```yaml
spec:
  hooks:
    pre:
      - name: pause-ci
        image: example/tool:1.0
        args: ["ci", "pause"]
        namespace: hooks-ci              # optional when exactly one hook namespace is allowed
        serviceAccountName: hook-runner  # optional, in the hook namespace
        envFrom:
          - secretRef: {name: ci-token}
        timeout: 10m                     # default 10m
        backoffLimit: 0                  # default 0
        onFailure: Fail                  # default Fail; Ignore records the hook as Ignored and continues
    post:
      - name: resume-ci
        image: example/tool:1.0
        args: ["ci", "resume"]
    preNode:
      - name: mute
        image: example/tool:1.0
        args: ["mute", "$(KANGAL_NODE_NAME)"]
    postNode:
      - name: unmute
        image: example/tool:1.0
        args: ["unmute", "$(KANGAL_NODE_NAME)"]
  groups:
    database:
      selector: {matchLabels: {workload: database}}
      hooks:
        pre: [{name: snapshot, image: example/backup:1.0}]
```

#### Failures

| Stage | With `onFailure: Fail` |
|-------|------------------------|
| plan `pre` | the plan fails before any node is touched; post hooks still run |
| group `pre` | the group is skipped and counts as one failure towards `failurePolicy` |
| `preNode` | the node fails before it is cordoned and counts towards `failurePolicy`; its `postNode` hooks still run |
| `post`, `postNode` | recorded; the remaining hooks still run and the result does not change |

With `onFailure: Ignore` the hook is recorded as `Ignored` and the rollout continues.

#### Environment variables

Every hook container gets these variables. Names starting with `KANGAL_` are reserved; a hook that
sets one in `env` fails preflight.

| Variable | Hooks | Value |
|----------|-------|-------|
| `KANGAL_PLAN` | all | PatchPlan name |
| `KANGAL_STAGE` | all | `pre`, `post`, `preNode` or `postNode` |
| `KANGAL_TARGET_TALOS_VERSION` | all | target Talos version, empty when not set |
| `KANGAL_TARGET_KUBERNETES_VERSION` | all | target Kubernetes version, empty when not set |
| `KANGAL_GROUP` | group and node hooks | the group (for node hooks: the node's group) |
| `KANGAL_NODE_NAME` | node hooks | node name |
| `KANGAL_NODE_UID` | node hooks | node UID |
| `KANGAL_NODE_IP` | node hooks | node InternalIP |
| `KANGAL_PROVIDER_ID` | node hooks | `spec.providerID`, empty on bare metal |
| `KANGAL_NODE_TALOS_VERSION` | node hooks | Talos version of the node when the hook starts |
| `KANGAL_NODE_KUBERNETES_VERSION` | node hooks | kubelet version of the node when the hook starts |
| `KANGAL_NODE_RESULT` | `postNode` | `Completed` or `Failed` |

#### Behaviour

- A hook runs at most once per plan (`pre`, `post`) or per node (`preNode`, `postNode`), also across
  operator restarts. Status is in `status.hooks` of the PatchPlan or PatchJob.
- `postNode` hooks run for every node that reached its `preNode` hooks, so they may run after a
  failed `preNode` hook. Make hooks idempotent.
- A PatchJob deleted while it runs does not run its `postNode` hooks. Give a mute or maintenance
  flag its own expiry.
- Deleting a failed PatchJob to retry the node runs its node hooks again.
- Node hooks hold the node's concurrency slot. Pause, cancel and the maintenance window do not stop
  a node that has started.
- Post hooks of a cancelled or finished plan wait for running pre hooks and, when the plan has node
  hooks, for running nodes.
- A health check with `skipAfterPreHooks: true` stops being evaluated once a `pre` hook of the plan
  or group, or a `preNode` hook of the node, has started.
- Finished hook Jobs are kept for `retention.history`.
- Hook containers run as user `65532`, non-root, with a read-only root filesystem (`/tmp` is
  writable), no capabilities and the `RuntimeDefault` seccomp profile (`restricted` Pod Security
  Standard).

Events: `HookStarted`, `HookSucceeded`, `HookFailed`, `HookFailureIgnored`.

See [node-hooks-datadog.yaml](config/samples/node-hooks-datadog.yaml) for a hook pair that mutes
Datadog for each node while it is upgraded.

#### Hook namespaces

Hooks run only in namespaces the admin allows; without any, hooks are rejected. The namespaces must
exist.

```bash
helm upgrade --install kangal-patch ./helm/kangal-patch -n kangal-patch \
  --set 'hooks.namespaces={hooks-backup,hooks-ci}'   # operator flag: --hook-namespaces
```

The chart grants the operator `get`, `list`, `watch` and `create` on Jobs in each namespace; without
Helm, create that Role and RoleBinding yourself. ServiceAccounts, RBAC and Secrets used by hooks are
yours to create in the hook namespace.

A hook selects its namespace with `namespace`, which may be omitted only when exactly one namespace
is allowed. A missing or disallowed namespace fails preflight (`InvalidHookNamespace`).

> **Security:** a hook can use any ServiceAccount and Secret in its namespace. Keep hook namespaces
> free of the operator's credentials and only let trusted users create or edit PatchPlans.

### Auto-update

Instead of naming a Talos version, a PatchPlan can follow the upstream
[siderolabs/talos releases](https://github.com/siderolabs/talos/releases). With
`target.autoUpdate.enabled: true` the PatchPlan is a template (phase `Watching`) that never patches
nodes itself. Every `checkInterval` it creates a child PatchPlan named `<template>-<version>` with
`target.talosVersion` set and the rest of the spec copied. The child runs the normal flow
(preflight, `PatchJobs`), so each release has its own PatchPlan and history.

```
Auto-update PatchPlan (Watching, patches no nodes itself)
  +-- child PatchPlan <template>-v1.14.1   -> PatchJobs per node
  +-- child PatchPlan <template>-v1.14.2   -> PatchJobs per node
```

Because children copy the template's `target`, set `source: factory` on templates that will
reach Talos 1.14 or later.

```yaml
spec:
  target:
    autoUpdate:
      enabled: true
      allow: patch          # patch (default) | minor
      checkInterval: 30m    # default 1h, minimum 1m
      minReleaseAge: 72h    # default 0s
```

- The current version is the lowest Talos version across the selected nodes. `allow: patch` only
  moves within the current minor; `allow: minor` also steps to the next minor, never skipping one.
- Only stable GitHub releases are considered, and a release must be at least `minReleaseAge` old.
- No new child is created while an earlier child is not `Completed` (including `Failed`); delete or
  fix it to resume. Children are independent plans: deleting the template does not delete them.
- Catch-up: before selecting a release, nodes that run a Talos version below the newest child's (for
  example nodes added by the autoscaler) get a catch-up child `<newest child>-<n>` for that version.
  It keeps the template's `nodeSelector` plus a `kubernetes.io/hostname In [...]` expression, needs
  no new Slack approval and reports in the newest child's thread. A lagging node whose `PatchJob` for
  that version failed is not caught up; no newer release is selected until you delete the failed job
  to retry it.
- `talosVersion` and `kubernetesVersion` must be omitted on a template. Releases are read
  anonymously from the GitHub API.
- `status.autoUpdate` shows the last check, the current, latest and pending (too young) versions,
  and the last created plan.

### Slack approval

An auto-update template can require approval before a release is rolled out. Each eligible release is
announced in a Slack channel with **Approve release** and **Reject release** buttons, and the child
PatchPlan is created only once enough approvers have approved. Without it, behaviour is unchanged.

```yaml
spec:
  target:
    autoUpdate:
      enabled: true
      approval:
        slack:
          enabled: true
          expireAfter: 72h   # optional; omitted = a pending approval never expires
```

The Slack connection, channel and approvers are operator-wide settings, shared by all plans.
The operator connects out to Slack with Socket Mode, so it needs no public endpoint, signing secret or OAuth.

**1. Create the Slack app** in your own workspace from [config/slack/app-manifest.yaml](config/slack/app-manifest.yaml):
run `make slack-app-url` and open the printed link, or choose *Create New App -> From a manifest* at
[api.slack.com/apps](https://api.slack.com/apps) and paste the file. Then, in Slack:

1. Install the app to the workspace and copy the bot token (`xoxb-...`).
2. *Basic Information -> App-Level Tokens*: create a token with the `connections:write` scope (`xapp-...`).
3. Invite the bot to the channel (`/invite @KangalPatch`) and copy the channel ID.
4. Optionally upload [config/slack/kangal-patch-icon.png](config/slack/kangal-patch-icon.png) as the app icon
   (it cannot be part of the manifest).

**2. Create the Secret and configure the operator.** See
[config/samples/slack-secret-example.yaml](config/samples/slack-secret-example.yaml).

```bash
# kubectl: edit the channel and approvers in config/slack/kustomization.yaml first
kubectl apply -f config/samples/slack-secret-example.yaml   # with your tokens
kubectl apply -k config/slack

# Helm
helm upgrade kangal-patch oci://ghcr.io/uozalp/helm/kangal-patch --reuse-values \
  --set slack.existingSecret=slack-credentials --set slack.channelID=C0123456789 \
  --set 'slack.approvers={U0123456789,U0987654321}' --set slack.requiredApprovals=2
```

**Extra fields in the message.** Annotations on the template with the prefix `slack.kangalpatch.ozalp.dk/` are
listed under the plan name, so approvers can see which environment and cluster a release is for:

```yaml
metadata:
  name: talosdev-auto-update
  annotations:
    slack.kangalpatch.ozalp.dk/environment: Production
    slack.kangalpatch.ozalp.dk/cluster-name: talosdev
```

This adds the lines `Environment: Production` and `Cluster name: talosdev`. The part after the prefix is the label (`-` and `_`
become spaces, first letter capitalized); fields are sorted by label, at most 7 are shown, values are cut at 200
characters and shown as plain text. A message is re-rendered when its approval changes, so a changed annotation shows
up with the next vote or state change.

**Rollout status.** Once a release is approved, the child PatchPlan reports its progress as a reply in the thread of the
release message. It is a single message with a table of the nodes (group, phase, time) that is edited as nodes move
through Draining, Upgrading, Rebooting and so on, and that turns into the summary (result and duration) when the plan
finishes. Nodes that have not started yet show as Pending. A node that fails gets a new reply (once per node), which
also says "Halted, manual action needed" when the failure policy stopped the rollout. The operator keeps the message
locations in annotations of the child plan (`kangalpatch.ozalp.dk/slack-*`), next to the channel and thread it was
given when it was created.

Notes:

- A plan with `approval.slack.enabled` stays in `Watching` with an explanatory message and never upgrades while
  the operator has no valid Slack configuration (tokens and channel set, approver IDs like `U...`,
  `1 <= requiredApprovals <= number of approvers`). Tokens are read at startup; restart the pods after rotating them.
- Only the configured approvers can decide. A decision is checked against the approval stored in
  `status.autoUpdate.approval`, never against the Slack payload, so a message for an older release cannot approve a
  newer one. Restrict `update` on `patchplans/status` to the operator.
- One rejection is final. A rejected or expired version is not announced again (while it is in the last 10 entries
  of `status.autoUpdate.approval.history`); a newer release starts a new approval. To override, create a child
  PatchPlan by hand with `target.talosVersion`, which bypasses approval.
- A newer eligible release supersedes a pending approval. Cancelling the template cancels it.
- One message is posted per plan. Changing the app manifest's scopes requires reinstalling the app.
- Socket Mode apps cannot be listed in the Slack Marketplace; an app you create yourself is fine.

### Karpenter nodes

Nodes launched by [Karpenter](https://karpenter.sh) on AWS are replaced rather than upgraded in
place: Kangal publishes the target Talos release as an AMI and Karpenter's drift replaces the old
nodes. Kangal never edits an `EC2NodeClass` or `NodePool`; it only publishes the image and adds and
removes `karpenter.sh/do-not-disrupt` holds. The rest of the cluster (e.g. the control plane) is
patched in place as before.

One-time setup: an `EC2NodeClass` that selects the newest AMI with your schematic and cluster tag.

```yaml
apiVersion: karpenter.k8s.aws/v1
kind: EC2NodeClass
metadata: {name: talos}
spec:
  amiFamily: Custom                 # user data is the Talos machine config
  amiSelectorTerms:
    - tags:
        kangalpatch.ozalp.dk/schematic: "<schematic id>"
        kangalpatch.ozalp.dk/cluster: "<cluster name>"   # same as imagePublisher.aws.clusterName
```

Both tags are required: without `cluster`, an AMI published for one cluster drifts every other
cluster in the account that uses the same schematic. Then enable the publisher in the Helm values:

```yaml
imagePublisher:
  aws:
    enabled: true
    region: eu-west-1
    clusterName: prod
    bucket: my-talos-images
    serviceAccountAnnotations:
      eks.amazonaws.com/role-arn: arn:aws:iam::123456789012:role/kangal-image-publisher
```

The publish Job runs in the operator namespace under its own ServiceAccount
(`<release>-image-publisher`, annotate it with `serviceAccountAnnotations`). Without IRSA or Pod
Identity, set `imagePublisher.aws.credentialsSecret` to a Secret in the release namespace with the
keys `access_key`, `secret_key` and optionally `session_token`, the format the Vault AWS secrets
engine writes through the Vault Secrets Operator, see
[image-publisher-aws-secret-example.yaml](config/samples/image-publisher-aws-secret-example.yaml).
Credentials are read when the Job starts, so they must stay valid for `timeout`.

**AWS resources.** The account needs a private staging bucket (the raw disk image is uploaded there
and deleted after the import; one bucket can serve every cluster in the account) and the
[`vmimport` service role](https://docs.aws.amazon.com/vm-import/latest/userguide/required-permissions.html),
which has a fixed name and is account-wide. The identity the Job runs as needs:

- `s3:PutObject`, `s3:GetObject`, `s3:DeleteObject`, `s3:AbortMultipartUpload` and
  `s3:ListMultipartUploadParts` on the bucket objects, and `s3:ListBucket` and
  `s3:GetBucketLocation` on the bucket;
- `ec2:ImportSnapshot`, `ec2:DescribeImportSnapshotTasks`, `ec2:DescribeSnapshots`,
  `ec2:RegisterImage`, `ec2:DescribeImages` and `ec2:CreateTags`;
- `iam:PassRole` on the `vmimport` role.

[image-publisher-aws-iam.tf](config/samples/image-publisher-aws-iam.tf) creates the bucket, the
`vmimport` role and a policy with exactly these permissions.

**First image.** Karpenter needs an AMI with your tags before the `EC2NodeClass` switches to the tag
selector, otherwise it resolves no AMI and cannot launch nodes until a plan publishes one. Publish
the version the nodes run today once, by hand, with
[karpenter-publish-first-image.yaml](config/samples/karpenter-publish-first-image.yaml) (the same
Job the operator creates for a plan), and switch the selector afterwards. Every later release is
published by the operator as part of the plan.

Mark a group with `provisioner.karpenter` (full example:
[karpenter-upgrade.yaml](config/samples/karpenter-upgrade.yaml)):

```yaml
spec:
  target: {talosVersion: v1.12.3, source: factory, installer: aws}
  groups:
    controlPlane: {concurrency: 1}        # in place
    pool-a:
      selector: {matchLabels: {karpenter.sh/nodepool: a}}
      concurrency: 2
      provisioner: {karpenter: {replaceTimeout: 45m}}
  strategy: {order: [controlPlane, pool-a]}
```

Once every group before the first Karpenter group has finished, the plan:

1. holds every node of every Karpenter group with `karpenter.sh/do-not-disrupt: "true"` and the
   label `kangalpatch.ozalp.dk/held-by: <owner>` (the auto-update template for child plans, else
   the plan);
2. runs a publish Job per node architecture in the operator namespace, which streams
   `aws-<arch>.raw.xz` from the Image Factory into S3, imports it as a snapshot and registers the
   AMI (`status.image.images`). A failed Job fails the plan; delete the Job to retry;
3. waits until every involved `EC2NodeClass` lists the AMI in `status.amis` and sets
   `status.image.activatedTime`.

This step is not bound to maintenance windows: every node is held, so publishing replaces nothing.
Each node then goes through the usual scheduling, health checks, node hooks and windows, but is
released (its hold removed) instead of drained, and its PatchJob completes once Karpenter deleted
it. A node still not replaced after `replaceTimeout` is held again and its PatchJob fails. A node
that disappears before its release (spot, expiry) completes with "node replaced outside the plan".
Nodes Karpenter launches after `activatedTime` boot the new image and are left out of the plan.

Holds that are not ours are never removed; such a node waits in `Releasing` until `replaceTimeout`.
When the plan completes it releases every hold it still owns. A paused, failed, cancelled or
deleted plan keeps its holds and the image stays active, so held nodes stay on the old release.
Release them with a new plan for the same version, or by hand:

```bash
kubectl annotate node -l kangalpatch.ozalp.dk/held-by=<owner> karpenter.sh/do-not-disrupt-
kubectl label node -l kangalpatch.ozalp.dk/held-by=<owner> kangalpatch.ozalp.dk/held-by-
```

Preflight fails when a Karpenter group exists and the publisher is not enabled, `target` is not
`source: factory` with `installer: aws` or sets `secureBoot` or `kubernetesVersion`, a node is not
an AWS instance, the nodes run different schematics and `target.schematicID` is omitted (one image
is published per plan), a node of a Karpenter group has no `karpenter.sh/nodepool` label or a node
of an in-place group has one, or another node shares an `EC2NodeClass` with the Karpenter groups
without being in one (publishing would replace it uncontrolled).

Not supported: changing the Kubernetes version of replaced nodes, official Sidero AMIs, other
regions or clouds, and deleting old AMIs.

### Upgrading across multiple Talos versions

Talos does not reliably support jumping several minor versions in one upgrade. A large skip
(for example `v1.11.x` → `v1.14.x`) can fail silently: the upgrade call succeeds and the node
reboots, but it boots back into the *old* partition and no error is reported. The `PatchJob` then
appears stuck waiting for a target version that never arrives.

The preflight checks warn when the target is more than one Talos minor ahead of a node, but do not block it.
If you are multiple minor versions behind, upgrade in stages. For example `v1.11.x` → `v1.13.10` → `v1.14.0`:

```bash
# Stage 1: v1.11.x -> v1.13.10
kubectl apply -f - <<EOF
apiVersion: kangalpatch.ozalp.dk/v1alpha1
kind: PatchPlan
metadata:
  name: upgrade-stage-1
spec:
  target:
    talosVersion: v1.13.10
    source: factory
    installer: nocloud
  groups:
    workers: {concurrency: 1}
  talosConfig:
    endpoints: ["10.0.0.10:50000"]
    secretRef: {name: talos-credentials, namespace: kangal-patch}
EOF

# Wait for upgrade-stage-1 to reach phase Completed, then repeat with
# talosVersion: v1.14.0 as upgrade-stage-2.
```

See [Troubleshooting](#a-patchjob-is-stuck-in-rebooting) for how to recognise a stuck upgrade.

### Kubernetes version compatibility

Not every Kubernetes version runs on every Talos version. Before setting `target.kubernetesVersion`,
check the Talos support matrix for the Talos version your nodes run:
`https://docs.siderolabs.com/talos/<talos-version>/getting-started/support-matrix`

| Talos version | Supported Kubernetes versions |
|---|---|
| [1.14](https://docs.siderolabs.com/talos/v1.14/getting-started/support-matrix) | 1.37, 1.36, 1.35, 1.34, 1.33 |
| [1.13](https://docs.siderolabs.com/talos/v1.13/getting-started/support-matrix) | 1.36, 1.35, 1.34, 1.33, 1.32, 1.31 |
| [1.12](https://docs.siderolabs.com/talos/v1.12/getting-started/support-matrix) | 1.35, 1.34, 1.33, 1.32, 1.31, 1.30 |
| [1.11](https://docs.siderolabs.com/talos/v1.11/getting-started/support-matrix) | 1.34, 1.33, 1.32, 1.31, 1.30, 1.29 |
| [1.10](https://docs.siderolabs.com/talos/v1.10/getting-started/support-matrix) | 1.33, 1.32, 1.31, 1.30, 1.29, 1.28 |

This table goes stale with every release; the linked matrices are authoritative. The
[preflight checks](#preflight-checks) reject a `target.kubernetesVersion` outside the range of a
built-in copy of this table. Talos versions newer than the built-in table are not checked.

### Upgrading across multiple Kubernetes versions

Kubernetes does not allow the API server to skip a minor version. The preflight checks reject a
`target.kubernetesVersion` that is more than one minor ahead of a control plane node, or more than three
minors ahead of a worker's kubelet (the maximum
[version skew](https://kubernetes.io/releases/version-skew-policy/)). Upgrade one minor at a time.

## Configuration Reference

### PatchPlan spec

| Field | Type | Description | Default |
|-------|------|-------------|---------|
| `target` | object | Target Talos and/or Kubernetes version, see [Target spec](#target-spec) | Required |
| `nodeSelector` | LabelSelector | Complete population of nodes the plan may patch | all nodes |
| `groups` | map | Rollout groups with `selector` (label selector), `concurrency` (min 1, default 1), `healthChecks`, `healthGate`, `volumeDetach`, `hooks` and `provisioner`. `workers` and `controlPlane` are built in | `{}` |
| `groups.<name>.provisioner.karpenter` | object | Replace the group's nodes through Karpenter instead of patching them in place, see [Karpenter nodes](#karpenter-nodes) | `nil` |
| `provisioner.karpenter.replaceTimeout` | duration | How long a released node may take to disappear. Plan-level default; overridable per group | `45m` |
| `strategy.order` | []string | Group evaluation and rollout order | `[controlPlane, workers]` |
| `failurePolicy.type` | string | `Halt` or `Pause` | `Halt` |
| `failurePolicy.maxFailures` | int | Failed nodes the policy reacts to | `1` |
| `retention.history` | duration | How long finished PatchJobs are kept | `4320h` |
| `delayBetweenNodes` | duration | Minimum time between scheduling rounds | `5m` |
| `respectPDBs` | bool | Respect PodDisruptionBudgets while draining | `true` |
| `evictUnmanagedPods` | bool | Evict pods without a controller (deleted for good). When `false` the drain refuses and the PatchJob fails | `false` |
| `drainTimeout` | duration | Maximum time for a node drain | `5m` |
| `rebootTimeout` | duration | Maximum time for a reboot | `10m` |
| `kubernetesUpgradeTimeout` | duration | Maximum time for the kubelet and control plane to report the target Kubernetes version | `10m` |
| `paused` | bool | Pause the plan | `false` |
| `cancelled` | bool | Stop scheduling new nodes (`Cancelled` phase); setting it back to `false` resumes | `false` |
| `maintenance` | object | Maintenance window configuration | `nil` |
| `healthChecks` | []HealthCheck | CEL checks that must pass before each scheduling round, see [Health checks](#health-checks) | `[]` |
| `healthGate.etcd` | bool | Check etcd membership for control plane nodes. Dangerous to disable, see [Health gate](#health-gate). Overridable per group | `true` |
| `healthGate.timeout` | duration | Longest any health wait may last: health checks before scheduling (then counted as a failure), `HealthGate` or `PostRebootHealth` (then the PatchJob fails). Overridable per group | `10m` |
| `volumeDetach.enabled` | bool | Wait for the node's VolumeAttachments to go after the drain, see [Volume detach](#volume-detach). Overridable per group | `true` |
| `volumeDetach.timeout` | duration | Longest a drained node waits for its volumes. Overridable per group | `5m` |
| `volumeDetach.onTimeout` | string | `Fail` the PatchJob, `Continue` with a warning, or `ContinueIfOrphaned` (continue only if no pod on the node uses the remaining volumes, else fail). Overridable per group | `Fail` |
| `prePull.enabled` | bool | Pull the installer image onto the nodes before cordoning, see [Image pre-pull](#image-pre-pull) | `true` |
| `prePull.mode` | string | `all` or `perGroup` | `all` |
| `prePull.concurrency` | int | Nodes pulling at the same time | `2` |
| `prePull.timeout` | duration | How long a node may keep failing to pull before it counts as a failure | `10m` |
| `hooks.pre` / `hooks.post` | []Hook | Jobs run before and after the rollout, see [Hooks](#hooks). Groups have their own `hooks` | `[]` |
| `hooks.preNode` / `hooks.postNode` | []Hook | Jobs run before and after every node, see [Hooks](#hooks) | `[]` |
| `talosConfig.endpoints` | []string | Talos API endpoints; list several control plane nodes | Endpoints of the Secret's talosconfig |
| `talosConfig.secretRef` | object | Secret in the operator namespace with the Talos credentials | The `kangal-patch-talos` Secret, see [Provide Talos credentials](#1-provide-talos-credentials) |
| `talosConfig.certExpiryWarningDays` | int | Preflight warns when the client certificate expires within this many days, `0` disables; never for Talos-reissued credentials | `14` |

### Target spec

At least one of `talosVersion` or `kubernetesVersion` (or an enabled `autoUpdate`) must be set;
both can be set to upgrade both in the same plan. Setting `kubernetesVersion` requires
`strategy.order` to schedule every control plane node before any worker (checked in preflight),
because a kubelet must never run newer than the control plane it connects to.

| Field | Type | Description | Default |
|-------|------|-------------|---------|
| `talosVersion` | string | Upgrades Talos OS, e.g. `v1.12.1`. Omit to leave Talos untouched | - |
| `kubernetesVersion` | string | Upgrades Kubernetes components, e.g. `v1.32.4`; can be combined with `talosVersion`. Patches the kubelet, on control plane nodes the kube-apiserver, controller-manager and scheduler static pods, and the cluster-wide kube-proxy DaemonSet. No drain or reboot required | - |
| `source` | string | How the Talos installer image is resolved: `factory` (recommended; required from Talos 1.14) or `ghcr` (legacy, Talos < 1.14). See [Talos installer source](#talos-installer-source) | `ghcr` |
| `installer` | string | Installer type, e.g. `aws`, `nocloud`. Required when `source=factory` | - |
| `schematicID` | string | Talos Factory schematic ID. If omitted with `source=factory`, each node's running schematic is kept; if set, it becomes the target schematic | - |
| `secureBoot` | bool | Use the secure boot installer. Only applies with `source=factory` | `false` |
| `allowTalosDowngrade` | bool | Allow `talosVersion` to be older than a node's running version (rollback). Without it such a plan fails preflight. Not allowed on auto-update templates. Kubernetes downgrades are never allowed | `false` |
| `autoUpdate.enabled` | bool | Make the plan a `Watching` template that creates child plans instead of patching nodes, see [Auto-update](#auto-update) | - |
| `autoUpdate.allow` | string | Largest automatic change: `patch` or `minor` | `patch` |
| `autoUpdate.checkInterval` | duration | How often to check for releases (minimum 1m) | `1h` |
| `autoUpdate.minReleaseAge` | duration | Minimum age of a release before it is used | `0s` |
| `autoUpdate.approval.slack.enabled` | bool | Require approval in Slack before a release is rolled out, see [Slack approval](#slack-approval) | - |
| `autoUpdate.approval.slack.expireAfter` | duration | How long a release may wait for a decision; omitted = never | - |

### Maintenance spec

| Field | Type | Description |
|-------|------|-------------|
| `excludeDates` | []string | Dates (YYYY-MM-DD) on which patching is not allowed |
| `windows` | []MaintenanceWindow | Time windows in which patching is allowed |
| `timeZone` | string | IANA time zone for `windows` and `excludeDates`, e.g. `Europe/Copenhagen`. Default `UTC` |

#### MaintenanceWindow

| Field | Type | Description |
|-------|------|-------------|
| `days` | []string | Days of the week, e.g. `Monday`, `Mon`. Empty means all days |
| `startTime` | string | Start time, `HH:MM` (in `timeZone`) |
| `endTime` | string | End time, `HH:MM` (in `timeZone`) |
| `disabled` | bool | Temporarily disable this window |

### Operator flags

| Flag | Default | Description |
|------|---------|-------------|
| `--metrics-bind-address` | `:8080` | Metrics endpoint address |
| `--health-probe-bind-address` | `:8081` | Health and readiness probe address |
| `--leader-elect` | `false` | Enable leader election (enabled by the Helm chart) |
| `--slack-channel-id` | - | Slack channel for release approvals; enables [Slack approval](#slack-approval) |
| `--slack-approvers` | - | Comma-separated Slack user IDs allowed to approve or reject |
| `--slack-required-approvals` | `1` | Approvals a release needs |
| `--hook-namespaces` | - | Comma-separated namespaces hook Jobs may run in, see [Hook namespaces](#hook-namespaces); empty rejects every hook |
| `--image-publisher-image` | - | Operator image the image publish Job runs; empty disables [Karpenter groups](#karpenter-nodes) |
| `--image-publisher-service-account` | - | ServiceAccount of the publish Job in the operator namespace |
| `--image-publisher-credentials-secret` | - | Secret in the operator namespace with AWS credentials (keys `access_key`, `secret_key`, optional `session_token`); empty uses the ServiceAccount's role |
| `--image-publisher-region` | - | AWS region images are published in |
| `--image-publisher-cluster-name` | - | Value of the `kangalpatch.ozalp.dk/cluster` tag on every published AMI |
| `--image-publisher-bucket` | - | S3 bucket the raw disk is staged in |
| `--image-publisher-timeout` | `1h` | How long the publish Job may run |

The Slack tokens are read from the `SLACK_BOT_TOKEN` and `SLACK_APP_TOKEN` environment variables.

## Examples

Ready-to-apply manifests are in [config/samples](config/samples):

| Sample | Purpose |
|--------|---------|
| [full-reference.yaml](config/samples/full-reference.yaml) | Every PatchPlan option in one file, with defaults explained |
| [simple-upgrade.yaml](config/samples/simple-upgrade.yaml) | Control plane first, then workers |
| [controlplane-only.yaml](config/samples/controlplane-only.yaml) | Patch only the control plane |
| [custom-groups.yaml](config/samples/custom-groups.yaml) | Custom rollout groups with a defined order |
| [node-hooks-datadog.yaml](config/samples/node-hooks-datadog.yaml) | Mute Datadog for each node while it is upgraded |
| [maintenance-window.yaml](config/samples/maintenance-window.yaml) | Restrict patching to maintenance windows |
| [auto-update.yaml](config/samples/auto-update.yaml) | Follow upstream Talos releases |
| [auto-update-slack-approval.yaml](config/samples/auto-update-slack-approval.yaml) | Auto-update with approval in Slack |
| [karpenter-upgrade.yaml](config/samples/karpenter-upgrade.yaml) | Control plane in place, Karpenter workers replaced |
| [karpenter-nodeclass.yaml](config/samples/karpenter-nodeclass.yaml) | `EC2NodeClass` that selects the images Kangal publishes |
| [karpenter-publish-first-image.yaml](config/samples/karpenter-publish-first-image.yaml) | One-off Job publishing the first AMI |
| [image-publisher-aws-iam.tf](config/samples/image-publisher-aws-iam.tf) | Staging bucket, `vmimport` role and publisher policy |
| [image-publisher-aws-secret-example.yaml](config/samples/image-publisher-aws-secret-example.yaml) | AWS credentials Secret of the publisher |
| [slack-secret-example.yaml](config/samples/slack-secret-example.yaml) | Slack tokens Secret |
| [talos-secret-example.yaml](config/samples/talos-secret-example.yaml) | Talos credentials Secret |
| [talos-serviceaccount.yaml](config/samples/talos-serviceaccount.yaml) | In-cluster Talos credentials via a `talos.dev` ServiceAccount |

## Troubleshooting

### A PatchPlan is `Failed` right after creation

Preflight failed. Read the reason and fix the cause; the checks are retried every minute.

```bash
kubectl get patchplan <name> -o jsonpath='{.status.conditions}' | jq
```

Common causes: missing or malformed credentials Secret, unreachable Talos endpoints, installer
image not found in the registry, another active plan targeting the same nodes, an unsupported
Talos/Kubernetes combination, a hook whose `namespace` is missing or not allowed, or a hook `env`
name starting with `KANGAL_`.

### A PatchJob is stuck in `Rebooting`

`kubectl get patchjob` shows the job in `Rebooting` with `currentTalosVersion` unchanged, even
though `kubectl get nodes` reports the node `Ready`. The node most likely booted back into its old
partition, typically after a multi-minor version skip. Confirm the installed version with the
`OS-IMAGE` column of `kubectl get nodes -o wide` or `talosctl -n <node-ip> version`, then retry
with an intermediate version, see [Upgrading across multiple Talos versions](#upgrading-across-multiple-talos-versions).
The job fails once `rebootTimeout` is exceeded.

### The plan stopped after a failure

Check `failurePolicy`. With `Halt` the plan is `Failed`; with `Pause` it waits with
`spec.paused: true`. Inspect the failed jobs with `kubectl describe patchjob <name>`, delete a
failed `PatchJob` to have its node retried, then resume the plan.

### Nothing is being scheduled

- The plan may be `Paused` or `Cancelled`.
- The current time may be outside the configured maintenance windows, or on an excluded date.
- The group's `concurrency` slots may all be in use (see the Lease query above).
- `delayBetweenNodes` has not yet elapsed since the last scheduling round.
- A health check is failing: the message starts with `HealthChecking:`; see `status.healthChecks`.
- A node waits in `HealthGate` or `PostRebootHealth`: its PatchJob message names the failing check.
- Another control plane node, possibly of another PatchPlan, is still being patched.
- The plan is `PrePulling`: the message names the nodes still pulling and their last error; see `status.prePulledNodes`.

### Operator logs

```bash
kubectl -n kangal-patch logs deploy/kangal-patch
```

## Uninstalling

```bash
helm uninstall kangal-patch --namespace kangal-patch
# or
kubectl delete -k config/manager

# Removing the CRDs also deletes all PatchPlans and PatchJobs
kubectl delete -k config/crd
```

## Development

Run `make help` for all targets.

```bash
make build          # Build the manager binary
make test           # Regenerate manifests and code, then fmt, vet and test
make lint           # Run golangci-lint
make run            # Run the controller against the current kubeconfig
make manifests      # Regenerate CRDs and RBAC
make generate       # Regenerate deepcopy code
make docker-build IMG=ghcr.io/uozalp/kangal-patch TAG=dev
make install        # Install CRDs into the current cluster
make deploy         # Deploy the operator into the current cluster
```

## Contributing

Contributions are welcome. Open an issue to discuss larger changes, then submit a pull request.
Before submitting, run `make test` and `make lint`.

## License

Released under the MIT License. See [LICENSE](LICENSE).
