---
title: Create a PatchPlan
description: Write and apply your first PatchPlan.
---
```yaml
apiVersion: kangalpatch.ozalp.dk/v1alpha1
kind: PatchPlan
metadata:
  name: simple-upgrade
spec:
  target:
    talosVersion: v1.14.8
    source: factory

  # Control plane first, then workers (this is the default order)
  strategy:
    order: [controlPlane, workers]

  # How many nodes of a group are patched at once
  groups:
    controlPlane:
      concurrency: 1
    workers:
      concurrency: 1

  # Timing
  delayBetweenNodes: 300s

  # Safety
  respectPDBs: true
  drainTimeout: 5m
  rebootTimeout: 10m
  failurePolicy:
    type: Halt
    maxFailures: 1

  # Talos API
  talosConfig:
    endpoints:
      - 10.0.0.10:50000
    secretRef:
      name: talos-credentials
      namespace: kangal-patch
```

```bash
kubectl apply -f patchplan.yaml
```

## Talos installer source

`target.source` controls how the installer image is resolved.

| `source` | Installer image | Use for |
|----------|-----------------|---------|
| `factory` (default) | `factory.talos.dev/{installer}-installer[-secureboot]/{schematicID}:{talosVersion}` | All plans. Required for Talos 1.14 and later. Supports schematics and secure boot |
| `ghcr` | `ghcr.io/siderolabs/installer:{talosVersion}` | Legacy: Talos releases before 1.14 that do not need a custom schematic |

:::note

Since Talos 1.14.0 the default installer image is served by Image Factory and
`ghcr.io/siderolabs/installer` is no longer published with releases. `ghcr` is retained for older
Talos versions and has to be set explicitly. The preflight registry check fails a plan whose
installer image does not exist.

:::

With `source: factory`, the image also depends on the installer type (`aws`, `metal`, `nocloud`,
...) and secure boot. When `installer` or `secureBoot` is omitted, the operator reads the platform
and secure boot state of each node, so one plan can cover nodes on different platforms. Set them
only to override what a node runs today.

:::caution

`source` used to default to `ghcr`. Plans that already exist keep the stored `ghcr` value, but a
new plan, or one deleted and re-applied, that omits `source` now uses Image Factory. Set
`source: ghcr` to keep the old behavior. Nodes that were not installed from a factory image report
no schematic, so set `schematicID` when moving them to `factory`
(`376567988ad370138ad8b2698212367b8edcb69b5fd68c80be1f2ec7d603b4ba` is the schematic without any
customization).

:::

**Without `schematicID`: keep each node's schematic.** The operator detects the schematic each node
is currently running and uses it for that node's installer image, so a version upgrade does not
lose the node's system extensions or kernel arguments.

```yaml
spec:
  target:
    talosVersion: v1.14.8
```

**With `schematicID`: set the target schematic.** The given schematic is used for every node. This
can intentionally change the extensions and customization of the Talos image.

```yaml
spec:
  target:
    talosVersion: v1.14.8
    schematicID: 376567988ad370138ad8b2698212367b8edcb69b5fd68c80be1f2ec7d603b4ba
    installer: aws                    # optional; overrides each node's platform
    secureBoot: true                  # optional; adds the -secureboot suffix
  groups:
    workers:
      concurrency: 2
  talosConfig:
    endpoints:
      - 10.0.0.10:50000
    secretRef:
      name: talos-credentials
      namespace: kangal-patch
```
