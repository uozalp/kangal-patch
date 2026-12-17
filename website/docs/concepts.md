---
title: How it works
description: PatchPlan, PatchJob and the phases a rollout moves through.
---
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

## How it works

1. The operator selects the nodes named by `nodeSelector` and assigns each to the first matching
   group in `strategy.order`.
2. Preflight checks run once. Nothing is scheduled until they all pass.
3. The installer image is pre-pulled onto the nodes.
4. For each node: cordon and drain → wait for volumes to detach → Talos upgrade → reboot → verify
   (and, if requested, patch the Kubernetes components and validate them).
5. Per-group concurrency, timing and failure settings are enforced throughout.
6. If failures exceed the threshold, the plan halts or pauses according to `failurePolicy`.

### PatchPlan phases

| Phase | Meaning |
|-------|---------|
| `Pending` | Created, waiting to start |
| `Preflighting` | Running preflight checks |
| `PrePulling` | Pulling the installer image onto the nodes, see [Image pre-pull](./guides/image-pre-pull.md) |
| `PreHooks` | Running the plan's pre hooks, see [Hooks](./guides/hooks.md) |
| `InProgress` | Nodes are being patched |
| `Paused` | Paused by `spec.paused` or by the `Pause` failure policy |
| `Cancelled` | Scheduling stopped by `spec.cancelled`. Not requeued; setting `cancelled` back to `false` resumes the plan |
| `Completed` | All nodes processed |
| `Failed` | Either preflight failed (not terminal: retried every minute, recovers once fixed) or the `Halt` failure threshold was reached (terminal) |
| `Watching` | Auto-update template that spawns child plans |

### PatchJob phases

```mermaid
flowchart LR
  HG[HealthGate] --> PRE([PreNodeHooks])
  PRE --> P[Pending] --> D[Draining] --> V([WaitingForVolumeDetach]) --> U[Upgrading] --> R[Rebooting] --> PH[PostRebootHealth]
  PH --> UK([UpgradingKubernetes]) --> VK([ValidatingKubernetes]) --> POST([PostNodeHooks]) --> C[Completed]
  PRE -. Karpenter group .-> REL[Releasing] --> W[WaitingForReplacement] --> POST
```

Rounded phases only appear when the feature behind them is in use. Any phase can end in `Failed`.

`HealthGate` → (`PreNodeHooks`) → `Pending` → `Draining` → (`WaitingForVolumeDetach`) → `Upgrading` → `Rebooting` → `PostRebootHealth` → `UpgradingKubernetes` → `ValidatingKubernetes` → (`PostNodeHooks`) → `Completed` (or `Failed`).
Kubernetes phases only apply when `target.kubernetesVersion` is set; a Kubernetes-only upgrade
starts at `PreNodeHooks` or `UpgradingKubernetes`. See [Health gate](./guides/health-gate.md) for the two
health phases, [Volume detach](./guides/volume-detach.md) for `WaitingForVolumeDetach`, which only appears
when the drained node still has volumes attached, and [Hooks](./guides/hooks.md) for `PreNodeHooks` and
`PostNodeHooks`, which only appear when the plan has `preNode` or `postNode` hooks.
Nodes of a Karpenter group are replaced instead: `HealthGate` → (`PreNodeHooks`) → `Releasing` →
`WaitingForReplacement` → (`PostNodeHooks`) → `Completed`, see [Karpenter nodes](./guides/karpenter.md).
