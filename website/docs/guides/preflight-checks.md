---
title: Preflight checks
description: Checks that block a rollout before any node is touched.
---
Before the first `PatchJob` of a plan is created, the controller runs these checks once (phase
`Preflighting`) and schedules nothing until all pass:

- The node selection resolves to at least one node, and `strategy.order` is valid and claims at least one of them.
- When `target.kubernetesVersion` is set, `strategy.order` schedules every control plane node before any worker (the order is never changed for you).
- No other `InProgress` or `Paused` PatchPlan targets any of the same nodes (auto-update templates are ignored).
- The Kubernetes API reports ready (`/readyz`).
- The Talos credentials work against the configured endpoints and have the `os:admin` role (checked with an empty dry-run `ApplyConfiguration`, which changes nothing), and every selected node answers on the Talos API.
- With `etcdSnapshot` enabled and a snapshot taken for some control plane node of the rollout (not when `healthGate.etcd` is false), the Secret exists and the bucket is writable (`EtcdSnapshotUnavailable`).
- The Talos installer image exists in the registry for nodes that still need the upgrade.
- Every hook runs in an allowed [hook namespace](./hooks.md#hook-namespaces) and sets no `env` name starting with `KANGAL_` (`ReservedHookEnv`).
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
