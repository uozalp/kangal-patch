---
title: Hooks
description: Run your own Jobs around the rollout, each group and each node.
---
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

## Failures

| Stage | With `onFailure: Fail` |
|-------|------------------------|
| plan `pre` | the plan fails before any node is touched; post hooks still run |
| group `pre` | the group is skipped and counts as one failure towards `failurePolicy` |
| `preNode` | the node fails before it is cordoned and counts towards `failurePolicy`; its `postNode` hooks still run |
| `post`, `postNode` | recorded; the remaining hooks still run and the result does not change |

With `onFailure: Ignore` the hook is recorded as `Ignored` and the rollout continues.

## Environment variables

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

## Behaviour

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

See [node-hooks-datadog.yaml](https://github.com/uozalp/kangal-patch/blob/main/config/samples/node-hooks-datadog.yaml) for a hook pair that mutes
Datadog for each node while it is upgraded.

## Hook namespaces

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

:::warning[Security]

a hook can use any ServiceAccount and Secret in its namespace. Keep hook namespaces
free of the operator's credentials and only let trusted users create or edit PatchPlans.

:::
