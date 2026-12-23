---
title: "Configure Prometheus"
date: 2025-04-28
weight: 2
description: >
  Prometheus Support
---


This page shows how you configure LWS to use prometheus metrics.

## Before you begin

Make sure you the following conditions are set:

- A Kubernetes cluster is running.
- The kubectl command-line tool has communication with your cluster.
- Prometheus is [installed](https://prometheus-operator.dev/docs/getting-started/installation/)
- Cert Manager can be optionally [installed](https://cert-manager.io/docs/installation/)

LWS supports either Kustomize or installation via a Helm chart.

### Kustomize Installation

1. Enable `prometheus` in `config/default/kustomization.yaml` and uncomment all sections with 'PROMETHEUS'.

#### Kustomize Prometheus with certificates

If you want to enable TLS verification for the metrics endpoint, follow the directions below.

1. Set `internalCertManagement.enable` to `false` in the LWS configuration.
2. Comment out the `internalcert` folder in `config/default/kustomization.yaml`.
3. Enable `cert-manager` in `config/default/kustomization.yaml` and uncomment all sections with 'CERTMANAGER'.
4. To enable secure metrics with TLS protection, uncomment all sections with 'PROMETHEUS-WITH-CERTS'.

### Helm Installation

#### Prometheus installation

LWS can also supports helm deployment for Prometheus.

1. Set `enablePrometheus` in your values.yaml file to true.

#### Helm Prometheus with certificates

If you want to secure the metrics endpoints with external certificates:

1. Set `internalCertManagement.enable` to `false` in the LWS configuration.
2. Set both `enableCertManager` and `enablePrometheus` to true.
3. Provide values for the tlsConfig, see the example below:

An example for your tlsConfig in the helm chart could be as follows:

```yaml
...
metrics:
  prometheusNamespace: monitoring
# tls configs for serviceMonitor
  serviceMonitor:
    tlsConfig:
      serverName: lws-controller-manager-metrics-service.lws-system.svc
      ca:
        secret:
          name: lws-metrics-server-cert
          key: ca.crt
```

The secrets must reference the cert manager generated secrets.

## LWS metrics

Besides the [controller-runtime metrics](https://book.kubebuilder.io/reference/metrics-reference), the LWS controller manager serves these counters on the same endpoint:

| Metric | Labels | Description |
|---|---|---|
| `lws_group_recreations_total` | `namespace`, `name`, `reason` | Groups the pod controller recreated by deleting their leader pod. `reason` is `PodRestart` when the restart policy recreated the group after a container of the group restarted or a pod of the group was deleted, and `UpgradeSplit` when an LWS upgrade split the group across PodGroups. |
| `lws_group_restart_budget_exhausted_total` | `namespace`, `name` | Groups terminated because they used up `maxGroupRestarts`. Such a group stays down until it is recovered explicitly. |
| `lws_group_restart_backoffs_total` | `namespace`, `name` | Group recreations delayed by `restartBackoff`. |
| `lws_disaggregatedset_slice_rollouts_started_total` | `namespace`, `name` | Slice rollouts that started: a DisaggregatedSet slice began to roll to another revision. A rollout of a DisaggregatedSet with 10 slices counts 10 times. |
| `lws_disaggregatedset_slice_rollouts_completed_total` | `namespace`, `name` | Slice rollouts that completed: the slice's old revisions are drained and its target revision is Ready. |
| `lws_disaggregatedset_rollout_recovery_steps_total` | `namespace`, `name`, `reason` | DisaggregatedSet rollout steps that went past `maxSurge` or `maxUnavailable` to unblock the rollout. `reason` is `BootstrapSurge` when the step created a target replica without a free `maxSurge` slot, `AvailabilityFallback` when it retired old replicas past `maxUnavailable` to release capacity for target Pods the scheduler reports as unschedulable, and `ZeroTargetRelease` when it released a group of a role whose target is 0 past `maxUnavailable` because the scheduler keeps rejecting a peer role's replacement. |

`namespace` and `name` identify the LeaderWorkerSet, or the DisaggregatedSet for the `lws_disaggregatedset_*` counters. An object's series start at 0 when its controller first reconciles it and are removed when the object is deleted. `rate()` and `increase()` see the first event only if Prometheus scraped the 0 before it.

A slice's rollout counts once when it starts and once when it completes, even if the controller emits its `RollingUpdateStarted` or `RollingUpdateCompleted` event again. It starts when the controller creates the slice's target revision, also while a canary holds the slice's groups on the old one. A rollback to a revision whose LeaderWorkerSets still exist counts as a start too, without a `RollingUpdateStarted` event.
