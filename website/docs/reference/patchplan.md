---
title: PatchPlan reference
description: Every PatchPlan field with its default.
---
## PatchPlan spec

| Field | Type | Description | Default |
|-------|------|-------------|---------|
| `target` | object | Target Talos and/or Kubernetes version, see [Target spec](#target-spec) | Required |
| `nodeSelector` | LabelSelector | Complete population of nodes the plan may patch | all nodes |
| `groups` | map | Rollout groups with `selector` (label selector), `concurrency` (min 1, default 1), `healthChecks`, `healthGate`, `volumeDetach`, `hooks` and `provisioner`. `workers` and `controlPlane` are built in | `{}` |
| `groups.<name>.provisioner.karpenter` | object | Replace the group's nodes through Karpenter instead of patching them in place, see [Karpenter nodes](../guides/karpenter.md) | `nil` |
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
| `healthChecks` | []HealthCheck | CEL checks that must pass before each scheduling round, see [Health checks](../guides/health-checks.md) | `[]` |
| `healthGate.etcd` | bool | Check etcd membership for control plane nodes. Dangerous to disable, see [Health gate](../guides/health-gate.md). Overridable per group | `true` |
| `healthGate.timeout` | duration | Longest any health wait may last: health checks before scheduling (then counted as a failure), `HealthGate` or `PostRebootHealth` (then the PatchJob fails). Overridable per group | `10m` |
| `volumeDetach.enabled` | bool | Wait for the node's VolumeAttachments to go after the drain, see [Volume detach](../guides/volume-detach.md). Overridable per group | `true` |
| `volumeDetach.timeout` | duration | Longest a drained node waits for its volumes. Overridable per group | `5m` |
| `volumeDetach.onTimeout` | string | `Fail` the PatchJob, `Continue` with a warning, or `ContinueIfOrphaned` (continue only if no pod on the node uses the remaining volumes, else fail). Overridable per group | `Fail` |
| `prePull.enabled` | bool | Pull the installer image onto the nodes before cordoning, see [Image pre-pull](../guides/image-pre-pull.md) | `true` |
| `prePull.mode` | string | `all` or `perGroup` | `all` |
| `prePull.concurrency` | int | Nodes pulling at the same time | `2` |
| `prePull.timeout` | duration | How long a node may keep failing to pull before it counts as a failure | `10m` |
| `etcdSnapshot.enabled` | bool | Snapshot etcd and upload it to S3 before control plane nodes, see [etcd snapshot](../guides/etcd-snapshot.md) | `false` |
| `etcdSnapshot.clusterName` | string | Folder in the bucket; required when enabled | |
| `etcdSnapshot.s3.bucket` / `prefix` / `region` | string | Destination bucket; the key is `<prefix>/<clusterName>/<plan>/<time>-<version>.snapshot` | |
| `etcdSnapshot.s3.endpoint` / `forcePathStyle` | string / bool | For MinIO, Ceph, R2 and similar | |
| `etcdSnapshot.s3.secretRef` | object | Secret in the operator namespace with `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`; without it the ambient credentials are used | |
| `etcdSnapshot.s3.kmsKeyID` | string | SSE-KMS key; SSE-S3 is requested without it | |
| `etcdSnapshot.retain` | int | Snapshots kept per plan, `0` keeps all | `0` |
| `etcdSnapshot.timeout` | duration | How long a snapshot may keep failing before it counts as a failure and blocks control plane nodes | `10m` |
| `etcdSnapshot.staleAfter` | duration | A snapshot older than this is retaken before the next control plane node (at least `5m`) | `1h` |
| `hooks.pre` / `hooks.post` | []Hook | Jobs run before and after the rollout, see [Hooks](../guides/hooks.md). Groups have their own `hooks` | `[]` |
| `hooks.preNode` / `hooks.postNode` | []Hook | Jobs run before and after every node, see [Hooks](../guides/hooks.md) | `[]` |
| `talosConfig.endpoints` | []string | Talos API endpoints; list several control plane nodes | Endpoints of the Secret's talosconfig |
| `talosConfig.secretRef` | object | Secret in the operator namespace with the Talos credentials | The `kangal-patch-talos` Secret, see [Provide Talos credentials](../getting-started/credentials.md) |
| `talosConfig.certExpiryWarningDays` | int | Preflight warns when the client certificate expires within this many days, `0` disables; never for Talos-reissued credentials | `14` |


## Target spec

At least one of `talosVersion` or `kubernetesVersion` (or an enabled `autoUpdate`) must be set;
both can be set to upgrade both in the same plan. Setting `kubernetesVersion` requires
`strategy.order` to schedule every control plane node before any worker (checked in preflight),
because a kubelet must never run newer than the control plane it connects to.

| Field | Type | Description | Default |
|-------|------|-------------|---------|
| `talosVersion` | string | Upgrades Talos OS, e.g. `v1.14.8`. Omit to leave Talos untouched | - |
| `kubernetesVersion` | string | Upgrades Kubernetes components, e.g. `v1.32.4`; can be combined with `talosVersion`. Patches the kubelet, on control plane nodes the kube-apiserver, controller-manager and scheduler static pods, and the cluster-wide kube-proxy DaemonSet. No drain or reboot required | - |
| `source` | string | How the Talos installer image is resolved: `factory` (required from Talos 1.14) or `ghcr` (legacy, Talos < 1.14). See [Talos installer source](../getting-started/first-plan.md#talos-installer-source) | `factory` |
| `installer` | string | Installer type, e.g. `aws`, `nocloud`. Only applies with `source=factory` | each node's platform |
| `schematicID` | string | Talos Factory schematic ID. If omitted with `source=factory`, each node's running schematic is kept; if set, it becomes the target schematic | - |
| `secureBoot` | bool | Use the secure boot installer. Only applies with `source=factory` | as each node booted |
| `allowTalosDowngrade` | bool | Allow `talosVersion` to be older than a node's running version (rollback). Without it such a plan fails preflight. Not allowed on auto-update templates. Kubernetes downgrades are never allowed | `false` |
| `autoUpdate.enabled` | bool | Make the plan a `Watching` template that creates child plans instead of patching nodes, see [Auto-update](../guides/auto-update.md) | - |
| `autoUpdate.allow` | string | Largest automatic change: `patch` or `minor` | `patch` |
| `autoUpdate.checkInterval` | duration | How often to check for releases (minimum 1m) | `1h` |
| `autoUpdate.minReleaseAge` | duration | Minimum age of a release before it is used | `0s` |
| `autoUpdate.approval.slack.enabled` | bool | Require approval in Slack before a release is rolled out, see [Slack approval](../guides/slack-approval.md) | - |
| `autoUpdate.approval.slack.expireAfter` | duration | How long a release may wait for a decision; omitted = never | - |
| `autoUpdate.promotion.publish.stage` | string | Name of this cluster in the promotion chain, a DNS label such as `test`; becomes part of the record tag, see [Promotion gate](../guides/promotion.md) | - |
| `autoUpdate.promotion.publish.oci` | string | OCI repository completed versions are recorded in, e.g. `ghcr.io/acme/kangal-promotions` | - |
| `autoUpdate.promotion.publish.secretRef` | object | `kubernetes.io/dockerconfigjson` Secret in the operator namespace with push rights | operator's own credentials |
| `autoUpdate.promotion.waitFor[].stage` | string | Upstream stage that must have completed a release first | - |
| `autoUpdate.promotion.waitFor[].oci` | string | OCI repository the upstream stage publishes to | - |
| `autoUpdate.promotion.waitFor[].soak` | duration | How long a version must have been completed upstream before it is used | `0s` |
| `autoUpdate.promotion.waitFor[].secretRef` | object | `kubernetes.io/dockerconfigjson` Secret in the operator namespace with pull rights | operator's own credentials, else anonymous |


## Maintenance spec

| Field | Type | Description |
|-------|------|-------------|
| `excludeDates` | []string | Dates (YYYY-MM-DD) on which patching is not allowed |
| `windows` | []MaintenanceWindow | Time windows in which patching is allowed |
| `timeZone` | string | IANA time zone for `windows` and `excludeDates`, e.g. `Europe/Copenhagen`. Default `UTC` |

### MaintenanceWindow

| Field | Type | Description |
|-------|------|-------------|
| `days` | []string | Days of the week, e.g. `Monday`, `Mon`. Empty means all days |
| `startTime` | string | Start time, `HH:MM` (in `timeZone`) |
| `endTime` | string | End time, `HH:MM` (in `timeZone`) |
| `disabled` | bool | Temporarily disable this window |
