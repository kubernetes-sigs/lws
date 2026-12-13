---
title: "Monitor status with kube-state-metrics"
date: 2026-12-08
weight: 3
description: >
  Export LeaderWorkerSet and DisaggregatedSet status with kube-state-metrics, and alert on it.
---

The LWS controller manager serves counters for the decisions it makes (see
[Configure Prometheus](../prometheus/)). The state of each object, such as how
many groups are ready or whether a rollout is in progress, is in its status:
kube-state-metrics exports it with a
[custom resource state configuration](https://github.com/kubernetes/kube-state-metrics/blob/main/docs/metrics/extend/customresourcestate-metrics.md).

## Before you begin

- kube-state-metrics runs in the cluster and Prometheus scrapes it. The configuration below uses the custom resource state format of kube-state-metrics v2.20.
- The example alerts are a `PrometheusRule` for the [Prometheus Operator](https://prometheus-operator.dev/).

## Configure kube-state-metrics

Create the ConfigMap in the namespace kube-state-metrics runs in:

{{< include file="examples/monitoring/kube-state-metrics.yaml" lang="yaml" >}}

kube-state-metrics needs `list` and `watch` on both resources and on
`customresourcedefinitions`. With the kube-state-metrics Helm chart, point it at
the ConfigMap and add the rules for both resources (the chart adds the
CustomResourceDefinition rule itself), and leave out the ClusterRole above:

```yaml
customResourceState:
  enabled: true
  create: false
  name: lws-kube-state-metrics-config
rbac:
  extraRules:
    - apiGroups: ["leaderworkerset.x-k8s.io"]
      resources: ["leaderworkersets"]
      verbs: ["list", "watch"]
    - apiGroups: ["disaggregatedset.x-k8s.io"]
      resources: ["disaggregatedsets"]
      verbs: ["list", "watch"]
```

Without the chart, mount the ConfigMap into the kube-state-metrics container,
pass `--custom-resource-state-config-file=<mount path>/config.yaml`, and bind the
`lws-kube-state-metrics` ClusterRole to its service account.

## Metrics

Every series has the `namespace` and `name` of its object.

| Metric | Labels | Value |
|---|---|---|
| `kube_leaderworkerset_spec_replicas` | | Desired groups. |
| `kube_leaderworkerset_status_replicas` | | Groups created, ready or not. |
| `kube_leaderworkerset_status_ready_replicas` | | Ready groups. |
| `kube_leaderworkerset_status_updated_replicas` | | Groups on the current revision. |
| `kube_leaderworkerset_status_condition` | `condition`, `reason`, `status` | 1 on the series whose `status` (`True`, `False` or `Unknown`) is the condition's status, 0 on the other two. |
| `kube_disaggregatedset_spec_slices` | | Desired slices. |
| `kube_disaggregatedset_status_updated_slices` | | Slices on the target revision with no active old revision. |
| `kube_disaggregatedset_status_updating_slices` | | Slices mid-rollout. |
| `kube_disaggregatedset_role_desired_replicas` | `role` | Replicas the controller drives the role toward, across slices. Absent while a target is unknown. |
| `kube_disaggregatedset_role_min_available_replicas` | `role` | The role's availability floor across slices. Absent while a target is unknown. |
| `kube_disaggregatedset_role_replicas` | `role` | Replicas of the role. |
| `kube_disaggregatedset_role_ready_replicas` | `role` | Ready replicas of the role. |
| `kube_disaggregatedset_role_available_replicas` | `role` | Ready replicas of the role that can serve requests. |
| `kube_disaggregatedset_role_updated_replicas` | `role` | Replicas of the role on the target revision. |
| `kube_disaggregatedset_status_condition` | `condition`, `reason`, `status` | As for LeaderWorkerSet. |

A DisaggregatedSet's `Progressing` condition tells a held canary (`reason="CanaryHeld"`)
from a rollout or scaling that is still moving (`reason="RolloutInProgress"`).

## Example alerts

{{< include file="examples/monitoring/alerts.yaml" lang="yaml" >}}

`DisaggregatedSetProgressingTooLong` leaves out a held canary and a role whose
scaler target is unresolved (`reason="ReplicaTargetsUnresolved"`).

`DisaggregatedSetBelowMinimumAvailable` compares each role's available replicas
with its floor, so it names the role. While a role's targets are unresolved its
floor series is absent, and the alert stays silent for that role. Sub-role
replicas are not exported, so `DisaggregatedSetSubRoleBelowMinimumAvailable`
fires on the `MinimumReplicasAvailable` condition only when no role is below
its floor, which leaves a sub-role below its own.
