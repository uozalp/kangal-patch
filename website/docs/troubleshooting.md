---
title: Troubleshooting
description: Common problems and how to resolve them.
---
## A PatchPlan is `Failed` right after creation

Preflight failed. Read the reason and fix the cause; the checks are retried every minute.

```bash
kubectl get patchplan <name> -o jsonpath='{.status.conditions}' | jq
```

Common causes: missing or malformed credentials Secret, unreachable Talos endpoints, installer
image not found in the registry, another active plan targeting the same nodes, an unsupported
Talos/Kubernetes combination, a hook whose `namespace` is missing or not allowed, or a hook `env`
name starting with `KANGAL_`.

## A PatchJob is stuck in `Rebooting`

`kubectl get patchjob` shows the job in `Rebooting` with `currentTalosVersion` unchanged, even
though `kubectl get nodes` reports the node `Ready`. The node most likely booted back into its old
partition, typically after a multi-minor version skip. Confirm the installed version with the
`OS-IMAGE` column of `kubectl get nodes -o wide` or `talosctl -n <node-ip> version`, then retry
with an intermediate version, see [Upgrading across multiple Talos versions](./guides/version-upgrades.md#upgrading-across-multiple-talos-versions).
The job fails once `rebootTimeout` is exceeded.

## The plan stopped after a failure

Check `failurePolicy`. With `Halt` the plan is `Failed`; with `Pause` it waits with
`spec.paused: true`. Inspect the failed jobs with `kubectl describe patchjob <name>`, delete a
failed `PatchJob` to have its node retried, then resume the plan.

## Nothing is being scheduled

- The plan may be `Paused` or `Cancelled`.
- The current time may be outside the configured maintenance windows, or on an excluded date.
- The group's `concurrency` slots may all be in use (see the Lease query above).
- `delayBetweenNodes` has not yet elapsed since the last scheduling round.
- A health check is failing: the message starts with `HealthChecking:`; see `status.healthChecks`.
- A node waits in `HealthGate` or `PostRebootHealth`: its PatchJob message names the failing check.
- Another control plane node, possibly of another PatchPlan, is still being patched.
- The plan is `SnapshottingEtcd`: the message names the last error; see `status.etcdSnapshot` and [etcd snapshot](./guides/etcd-snapshot.md).
- The plan is `PrePulling`: the message names the nodes still pulling and their last error; see `status.prePulledNodes`.

## Restore etcd from a snapshot

Use this only when etcd quorum is lost and cannot be recovered, for example because two of three
control plane nodes were lost during an upgrade. A failed Talos upgrade of one node is usually fixed
by rolling that node back to its previous image, not by restoring.

:::warning
A restore replaces etcd with the snapshot, so **every change made to the cluster after the snapshot
was taken is lost**. The snapshot holds etcd only. Rebuilding nodes also needs the **machine
configs and cluster secrets**, which are not in it. Keep them somewhere else.
:::

The operator never restores. It runs on the cluster being restored, which is down without quorum.
The procedure follows the Talos [Disaster Recovery](https://docs.siderolabs.com/talos/v1.14/build-and-extend-talos/cluster-operations-and-maintenance/disaster-recovery)
guide; check it for your Talos version before running anything.

1. Find the snapshot: `status.etcdSnapshot` of the PatchPlan (`bucket`, `key`, `sha256`), or in the
   failure message in Slack. If the API server is down, list `<prefix>/<clusterName>/<plan name>/` in the bucket and take the latest `.snapshot`.
2. Download it and check it against the `.sha256` object next to it:

   ```bash
   aws s3 cp s3://<bucket>/<key> db.snapshot
   aws s3 cp s3://<bucket>/<key>.sha256 db.snapshot.sha256
   echo "$(cut -d' ' -f1 db.snapshot.sha256)  db.snapshot" | sha256sum -c -
   ```

3. Make sure etcd cannot be recovered the normal way first: compare `talosctl -n <IP> etcd members`
   across the healthy nodes and check `talosctl -n <IP> service etcd`. Restoring quorum is better
   than a full restore.
4. Check that no control plane node has machine type `init`: `talosctl -n <IP1>,<IP2>,... get machinetype`.
5. Replace control plane nodes lost to hardware failure with nodes built from the backed-up machine
   configs, so they carry the same secrets. On a node that is up but whose etcd is not, wipe the
   `EPHEMERAL` partition, which removes the etcd data:

   ```bash
   talosctl -n <IP> reset --graceful=false --reboot --system-labels-to-wipe=EPHEMERAL
   ```

   Afterwards every control plane node boots with the `etcd` service in state `Preparing`
   (`talosctl -n <IP> service etcd`).
6. Bootstrap from the snapshot on one control plane node:

   ```bash
   talosctl -n <IP> bootstrap --recover-from=./db.snapshot
   ```

   The other control plane nodes join once the control plane endpoint is up.
7. The restored etcd also holds the PatchPlans and PatchJobs as they were at snapshot time. Before the
   operator continues, review them and pause (`spec.paused: true`) or cancel the plan you were running.

## Operator logs

```bash
kubectl -n kangal-patch logs deploy/kangal-patch
```
