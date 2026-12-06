---
title: "Gang scheduling"
linkTitle: "Gang scheduling"
weight: 4
description: >
  Schedule each leader-worker replica as a gang with native Kubernetes
  scheduling or with Volcano.
---

## Introduction

Gang scheduling starts all pods of a LeaderWorkerSet replica together or keeps
them all pending, so a replica never runs with only some of its pods. LWS
supports two gang schedulers:

- **Kubernetes Workload-Aware Scheduling (WAS)** uses the default Kubernetes
  scheduler. It needs Kubernetes 1.37 with alpha features enabled, and no
  extra scheduler. LWS creates `scheduling.k8s.io` `Workload` and `PodGroup`
  objects.
- **Volcano** uses the [Volcano](https://volcano.sh/) scheduler, which you
  install in the cluster. LWS creates one Volcano `PodGroup` per replica.

The LWS controller uses one scheduler provider at a time, so choose one of
them for the whole cluster. Both examples request only CPU and memory, so they
do not require accelerators or a device plugin.

## Gang scheduling (WAS)

This example creates two LeaderWorkerSet replicas of two pods each. The empty
`spec.scheduling: {}` opts into native Workload-Aware Scheduling and selects
the default behavior: the leader and worker in each replica form an
independent gang. Kubernetes admits both members of a replica together or
keeps both pending.

### Before you begin {#before-you-begin-was}

Complete the [native gang scheduling installation
prerequisites](../../../installation/#enable-native-gang-scheduling).

### Create the LeaderWorkerSet {#create-the-leaderworkerset-was}

{{< include file="examples/leaderworkerset/gang-scheduling/lws.yaml" lang="yaml" >}}

Apply it:

```shell
kubectl apply -f https://raw.githubusercontent.com/kubernetes-sigs/lws/refs/heads/main/site/static/examples/leaderworkerset/gang-scheduling/lws.yaml
```

Wait for both replicas to become ready:

```shell
kubectl wait leaderworkerset/lws-gang \
  --for=jsonpath='{.status.readyReplicas}'=2 --timeout=5m
```

### Verify scheduling {#verify-scheduling-was}

LWS creates one `Workload` and two `PodGroup` objects. Each PodGroup has a gang
minimum of two, matching the replica size:

```shell
kubectl get workloads,podgroups \
  -l leaderworkerset.sigs.k8s.io/name=lws-gang

kubectl get podgroups \
  -l leaderworkerset.sigs.k8s.io/name=lws-gang \
  -o custom-columns='NAME:.metadata.name,MIN-COUNT:.spec.schedulingPolicy.gang.minCount,INITIALLY-SCHEDULED:.status.conditions[?(@.type=="PodGroupInitiallyScheduled")].status'
```

Confirm that every pod names its PodGroup and has been assigned a node:

```shell
kubectl get pods \
  -l leaderworkerset.sigs.k8s.io/name=lws-gang \
  -o custom-columns='NAME:.metadata.name,NODE:.spec.nodeName,PODGROUP:.spec.schedulingGroup.podGroupName'
```

### Clean up {#clean-up-was}

Deleting the LeaderWorkerSet also deletes its Workload and PodGroups:

```shell
kubectl delete -f https://raw.githubusercontent.com/kubernetes-sigs/lws/refs/heads/main/site/static/examples/leaderworkerset/gang-scheduling/lws.yaml
```

## Gang scheduling (Volcano)

This example creates two LeaderWorkerSet replicas of four pods each and
schedules them with Volcano. LWS creates one Volcano `PodGroup` per replica, so
Volcano starts all four pods of a replica together or keeps them all pending.

### Before you begin {#before-you-begin-volcano}

Install Volcano in your cluster by following the
[Volcano installation guide](https://volcano.sh/docs/gettingstarted/installation/).

This page assumes the default Volcano install, where the scheduler runs as the
`volcano-scheduler` service account in the `volcano-system` namespace. LWS
[metadata protection](../../../installation/) is on by default and lets only
`system:kube-scheduler` and that service account write protected pod
annotations when binding pods. If you installed Volcano with another Helm
release name or namespace, its scheduler runs as
`system:serviceaccount:<namespace>:<release>-scheduler`. Add that name to
`metadataProtection.bindingAnnotationUsernames` in Helm, or to the
`bindingAnnotationUsernames` variable in
`charts/lws/files/metadata-protection-policy.yaml` for Kustomize. Otherwise the
policy denies Volcano's bindings and the pods are not scheduled.

Then select the Volcano provider in the LWS controller. This setting applies
to every LeaderWorkerSet in the cluster: LWS adds the Volcano PodGroup
annotation to every new LeaderWorkerSet pod and creates a Volcano PodGroup for
every replica, including replicas whose pods use another scheduler. It also
stops creating the `Workload` and `PodGroup` objects that WAS uses, so
LeaderWorkerSets that rely on WAS can stop scheduling new or replacement
pods. Delete or migrate those LeaderWorkerSets before you switch providers.

With Helm, add this value to the install command in the
[installation guide](../../../installation/#install-by-helm). The chart then
also grants the controller access to Volcano PodGroups:

```shell
--set gangSchedulingManagement.schedulerProvider=volcano
```

To add it to an existing release, also pass `--reuse-values` or your values
file to `helm upgrade`. Otherwise Helm resets your other settings, such as
custom metadata protection identities, to the chart defaults.

To install with kubectl from a local checkout of this repository, use a new
cluster. These steps install the development version:
`config/manager/kustomization.yaml` sets the controller image to the staging
`main` build, so applying them over a released installation also replaces its
controller image and CRDs.

1. Add `../components/volcano` to the `components` list in
   `config/default/kustomization.yaml`. This grants the controller access to
   Volcano PodGroups.
2. Add the provider to `config/manager/controller_manager_config.yaml`:

   ```yaml
   gangSchedulingManagement:
     schedulerProvider: volcano
   ```

3. Apply the manifests:

   ```shell
   kubectl apply --server-side -k config/default
   ```

If LWS was already running, restart the controller to load the new
configuration:

```shell
kubectl rollout restart deployment/lws-controller-manager -n lws-system
```

In both cases, wait for the controller before you create a LeaderWorkerSet.
The LWS admission webhooks reject requests until it is ready:

```shell
kubectl rollout status deployment/lws-controller-manager -n lws-system --timeout=5m
```

### Create the LeaderWorkerSet {#create-the-leaderworkerset-volcano}

Pods use Volcano because the worker template sets `schedulerName: volcano`,
and the leader uses the worker template when no leader template is given.

{{< include file="examples/leaderworkerset/gang-scheduling/lws-volcano.yaml" lang="yaml" >}}

To place every PodGroup in a Volcano queue, set the
`scheduling.volcano.sh/queue-name` annotation on the LeaderWorkerSet.
PodGroups also inherit every LeaderWorkerSet annotation that starts with
`volcano.sh/`. The commented annotations in the example show both. Set them
before you create the LeaderWorkerSet: LWS reads them only when it creates a
PodGroup and does not update existing PodGroups, so to change them later,
delete and recreate the LeaderWorkerSet.

The `startupPolicy` field sets the `minMember` of each PodGroup:

- `LeaderCreated` (default): `minMember` is the replica size, so the leader
  and all workers are scheduled together.
- `LeaderReady`: `minMember` is `1`, so the leader can be scheduled before
  its workers. The PodGroup's `minResources` still covers the whole replica,
  and Volcano does not schedule the leader until the cluster has room for
  those resources. With Volcano's default `overcommit` plugin this check
  allows some overcommitment, so workers can still wait for resources after
  the leader starts.

Apply it:

```shell
kubectl apply -f https://raw.githubusercontent.com/kubernetes-sigs/lws/refs/heads/main/site/static/examples/leaderworkerset/gang-scheduling/lws-volcano.yaml
```

Wait for both replicas to become ready:

```shell
kubectl wait leaderworkerset/lws-volcano \
  --for=jsonpath='{.status.readyReplicas}'=2 --timeout=5m
```

### Verify scheduling {#verify-scheduling-volcano}

LWS creates one PodGroup for each replica. With the default startup policy,
each PodGroup has a `minMember` of four, matching the replica size:

```shell
kubectl get podgroups.scheduling.volcano.sh \
  -l leaderworkerset.sigs.k8s.io/name=lws-volcano \
  -o custom-columns='NAME:.metadata.name,MIN-MEMBER:.spec.minMember,PHASE:.status.phase'
```

Each pod names its PodGroup in the `scheduling.k8s.io/group-name` annotation:

```shell
kubectl get pods \
  -l leaderworkerset.sigs.k8s.io/name=lws-volcano \
  -o custom-columns='NAME:.metadata.name,NODE:.spec.nodeName,PODGROUP:.metadata.annotations.scheduling\.k8s\.io/group-name'
```

### Clean up {#clean-up-volcano}

Each PodGroup is owned by its replica's leader pod, so deleting the
LeaderWorkerSet also deletes its PodGroups:

```shell
kubectl delete -f https://raw.githubusercontent.com/kubernetes-sigs/lws/refs/heads/main/site/static/examples/leaderworkerset/gang-scheduling/lws-volcano.yaml
```

## See also

- [Gang scheduling concepts](../../../concepts/leaderworkerset/gang-scheduling/):
  the WAS scheduling lifecycle and restrictions.
- [Volcano network topology](../../../concepts/leaderworkerset/volcano-scheduling/):
  keep each replica within one topology domain, such as a rack.
