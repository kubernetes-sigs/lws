---
title: "Failure Handling and Restart Policies"
linkTitle: "Failure Handling"
weight: 70
description: >
  Learn how LeaderWorkerSet handles pod and node failures with configurable restart policies.
aliases:
- /docs/concepts/failure-handling/
---

LeaderWorkerSet provides configurable failure handling for pod groups, ensuring that pod and node failures in distributed workloads are handled consistently according to the coupling requirements of the application.

Configure the failure and restart behavior via `.spec.leaderWorkerTemplate.restartPolicy`:

### RecreateGroupOnPodRestart (Default)

When any pod in a group fails or restarts, the entire replica group (leader + all workers) is deleted and recreated.

- **Pod Failures:** If a single container restarts, a pod is deleted, or a pod enters the terminal `Failed` phase (for example after kubelet node-pressure eviction, node shutdown, or admission rejection), all other pods in the group are terminated and recreated simultaneously to ensure all processes restart fresh and re-initialize collective communication or distributed caches cleanly. In `Hash` mode, LWS also deletes terminal leader pods so orphaned workers are torn down and replacement leaders can be admitted. In `Ordinal` mode, if the leader StatefulSet deletes a `Failed` leader before LWS reconciles it, LWS observes the leader as already deleting and does not charge the restart counter for that deletion.
- **Node Failures:** When a node hosting any pod in the replica fails or becomes unreachable, the entire replica group is deleted and recreated on healthy nodes, respecting topology placement constraints.
- **Primary Use Case:** Tightly coupled multi-host distributed inference and training (e.g., tensor-parallel or pipeline-parallel models) where a single pod or node failure breaks collective communication.

{{< include file="examples/leaderworkerset/failure-handling/recreate-group-on-pod-restart.yaml" lang="yaml" >}}

### None

Only the failed pod is restarted or rescheduled. Other pods in the group continue running without interruption.

- **Pod Failures:** If an individual pod or container fails, only that specific pod is restarted by Kubernetes.
- **Node Failures:** When a node fails, only the pods residing on that failed node are rescheduled. Other pods in the replica remain running on their existing nodes.
- **Primary Use Case:** Loosely coupled workers or workloads with application-level fault tolerance where individual pods can reconnect or recover independently.

{{< include file="examples/leaderworkerset/failure-handling/none.yaml" lang="yaml" >}}

### RecreateGroupAfterStart

When the controller observes a pod failure directly, it skips group recreation while any member is in the `Pending` phase (for example during image pulls or initial scheduling) or has entered `Failed` before the group has been recorded as started. If a member is `Pending` because the scheduler could not place it, the controller records a `GroupUnschedulable` warning event. Once a group has been recorded as started, a subsequent failure—including a pod entering `Failed`, a container restart, or a worker deletion or replacement—qualifies the group for recreation, as described below.

- **Pod Failures:** Recreates the entire group if a pod fails after all pods in the replica have started. During initial startup, Kubernetes can handle individual pod restarts while LWS waits for the group to start.
- **Node Failures:** If a node fails after all pods in the replica have started, LWS can recreate the group on healthy nodes. A recorded worker deletion or replacement can trigger that recovery even while a replacement worker is still `Pending`.
- **Primary Use Case:** Workloads with large container images or long startup times where you want strict collective restart semantics in production once running, but want to prevent recreation loops during the initial rollout.

When LWS checks the current members for startup, each of the following `Pending` states defers recreation. A pod that has no `PodScheduled` condition yet, because the scheduler has not reported a result for it, is treated as starting.

- **Held by a scheduling gate** (`PodScheduled=False` with reason `SchedulingGated`): the scheduler has not tried to place the pod yet. Every leader starts gated until LWS admits it, so a gated leader may not have worker pods yet.
- **Placed and starting** (`PodScheduled=True`): the pod is on a node and is pulling images or starting containers.
- **Unschedulable** (`PodScheduled=False` with any other reason, such as `Unschedulable`): the scheduler tried and failed to place the pod, for example while a gang-scheduled group waits for capacity. LWS keeps waiting rather than recreate a group that cannot be placed, and records a `GroupUnschedulable` warning event when it skips a recreation. While a leader is unschedulable, the LWS `Progressing` condition also has reason `GroupUnschedulable` and reports how many replicas cannot be scheduled.

{{% alert title="Note" color="info" %}}
The `RecreateGroupAfterStart` restart policy is supported in LWS version 0.9.0+.
{{% /alert %}}

{{< include file="examples/leaderworkerset/failure-handling/recreate-group-after-start.yaml" lang="yaml" >}}

## Worker identity across controller restarts

For `RecreateGroupOnPodRestart` and `RecreateGroupAfterStart`, a worker that disappears while the controller process is down would otherwise leave no failure for the next process to see: the deleted Pod is already gone, and a StatefulSet replacement has the same name but a new UID and no restart count.

LWS stores the revision, worker count, and a digest of the worker Pod UIDs in the leader Pod annotation `leaderworkerset.sigs.k8s.io/worker-uids`. With `RecreateGroupOnPodRestart`, it records the group once all its non-terminal workers exist (`size > 1`). With `RecreateGroupAfterStart`, it records the group (including `size: 1`) once every member has left `Pending` without entering a terminal phase (`Failed` or `Succeeded`).

A later reconcile, including the first after the controller starts, checks the record for missing or replaced workers and applies the group's restart policy, including `maxGroupRestarts` and `restartBackoff`. For `RecreateGroupAfterStart`, a record marked `:started` confirms that the original group started. A missing or replaced worker then qualifies the group for recreation even if the replacement is still `Pending` or unschedulable. Each replacement leader establishes its own record. Worker Pods can be deleted independently of the record.

The controller needs a prior record to recover a missed deletion. Before that record is written, worker deletions are handled when the controller observes them.

## Limit Automatic Group Recreation

For `RecreateGroupOnPodRestart` and `RecreateGroupAfterStart`, set
`maxGroupRestarts` to limit how many times LWS can automatically recreate each
replica group. When the field is unset, group recreation remains unlimited. A
value of `0` disables automatic group recreation on the first qualifying
failure.

{{< include file="examples/leaderworkerset/failure-handling/bounded-group-recovery.yaml" lang="yaml" >}}

The budget is tracked independently for each replica group and Pod template
revision. It is consumed only when LWS initiates a group recreation. The field
is supported with both `Ordinal` and `Hash` [group identity](../group-identity/)
modes, and is not supported with `restartPolicy: None`. In `Hash` mode, a
recreated group receives a new group key, and LWS transfers the recreating
group's restart count when admitting the replacement leader so the budget
persists across replacements.

When a group exhausts its budget, LWS:

1. Terminates the leader and worker Pods to release their scheduled resources.
2. Retains Pod API objects that can still receive cleanup finalizers and stops
   automatic recreation of that group (in `Hash` mode, the retained leader holds
   back its gated replacement leader under both `PostTermination` and
   `Immediate` replacement policies). A Pod that was already deleting may
   disappear because Kubernetes does not allow adding a finalizer at that point.
3. Sets `Degraded=True` with reason `ReplicaRestartBudgetExceeded`. Other
   replica groups continue running.

{{% alert title="Kubernetes version requirement" color="warning" %}}
Budget exhaustion handling requires Kubernetes 1.27 or later. It relies on the
[Kubernetes 1.27+ Pod deletion flow](https://kubernetes.io/docs/concepts/workloads/pods/pod-lifecycle/#termination-of-pods)
to stop containers and transition deleted Pods to a terminal phase while
finalizers retain their API objects. The general LWS minimum Kubernetes version
remains unchanged.
{{% /alert %}}

Retaining a Pod API object preserves its status, but does not guarantee that
`kubectl logs` remains available after the container runtime removes the
terminated container. Use an external logging system when logs must survive
group termination.

### Recover an Exhausted Group

After fixing the underlying problem, explicitly recover one exhausted group by
annotating its retained leader Pod:

```shell
kubectl annotate pod <leader-pod-name> leaderworkerset.sigs.k8s.io/recover=true
```

LWS then clears that group's count, removes the cleanup finalizers, and allows
a replacement group to start (created by the StatefulSet in `Ordinal` mode, or
admitted from the gated replacement leader in `Hash` mode) with a fresh budget.
Editing or unsetting `maxGroupRestarts`, or deleting retained Pods, does not
recover an exhausted group. LWS deletion, scale-down, and selecting the group
for replacement during a rollout remove retained objects as normal lifecycle
cleanup rather than starting recovery.

## Freeze a Group for Inspection

Budget exhaustion terminates the group before its Pods can be inspected. To keep
a group running exactly as it is, freeze it by annotating its leader Pod:

```shell
kubectl annotate pod <leader-pod-name> leaderworkerset.sigs.k8s.io/freeze=true
```

While a group is frozen, LWS does not recreate it on failure, does not charge
its restart budget, and does not start a backoff timer for it. Its processes,
devices and network state stay in place, so they can be attached to with
`kubectl exec`. Other replica groups are unaffected.

Removing the annotation restores normal failure handling: a group that is still
failing is recreated at that point, charging its budget as usual.

Freezing only suppresses automatic failure recovery. It does not hold back
deletions the user asked for, such as LWS deletion, scale-down, or a rollout
replacing the group, and it does not resume a group that already exhausted its
restart budget.

## Group Restart Backoff

For `RecreateGroupOnPodRestart` and `RecreateGroupAfterStart`, set `restartBackoff` to space out tight recreation loops by applying an exponential backoff delay before recreating each replica group:

```yaml
apiVersion: leaderworkerset.x-k8s.io/v1
kind: LeaderWorkerSet
metadata:
  name: example
spec:
  leaderWorkerTemplate:
    restartPolicy: RecreateGroupOnPodRestart
    restartBackoff:
      baseSeconds: 10
      capSeconds: 300
```

- **Delay Calculation:** The backoff delay is computed as `min(baseSeconds * 2^count, capSeconds)`. The default `baseSeconds` is 10 and `capSeconds` is 300.
- **Clock Semantics:** The delay enforces that a group must have existed for at least `min(baseSeconds * 2^count, capSeconds)` before it can be recreated. The delay is measured from **leader Pod creation time**, not from the failure time. A group that has run stably for longer than the computed delay recovers immediately on failure, providing a reset mechanism analogous to CrashLoopBackOff.
- **Shared Restart Counter:** `restartBackoff` reads and increments the same per-group restart counter as `maxGroupRestarts`. Both features can be used together: `restartBackoff` spaces out recreations while `maxGroupRestarts` places an upper bound on total automatic recreation attempts.
- **Worker Failure During Backoff:** When a recreation is triggered by a deleted worker and deferred by backoff, the leader pod remains until the backoff delay elapses before deleting the group. While deferred, LWS emits a `GroupRestartBackoff` event on the LeaderWorkerSet with the remaining delay and restart count.

## Accelerate Group Rebuild and Teardown

To reduce teardown and recreation latency when groups are deleted or rebuilt, you can configure `.spec.podTerminationPolicy: Parallel`. This enables concurrent termination of leader and worker pods instead of waiting for sequential cascading deletion. See [Pod Termination Policy](../pod-termination-policy/) for details.

