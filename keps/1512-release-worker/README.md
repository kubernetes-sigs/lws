# KEP-1512: Release a Single Worker

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [User Stories](#user-stories)
    - [Story 1: The engine can't grow back](#story-1-the-engine-cant-grow-back)
    - [Story 2: The engine can grow back but the worker fails to join](#story-2-the-engine-can-grow-back-but-the-worker-fails-to-join)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [API](#api)
  - [Pod Webhook](#pod-webhook)
  - [Pod Controller](#pod-controller)
  - [Gang Scheduling](#gang-scheduling)
  - [Open Questions](#open-questions)
  - [Test Plan](#test-plan)
    - [Unit tests](#unit-tests)
    - [Integration tests](#integration-tests)
    - [e2e tests](#e2e-tests)
  - [Graduation Criteria](#graduation-criteria)
- [Implementation History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
<!-- /toc -->

## Summary

This KEP lets a client give up one worker of a running group with
`restartPolicy: None`. LWS deletes the worker and keeps its replacement on a
scheduling gate, so it does not take a node. The rest of the group keeps
running. The client can bring the worker back later.

## Motivation

Some engines can drop a failed rank and keep serving with the ranks that are
left. With `restartPolicy: None` LWS replaces only the failed worker, which is
right when the engine can take it back.

When it can't, the new worker starts, takes its GPUs and never joins. Those
GPUs stay idle until the whole group is replaced. A client has no good way to
free them:

- deleting the Pod does not help because the StatefulSet recreates it
- `size` is one value for all groups, and in-place resize is a non-goal of
  [KEP-552](/keps/552-worker-resizing)
- replacing the group stops an engine that is still serving

### Goals

- Free the resources of a chosen worker while the rest of its group runs.
- Support any worker index and not only the last one.
- Let the client bring the worker back.

### Non-Goals

- Decide when to release a worker. LWS does not know if the engine can take it
  back, so it never releases one on its own.
- Change the group size, the worker indexes or `LWS_GROUP_SIZE`.
- Release the leader.
- Support restart policies that recreate the group.

## Proposal

The client sets an annotation on the leader Pod with the worker indexes to
release:

```shell
kubectl annotate pod demo-0 leaderworkerset.sigs.k8s.io/released-workers=2
```

LWS deletes worker 2. The StatefulSet creates it again and the new Pod stays
Pending on the scheduling gate `leaderworkerset.sigs.k8s.io/worker-released`.
Several indexes are separated by commas. Removing an index lifts its gate.

### User Stories

#### Story 1: The engine can't grow back

An engine runs on 4 Pods and loses one. It shrinks and serves with 3 but does
not support adding a rank. The client releases the worker right away and
another workload uses the GPUs.

#### Story 2: The engine can grow back but the worker fails to join

The engine supports adding a rank, so the client lets LWS replace the worker
and tries to add it. After its own timeout the client stops trying and releases
the worker. Until then nothing differs from today.

### Notes/Constraints/Caveats

- **The release ends with the leader Pod.** The annotation is on the Pod, so a
  rolling update or a replaced leader starts a full group.
- **Getting the worker back is not guaranteed.** Once the resources are free
  another Pod can take them, and the worker then waits for capacity.
- **The group is not ready while a worker is released.** The worker StatefulSet
  has a Pending Pod, so the LWS reports `Available=False` and
  `Progressing=True`. See the open questions.
- **Frozen groups.** `leaderworkerset.sigs.k8s.io/freeze` stops LWS from
  recreating a group on its own. A release is an explicit request, so it also
  works while the group is frozen.
- **Quota.** The gated Pod still exists and counts against a `ResourceQuota`.

### Risks and Mitigations

**A client releases a healthy worker.** The annotation needs permission to
update Pods. Someone who has it can already break the group in other ways. LWS
records a `WorkerReleased` event for each deleted worker.

**A rolling update can wait on a released worker.** A group with a released
worker counts as unavailable. When the update reaches the group it gets a new
leader and all its workers.

## Design Details

### API

```go
// ReleasedWorkersAnnotationKey is set by a user on a leader Pod to give up
// the listed workers of that group, e.g. "2,3".
ReleasedWorkersAnnotationKey = "leaderworkerset.sigs.k8s.io/released-workers"

// WorkerReleasedSchedulingGate is the scheduling gate that holds the
// replacement of a released worker.
WorkerReleasedSchedulingGate = "leaderworkerset.sigs.k8s.io/worker-released"
```

This follows `leaderworkerset.sigs.k8s.io/freeze` and
`leaderworkerset.sigs.k8s.io/recover`, which are also set by a user on one
leader Pod. The key is added to the user annotations that the metadata
protection policy allows.

An entry that is not the index of a worker in the group is ignored. This
includes 0, which is the leader.

### Pod Webhook

A scheduling gate can only be set when a Pod is created. When the webhook
admits a worker, it reads the leader from the cache and adds the gate if the
index is listed.

### Pod Controller

When the controller reconciles a leader it compares the annotation with the
workers of the group:

| Worker is listed | Pod has the gate | Action |
|---|---|---|
| yes | no | delete the Pod with a UID precondition |
| yes | yes | nothing |
| no | yes | remove the gate |
| no | no | nothing |

The controller acts on the current state and not on the change, so it continues
after a restart. If the webhook read a stale leader and did not add the gate,
the controller sees an ungated released worker and deletes it again.

With a restart policy that recreates the group, the list is treated as empty.
Deleting a worker would recreate the group and undo the release.

### Gang Scheduling

A gang scheduler can wait for all the Pods of a group. Running Pods are not
affected by the release, but a gated member may change how the scheduler counts
the group. The behavior has to be checked for each scheduler provider. This KEP
proposes to ignore the annotation when `spec.scheduling` is set until that is
done.

### Open Questions

1. Annotation or spec field? The spec describes all groups alike, so a field
   would need a list by group index. It would also outlive the leader, and then
   someone has to clear it after the group is replaced. This KEP proposes the
   annotation.
2. Should a group with a released worker count as ready? If it does, the LWS
   stays `Available` while the engine serves with fewer workers. If it does
   not, the status shows that the group is not complete. This KEP keeps it not
   ready in alpha, so readiness does not change.

### Test Plan

[x] I/we understand the owners of the involved components may require updates to
existing tests to make this code solid enough prior to committing the changes necessary
to implement this enhancement.

#### Unit tests

- `pkg/controllers`: each row of the table above, and a restart policy that
  recreates the group.
- `pkg/webhooks`: the gate is added only to a listed worker.

#### Integration tests

- The metadata protection policy allows the annotation.
- A restart of the controller does not end the release.

#### e2e tests

- Release a worker, check that a waiting Pod gets its node and that the other
  Pods keep their UIDs, then remove the annotation and wait for a ready group.
- Release a worker that is not the last one.
- A rolling update ends the release.

### Graduation Criteria

**Alpha**

- the annotation works with `restartPolicy: None`
- unit, integration and e2e tests
- the failure handling page documents the annotation

**Beta**

- feedback from at least one client that releases workers
- defined behavior with gang scheduling
- a decision on the readiness question

## Implementation History

- 2026-12-27: Initial KEP.

## Drawbacks

A group can run with fewer workers than `size` for a long time, which is a new
state that users and tools have to understand. The Pod webhook also reads the
leader each time a worker is created.

## Alternatives

**Scale down the worker StatefulSet.** A StatefulSet removes the highest index
first, so this can only release the last workers.

**Change `size` for one group.** This changes the group size that the other
workers were started with. KEP-552 left in-place resize out.

**The client adds the gate with its own webhook.** Every client would need a
webhook on Pod creation, and LWS would not know why the worker is Pending.

**The client keeps deleting the Pod.** Each new Pod can be scheduled before it
is deleted, so the GPUs are never really free.
