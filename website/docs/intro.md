---
title: Overview
description: What KangalPatch is and what it does.
slug: /
---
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
- **Karpenter nodes on AWS** replaced from a freshly published Talos AMI, one by one, under the same rollout rules
- **Pre and post hooks** that run your Jobs around the rollout, around each group and around each node (backups, pausing CI, muting monitoring for one host)
- **Failure budgets** that halt or pause the rollout when a threshold is reached
- **Maintenance windows** with date exclusions
- **Auto-update** that follows upstream Talos releases, with a minimum release age, optionally approved in Slack
- **Pause, resume and cancel** for manual intervention
- **Live status tracking** per plan, group and node
- **Automatic cleanup** of finished `PatchJobs` after a retention period
