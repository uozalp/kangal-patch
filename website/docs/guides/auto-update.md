---
title: Auto-update
description: Follow upstream Talos releases automatically.
---
Instead of naming a Talos version, a PatchPlan can follow the upstream
[siderolabs/talos releases](https://github.com/siderolabs/talos/releases). With
`target.autoUpdate.enabled: true` the PatchPlan is a template (phase `Watching`) that never patches
nodes itself. Every `checkInterval` it creates a child PatchPlan named `<template>-<version>` with
`target.talosVersion` set and the rest of the spec copied. The child runs the normal flow
(preflight, `PatchJobs`), so each release has its own PatchPlan and history.

```
Auto-update PatchPlan (Watching, patches no nodes itself)
  +-- child PatchPlan <template>-v1.14.7   -> PatchJobs per node
  +-- child PatchPlan <template>-v1.14.8   -> PatchJobs per node
```

Because children copy the template's `target`, leave `source` at its default (`factory`), which
Talos 1.14 and later require.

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
- To hold a release back until another cluster has completed it, see the [Promotion gate](promotion.md).
