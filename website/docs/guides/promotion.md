---
title: Promotion gate
description: Hold back a release until an upstream cluster has completed it.
---
A downstream cluster (for example prod) can refuse to roll out a Talos release until an upstream
cluster (for example test) has completed that same release. Clusters cannot see each other, so they
share small records stored as OCI artifacts in a container registry: the upstream cluster publishes
"version X completed here", the downstream cluster reads it. A plan without `promotion` behaves as
before.

```yaml
# upstream (test) cluster
spec:
  target:
    autoUpdate:
      enabled: true
      promotion:
        publish:
          stage: test
          oci: ghcr.io/acme/kangal-promotions
          secretRef:
            name: kangal-promotions-push
```

```yaml
# downstream (prod) cluster
spec:
  target:
    autoUpdate:
      enabled: true
      promotion:
        waitFor:
          - stage: test
            oci: ghcr.io/acme/kangal-promotions
            soak: 72h
            secretRef:
              name: kangal-promotions-pull
```

- `publish` and `waitFor` can both be set on one plan, so chains work (dev, then staging, then prod).
- `waitFor` is a list and every entry must be satisfied.
- `stage` is a DNS label, because it becomes part of the tag.
- `soak` (default `0s`) is how long a version must have been completed upstream before it is used.
- `secretRef` is optional, see [Credentials](#credentials).

## How it works

**Publishing.** When a child plan of a template with `promotion.publish` is `Completed` with zero
failed nodes, the operator pushes one artifact tagged `<stage>-<version>`, for example `test-v1.14.8`
(artifact type `application/vnd.kangalpatch.promotion.v1+json`). Its single JSON layer holds the stage,
version, `completedAt`, cluster name (the plan's `etcdSnapshot.clusterName`, if set), node count and plan
name; the stage, version and `completedAt` are mirrored into the manifest annotations, so a reader needs
one manifest request.

- A plan that ended `Failed` or `Cancelled`, or completed with failed nodes, publishes nothing. If
  nodes lag and a catch-up plan for the same version later completes without failures, that plan publishes.
- Publishing is idempotent and an existing tag is never overwritten, so `completedAt` never moves.
- A publish error never fails the rollout. It is retried every 5 minutes and shown in
  `status.autoUpdate.promotion.publishError` and as a `PromotionPublishFailed` Event.

**Gating.** Each release check looks up the candidate versions, after `allow` and `minReleaseAge`. A
version is taken only when every `waitFor` entry has a record for it and `completedAt + soak` has
passed. The gate fails closed: a missing record, an unreachable registry or bad credentials all hold
the release back, and nothing ever times out into "go ahead". If the upstream stage skipped a version,
this cluster only takes versions the upstream stage completed. Every other gate (`allow`,
`minReleaseAge`, Slack approval, maintenance windows) still applies.

## Credentials

The operator namespace holds the Secrets. A `secretRef` names a `kubernetes.io/dockerconfigjson`
Secret; its `namespace` must be the operator namespace or omitted.

```sh
kubectl -n kangal-patch create secret docker-registry kangal-promotions-push \
  --docker-server=ghcr.io --docker-username=<user> --docker-password=<token>
```

Whoever can push to the promotion repository decides what prod takes. Give upstream clusters a push
token for their own repository, and give downstream clusters a read-only token through `secretRef`,
never the operator's own Docker config.

Without `secretRef` the operator uses the Docker configuration (`~/.docker/config.json` and its
credential helpers) of its own container, and anonymous access when there is none.

| Registry | Push (`publish`) | Pull (`waitFor`) |
|----------|------------------|------------------|
| GHCR | A personal access token (classic) with `write:packages`. Fine-grained tokens are not supported by GitHub Packages, and `GITHUB_TOKEN` only works inside GitHub Actions | A personal access token (classic) with `read:packages`, or none for a public package |
| ECR | Credentials from `aws ecr get-login-password` | The same. These tokens expire after 12 hours, so refresh the Secret on a schedule |
| Other | A username and password or token with push rights | A pull-only credential, or none for a public repository |

The operator does not exchange cloud identities (IRSA, Pod Identity, workload identity) for registry
tokens itself. Refresh a Secret from them instead.

On GHCR a package first pushed under a user or organization is private. Make the package public, or
grant the pulling credential read access, before the downstream cluster reads it.

## Checking the setup

Every release check verifies each repository and credential: push access for `publish`, pull access
for `waitFor`. Failures are listed in `status.autoUpdate.promotion.problems` and raised as a
`PromotionCheckFailed` Event, so a bad token is visible before it silently holds prod back.
Publishing checks write access by pushing the empty OCI descriptor, which leaves nothing behind.

## Manual override

To roll out a release that is not promoted yet, annotate the template with the exact version:

```sh
kubectl annotate patchplan prod kangalpatch.ozalp.dk/promotion-override=v1.14.8
```

- The version is treated as promoted and soaked. Only the promotion gate is bypassed; `allow`,
  `minReleaseAge`, Slack approval and the rest still apply. The annotation is read at the next release
  check, so it can take up to `checkInterval` to take effect.
- It must be an exact version, never `true`. A version that is not a real, permitted release does
  nothing and is reported in `status.autoUpdate.promotion.overrideIgnored`, for example
  `override v1.14.9 ignored: not an eligible release`.
- The annotation stays on the template until you remove it. It names one version, so it has no effect
  once that version is rolled out.
- The child plan created for that version gets `kangalpatch.ozalp.dk/promotion-overridden: <version>`,
  and a `PromotionOverridden` Event is emitted, so overridden rollouts can be found later.
- With Slack approval, the release message says the promotion gate was overridden.

## Slack

The approval message of a gated release shows the evidence, for example `Promotion: completed in test
3 days ago`.

## Troubleshooting

`status.autoUpdate.promotion.heldBack` and the plan's `status.message` give the reason for each
release that is not taken:

| Message | Meaning |
|---------|---------|
| `v1.14.8 held back: not yet completed in stage test` | No record exists. Check the upstream plan completed without failed nodes, and that its `publish.oci` and `stage` match this `waitFor` entry |
| `v1.14.8 held back: completed in stage test <time>, soak until <time>` | The record exists and is soaking |
| `v1.14.8 held back: cannot read stage test: ...` | The registry is unreachable, the credentials are wrong or the Secret is missing. See `status.autoUpdate.promotion.problems` |

List the records with `oras repo tags <repository>` and inspect one with
`oras manifest fetch <repository>:test-v1.14.8`.
