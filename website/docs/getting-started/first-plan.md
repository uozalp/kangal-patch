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
    talosVersion: v1.11.6
    source: factory
    installer: nocloud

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
| `factory` | `factory.talos.dev/{installer}-installer[-secureboot]/{schematicID}:{talosVersion}` | Recommended. Required for Talos 1.14 and later. Supports schematics and secure boot |
| `ghcr` (default) | `ghcr.io/siderolabs/installer:{talosVersion}` | Legacy: Talos releases before 1.14 that do not need a custom schematic |

:::note

Since Talos 1.14.0 the default installer image is served by Image Factory and
`ghcr.io/siderolabs/installer` is no longer published with releases. `ghcr` is retained for older
Talos versions; for Talos 1.14 and later set `source: factory`. The preflight registry check fails
a plan whose installer image does not exist.

:::

With `source: factory`, `installer` is required (`aws`, `azure`, `nocloud`, ...).

**Without `schematicID`: keep each node's schematic.** The operator detects the schematic each node
is currently running and uses it for that node's installer image, so a version upgrade does not
lose the node's system extensions or kernel arguments.

```yaml
spec:
  target:
    talosVersion: v1.12.1
    source: factory
    installer: nocloud
```

**With `schematicID`: set the target schematic.** The given schematic is used for every node. This
can intentionally change the extensions and customization of the Talos image.

```yaml
spec:
  target:
    talosVersion: v1.12.1
    source: factory
    installer: aws
    schematicID: 376567988ad370138ad8b2698212367b8edcb69b5fd68c80be1f2ec7d603b4ba
    secureBoot: true                  # adds the -secureboot suffix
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
