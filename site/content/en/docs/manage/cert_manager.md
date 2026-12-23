---
title: "Configure external cert-manager"
date: 2025-04-28
weight: 1
description: >
  Cert Manager Support
---

Configure cert-manager to issue and rotate LWS certificates.

## Before you begin

Make sure the following conditions are set:

- A Kubernetes cluster is running.
- The kubectl command-line tool has communication with your cluster.
- Cert Manager is [installed](https://cert-manager.io/docs/installation/)

LWS supports either Kustomize or installation via a Helm chart.

### Kustomize Installation

1. Set `internalCertManagement.enable` to `false` in
   `config/manager/controller_manager_config.yaml`.
2. In `config/default/kustomization.yaml`, comment out the `../internalcert`
   resource and uncomment `../certmanager`. Enable `webhookcainjection_patch.yaml`
   and uncomment the `replacements` block marked `[CERTMANAGER]`.
3. In `config/crd/kustomization.yaml`, uncomment the `[CERTMANAGER]` patch for
   the conversion webhook's CA injection.
4. Apply the manifests from the repository root.

   ```shell
   kubectl apply --server-side -k config/default
   ```

### Helm Installation

Configure the chart to use cert-manager.

```yaml
enableCertManager: true
```

Pass the file with `--values` when you [install LWS](../../installation/#install-by-helm)
or [upgrade it](../../installation/#upgrade-by-helm). The chart disables
internal certificate management, creates the cert-manager Issuer and
Certificates, and configures webhook CA injection.

Wait for the webhook certificate in the default `lws-system` namespace.

```shell
kubectl -n lws-system wait --for=condition=Ready certificate/lws-serving-cert --timeout=5m
```

To scrape metrics using the cert-manager certificate, follow the
[Prometheus Helm instructions](../prometheus/#helm-prometheus-with-certificates).
