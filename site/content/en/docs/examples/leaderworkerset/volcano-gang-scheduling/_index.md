---
title: "Volcano gang scheduling"
linkTitle: "Volcano gang scheduling"
weight: 5
description: >
  Schedule each leader-worker replica as a gang with the Volcano scheduler.
---

This example creates two LeaderWorkerSet replicas of four pods each and
schedules them with [Volcano](https://volcano.sh/). LWS creates one Volcano
`PodGroup` per replica, so Volcano starts all four pods of a replica together
or keeps them all pending.

To use the native Kubernetes scheduler instead, see
[Gang scheduling](../gang-scheduling/).

## Before you begin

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

## Enable the Volcano provider

With Helm, add this value to the install or upgrade command in the
[installation guide](../../../installation/#install-by-helm). The chart then
also grants the controller access to Volcano PodGroups:

```shell
--set gangSchedulingManagement.schedulerProvider=volcano
```

To install with kubectl from a local checkout of this repository:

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
kubectl rollout status deployment/lws-controller-manager -n lws-system --timeout=5m
```

## Create the LeaderWorkerSet

The example requests only CPU and memory. Pods use Volcano because the worker
template sets `schedulerName: volcano`, and the leader uses the worker template
when no leader template is given.

{{< include file="examples/leaderworkerset/volcano-gang-scheduling/lws.yaml" lang="yaml" >}}

Apply it from the documentation site:

```shell
kubectl apply -f https://lws.sigs.k8s.io/examples/leaderworkerset/volcano-gang-scheduling/lws.yaml
```

Wait for both replicas to become ready:

```shell
kubectl wait leaderworkerset/lws-volcano \
  --for=jsonpath='{.status.readyReplicas}'=2 --timeout=5m
```

## Inspect the PodGroups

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

## Startup policy

The `startupPolicy` field sets the `minMember` of each PodGroup:

- `LeaderCreated` (default): `minMember` is the replica size, so the leader
  and all workers are scheduled together.
- `LeaderReady`: `minMember` is `1`, so the leader can be scheduled before
  its workers. The PodGroup's `minResources` still covers the whole replica,
  and Volcano does not schedule the leader until the cluster has room for
  those resources. With Volcano's default `overcommit` plugin this check
  allows some overcommitment, so workers can still wait for resources after
  the leader starts.

## Queues and PodGroup annotations

To place every PodGroup in a Volcano queue, set the
`scheduling.volcano.sh/queue-name` annotation on the LeaderWorkerSet.
PodGroups also inherit every LeaderWorkerSet annotation that starts with
`volcano.sh/`. The commented annotations in the example show both.

To keep each replica within one topology domain, such as a rack, see
[Volcano network topology](../../../concepts/leaderworkerset/volcano-scheduling/).

## Clean up

Each PodGroup is owned by its replica's leader pod, so deleting the
LeaderWorkerSet also deletes its PodGroups:

```shell
kubectl delete -f https://lws.sigs.k8s.io/examples/leaderworkerset/volcano-gang-scheduling/lws.yaml
```
