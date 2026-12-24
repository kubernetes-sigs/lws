---
title: "Configure Prometheus"
date: 2025-04-28
weight: 2
description: >
  Prometheus Support
---


Use a Prometheus Operator ServiceMonitor to scrape metrics from the LWS controller manager.

## Before you begin

- A Kubernetes cluster is running.
- The kubectl command-line tool has communication with your cluster.
- [Prometheus Operator](https://prometheus-operator.dev/docs/getting-started/installation/)
  and the ServiceMonitor CRD are installed.
- For metrics certificate verification, install
  [cert-manager](https://cert-manager.io/docs/installation/).

LWS supports either Kustomize or installation via a Helm chart.

### Kustomize Installation

In `config/default/kustomization.yaml`, uncomment `../prometheus` in `resources`,
then apply the manifests from the repository root.

```shell
kubectl apply --server-side -k config/default
```

#### Kustomize Prometheus with certificates

To verify the metrics server certificate, make the following changes before
applying the manifests.

1. Follow the [cert-manager Kustomize configuration](../cert_manager/#kustomize-installation).
2. In `config/default/kustomization.yaml`, enable `cert_metrics_manager_patch.yaml`
   to mount the metrics certificate in the controller manager.
3. In `config/components/prometheus/kustomization.yaml`, enable the
   `monitor_tls_patch.yaml` patch under `[PROMETHEUS-WITH-CERTS]`.

### Helm Installation

#### Prometheus installation

Set `enablePrometheus` in your Helm values file and pass the file with
`--values` when you [install LWS](../../installation/#install-by-helm) or
[upgrade it](../../installation/#upgrade-by-helm).

```yaml
enablePrometheus: true
```

The chart creates the ServiceMonitor in the LWS release namespace. Check that
your Prometheus instance selects that namespace and the ServiceMonitor's labels.
If your instance selects a release label, set `serviceMonitor.extraLabels`
to match it. In this example, Prometheus selects `release: platform-monitoring`.

```yaml
enablePrometheus: true
serviceMonitor:
  extraLabels:
    release: platform-monitoring
```

The chart's RoleBinding references the `prometheus-k8s` and `prometheus-operator`
ServiceAccounts in the `monitoring` namespace. If your installation uses other
ServiceAccounts, grant them the corresponding discovery permissions in the
LWS namespace.

The Prometheus ServiceAccount also needs `get` permission on the non-resource
URL `/metrics`. A namespaced RoleBinding cannot grant this permission, and LWS
returns `403 Forbidden` to an authenticated scraper that lacks it. The
`prometheus-k8s` ServiceAccount in kube-prometheus already has this permission.

If your Prometheus ServiceAccount lacks this permission, bind it to the chart's
`<fullname>-metrics-reader` ClusterRole. For example, with an LWS release named
`lws` and a ServiceAccount named `prometheus` in `platform-monitoring`, run:

```shell
kubectl create clusterrolebinding lws-prometheus-metrics-reader \
  --clusterrole=lws-metrics-reader \
  --serviceaccount=platform-monitoring:prometheus
```

Replace the ClusterRole and ServiceAccount names and the ServiceAccount
namespace as needed.

#### Helm Prometheus with certificates

Enable both Prometheus and cert-manager in your Helm values file.

```yaml
enablePrometheus: true
enableCertManager: true
```

The chart sets the ServiceMonitor's TLS server name from the metrics Service
and release namespace. The ServiceMonitor uses the CA from the Secret that
cert-manager populates.

Wait for the metrics certificate and check the ServiceMonitor. The commands
use release `lws` and namespace `lws-system`.

```shell
kubectl -n lws-system wait --for=condition=Ready certificate/lws-metrics-cert --timeout=5m
kubectl -n lws-system get servicemonitor lws-controller-manager-metrics-monitor
```

In Prometheus, verify that the LWS `/metrics` targets are up.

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

### Example alerts

{{< include file="examples/monitoring/controller-alerts.yaml" lang="yaml" >}}

`LeaderWorkerSetGroupsKeepRestarting` counts the restarts of all groups of a
LeaderWorkerSet, so set its threshold above the number of groups that one node
failure restarts.

For alerts on the status of both resources, such as a group that used up its
restart budget, see [Monitor status with kube-state-metrics](../kube_state_metrics/#example-alerts).
