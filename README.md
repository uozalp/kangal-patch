<div align="center">
  <img src="website/static/logo.png" alt="KangalPatch Logo" width="250"/>

  <h1>KangalPatch</h1>

  <p><strong>A Kubernetes operator for safe, rolling upgrades of Talos Linux clusters.</strong></p>

  <p>
    <a href="LICENSE">MIT License</a> ·
    <a href="https://kangalpatch.ozalp.dk/">Website</a> ·
    <a href="https://kangalpatch.ozalp.dk/docs/">Documentation</a> ·
    <a href="https://kangalpatch.ozalp.dk/docs/getting-started/installation/">Installation</a> ·
    <a href="https://kangalpatch.ozalp.dk/docs/troubleshooting/">Troubleshooting</a>
  </p>
</div>


---

## Overview

KangalPatch automates rolling upgrades of Talos Linux nodes and the Kubernetes components running
on them. For every node it handles draining, the OS upgrade, the reboot and the readiness checks,
while respecting PodDisruptionBudgets and the failure thresholds you configure.

You describe the desired state in a `PatchPlan`; the operator works out which nodes are affected,
runs preflight checks, and rolls the change out group by group.

## Features

- **Rolling Talos OS upgrades** with per-group concurrency limits
- **Kubernetes version upgrades** (kubelet, control plane static pods, kube-proxy) without reboots
- **Rollout groups and ordering** to patch databases, GPU nodes, workers and control plane in the order you choose
- **Safe draining** with PodDisruptionBudget enforcement
- **Preflight checks** that block a rollout before any node is touched
- **Health gate** before drain and after reboot: Node and Talos ready, etcd membership complete, control plane one at a time
- **Custom health checks** in CEL that hold the rollout until anything in the cluster is healthy
- **Volume detach wait** after drain, so no PersistentVolume is still attached when a node reboots
- **Image pre-pull** of the installer image before any node is cordoned
- **etcd snapshot** uploaded to S3 before control plane nodes are upgraded; no snapshot, no control plane upgrade
- **Karpenter nodes on AWS** replaced from a freshly published Talos AMI, one by one, under the same rollout rules
- **Pre and post hooks** that run your Jobs around the rollout, around each group and around each node (backups, pausing CI, muting monitoring for one host)
- **Failure budgets** that halt or pause the rollout when a threshold is reached
- **Maintenance windows** with date exclusions
- **Auto-update** that follows upstream Talos releases, with a minimum release age, optionally approved in Slack
- **Promotion gate** that holds a release back until an upstream cluster (for example test) has completed it, shared through an OCI registry
- **Pause, resume and cancel** for manual intervention
- **Live status tracking** per plan, group and node
- **Automatic cleanup** of finished `PatchJobs` after a retention period

## Quick start

```bash
helm install kangal-patch oci://ghcr.io/uozalp/helm/kangal-patch \
  --version 0.5.0 \
  --namespace kangal-patch \
  --create-namespace
```

Then give the operator [Talos credentials](https://kangalpatch.ozalp.dk/docs/getting-started/credentials/) and
[create a PatchPlan](https://kangalpatch.ozalp.dk/docs/getting-started/first-plan/).

## Documentation

| | |
|---|---|
| [Getting started](https://kangalpatch.ozalp.dk/docs/getting-started/) | Install, credentials, first rollout |
| [Guides](https://kangalpatch.ozalp.dk/docs/guides/) | Rollout groups, health checks, hooks, auto-update, Slack approval, Karpenter |
| [Reference](https://kangalpatch.ozalp.dk/docs/reference/) | Every PatchPlan field, operator flags, sample manifests |
| [Troubleshooting](https://kangalpatch.ozalp.dk/docs/troubleshooting/) | Failed preflight, stuck reboots, halted plans |

The documentation source is in [website/docs](website/docs).

## Contributing

Contributions are welcome. Open an issue to discuss larger changes, then submit a pull request.
Before submitting, run `make test` and `make lint`.
See [Development](https://kangalpatch.ozalp.dk/docs/development/) for the build and test targets.

## License

Released under the MIT License. See [LICENSE](LICENSE).
