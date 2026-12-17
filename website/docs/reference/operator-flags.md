---
title: Operator flags
description: Command-line flags of the operator.
---
| Flag | Default | Description |
|------|---------|-------------|
| `--metrics-bind-address` | `:8080` | Metrics endpoint address |
| `--health-probe-bind-address` | `:8081` | Health and readiness probe address |
| `--leader-elect` | `false` | Enable leader election (enabled by the Helm chart) |
| `--slack-channel-id` | - | Slack channel for release approvals; enables [Slack approval](../guides/slack-approval.md) |
| `--slack-approvers` | - | Comma-separated Slack user IDs allowed to approve or reject |
| `--slack-required-approvals` | `1` | Approvals a release needs |
| `--hook-namespaces` | - | Comma-separated namespaces hook Jobs may run in, see [Hook namespaces](../guides/hooks.md#hook-namespaces); empty rejects every hook |
| `--image-publisher-image` | - | Operator image the image publish Job runs; empty disables [Karpenter groups](../guides/karpenter.md) |
| `--image-publisher-service-account` | - | ServiceAccount of the publish Job in the operator namespace |
| `--image-publisher-credentials-secret` | - | Secret in the operator namespace with AWS credentials (keys `access_key`, `secret_key`, optional `session_token`); empty uses the ServiceAccount's role |
| `--image-publisher-region` | - | AWS region images are published in |
| `--image-publisher-cluster-name` | - | Value of the `kangalpatch.ozalp.dk/cluster` tag on every published AMI |
| `--image-publisher-bucket` | - | S3 bucket the raw disk is staged in |
| `--image-publisher-timeout` | `1h` | How long the publish Job may run |

The Slack tokens are read from the `SLACK_BOT_TOKEN` and `SLACK_APP_TOKEN` environment variables.
