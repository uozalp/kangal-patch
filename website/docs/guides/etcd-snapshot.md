---
title: etcd snapshot
description: Take an etcd snapshot and upload it to S3 before control plane nodes are upgraded.
---
Before a control plane node is upgraded, the operator takes an etcd snapshot through the Talos API
and uploads it to S3-compatible storage. If the snapshot or the upload fails, no control plane
node is touched. The snapshot contains every Secret of the cluster, so it is always uploaded with
server-side encryption.

Restore is not done by the operator. It runs on the cluster it would restore, and a restore wipes
etcd and loses every change after the snapshot, so it stays a manual decision, see
[Restore etcd from a snapshot](../troubleshooting.md#restore-etcd-from-a-snapshot).

## When it runs

- Right before a control plane node is scheduled, never at the start of the plan: workers may run
  for hours first and the snapshot must be fresh.
- Before **every** control plane node, but only when the latest snapshot is older than `staleAfter`
  (default `1h`). A normal control plane roll therefore takes one snapshot; a slow or paused roll
  takes another when it continues.
- Plans that schedule no control plane node take none. It applies to Talos and to Kubernetes-only upgrades.
- Skipped, with the state `Skipped`, for control plane nodes whose [health gate](./health-gate.md)
  has `etcd: false` (external etcd).

One snapshot is enough: every etcd member holds the same data. It is taken from a Ready control
plane node other than the one about to be upgraded when there is one.

The plan is in phase `SnapshottingEtcd` while it works. A failing snapshot is retried with backoff
(30s doubling to 2m). After `timeout` (default `10m`) it is given up, counts as one failure towards
`failurePolicy.maxFailures` and no control plane node is scheduled. With `Pause`, fix the cause and
set `spec.paused` back to `false` to try again.

## Configuration

```yaml
spec:
  etcdSnapshot:
    enabled: true
    clusterName: prod-eu-1        # required; the folder in the bucket, so one bucket serves many clusters
    s3:
      bucket: acme-etcd-snapshots
      prefix: prod                # optional
      region: eu-north-1
      endpoint: ""                # set for MinIO, Ceph, R2 and similar
      forcePathStyle: false       # usually true for MinIO
      kmsKeyID: ""                # SSE-KMS key; without it SSE-S3 is requested
      secretRef:
        name: kangal-etcd-s3      # optional; without it the ambient credentials (IRSA, Pod Identity) are used
    retain: 5                     # snapshots kept per plan; 0 or omitted keeps all
    timeout: 10m                  # how long a snapshot may keep failing
    staleAfter: 1h                # retake before the next control plane node when older; at least 5m
```

The Secret lives in the operator namespace and holds `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`,
see [etcd-snapshot.yaml](https://github.com/uozalp/kangal-patch/blob/main/config/samples/etcd-snapshot.yaml).
`clusterName` accepts lowercase letters, digits and `-`.

Objects are stored as

```
<prefix>/<clusterName>/<plan name>/<RFC3339 time>-<talos version>.snapshot
<prefix>/<clusterName>/<plan name>/<RFC3339 time>-<talos version>.snapshot.sha256
```

The `.sha256` file is in `sha256sum` format. For plans created by an
[auto-update](./auto-update.md) template the plan name is the name of the child plan, so each
release keeps its own `retain` snapshots.

## Verification

The snapshot is streamed to S3 without being held in memory or written to disk, while its SHA-256
is computed. It counts as taken when the upload succeeded, it is larger than 64 KiB and a `HEAD` on
the object reports the streamed size. A snapshot failing the check is deleted.

## Retention

After a successful upload the oldest snapshots under `<prefix>/<clusterName>/<plan name>/` beyond
`retain` are deleted with their checksums. A failure to prune is only a warning, in
`status.etcdSnapshot.message` and the `EtcdSnapshotRetentionFailed` Event.

## Preflight

When enabled and a snapshot will be taken for some control plane node (not for provisioner groups or
groups with `healthGate.etcd: false`), preflight checks that the Secret exists and
that the bucket is writable by writing and deleting a small object in the plan's folder. A bad
credential fails before any node is touched, with the reason `EtcdSnapshotUnavailable`.

## Status, Events and Slack

```bash
kubectl get patchplan <name> -o jsonpath='{.status.etcdSnapshot}'
```

`status.etcdSnapshot` holds `state` (`Succeeded`, `Failed` or `Skipped`), `bucket`, `key`, `size`,
`sha256`, `takenAt`, `node` and `message`. After a failure the other fields still describe the last
successful snapshot. Events: `EtcdSnapshotStarted`, `EtcdSnapshotCompleted`, `EtcdSnapshotFailed`,
`EtcdSnapshotRetentionFailed`, `EtcdSnapshotSkipped`.

When a control plane node fails, the Slack failure message names the snapshot location, its
checksum and links to the restore instructions.

## IAM policy

The credentials need to write, read the size of, list and delete objects under the cluster's folder:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Action": ["s3:PutObject", "s3:GetObject", "s3:DeleteObject"],
      "Resource": "arn:aws:s3:::acme-etcd-snapshots/prod/prod-eu-1/*"
    },
    {
      "Effect": "Allow",
      "Action": "s3:ListBucket",
      "Resource": "arn:aws:s3:::acme-etcd-snapshots",
      "Condition": { "StringLike": { "s3:prefix": "prod/prod-eu-1/*" } }
    }
  ]
}
```

With `kmsKeyID` also allow `kms:GenerateDataKey` and `kms:Decrypt` on the key. Give each cluster
its own folder in the policy so a cluster can never touch another one's snapshots.

## MinIO

```yaml
spec:
  etcdSnapshot:
    enabled: true
    clusterName: lab
    s3:
      bucket: etcd-snapshots
      endpoint: https://minio.example.com
      forcePathStyle: true
      secretRef:
        name: kangal-etcd-s3
```

Server-side encryption is always requested, and MinIO rejects that unless its KMS is configured
(or `kmsKeyID` names a key of it). Preflight shows the error before any node is touched.

## Credentials and memory

Taking a snapshot needs the Talos role `os:etcd:backup`, `os:operator` or `os:admin`. The
`os:admin` role the operator already needs for upgrades covers it, so the default credentials work
unchanged. The memory of an upload is bounded by its part buffers (two parts of 8 MiB in flight),
not by the size of the snapshot.

Client-side encryption is not built in. It would sit between the Talos stream and the upload.
