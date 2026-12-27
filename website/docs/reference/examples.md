---
title: Examples
description: Ready-to-apply sample manifests.
---
Ready-to-apply manifests are in [config/samples](https://github.com/uozalp/kangal-patch/tree/main/config/samples):

| Sample | Purpose |
|--------|---------|
| [full-reference.yaml](https://github.com/uozalp/kangal-patch/blob/main/config/samples/full-reference.yaml) | Every PatchPlan option in one file, with defaults explained |
| [simple-upgrade.yaml](https://github.com/uozalp/kangal-patch/blob/main/config/samples/simple-upgrade.yaml) | Control plane first, then workers |
| [controlplane-only.yaml](https://github.com/uozalp/kangal-patch/blob/main/config/samples/controlplane-only.yaml) | Patch only the control plane |
| [custom-groups.yaml](https://github.com/uozalp/kangal-patch/blob/main/config/samples/custom-groups.yaml) | Custom rollout groups with a defined order |
| [node-hooks-datadog.yaml](https://github.com/uozalp/kangal-patch/blob/main/config/samples/node-hooks-datadog.yaml) | Mute Datadog for each node while it is upgraded |
| [maintenance-window.yaml](https://github.com/uozalp/kangal-patch/blob/main/config/samples/maintenance-window.yaml) | Restrict patching to maintenance windows |
| [etcd-snapshot.yaml](https://github.com/uozalp/kangal-patch/blob/main/config/samples/etcd-snapshot.yaml) | etcd snapshot to S3 before the control plane, with its Secret |
| [auto-update.yaml](https://github.com/uozalp/kangal-patch/blob/main/config/samples/auto-update.yaml) | Follow upstream Talos releases |
| [auto-update-slack-approval.yaml](https://github.com/uozalp/kangal-patch/blob/main/config/samples/auto-update-slack-approval.yaml) | Auto-update with approval in Slack |
| [auto-update-promotion-upstream.yaml](https://github.com/uozalp/kangal-patch/blob/main/config/samples/auto-update-promotion-upstream.yaml) | Auto-update that publishes completed versions (test cluster) |
| [auto-update-promotion-downstream.yaml](https://github.com/uozalp/kangal-patch/blob/main/config/samples/auto-update-promotion-downstream.yaml) | Auto-update held back until an upstream stage completed the release (prod cluster) |
| [promotion-secret-example.yaml](https://github.com/uozalp/kangal-patch/blob/main/config/samples/promotion-secret-example.yaml) | Registry credentials for the promotion gate |
| [karpenter-upgrade.yaml](https://github.com/uozalp/kangal-patch/blob/main/config/samples/karpenter-upgrade.yaml) | Control plane in place, Karpenter workers replaced |
| [karpenter-nodeclass.yaml](https://github.com/uozalp/kangal-patch/blob/main/config/samples/karpenter-nodeclass.yaml) | `EC2NodeClass` that selects the images Kangal publishes |
| [karpenter-publish-first-image.yaml](https://github.com/uozalp/kangal-patch/blob/main/config/samples/karpenter-publish-first-image.yaml) | One-off Job publishing the first AMI |
| [image-publisher-aws-iam.tf](https://github.com/uozalp/kangal-patch/blob/main/config/samples/image-publisher-aws-iam.tf) | Staging bucket, `vmimport` role and publisher policy |
| [image-publisher-aws-secret-example.yaml](https://github.com/uozalp/kangal-patch/blob/main/config/samples/image-publisher-aws-secret-example.yaml) | AWS credentials Secret of the publisher |
| [slack-secret-example.yaml](https://github.com/uozalp/kangal-patch/blob/main/config/samples/slack-secret-example.yaml) | Slack tokens Secret |
| [talos-secret-example.yaml](https://github.com/uozalp/kangal-patch/blob/main/config/samples/talos-secret-example.yaml) | Talos credentials Secret |
| [talos-serviceaccount.yaml](https://github.com/uozalp/kangal-patch/blob/main/config/samples/talos-serviceaccount.yaml) | In-cluster Talos credentials via a `talos.dev` ServiceAccount |
