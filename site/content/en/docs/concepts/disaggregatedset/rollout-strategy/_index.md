---
title: "Rollout Strategy"
linkTitle: "Rollout Strategy"
weight: 50
description: >
  How DisaggregatedSet coordinates updates across roles, with an animated example of the fractional window and rollout budgets.
---

A serving application may need Encode, Prefill, and Decode to work together. Updating all the Encode groups while barely starting Prefill and Decode can leave new groups without the matching roles they need.

DisaggregatedSet coordinates their replacement **by proportion, not by equal numbers of groups**. The fractional coordination window limits how far one role's rollout can lead another. Separately, each role's `maxSurge` and `maxUnavailable` control extra replicas and availability.

The example below replaces **4 Encode, 13 Prefill, and 7 Decode groups** from revision A with revision B.

{{< canvas-animation data="/animations/fractional.json" title="Fractional rollout window: 4 Encode, 13 Prefill, and 7 Decode groups" >}}
Old A groups retire as new B groups become Ready. The moving 25-point window keeps the roles progressing together; both rollout budgets are 10%. Each square is a single-Pod group. Timing is illustrative.
{{< /canvas-animation >}}

## Set the rollout budgets

The unit is a **replica group**, which can contain a leader Pod and worker Pods. A group counts as Ready only when all its expected Pods are Ready. A running leader alone is not enough.

For example, set both budgets to `10%` in each role's `spec.rolloutStrategy.rollingUpdateConfiguration`:

```yaml
rolloutStrategy:
  rollingUpdateConfiguration:
    maxSurge: 10%
    maxUnavailable: 10%
```

- `maxSurge` allows extra groups above the desired count, including groups still starting. Percentages round **up**.
- `maxUnavailable` allows Ready capacity to fall below the desired count. Percentages round **down**. If both budgets resolve to `0` (for example, `20%` with `maxSurge: 0` below 5 groups), the controller uses `maxUnavailable: 1`.

The minimum Ready count is `desired - maxUnavailable`; the maximum requested count is `desired + maxSurge`. Both count across old and new revisions of the role. Terminating Pods can take time to disappear.

## One percentage for all roles

Use one set-wide percentage to hold a rollout for canary analysis:

```yaml
spec:
  rolloutStrategy:
    canary:
      percent: 25
      dimension: Groups
```

By default, this requests 25% of each role's replica groups on the new revision, independently in every slice. It works with both Ordinal and Hash groups, including virtual roles: each sub-role gets its own share. It does **not** set a traffic percentage or account for different GPU sizes.

To divide complete slices instead, set `dimension: Slices` inside the `canary` block. With eight slices of 1 Prefill + 1 Decode and `canary.percent: 25`, slices 0 and 1 roll to B while six stay on A. At 50%, slices 2 and 3 also roll to B; returning to 25% is rejected. A subsequent B → C update runs inside the selected slices, leaving the others on A.

Choose `Groups` (the default) or `Slices` explicitly; there is no automatic choice. Dimension changes are rejected during a partial canary, and `Slices` also requires an unchanged slice count. Finish at 100% or omit the percentage before changing them. Slice autoscaling is not part of this feature. See the [Argo CD slice example](../argo-cd/#canary-complete-slices).

- Set `0` with the template change to start with all surviving groups old. Raise it to advance. **At `100` or with the percentage omitted, the rollout finishes and the old baseline can be cleaned up.** The completed version becomes the next canary's baseline. Without an old revision, initial creation still starts the full desired workload.
- Counts round up, keeping at least one old and one new group during a partial canary. At 25%, 4 groups become 3 old + 1 new; 8 groups become 6 old + 2 new. With just 2 groups, any partial percentage leaves 1 old + 1 new.
- A group canary starting at one group stays on the baseline. If both versions already have groups, an Immediate reduction to one instead retains their last pair, avoiding repeated restarts when demand moves between one and two. See [small-role behavior and capacity costs](#when-autoscaling-asks-for-one-group).
- Another template update replaces the canary while retaining its baseline. At 50%, an A/B hold becomes A/C: B rolls to C within the canary half, while A's groups remain unchanged at fixed demand and percentage. See the [animated example](../argo-cd/#replace-the-canary-while-keeping-its-baseline).
- **Only Immediate applies demand changes during a partial canary**, independently for `scaleUpDuringRollout` and `scaleDownDuringRollout`. With Immediate in both directions, at 25%, scaling 3 old + 1 new up to 8 gives 6 old + 2 new; scaling back to 4 returns to 3 old + 1 new. Deferred keeps the previously accepted count in its direction, including for zero requests. Promotion and B → C replacement still proceed at that size. Saved counts survive restarts; switching to Immediate applies only the latest request. Readiness, `maxSurge`, and `maxUnavailable` still apply. At 100% or omission, ordinary policies resume, including normal Deferred readiness-paced scale-up.
- Percentage changes only move forward during a partial canary: `25 → 50` is allowed, but `50 → 25` and `25 → 0` are rejected. Start at `0` to hold the baseline before the first promotion. LWS records the oldest revision with surviving groups as the baseline and keeps that choice across controller restarts. This is not a judgment that the baseline is healthy at the application level.
- Starting another partial canary requires the [completion checks](#canary-status-and-completion) below. Writing `100` alone is not completion.
- Restoring the surviving baseline's templates makes it the desired target and converges fully to it, even if the percentage remains set. During a partial canary, baseline LWS templates survive even at zero replicas. Percentage changes alone cannot recreate a deleted revision after finalization at 100% or with the percentage omitted.
- The embedded LWS `partition` field remains unsupported. This control belongs to DisaggregatedSet, not the child LWS rollout.

{{% alert title="Rollback requires restoring the templates" color="danger" %}}
**Restore the stable templates in Git and remove `canary.percent` in the same change.** Removing the percentage alone would finish deploying the new templates. Wait for the rollback to finish, then explicitly set an initial percentage with the next canary release's templates.
{{% /alert %}}

A settled, fully Ready hold reports `Progressing=True` with reason `CanaryHeld`, and its message includes the percentage and observed new/desired counts. For Git-driven promotion and health configuration with stock Argo CD, see [Canary Rollouts with Argo CD](../argo-cd/). This is not native Argo Rollouts workload support.

Some requests cannot form a valid canary:

- A new positive partial group canary (`1`–`99`) cannot split a one-group role. The DisaggregatedSet controller keeps that whole slice on A and continues scaling it, so it remains a complete serving revision. `Progressing` explains the limitation rather than reporting a successful canary hold. Whole-slice canaries can avoid this limitation when at least two slices exist.
- If another role resumes from zero at one group, the controller keeps already-issued canary groups in its peers. For example, it retains Prefill A/B while Decode resumes on A only. B's Prefill does not count as serving until B also has Decode; further canary growth waits for Decode to split. This is not a settled hold.
- With Immediate in the corresponding direction, the controller can scale existing roles to and from zero. If every role reaches zero during a canary, it keeps A and the target's LWS templates at zero; scaling up restores the split rather than promoting the target. In slice mode, role resizing keeps the same selected slices.
- The recorded baseline must still contain the requested role/sub-role templates. Finish renames or role-layout changes before starting another canary. A missing template or ambiguous baseline identity cannot safely be guessed: `Progressing` explains why work is waiting. There is no separate canary-blocked condition.

### When autoscaling asks for one group

Suppose A and B each run 1 Prefill + 4 Decode at 50%. If Immediate admits a Prefill reduction to one, LWS keeps **the existing A and B Prefill groups**, including groups still loading. Decode stays unchanged. Repeated Prefill requests of 1 → 2 → 1 therefore do not tear down and reload B.

This costs **one extra group per affected role/sub-role, per slice**, possibly for the entire partial canary. It uses the first surge slot; with `maxSurge: 0`, retaining the pair is an explicit one-group exception. During B → C, bounded bootstrap recovery can temporarily borrow a further slot, but retention keeps only one group across the canary side—not one per old revision.

Requested replicas remain one; observed counts show the extra group. `Progressing` explains the delayed reduction and `status.canary.settled` stays false, so the Argo CD health check remains Progressing. Demand returning to two removes the excess. An admitted zero request, promotion to 100%, or omission of the percentage releases retention. Deferred scale-down still queues reductions.

If Decode resumes from zero at one, it starts on A while the Prefill pair remains. B's Prefill does not count as serving without B Decode, and further canary growth waits for Decode to split. A fresh External role also starts with one group until its scaler is updated. Set an autoscaler minimum of two per required role/sub-role if the canary must start and settle without this boundary; an existing pair is protected from restarts even below that minimum.

With Ordinal virtual roles, shrinking their shared LWS can move sub-role labels onto already-running low-index groups before deleting higher ordinals. Because they share a Pod template, the survivors can serve Prefill without new Pods. A logical role's Pod names need not stay the same when a peer shrinks.

### Canary status and completion

Tools can read the observed request and rollout identity without parsing condition messages:

```yaml
status:
  canary:
    percent: 25
    dimension: Groups
    baselineRevisions: [revision-a]
    targetRevision: revision-b
    settled: true
```

`settled` means the requested hold is Ready, not that application checks passed. The baseline list spans slices and can be empty while LWS identifies the baseline. Counts remain in `status.roleStatuses`, including sub-role counts. Match `status.observedGeneration` to `metadata.generation`; with External scaling, also compare reported `desiredReplicas` to the RoleScaler's `spec.replicas`, since those updates do not change the parent generation.

At `100` or omission, **`status.canary` remains with `settled: false` until all old LWS objects disappear**, including objects still being deleted. Admission allows a new partial canary only when:

- The controller has observed the current generation.
- `status.canary` is absent.
- Every role reports `updatedReplicas == replicas`.

These checks reject a quick `50 → 100 → 25` before finalization finishes. They do not require `Available=True`: unready Pods or a single-revision scale-up do not by themselves prevent the next canary. Initial creation without history proceeds normally. Once complete, the current version becomes the next baseline; commit the next starting percentage together with the next templates.

## What is the fractional window?

The window limits how far one role can get ahead of the others. Its width is **`1 / smallest non-zero role count`**, calculated automatically.

For the old revision, progress is the fraction of its original groups removed. The window moves with the least-advanced role; the others can advance within its width. **It is not a batch size.**

The new revision's growth is coordinated separately, using the fraction of each role's target already requested.

## The window is not an unavailability allowance

Fitting inside the window is not enough: a removal must also respect each role's **`maxUnavailable` budget**.

The new revision counts as replacement serving capacity only once it has a Ready group in **every required role**. Groups still starting do not count as Ready capacity.

## Watch availability during a rollout

The DisaggregatedSet reports two different signals:

- `Available` means every role has reached its desired count, with all of it Ready and updated. It can be False while existing groups still serve, and True before empty old LWS objects finish being deleted.
- `MinimumReplicasAvailable` compares serving capacity with the availability floor for the **latest requested demand**. A requested scale-up can make it False even when all existing groups remain Ready.

A successful partial canary hold reports `Progressing=True` with reason `CanaryHeld` and **`Available=False`**, even when all requested groups are Ready and serving. Do not use `Available=False` alone as an outage alert during a hold. Monitor serving counts and application health alongside `MinimumReplicasAvailable`, accounting for pending demand; the replica floor does not check errors, latency, or model output.

During a partial canary, the **planner's floor** and the **role requirements used to count `availableReplicas`** follow admitted demand, not a queued Deferred request. Requesting zero does not make a still-required role optional; a queued increase from an admitted zero does not reactivate it yet.

However, `minAvailableReplicas` and `MinimumReplicasAvailable` still use the latest **requested** demand. For example, a Deferred request from 4 to 8 groups with `maxUnavailable: 0` leaves 4 serving groups but raises the reported minimum to 8. The condition becomes False without any loss of serving capacity; do not treat this queued increase alone as an outage.

Each entry in `status.roleStatuses` (and its `subRoleStatuses`) shows the numbers behind it:

- `minAvailableReplicas` is the requested-demand floor, `desired - maxUnavailable` per slice, totalled across slices. It is unset while the role's target is unknown, and the condition is then `Unknown`, unless another role is already below its floor, which makes it `False`.
- `availableReplicas` counts Ready groups that can actually serve: those in a revision of a slice where **every required role** has a Ready group. A Ready Prefill group in the old revision does not count without a Ready old Decode, even when new Decode groups are Ready.

For example, with `maxUnavailable: 1`, a 4-group Decode role being replaced reports `minAvailableReplicas: 3`. While three old groups still serve, `MinimumReplicasAvailable` stays True; if one more is lost before its replacement is Ready, it becomes False and names the role, for example `decode (2/3)`.

A scale-up is judged against the new target. Raising Decode from 4 to 6 with `maxUnavailable: 1` sets the floor to 5, so the condition is False until one new group is Ready. Use a larger `maxUnavailable`, such as a percentage, if scale-ups should not count as a shortfall.

These checks govern ordinary rollout steps; they cannot prevent unrelated Pod or node failures or guarantee enough GPU capacity. For changing replica counts, see [Scaling during a rollout](../#scaling-during-a-rollout). The [design proposal](https://github.com/kubernetes-sigs/lws/tree/main/keps/766-DisaggregatedSet#n-dimensional-rolling-update-algorithm) also covers interrupted rollouts and bounded recovery.

### When a rollout cannot progress

A rollout can reach a state with no valid next step while old groups still wait for their replacements. For example, the scheduler keeps rejecting a replacement after the availability fallback spent its extra group, or a replacement group exhausts its `maxGroupRestarts`. When no replica change fits the budgets and every other group is Ready, `Progressing` becomes False with reason `RolloutStalled`. The message names up to three blocked slices, their roles and the held replacements, for example `for slice 0` and `model/x, model/y`. The controller records one `RolloutStalled` Warning event when the stall starts.

`Progressing` is one condition for the whole set, so one stalled slice makes it False even while other slices keep rolling out. If another slice stalls in the meantime, the message changes but no new Warning event is recorded.

Groups that are still starting or terminating can unblock the rollout, so the reason stays `RolloutInProgress` while they settle. Replacements that only wait for the scheduler after every old group has drained are a capacity wait, not a stall. To continue a stalled rollout, add capacity, recover the exhausted group, or change a blocked role's `maxSurge`, `maxUnavailable` or replicas. With `maxConcurrentSlices`, a stalled slice keeps its slot. A canary hold is a requested pause and keeps `Progressing` True. LeaderWorkerSet reports a rolling update that cannot progress the same way, so one alert on `Progressing` False with reason `RolloutStalled` covers both.

## Pace rollouts across slices

For a multi-slice `DisaggregatedSet`, per-role `maxSurge` and `maxUnavailable` govern updates inside each slice. By default, every slice rolls in parallel.

Set `spec.rolloutStrategy.maxConcurrentSlices` to limit how many slices roll out at once:

```yaml
spec:
  slices: 4
  rolloutStrategy:
    maxConcurrentSlices: 1
```

The field accepts an integer of at least `1` or a percentage from `"1%"` to `"100%"` of `spec.slices`. Percentages round down with a minimum of `1`.

The controller admits waiting slices in ascending slice index order as active slices finish. Waiting slices stay on the old revision, follow `spec.scalingPolicy`, and do not create target-revision LeaderWorkerSet or `ComputeDomain` objects until admission.

`maxConcurrentSlices` composes with `spec.rolloutStrategy.canary` in both `Groups` and `Slices` dimensions. `canary` sets the target split for the current step, and `maxConcurrentSlices` bounds how many slices move toward that split in parallel. See [Slices in DisaggregatedSet](../slices/#pacing-rollouts-across-slices) for details.
