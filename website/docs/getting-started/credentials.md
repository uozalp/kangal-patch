---
title: Talos credentials
description: Give the operator access to the Talos API.
---
Pick one source. A plan without `talosConfig.secretRef` uses the in-cluster one.

## In-cluster (Talos API access from Kubernetes)

Talos can issue credentials to a namespace through a `talos.dev` `ServiceAccount`, so no Secret has
to be created by hand. Control plane nodes must allow the operator namespace and the role
(this needs `machine.features.rbac: true`):

```yaml
# Talos v1.14 and above
apiVersion: v1alpha1
kind: KubeTalosAPIAccessConfig
allowedRoles:
  - os:admin
allowedKubernetesNamespaces:
  - kangal-patch
```

```yaml
# Talos before v1.14: machine config patch
machine:
  features:
    rbac: true
    kubernetesTalosAPIAccess:
      enabled: true
      allowedRoles:
        - os:admin
      allowedKubernetesNamespaces:
        - kangal-patch
```

```bash
# Apply to every existing control plane node (patch.yaml holds the machine config patch above)
talosctl -n <cp1>,<cp2>,<cp3> patch machineconfig --patch @patch.yaml
```

Then let the Helm chart request the credential. Talos creates the Secret `kangal-patch-talos` with a
talosconfig under the key `config`:

```bash
helm upgrade --install kangal-patch ./helm/kangal-patch -n kangal-patch --set talos.serviceAccount.create=true
```

Without Helm, apply [config/samples/talos-serviceaccount.yaml](https://github.com/uozalp/kangal-patch/blob/main/config/samples/talos-serviceaccount.yaml)
in the operator namespace instead. The role must be `os:admin`: tested on Talos v1.14, `os:operator` and `os:reader` are denied the
Talos upgrade call and reading the machine config (needed to patch Kubernetes components), and
`os:operator` can only read nodes and pull images. Preflight fails with `TalosPermissionDenied` when
the role is too weak.

## Secret created by hand

The operator reads the Talos API credentials from a Secret in the operator namespace. Each key
holds the PEM value, either raw (as stored by `kubectl create secret generic --from-file`) or
**base64-encoded** (the encoding used in a `talosconfig` file, so the values can be copied from it).

```bash
CA_CERT=$(base64 -w0 < /path/to/ca.crt)
CLIENT_CERT=$(base64 -w0 < /path/to/client.crt)
CLIENT_KEY=$(base64 -w0 < /path/to/client.key)

kubectl create secret generic talos-credentials \
  --namespace kangal-patch \
  --from-literal=ca.crt="$CA_CERT" \
  --from-literal=tls.crt="$CLIENT_CERT" \
  --from-literal=tls.key="$CLIENT_KEY"
```

A manifest example is available in [config/samples/talos-secret-example.yaml](https://github.com/uozalp/kangal-patch/blob/main/config/samples/talos-secret-example.yaml).

:::warning

These credentials grant full administrative access to the Talos API. Restrict access to the
Secret with RBAC and consider an external secret manager.

:::

Reference it from the plan with `talosConfig.secretRef`. A Secret holding a talosconfig under the key
`config` (like the in-cluster one) is accepted there too.

## Endpoints

List several control plane endpoints in `talosConfig.endpoints` so rebooting one does not break the
run; the Talos client fails over between them. If `endpoints` is omitted, the ones in the Secret's
talosconfig are used; for the in-cluster credential that is the `talos.default` Service, which Talos
keeps pointed at all control plane nodes, so no `endpoints` are needed there. Preflight warns about a single endpoint and, if the client certificate expires
within `talosConfig.certExpiryWarningDays` (default 14, `0` disables), about that too. The in-cluster
credential is exempt: Talos issues it for 6 hours and reissues it when less than an hour is left, and
the operator reads the Secret on every connection.
