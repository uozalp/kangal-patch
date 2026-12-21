---
title: Upgrading across versions
description: Multi-version Talos and Kubernetes upgrades and version compatibility.
---
## Upgrading across multiple Talos versions

Talos does not reliably support jumping several minor versions in one upgrade. A large skip
(for example `v1.11.x` → `v1.14.x`) can fail silently: the upgrade call succeeds and the node
reboots, but it boots back into the *old* partition and no error is reported. The `PatchJob` then
appears stuck waiting for a target version that never arrives.

The preflight checks warn when the target is more than one Talos minor ahead of a node, but do not block it.
If you are multiple minor versions behind, upgrade in stages. For example `v1.11.x` → `v1.13.10` → `v1.14.0`:

```bash
# Stage 1: v1.11.x -> v1.13.10
kubectl apply -f - <<EOF
apiVersion: kangalpatch.ozalp.dk/v1alpha1
kind: PatchPlan
metadata:
  name: upgrade-stage-1
spec:
  target:
    talosVersion: v1.13.10
    source: factory
    installer: nocloud
  groups:
    workers: {concurrency: 1}
  talosConfig:
    endpoints: ["10.0.0.10:50000"]
    secretRef: {name: talos-credentials, namespace: kangal-patch}
EOF

# Wait for upgrade-stage-1 to reach phase Completed, then repeat with
# talosVersion: v1.14.0 as upgrade-stage-2.
```

See [Troubleshooting](../troubleshooting.md#a-patchjob-is-stuck-in-rebooting) for how to recognise a stuck upgrade.


## Kubernetes version compatibility

Not every Kubernetes version runs on every Talos version. Before setting `target.kubernetesVersion`,
check the Talos support matrix for the Talos version your nodes run:
`https://docs.siderolabs.com/talos/<talos-version>/getting-started/support-matrix`

| Talos version | Supported Kubernetes versions |
|---|---|
| [1.15](https://docs.siderolabs.com/talos/v1.15/getting-started/support-matrix) | 1.38, 1.37, 1.36, 1.35, 1.34, 1.33 |
| [1.14](https://docs.siderolabs.com/talos/v1.14/getting-started/support-matrix) | 1.37, 1.36, 1.35, 1.34, 1.33 |
| [1.13](https://docs.siderolabs.com/talos/v1.13/getting-started/support-matrix) | 1.36, 1.35, 1.34, 1.33, 1.32, 1.31 |
| [1.12](https://docs.siderolabs.com/talos/v1.12/getting-started/support-matrix) | 1.35, 1.34, 1.33, 1.32, 1.31, 1.30 |
| [1.11](https://docs.siderolabs.com/talos/v1.11/getting-started/support-matrix) | 1.34, 1.33, 1.32, 1.31, 1.30, 1.29 |
| [1.10](https://docs.siderolabs.com/talos/v1.10/getting-started/support-matrix) | 1.33, 1.32, 1.31, 1.30, 1.29, 1.28 |

This table goes stale with every release; the linked matrices are authoritative. The
[preflight checks](./preflight-checks.md) reject a `target.kubernetesVersion` outside the range of a
built-in copy of this table. Talos versions newer than the built-in table are not checked.


## Upgrading across multiple Kubernetes versions

Kubernetes does not allow the API server to skip a minor version. The preflight checks reject a
`target.kubernetesVersion` that is more than one minor ahead of a control plane node, or more than three
minors ahead of a worker's kubelet (the maximum
[version skew](https://kubernetes.io/releases/version-skew-policy/)). Upgrade one minor at a time.
