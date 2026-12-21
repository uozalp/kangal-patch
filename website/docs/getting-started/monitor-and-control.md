---
title: Monitor and control
description: Follow a rollout and pause, resume or cancel it.
---
## Monitor progress

```console
$ kubectl get patchplan -w
NAME             PHASE       TALOSTARGET   K8STARGET   TOTAL   RUNNING   COMPLETED   FAILED   AGE
simple-upgrade   Completed   v1.14.8                   6       0         6           0        79m

$ kubectl get patchjob
$ kubectl get patchplan simple-upgrade -o jsonpath='{.status}' | jq
{
  "completedNodes": 6,
  "completionTime": "2025-12-28T20:54:03Z",
  "failedNodes": 0,
  "lastNodeScheduledAt": "2025-12-28T20:54:03Z",
  "message": "all nodes processed",
  "phase": "Completed",
  "startTime": "2025-12-28T19:32:29Z",
  "targetTalosVersion": "v1.14.8",
  "totalNodes": 6
}
```


## Pause, resume and cancel

Pause and resume:

```bash
kubectl patch patchplan simple-upgrade --type merge -p '{"spec":{"paused":true}}'
kubectl patch patchplan simple-upgrade --type merge -p '{"spec":{"paused":false}}'
```

Cancel:

```bash
kubectl patch patchplan simple-upgrade --type merge -p '{"spec":{"cancelled":true}}'
```

A cancelled plan moves to the `Cancelled` phase and the controller stops scheduling new nodes.
Unlike pause, the plan is not requeued, and `PatchJobs` already in progress are not interrupted and
run to completion. Cancelling is not enforced as irreversible: setting `cancelled` back to `false`
resumes scheduling. To stop for good, delete the plan.
