---
title: Development
description: Build, test and contribute.
---
Run `make help` for all targets.

```bash
make build          # Build the manager binary
make test           # Regenerate manifests and code, then fmt, vet and test
make lint           # Run golangci-lint
make run            # Run the controller against the current kubeconfig
make manifests      # Regenerate CRDs and RBAC
make generate       # Regenerate deepcopy code
make docker-build IMG=ghcr.io/uozalp/kangal-patch TAG=dev
make install        # Install CRDs into the current cluster
make deploy         # Deploy the operator into the current cluster
```


## Contributing

Contributions are welcome. Open an issue to discuss larger changes, then submit a pull request.
Before submitting, run `make test` and `make lint`.
