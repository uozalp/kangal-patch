---
title: Image pre-pull
description: Pull the installer image before nodes are cordoned.
---
Before the first node is cordoned, the operator pulls each node's installer image onto that node
through the Talos image API (Talos 1.13 and newer), into the `system` containerd namespace the
upgrade reads from. Registry, schematic or tag problems then show up before any node is touched,
and the cordoned window no longer includes the download. The image is resolved exactly like the
upgrade does (`source`, `schematicID` or the node's current schematic, `secureBoot`).

The plan is in phase `PrePulling` while it waits, its message counting the nodes done and the
last error of each node waiting for a retry. A pull without progress for 90s is aborted and
retried with backoff (1m doubling to 5m). A node failing for longer than `prePull.timeout`
(default `10m`) is given up: it counts towards `failurePolicy` and is later upgraded without a
pre-pulled image. Nodes already at the target and nodes on Talos older than 1.13 are skipped with
an Event. Results are kept in `status.prePulledNodes` by node and UID, so a node that joins later or
is recreated is pulled before its turn; a pull interrupted by an operator restart starts again.

```yaml
spec:
  prePull:
    enabled: true          # default true; set false for air-gapped clusters or slow links
    mode: all              # default all: every node before the first one; perGroup: each group right before it starts
    concurrency: 2         # default 2; nodes downloading at the same time (not how many are upgraded at once)
    timeout: 10m           # default 10m; how long a node may keep failing before it counts as a failure
```

Events: `PrePullStarted`, `PrePullSkipped`, `PrePullFailed`, `PrePullCompleted`. No extra Kubernetes
RBAC; the Talos credentials must allow the image pull (`os:operator` or higher).
