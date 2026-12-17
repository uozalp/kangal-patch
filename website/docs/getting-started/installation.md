---
title: Installation
description: Install the operator with Helm or kubectl.
---
## Prerequisites

- A Kubernetes cluster running Talos Linux
- `kubectl` configured for the cluster
- Helm 3.x (for Helm installation)
- Client credentials for the Talos API (CA certificate, client certificate and key)

## Install with Helm

```bash
helm install kangal-patch oci://ghcr.io/uozalp/helm/kangal-patch \
  --version 0.5.0 \
  --namespace kangal-patch \
  --create-namespace
```

Chart settings (replicas, resources, leader election, RBAC) are documented in
[helm/kangal-patch/values.yaml](https://github.com/uozalp/kangal-patch/blob/main/helm/kangal-patch/values.yaml). Two replicas with leader election are the default.

The chart installs the CRDs from its `crds/` directory on first install. Helm never upgrades or deletes them, so on
chart upgrades apply the CRDs from the GitHub Release (or `kubectl apply -k config/crd`) first.

## Install with kubectl

```bash
# CRDs
kubectl apply -k config/crd

# RBAC and operator
kubectl apply -k config/manager
```

## Verify the installation

```bash
kubectl -n kangal-patch get pods
kubectl get crd patchplans.kangalpatch.ozalp.dk patchjobs.kangalpatch.ozalp.dk
```


## Uninstalling

```bash
helm uninstall kangal-patch --namespace kangal-patch
# or
kubectl delete -k config/manager

# Removing the CRDs also deletes all PatchPlans and PatchJobs
kubectl delete -k config/crd
```
