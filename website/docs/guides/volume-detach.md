---
title: Volume detach
description: Wait for PersistentVolumes to detach before a reboot.
---
After the drain and before the Talos upgrade, a node waits until no `storage.k8s.io/v1`
`VolumeAttachment` points at it any more, so a CSI volume is never still attached to a node that
reboots (stale attachments, multi-attach errors on the node the pod moved to). A node without
attachments goes straight to `Upgrading`; one with attachments waits in phase
`WaitingForVolumeDetach`, its message listing the remaining attachments. Single-node clusters
never wait, since the pods had nowhere to go.

Once `volumeDetach.timeout` (default `5m`) passes, `onTimeout: Fail` (default) fails the PatchJob,
releases the cordon and counts towards `failurePolicy`; `onTimeout: Continue` upgrades anyway and
records a warning Event. Use `Continue` for attachments that never detach on drain, for example
volumes used by DaemonSet pods.

`onTimeout: ContinueIfOrphaned` is the safer middle: at the timeout it checks the pods still on the
node (DaemonSet, static and terminating pods). If none of them mounts a remaining volume, the
attachments are orphaned, for example a stale attachment of a deleted PVC, and the node is upgraded
anyway with a warning Event, since the reboot clears them. If a pod on the node still uses one, the
PatchJob fails like `Fail`, naming the attachment and PVC. An attachment whose PV is gone or unbound
counts as orphaned. Events: `VolumeDetachWaiting`, `VolumeDetachTimeout`.

```yaml
spec:
  volumeDetach:
    timeout: 5m
  groups:
    database:
      selector: {matchLabels: {workload: database}}
      volumeDetach:
        timeout: 10m       # group fields override the plan's
    gpu:
      selector: {matchLabels: {gpu: "true"}}
      volumeDetach:
        enabled: false
```

Needs `get`, `list` and `watch` on `volumeattachments.storage.k8s.io`, and `get` on
`persistentvolumes` for `ContinueIfOrphaned`, included in the Helm chart
and `config/rbac`.
