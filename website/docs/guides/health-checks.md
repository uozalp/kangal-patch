---
title: Custom health checks
description: Hold a rollout on your own CEL conditions.
---
Health checks gate the rollout on anything in the cluster: a database operator, storage, ingress,
GitOps objects. Before each scheduling round the plan-wide `healthChecks` and those of the group
about to be scheduled are evaluated; no node is started until all of them pass. They are also
evaluated after each node's reboot, in the [health gate](./health-gate.md).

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
- `skipAfterPreHooks` stops evaluating the check once a pre hook has started, see [Hooks](./hooks.md).
- A failing check holds the run: the message starts with `HealthChecking:` and the checks are
  re-evaluated with backoff from 15s up to 5m. Each time checks keep failing longer than the
  group's [`healthGate.timeout`](./health-gate.md) (default `10m`), it counts as one failure towards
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
