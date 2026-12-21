---
title: Karpenter nodes on AWS
description: Replace Karpenter nodes from a published Talos AMI.
---
Nodes launched by [Karpenter](https://karpenter.sh) on AWS are replaced rather than upgraded in
place: Kangal publishes the target Talos release as an AMI and Karpenter's drift replaces the old
nodes. Kangal never edits an `EC2NodeClass` or `NodePool`; it only publishes the image and adds and
removes `karpenter.sh/do-not-disrupt` holds. The rest of the cluster (e.g. the control plane) is
patched in place as before.

One-time setup: an `EC2NodeClass` that selects the newest AMI with your schematic and cluster tag.

```yaml
apiVersion: karpenter.k8s.aws/v1
kind: EC2NodeClass
metadata: {name: talos}
spec:
  amiFamily: Custom                 # user data is the Talos machine config
  amiSelectorTerms:
    - tags:
        kangalpatch.ozalp.dk/schematic: "<schematic id>"
        kangalpatch.ozalp.dk/cluster: "<cluster name>"   # same as imagePublisher.aws.clusterName
```

Both tags are required: without `cluster`, an AMI published for one cluster drifts every other
cluster in the account that uses the same schematic. Then enable the publisher in the Helm values:

```yaml
imagePublisher:
  aws:
    enabled: true
    region: eu-west-1
    clusterName: prod
    bucket: my-talos-images
    serviceAccountAnnotations:
      eks.amazonaws.com/role-arn: arn:aws:iam::123456789012:role/kangal-image-publisher
```

The publish Job runs in the operator namespace under its own ServiceAccount
(`<release>-image-publisher`, annotate it with `serviceAccountAnnotations`). Without IRSA or Pod
Identity, set `imagePublisher.aws.credentialsSecret` to a Secret in the release namespace with the
keys `access_key`, `secret_key` and optionally `session_token`, the format the Vault AWS secrets
engine writes through the Vault Secrets Operator, see
[image-publisher-aws-secret-example.yaml](https://github.com/uozalp/kangal-patch/blob/main/config/samples/image-publisher-aws-secret-example.yaml).
Credentials are read when the Job starts, so they must stay valid for `timeout`.

**AWS resources.** The account needs a private staging bucket (the raw disk image is uploaded there
and deleted after the import; one bucket can serve every cluster in the account) and the
[`vmimport` service role](https://docs.aws.amazon.com/vm-import/latest/userguide/required-permissions.html),
which has a fixed name and is account-wide. The identity the Job runs as needs:

- `s3:PutObject`, `s3:GetObject`, `s3:DeleteObject`, `s3:AbortMultipartUpload` and
  `s3:ListMultipartUploadParts` on the bucket objects, and `s3:ListBucket` and
  `s3:GetBucketLocation` on the bucket;
- `ec2:ImportSnapshot`, `ec2:DescribeImportSnapshotTasks`, `ec2:DescribeSnapshots`,
  `ec2:RegisterImage`, `ec2:DescribeImages` and `ec2:CreateTags`;
- `iam:PassRole` on the `vmimport` role.

[image-publisher-aws-iam.tf](https://github.com/uozalp/kangal-patch/blob/main/config/samples/image-publisher-aws-iam.tf) creates the bucket, the
`vmimport` role and a policy with exactly these permissions.

**First image.** Karpenter needs an AMI with your tags before the `EC2NodeClass` switches to the tag
selector, otherwise it resolves no AMI and cannot launch nodes until a plan publishes one. Publish
the version the nodes run today once, by hand, with
[karpenter-publish-first-image.yaml](https://github.com/uozalp/kangal-patch/blob/main/config/samples/karpenter-publish-first-image.yaml) (the same
Job the operator creates for a plan), and switch the selector afterwards. Every later release is
published by the operator as part of the plan.

Mark a group with `provisioner.karpenter` (full example:
[karpenter-upgrade.yaml](https://github.com/uozalp/kangal-patch/blob/main/config/samples/karpenter-upgrade.yaml)):

```yaml
spec:
  target: {talosVersion: v1.14.8, source: factory, installer: aws}
  groups:
    controlPlane: {concurrency: 1}        # in place
    pool-a:
      selector: {matchLabels: {karpenter.sh/nodepool: a}}
      concurrency: 2
      provisioner: {karpenter: {replaceTimeout: 45m}}
  strategy: {order: [controlPlane, pool-a]}
```

Once every group before the first Karpenter group has finished, the plan:

1. holds every node of every Karpenter group with `karpenter.sh/do-not-disrupt: "true"` and the
   label `kangalpatch.ozalp.dk/held-by: <owner>` (the auto-update template for child plans, else
   the plan);
2. runs a publish Job per node architecture in the operator namespace, which streams
   `aws-<arch>.raw.xz` from the Image Factory into S3, imports it as a snapshot and registers the
   AMI (`status.image.images`). A failed Job fails the plan; delete the Job to retry;
3. waits until every involved `EC2NodeClass` lists the AMI in `status.amis` and sets
   `status.image.activatedTime`.

This step is not bound to maintenance windows: every node is held, so publishing replaces nothing.
Each node then goes through the usual scheduling, health checks, node hooks and windows, but is
released (its hold removed) instead of drained, and its PatchJob completes once Karpenter deleted
it. A node still not replaced after `replaceTimeout` is held again and its PatchJob fails. A node
that disappears before its release (spot, expiry) completes with "node replaced outside the plan".
Nodes Karpenter launches after `activatedTime` boot the new image and are left out of the plan.

Holds that are not ours are never removed; such a node waits in `Releasing` until `replaceTimeout`.
When the plan completes it releases every hold it still owns. A paused, failed, cancelled or
deleted plan keeps its holds and the image stays active, so held nodes stay on the old release.
Release them with a new plan for the same version, or by hand:

```bash
kubectl annotate node -l kangalpatch.ozalp.dk/held-by=<owner> karpenter.sh/do-not-disrupt-
kubectl label node -l kangalpatch.ozalp.dk/held-by=<owner> kangalpatch.ozalp.dk/held-by-
```

Preflight fails when a Karpenter group exists and the publisher is not enabled, `target` is not
`source: factory` with `installer: aws` or sets `secureBoot` or `kubernetesVersion`, a node is not
an AWS instance, the nodes run different schematics and `target.schematicID` is omitted (one image
is published per plan), a node of a Karpenter group has no `karpenter.sh/nodepool` label or a node
of an in-place group has one, or another node shares an `EC2NodeClass` with the Karpenter groups
without being in one (publishing would replace it uncontrolled).

Not supported: changing the Kubernetes version of replaced nodes, official Sidero AMIs, other
regions or clouds, and deleting old AMIs.
