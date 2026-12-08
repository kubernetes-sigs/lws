# KEP-1390: Freezing a Replica Group Across Rollouts and Scale-Down

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [User Stories](#user-stories)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [API](#api)
  - [Why a Barrier Rather Than a Skip](#why-a-barrier-rather-than-a-skip)
  - [Rollout](#rollout)
  - [Scale-Down and Scale-Up](#scale-down-and-scale-up)
  - [Interaction with Existing Failure Handling](#interaction-with-existing-failure-handling)
  - [Status, Events and Metrics](#status-events-and-metrics)
  - [Unfreezing](#unfreezing)
  - [Hash Mode](#hash-mode)
  - [Test Plan](#test-plan)
  - [Graduation Criteria](#graduation-criteria)
- [Implementation History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
<!-- /toc -->

## Summary

Phase 1 of #1390 makes a replica group survive Pod failures: with
`leaderworkerset.sigs.k8s.io/freeze=true` on its leader Pod, the group is not
recreated and its restart budget is not charged. It says nothing about deletions
the user asks for, so a rolling update or a scale-down still takes a frozen group
away and the state being inspected is lost.

This KEP adds the missing half. A frozen group becomes a **barrier**: the leader
StatefulSet never updates or deletes a frozen ordinal, other groups keep moving
around it, and the barrier is reported as a condition, an event and a metric so
it cannot be mistaken for a stalled controller.

## Motivation

A multi-host inference group is expensive to bring up: a slice is allocated
whole, weights are loaded per replica, the collective is formed, and in a
disaggregated deployment the P/D pair has to establish its transfer path before
the group can serve. When a group misbehaves in a way that is hard to reproduce,
the live group is the only copy of the evidence — the faulty process, its GPU
memory, its network state. Restarting it destroys that evidence.

Operators therefore freeze a group, then keep working on the workload: they roll
out a fix to the other groups, or bring the replica count down to reduce load
while they investigate. Today both of those actions delete the frozen group.
`maxGroupRestarts` does not help either: it takes effect only after the budget is
exhausted, by which point the Pods are already terminated, and it cannot be
triggered on demand.

### Goals

- Keep a frozen group untouched by rolling updates and scale-down, without
  requiring the user to freeze the whole LeaderWorkerSet.
- Make the barrier observable: why the rollout has not completed, and that a
  scale-down is being held above the requested count.
- Resume normal handling on unfreeze, with no separate repair step.
- Leave the existing failure-handling behavior of Phase 1 unchanged.

### Non-Goals

- Freezing a group that has already exhausted its restart budget. Its termination
  is in progress under the cleanup finalizer and must finish, or the finalizer
  would never be released.
- Freezing across group recreation. The annotation lives on a leader Pod; a group
  that is recreated gets a new one, and carrying freeze state across recreation
  is a separate problem with its own persistence question.
- Pausing a whole LeaderWorkerSet. Holding the partition at the current position
  already stops progress; this KEP is about a single group in the middle.
- Skipping individual Pods of a group. A group is frozen or it is not.

## Proposal

The `leaderworkerset.sigs.k8s.io/freeze` annotation from Phase 1 becomes
optional input to rollout and scale planning. While any group is frozen, the
controller clamps the leader StatefulSet so that no frozen ordinal is updated or
deleted:

- `partition = max(plannedPartition, highestFrozenOrdinal + 1)`
- `replicas = max(plannedReplicas, highestFrozenOrdinal + 1)`

The StatefulSet therefore may stay larger than `spec.replicas` for as long as a
group above the requested count stays frozen. That gap is reported explicitly
instead of being papered over.

The whole feature is behind a default-off `GroupFreeze` gate in the LWS
configuration API, independent of the Phase 1 annotation, so an installation can
adopt the annotation without adopting the barrier.

### User Stories

**Debugging a bad group while the fleet moves on.** A 6-group LeaderWorkerSet
runs a collective that hangs in one group. The operator freezes that group,
rolls out a patched image with `maxSurge: 1`, and watches the other five move to
the new revision. Group 3 stays on the old revision, running, with its GPU state
intact. `Progressing` reports `BlockedByFrozenGroup` naming group 3.

**Reducing load during an investigation.** Traffic drops and the operator scales
from 6 to 2. The frozen group is ordinal 3, so the StatefulSet stays at 4 and
ordinals 5 and 4 are removed; ordinals 0-3 keep running. `status.replicas`
reports 4 while `spec.replicas` is 2, and `ScaleDownBlocked` names group 3.
Unfreezing deletes group 3 on the next reconcile and the StatefulSet settles at
2.

### Notes/Constraints/Caveats

- Ordinals are the unit, and the two directions are opposite. A rollout proceeds
  from the highest ordinal downwards, so a frozen group at ordinal `i` stops the
  rollout at `i`: ordinals at or below it stay on the old revision. A scale-down
  removes the highest ordinal first, so the same frozen group holds everything at
  or above it. Freezing a low ordinal in a large LeaderWorkerSet therefore stalls
  nearly the whole rollout. The condition makes this visible; it does not make it
  cheap, and the only lever is which ordinal is chosen.
- The StatefulSet is allowed to exceed `spec.replicas`. Anything that reads the
  StatefulSet directly rather than the LeaderWorkerSet status (dashboards,
  capacity calculations) will see the larger number. This is the price of not
  touching the group; see Alternatives for the path that avoids it.
- Freeze state is a Pod annotation, so it is lost if the leader Pod is recreated
  for any reason, including a node failure. Phase 2 does not change that.
- The annotation is admitted through the metadata-protection policy allowlist
  next to `recover`, as in Phase 1.

### Risks and Mitigations

**A frozen group silently blocks a rollout forever.** Mitigated by the
`BlockedByFrozenGroup` reason on `Progressing`, a `GroupFrozenBlocking` event
emitted once per rollout attempt per group, and a metric. Anti-affinity,
`PodDisruptionBudget` and `maxUnavailable` accounting all continue to see the
frozen group as unavailable, so the rollout cannot claim to have met its budget.

**A frozen group keeps a StatefulSet larger than `spec.replicas`.** Mitigated by
`ScaleDownBlocked` and by documenting `status.replicas` as the StatefulSet size
and `spec.replicas` as the request. A frozen group can always be released by
removing one annotation.

**Interaction with canary and external scaling.** A DisaggregatedSet role that
is mid-canary will stall at the frozen slice for the same reason. This is
accepted for alpha; slice-level freeze is out of scope here and would be its own
KEP.

**Annotation abuse.** Freezing every group effectively pauses the workload while
leaving the LeaderWorkerSet reporting a normal spec. This is already possible by
holding the partition, and requires cluster write access to Pods, so it is not a
new privilege boundary.

## Design Details

### API

No new API field. The only new user-facing surface is the optional gate:

```yaml
apiVersion: config.lws.x-k8s.io/v1
kind: Configuration
featureGates:
  GroupFreeze: true
```

and the Phase 1 annotation, unchanged:

```shell
kubectl annotate pod <leader-pod-name> leaderworkerset.sigs.k8s.io/freeze=true
```

A new condition reason and two events are added; no existing field changes
meaning.

### Why a Barrier Rather Than a Skip

The design question is whether a frozen group can be *skipped* — left out of the
rollout while everything above it proceeds. In `Ordinal` mode it cannot, for two
structural reasons:

1. `partition` is a threshold, not a set. A StatefulSet updates ordinals at or
   above `partition`, so to update ordinal 5 while leaving ordinal 3 alone one
   would have to set `partition` to 4 and 6 at the same time.
2. `replicas` is a prefix. Scale-down always removes the highest ordinal first,
   so a frozen ordinal `i` requires `replicas >= i+1`. The API cannot express
   "keep `i`, delete everything above it".

Skipping would therefore require the frozen group to leave the StatefulSet and
become an orphan. That path was examined and rejected for alpha:

- The StatefulSet controller creates the Pods it is missing in one loop. A frozen
  ordinal whose Pod exists but is unowned makes `createPod` fail with
  `AlreadyExists`, which aborts the whole loop, so the StatefulSet would also stop
  creating the ordinals above it.
- A frozen group is a leader Pod *plus* a worker StatefulSet owned by that Pod.
  Orphaning the leader means re-owning or orphaning the worker StatefulSet, its
  Pods and its PVCs, and re-adopting all of them on unfreeze. Partial ownership
  changes on live Pods are where data loss lives.

Given that, a barrier that costs a larger StatefulSet is the honest trade. It
requires no ownership changes, no finalizer juggling and no change to StatefulSet
internals, and every consequence of it can be reported.

### Rollout

`planRollingUpdate` keeps its current logic and gains a final clamp after the
existing floor is applied:

```
highest := highestFrozenOrdinal(states)   // -1 when nothing is frozen
if highest >= 0 {
    partition = max(partition, highest+1)
    replicas  = max(replicas,  highest+1)
}
```

The clamp needs to know which ordinals are frozen, and the plan currently has no
way to ask. The smallest change is to record it where the leader Pods are already
read: `readReplicaStatesAndLeaders` gains `frozen: leaderPod.Annotations[GroupFreezeAnnotationKey] == "true"`
on `replicaState`, next to the existing `degraded`, and `planRollingUpdate` reads
it from `states`. No new API call and no new parameter.

Consequences, all of which fall out of the clamp rather than needing their own
code:

- Groups above the highest frozen ordinal still roll forward and still contribute
  to the ready-count accounting, so a rollout continues around the barrier.
- A frozen group below the user's partition does not move the clamp, because
  `max(userPartition, highest+1)` is already `userPartition`. That is the intended
  outcome: the rollout never reaches below the partition anyway.
- `maxSurge` still works: surge replicas take ordinals above `replicas`, so they
  are created and retired above the barrier rather than through it.
- The rollout does not complete while a frozen group sits on an older revision.
  `rolloutBaselineActive` already keeps the baseline while a desired group runs
  an older revision, so the baseline and the surge replica are retained, which is
  the correct outcome: the rollout genuinely is not done.
- `deleteStaleOrdinalLeaders` skips frozen ordinals; their leaders are not stale
  deletions, they are held on purpose.

### Scale-Down and Scale-Up

Scale-down uses the same clamp. When `spec.replicas` drops below a frozen
ordinal, the StatefulSet stays at `highest+1` and the reconciliation reports
`ScaleDownBlocked` with the highest blocked ordinal. Scale-up is unaffected: new
ordinals are always above the barrier.

The `FrozenGroupsBlocking` path must not touch the rollout floor guard from
#1258/#1384: the guard exists to keep a minimum of Ready groups during a
scale-down, while this clamp keeps specific groups alive. Both are applied, in
that order, and the larger value wins.

### Interaction with Existing Failure Handling

Phase 1 behavior is unchanged: a frozen group is not recreated and is not charged
against `maxGroupRestarts`. The exhausted-budget check stays ahead of the freeze
check, so an exhausted group that is frozen still terminates.

One case is deliberately excluded: if a frozen group's leader Pod is deleted by
something outside the controller (node eviction, `kubectl delete pod`), the group
is gone and the barrier with it. The controller does not attempt to keep the
StatefulSet from replacing an evicted Pod; doing so would make a frozen group
look healthy while providing no evidence.

### Status, Events and Metrics

New condition:

```
Progressing = False, reason = BlockedByFrozenGroup
message: "rollout is blocked by frozen group(s) 3"
```

New event, emitted once per group per rollout attempt so a stuck workload does
not spam the Event stream:

```
GroupFrozenBlocking   Warning   group 3 is frozen on revision rev-0; holding partition at 4
```

Scale-down uses the same condition with a distinct message, and an event:

```
GroupFrozenBlocking   Warning   cannot scale below 4 while group 3 is frozen
```

`status.replicas` continues to report the StatefulSet size. `status.readyReplicas`
continues to count Ready groups, and a frozen group is excluded from it as an
unready group, so a client that subtracts them sees the real gap. An open
question for review is whether to add `status.frozenGroups` (an `int32`, not a
list) so the difference between the two counts is self-explanatory; the
alternative is to leave it to the condition message.

New metric:

```
leaderworkerset_frozen_groups{namespace,name}   gauge
```

### Unfreezing

Removing the annotation is the whole resume procedure. The next reconcile
recomputes the plan without the clamp, so:

- a rollout that was held resumes from the frozen ordinal;
- a scale-down that was held completes;
- a group that is now above `spec.replicas` is deleted, which is what the user
  asked for while it was frozen.

No repair path is needed because the controller never persisted a decision that
outlives the annotation.

### Hash Mode

Hash mode uses a leader Deployment, and a Deployment cannot skip a Pod either: a
template change rolls out a new ReplicaSet, so per-Pod selection does not exist.
The Phase 1 annotation therefore keeps its failure-handling meaning, and the
barrier does not apply. Deployments do offer `pod-deletion-cost`, which could
express "delete this replica last"; that is a separate design and is listed as
future work rather than claimed here.

### Test Plan

**Unit**

- Clamp: frozen ordinal 0/2/5 with the rollout below, above and equal to it.
- Scale-down: `spec.replicas` below a frozen ordinal holds `replicas` at
  `highest+1`; `spec.replicas` above it does not change anything.
- Surge: `maxSurge` replicas are created above the barrier and retired.
- Multiple frozen groups: the highest one wins for both partition and replicas.
- A frozen group already on the target revision keeps the baseline, matching the
  existing "Degraded group on the old revision" case.
- Exhausted and frozen: termination still proceeds.
- Unfreeze resumes the pending rollout and the pending scale-down in one
  reconcile.
- `GroupFreeze` gate off: the annotation has only its Phase 1 meaning.

**Integration (envtest)**

- Two groups, one frozen; roll the template through the controller and assert the
  frozen ordinal keeps its revision while the others move, and that
  `BlockedByFrozenGroup` is reported.
- Scale down past the frozen ordinal; assert the StatefulSet size, the
  `ScaleDownBlocked` message, then unfreeze and assert convergence.
- Gate off: same scenario, frozen group is rolled like any other.

**End-to-End**

- Opt-in, one job: 4 groups, freeze ordinal 1, roll the image, assert groups 2
  and 3 move, group 1 does not, and the condition is present. Then unfreeze and
  assert the rollout completes.
- Scale-down e2e in the same job.

### Graduation Criteria

**Alpha**

- `GroupFreeze` gate, default off.
- Barrier applied to rollout and scale-down with the condition, events and metric
  described above.
- Unit, integration and one opt-in e2e job.
- Documented interaction with `maxSurge`, `maxUnavailable`, canary, and the
  StatefulSet-versus-`spec.replicas` gap.

**Beta**

- Two release cycles of feedback, including at least one report of a barrier
  being useful and one of it being confusing.
- A decision on `status.frozenGroups`.
- A decision on whether freeze state should survive group recreation, and if so,
  where it is persisted.
- Metrics and the condition validated against a real debugging workflow.

**GA**

- Barrier behavior stable across upgrade, scale, rollout, and group recreation.
- No known path where a frozen group loses evidence without an explicit user
  action.

## Implementation History

- 2026-12-01: Phase 1 (failure handling only) proposed as #1390, prototype in
  #1391.
- 2026-12-03: Phase 2 design drafted after Phase 1 moved to review.

## Drawbacks

- The StatefulSet can exceed `spec.replicas`, so the LeaderWorkerSet's own object
  graph temporarily disagrees with its spec. Every consumer of the StatefulSet
  size has to read the condition to understand why.
- A frozen low ordinal is close to a full stall, and the only lever is the
  ordinal chosen. A user who freezes group 0 of a 100-group workload effectively
  stops rollouts.
- Freeze is per group and per Pod, so a controller restart or a Pod eviction
  silently ends the freeze.

## Alternatives

**Orphan the frozen group (skip semantics).** Described under
[Why a Barrier Rather Than a Skip](#why-a-barrier-rather-than-a-skip). It is the
only way to leave a group out of the StatefulSet entirely, and it fails on
`AlreadyExists` for the ordinals above it, plus the ownership churn described
there. Worth revisiting if the StatefulSet controller ever tolerates an ordinal
whose Pod is unowned, or if LWS moves the leader off StatefulSets.

**A per-group `deletion-cost` style hint.** Order scale-down so frozen groups go
last instead of blocking. This does not help rollouts at all, and it still deletes
the group eventually, which is exactly the outcome being avoided.

**A `spec.paused` field plus a separate group selector.** Pausing is already
expressible with the partition; a selector is a larger API surface that says the
same thing as an annotation, and it would be a second source of truth for which
groups are frozen.

**Do nothing, and tell users to freeze the whole workload.** Rejected because the
motivating story is precisely "keep debugging one group while the rest of the
fleet moves".
