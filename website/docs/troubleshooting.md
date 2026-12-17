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
- The plan is `PrePulling`: the message names the nodes still pulling and their last error; see `status.prePulledNodes`.

## Operator logs

```bash
kubectl -n kangal-patch logs deploy/kangal-patch
```
