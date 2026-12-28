# KEP-1511: Per-Group Lifecycle Status

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [User Stories](#user-stories)
    - [Story 1: Recovery controller](#story-1-recovery-controller)
    - [Story 2: Finding the failed group](#story-2-finding-the-failed-group)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [API](#api)
  - [States](#states)
  - [State Derivation](#state-derivation)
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

This KEP adds `status.groups` to the LeaderWorkerSet. Each entry reports the
lifecycle state of one group, the UID of its leader Pod and the time the state
last changed. A client can then see which group is being recreated and which
one LWS gave up on, without inspecting Pods.

## Motivation

LWS conditions describe the whole LeaderWorkerSet. When one of many groups
exhausts `maxGroupRestarts`, the LWS reports `Degraded=True` with reason
`ReplicaRestartBudgetExceeded` and does not name the group.

A client that reacts to failures has to know if LWS is already recreating a
group before it acts on it. Today it has to combine these signals:

- the leader Pod is missing or has a deletion timestamp
- the leader has the `group-recreate-pending` annotation
- the leader has the `group-restart-budget-exhausted` annotation
- a worker is older than its leader, so it belongs to the previous group
- a Pod was deleted or a container restarted, and the restart policy will react

[llm-d-resiliency](https://github.com/llm-d-incubation/llm-d-resiliency) does
this today. The logic copies LWS internals into the client and can break when
they change. A wrong answer means acting on a group while LWS replaces it.

### Goals

- Report the lifecycle state of each group in the LeaderWorkerSet status.
- Let a client tell two incarnations of the same group apart.
- Give the same meaning to the state under every `restartPolicy`.

### Non-Goals

- Change when or how LWS recreates a group.
- Report the state of single Pods.
- Report why a group failed.
- Support `groupIdentity: Hash` in alpha. Its groups have no stable index, so
  the list would need a different key.

## Proposal

The LeaderWorkerSet controller writes one entry per group on every status pass:

```yaml
status:
  groups:
  - index: 0
    state: Ready
    leaderUID: 30dcc7f5-...
    lastTransitionTime: "2026-12-26T17:33:23Z"
  - index: 1
    state: RecreateStopped
    leaderUID: aeb11032-...
    lastTransitionTime: "2026-12-26T17:33:37Z"
```

### User Stories

#### Story 1: Recovery controller

A controller repairs an inference engine in place after a worker fails. It
waits while the group is `RecreatePending` or `Recreating`, because LWS is
about to replace the Pods anyway. When the group is `RecreateStopped` it knows
that LWS will not act and it can recover the group itself.

#### Story 2: Finding the failed group

An operator sees `Degraded=True` on an LWS with 50 replicas. They read
`status.groups` to find the group that stopped, and annotate its leader with
`leaderworkerset.sigs.k8s.io/recover=true`.

### Notes/Constraints/Caveats

- A rolling update replaces leaders too, so groups go through `Recreating`
  during a rollout. The state says that the group is being replaced and not
  that it failed.
- With `restartPolicy: None` a replaced worker leaves the leader in place. The
  group is `NotReady` and not `Recreating`.

### Risks and Mitigations

**The status can lag.** A worker may have failed while the group still shows
`Ready` or `NotReady`, because the controller has not handled it yet. The state
is not a lock. Clients that delete Pods should use a UID precondition, so a
late decision does not hit the new group.

**Object size.** The list grows with `replicas`. It stops at 1000 entries and
an entry has only four small fields.

**More status writes.** The status is written when a state or a leader UID
changes and not on every reconcile. Changes seen in the same pass share one
write.

## Design Details

### API

```go
type LeaderWorkerSetStatus struct {
	// groups reports the lifecycle state of each group, by group index. It is
	// only populated with groupIdentity Ordinal and lists at most 1000 groups.
	// +listType=map
	// +listMapKey=index
	// +kubebuilder:validation:MaxItems=1000
	// +optional
	Groups []GroupStatus `json:"groups,omitempty"`
}

type GroupStatus struct {
	// index is the group index.
	// +required
	Index int32 `json:"index"`

	// state is the lifecycle state of the group.
	// +required
	State GroupState `json:"state"`

	// leaderUID is the UID of the last leader Pod observed for the group. It
	// tells two incarnations of the same group apart.
	// +optional
	LeaderUID types.UID `json:"leaderUID,omitempty"`

	// lastTransitionTime is when state last changed.
	// +required
	LastTransitionTime metav1.Time `json:"lastTransitionTime"`
}
```

### States

| State | Meaning |
|---|---|
| `Ready` | The leader and all workers are ready. |
| `NotReady` | The group is not ready and no recreation was observed. It is starting for the first time, or a Pod became unready in place. |
| `RecreatePending` | LWS will recreate the group when `restartBackoff` expires. |
| `Recreating` | The leader is being replaced, or it was replaced and the new group has not been ready yet. |
| `RecreateStopped` | `maxGroupRestarts` is exhausted. LWS will not recreate the group without intervention. |

### State Derivation

The controller already reads every leader Pod and worker StatefulSet when it
updates the conditions. The state comes from the same data and from the
previous entry of the group. The first match wins:

1. No leader Pod: `Recreating` if a leader was recorded before, otherwise
   `NotReady`.
2. The leader has the budget exhausted annotation: `RecreateStopped`. This
   comes before the deletion check because an exhausted leader is kept as a
   terminating Pod.
3. The leader is terminating: `Recreating`.
4. The leader has the recreate pending annotation: `RecreatePending`.
5. The group is ready: `Ready`.
6. The leader UID differs from the recorded one, or the state was already
   `Recreating`: `Recreating`.
7. Otherwise: `NotReady`.

Comparing leader UIDs makes this independent of who deleted the leader. It also
works after a controller restart, because the previous UID is in the status.

`lastTransitionTime` changes only with `state`. If a group is replaced again
before it was ready, only `leaderUID` changes.

Groups removed by a scale down are removed from the list. Surge groups of a
rolling update are listed while they exist.

The controller also has to reconcile when the recreate pending annotation
changes. It already does so for the budget exhausted one.

### Open Questions

1. Should the list hold every group or only the ones that are not `Ready`? The
   full list is easier to read and keeps the last leader UID, which the state
   derivation needs. A short list is smaller but needs another place for the
   UIDs. This KEP proposes the full list.
2. Should `Recreating` end when the new group is ready, or when all its Pods
   exist? This KEP proposes ready. The cost is that a new group that never
   starts stays `Recreating`, and clients need their own timeout.
3. Should a group with `leaderworkerset.sigs.k8s.io/freeze=true` have its own
   state? This KEP leaves it out, so a frozen group that fails is `NotReady`.

### Test Plan

[x] I/we understand the owners of the involved components may require updates to
existing tests to make this code solid enough prior to committing the changes necessary
to implement this enhancement.

#### Unit tests

- `pkg/controllers`: walk one group through every state, including a leader
  replaced between two passes, and check that a second pass changes nothing.

#### Integration tests

- A recreated group goes from `Recreating` to `Ready` with a new leader UID.
- An exhausted group is `RecreateStopped` while the other groups are unchanged.
- Scale down removes the entries of the deleted groups.

#### e2e tests

- Delete a worker until the budget is exhausted, recover the group and check
  the state after each step.

### Graduation Criteria

**Alpha**

- `status.groups` with `groupIdentity: Ordinal`
- unit, integration and e2e tests
- the failure handling page documents the states

**Beta**

- feedback from at least one client that uses the field
- a decision on `groupIdentity: Hash`

## Implementation History

- 2026-12-27: Initial KEP.

## Drawbacks

The status grows with the number of groups, and the states become API that LWS
has to keep stable when its recreation logic changes.

## Alternatives

**A condition or annotation on the leader Pod.** The leader is deleted during a
recreation, which is exactly when the client needs the answer.

**One LWS condition per group.** Condition types are meant to be a small fixed
set, and the message is not made for parsing.

**Name the failed groups in the `Degraded` message.** This helps a person but
clients would have to parse text. It also does not cover `Recreating`.

**Events or metrics.** Events expire and can be dropped. Metrics do not give a
client a consistent view of one object.

**Document the current signals.** This keeps the logic in every client and
turns the internal annotations into API.
