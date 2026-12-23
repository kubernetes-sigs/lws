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

[Issue #1390](https://github.com/kubernetes-sigs/lws/issues/1390) asks how an
operator can keep one replica group available for inspection. [Phase 1](https://github.com/kubernetes-sigs/lws/pull/1391)
proposes a leader Pod annotation that suppresses failure-triggered group
recreation. It does not protect the group when the operator updates the workload
template or requests fewer replicas.

This KEP proposes an opt-in **Ordinal rollout and scale-down barrier**. Once the
controller has observed a frozen leader, it must not issue a rollout or
scale-down plan that replaces or removes that leader. Groups with higher
ordinals remain eligible to update or scale down; groups with lower ordinals
may have to wait even if they are not frozen. Removing the annotation lets the
controller replan against the latest spec and any remaining frozen groups.

## Motivation

When one multi-host group hangs, its surviving processes may be the only place
to inspect the collective or network state. An operator may want to keep that
group, roll a fix to other groups, or return unused capacity. Pausing the entire
workload gives up progress that the leader StatefulSet could safely make.

### Goals

- Protect the identity of an observed frozen Ordinal leader during LWS-managed
  template rollouts and scale-down, including retirement of surge replicas.
- Keep normal rollout budgets, readiness and revision accounting for all groups.
- Tell operators which ordinal is holding a requested operation and what will
  resume when they remove the annotation.

### Non-Goals

- Sparse updates or deletion of arbitrary Ordinal groups; Hash rollout or
  scale-down protection; freezing an entire DisaggregatedSet slice.
- Pausing processes or kubelet restarts, bringing back failed processes,
  removing traffic, provisioning replacement capacity, or coordinating failover.
- Cancelling a deletion or update already issued, blocking workload deletion,
  eviction or upgrade-time scheduling-group repair, or transferring the freeze
  to a replacement Pod. An already exhausted restart budget follows its existing
  cleanup and recovery path.

## Proposal

Reuse the Phase 1 leader Pod annotation. With the proposed default-off
`GroupFreeze` gate enabled, let `h` be the highest ordinal of a currently owned,
non-terminating frozen leader that is not undergoing exhausted-budget cleanup.
Include existing leaders **above the new requested count**, not just desired
replicas. If none is frozen, use the ordinary plan unchanged. Otherwise, apply
both lower bounds to the ordinary planner's output:

```
partition = max(plannedPartition, h + 1)
replicas  = max(plannedReplicas,  h + 1)
```

### User Stories

**Roll a fix.** Start with six groups on the old revision and freeze ordinal 3
before changing the template. With enough availability budget, 5 and 4 can
update; 3, 2, 1 and 0 cannot. A partition of 4 protects the inspected group
without preventing updates to 4 and 5.

**Release capacity.** Starting with the same six groups and no other floor,
request two replicas. The leader StatefulSet target becomes four: 5 and 4 can
be removed, but 0 through 3 must remain. LWS still requests two. After the
operator unfreezes 3, normal scale-down can remove 3 and 2 without a second
edit to the LWS.

### Notes/Constraints/Caveats

The annotation lives on a Pod UID. Restarting the controller does not clear it;
replacing the leader does. Pod annotations and StatefulSet writes are not a
transaction: annotating a leader cannot recall an update already in flight.
Operators who need to preserve a group should freeze it *before* requesting the
rollout or scale-down. The barrier is not a lock against other writers.

### Risks and Mitigations

A high frozen ordinal may hold most of a rollout or keep more groups allocated
than requested, even on a scale-to-zero request. Do not write this larger count
back to LWS `spec.replicas` or the scaler. Report the effective limit and the
ordinal responsible. Holding extra groups consumes resources; it does not imply
that any of them are Ready.

If a frozen group is unready, the normal availability floor can prevent even a
higher ordinal from updating. Freeze neither consumes an extra disruption slot
nor makes an unhealthy group count as available. Permission to annotate leaders
can now delay release of capacity; enabling the gate is an operator decision.

## Design Details

### API

No new LWS spec field. The proposed controller configuration is:

```yaml
apiVersion: config.lws.x-k8s.io/v1
kind: Configuration
featureGates:
  GroupFreeze: true
```

Only the string `"true"` on the **leader Pod** activates freeze:

```shell
kubectl annotate pod <leader-pod-name> leaderworkerset.sigs.k8s.io/freeze=true
kubectl annotate pod <leader-pod-name> leaderworkerset.sigs.k8s.io/freeze-
```

Disabling the gate removes the Phase 2 barrier on subsequent reconciliation:
previously held work may proceed. It does not change the Phase 1 failure policy
or erase Pod annotations; re-enabling the gate uses the surviving leaders.

### Why a Barrier Rather Than a Skip

A StatefulSet's rolling-update `partition` is a threshold. To update ordinal 2,
the partition must be at most 2; to keep old ordinal 3 out of that same update,
it must be at least 4. No threshold meets both requirements. Conversely, updating
5 while retaining 3 is possible: set the partition to 4.

A StatefulSet's replica range is a contiguous prefix. Keeping ordinal 3 requires
at least four replicas. Deleting 5 and 4 is possible; keeping 3 while deleting
2 is not. Neither problem requires changing Pod ownership if we accept the
prefix as the unit held back.

### Rollout

Observe freeze state on existing leader Pods, verifying ownership and identity
rather than accepting a worker or a stale leader with a matching index. Reuse
the leader observations when available; a planning fast path that normally does
not read leaders cannot treat that as evidence that none are frozen. If the
required snapshot cannot be read, retry without issuing a destructive plan.
With the gate off, keep the current fast paths.

Apply the bounds before any consumer of the plan: normal StatefulSet apply,
scheduling-error scale-down, restart-count pruning and explicit stale-ordinal
leader deletion must all use the protected range. A direct delete for rollout
must not bypass the partition. Apply this on a new or superseding revision,
during rollout, and on scale-only reconciles. Keep the normal availability
floor, user partition and surge rules wherever they are more restrictive.
Compute completion and surge retirement from the protected plan and observed
revisions; do not report completion just because the partition cannot descend.
A frozen group already on the target revision is still protected from a later
update or scale-down; its annotation alone does not make this rollout incomplete.

### Scale-Down and Scale-Up

Scale-down may remove any otherwise eligible suffix above `h`, but must retain
at least `h + 1` groups. A higher floor in the ordinary plan still wins. For
example, freezing 3 does not block a reduction from six to five. A scale-up
above the retained prefix works normally; a request that only grows into the
already retained prefix does not require new Pods.

### Interaction with Existing Failure Handling

Phase 1 and the restart budget answer different questions:

| | Restart budget | Freeze (Phase 1 proposal) |
|---|---|---|
| When does it act? | After the group exhausts its allowed restarts. | Before the next automatic recreation, when the operator freezes the group. |
| What is preserved? | The retained leader records the exhausted state. | Surviving processes remain available for inspection; no restart is charged for a suppressed recreation. |
| How does it resume? | Set `recover=true` on the retained leader. | Remove `freeze`; a still-observable failure follows the normal policy. |

With one restart remaining, freezing before a failure-triggered recreation
leaves that restart available after inspection. Neighboring groups keep their
own budgets. Comparison adapted from [panpan0000's review discussion](https://github.com/kubernetes-sigs/lws/pull/1391#issuecomment-7521660174).

### Status, Events and Metrics

Keep `status.replicas` as the leader StatefulSet's **observed** replica count,
not its newly requested size. In the six-to-two example it can lag before
settling at four. Count Ready and updated groups using their actual readiness
and revisions. A healthy frozen group can be Ready; an old frozen group does
not become updated merely because the planner cannot reach it.

Propose `BlockedByFrozenGroup` as the condition reason when a requested step is
held by the barrier. Include the highest blocking ordinal and effective limit
(e.g. `requested 2 replicas; holding at 4 while group 3 is frozen`). Do not
report a blocked rollout just because a frozen leader exists: if the user
partition already excludes that prefix, or eligible groups are still advancing,
keep the normal progress report. Clear the reason when freeze no longer holds
the operation. The choice of condition type and `Progressing` polarity should
follow the shared [rollout status discussion](https://github.com/kubernetes-sigs/lws/issues/1380);
this KEP does not redefine `Available` or make scale-down a template rollout.

Emit a `GroupFrozenBlocking` Warning event when an operation first becomes held
or its blocking ordinal changes, not on every reconcile. The proposed
`leaderworkerset_frozen_groups{namespace,name}` gauge counts annotated groups for
an Ordinal workload with the gate enabled, whether or not they currently block
work. Do not use ordinal or Pod UID as metric labels. A dedicated frozen count
in LWS status is an open question, not required for alpha.

### Unfreezing

Both edges of the effective freeze flag on a leader Pod must enqueue the owning
LWS, including annotation-only updates. Removing the annotation or changing it
from `"true"` to `"false"` has the same effect. Recompute from current leaders
and the *latest* desired state; do not replay queued deletes or force a restart.
For example, with ordinals 1 and 3 frozen, releasing 1 first leaves the floor
at 4. Releasing 3 first lowers it to 2. Only releasing the last frozen group
removes the freeze floor altogether. Normal budgets still determine how many
reconciles are needed to converge.

### Hash Mode

Hash mode uses a leader Deployment, not an ordinal partition. Phase 1 proposes
retaining a frozen terminal Hash leader to protect surviving workers. It does
not preserve a failed process or select which leader a Deployment replaces. No
Phase 2 rollout or scale-down guarantee is proposed for Hash mode.

### Test Plan

These are acceptance tests for a future implementation.

- **Unit:** Compare the ordinary and protected plans for no frozen leaders,
  ordinals 0/middle/last, multiple frozen leaders, a frozen surge leader,
  scale-to-zero, and a stricter user partition or availability floor. Cover a
  frozen group already on the target revision, exhausted and terminating
  leaders, stale ownership, and a failed leader observation. Verify the normal
  apply, scheduling-error and explicit-delete paths cannot bypass the bounds.
- **Controller integration:** Seed three groups on the old revision, freeze 1,
  and change the template. Check that the leader StatefulSet allows 2 to update
  but retains the prefix. Drive observed child status in envtest; do not assume
  a native StatefulSet controller runs there. Check the condition when the
  barrier binds and its absence when the user partition is already stricter.
  Remove the annotation without another LWS edit and verify replanning. Repeat
  with two frozen groups, a scale-down, a controller restart, and the gate off.
  Check observed counts for both Ready and unready frozen groups.
- **End-to-end:** With real StatefulSet reconciliation, record the frozen
  leader and worker UIDs, roll a template, and then scale below the frozen
  ordinal. Verify higher eligible groups move, the inspected group keeps its
  UIDs, and the user replica request is unchanged. Unfreeze and wait for the
  current spec to converge. Use a separate case to verify rollout completion
  without scale-down. Hash behavior must not change with the gate enabled.

### Graduation Criteria

- **Alpha:** Default-off gate; both lower bounds and an observable reason for
  holding work; unit, integration and opt-in end-to-end coverage as above.
- **Beta:** Operator feedback on blocked rollouts and retained capacity; verify
  the condition and metric are useful during inspection and gate disablement.
  Decide whether an additional status count is needed.
- **GA:** Documented limits and stable behavior through controller upgrades,
  gate transitions and supported rollouts; no known LWS rollout or scale-down
  path bypasses an observed barrier.

## Implementation History

- 2026-12-01: [Enhancement issue](https://github.com/kubernetes-sigs/lws/issues/1390)
  and [Phase 1 failure-handling proposal](https://github.com/kubernetes-sigs/lws/pull/1391).
- 2026-12-03: Initial Phase 2 design drafted for review.

## Drawbacks

A single frozen leader can retain many unrelated groups or delay their update.
With 100 groups, freezing ordinal 99 can hold the whole rollout; freezing 0
protects only ordinal 0 if the ordinary availability budget allows progress.
An operator cannot protect evidence against leader replacement outside the
scope of this proposal.

## Alternatives

**Orphan the inspected group and skip it.** Removing an active ordinal from
StatefulSet ownership does not create a hole in the desired prefix. The
controller would still expect a Pod at that identity. Moving the leader and
its worker subtree to another owner and adopting them on release introduces
a separate identity and storage migration problem.

**Prefer frozen groups last during deletion.** A deletion-cost hint is not a
guarantee and does not protect a replica from template rollout.

**Pause the entire workload.** A high partition can hold a rollout, but it does
not prevent scale-down and needlessly holds eligible higher ordinals.
