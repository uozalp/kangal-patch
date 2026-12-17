---
title: Health gate
description: Built-in health checks before drain and after reboot.
---
Every node that gets a Talos upgrade passes a built-in health gate twice: in phase `HealthGate`
before it is drained, and in phase `PostRebootHealth` after it rebooted and was uncordoned. The
gate requires:

- The node is `Ready`, and every control plane node in the cluster is `Ready`.
- Talos reports the node in stage `running` and ready.
- For control plane nodes: etcd answers on every control plane node with a known leader, no errors
  and no learners, and has exactly one voting member per control plane node.
- After the reboot only: the plan's and the node's group [health checks](./health-checks.md) pass
  (`stableFor` is applied by the scheduler before the next node, not here).

While the gate fails the job waits, re-checking every 30s and backing off to 5m. Its message, and
the plan's message, name the failing check. Events `HealthGateFailing` and `HealthGatePassed` are
recorded on the PatchJob. Once `healthGate.timeout` (default `10m`, counted from entering the
phase) passes, the job fails and counts towards `failurePolicy`.

`healthGate.timeout` is the one limit for every health wait: the [health checks](./health-checks.md)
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
