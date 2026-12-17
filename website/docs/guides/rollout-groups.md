---
title: Rollout groups
description: Group nodes, order the groups and limit concurrency.
---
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
  that node. To cover nodes that joined later, create a new plan or use [auto-update](./auto-update.md),
  which catches them up. A node that existed before and is relabelled into the selector is not new.
- A node never has more than one unfinished `PatchJob` across all plans: a plan skips a node another
  plan is patching (Warning Event `NodeBusy`) and moves on to its next node.
