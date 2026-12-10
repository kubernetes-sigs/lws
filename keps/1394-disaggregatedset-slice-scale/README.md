# KEP-1394: Scale Subresource for DisaggregatedSet Slices

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [User Stories](#user-stories)
    - [Story 1: Scale whole P/D copies on load](#story-1-scale-whole-pd-copies-on-load)
    - [Story 2: A capacity planner owns the slice count](#story-2-a-capacity-planner-owns-the-slice-count)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [API](#api)
  - [Status Fields](#status-fields)
  - [Admission for /scale Writes](#admission-for-scale-writes)
  - [Interaction with Other Features](#interaction-with-other-features)
  - [Open Questions](#open-questions)
  - [Test Plan](#test-plan)
      - [Prerequisite testing updates](#prerequisite-testing-updates)
      - [Unit tests](#unit-tests)
      - [Integration tests](#integration-tests)
      - [e2e tests](#e2e-tests)
  - [Graduation Criteria](#graduation-criteria)
- [Implementation History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
<!-- /toc -->

## Summary

This KEP adds a `/scale` subresource to `DisaggregatedSet` that maps to `spec.slices`. HPA, KEDA, or a custom planner can then change the number of slices through the standard scale API, the same way [KEP-849][kep849] lets them change one role's replicas through `DisaggregatedSetRoleScaler`.

It also adds a validating webhook for `disaggregatedsets/scale`. The API server does not send `/scale` writes to the existing `DisaggregatedSet` webhook, so without it a scaler could set a slice count that a direct update is refused.

## Motivation

[KEP-846][kep846] added `spec.slices`: one slice is a full copy of the role topology, and changing the count adds or removes copies without a rollout. [KEP-849][kep849] added per-role scaling and, in [Alternative 2][kep849-alt2], left slice-count scaling to a follow-up:

> A slice-count `/scale` on the DS could ship in a future KEP alongside per-role autoscaling; it does not replace it.

So today, anything that speaks the scale subresource cannot drive `spec.slices`. Users patch it by hand or write a bespoke controller.

This is also the open thread from #948 and #949. That work tried to spread role replicas across slices, and in review the suggestion was a mechanism to scale the slices themselves, rather than many degenerate slices such as `0P1D`.

### Goals

1. Let any client of the scale subresource set the number of slices of a `DisaggregatedSet`.
2. Make a `/scale` write follow the same validation as a direct update of `spec.slices`.
3. Keep the [KEP-846][kep846] rule that changing `slices` never triggers a rollout.

### Non-Goals

1. Per-role scaling. That is [KEP-849][kep849].
2. Deriving the slice count from role replicas (the "slice budget" idea from #949). See [Alternatives](#alternatives).
3. Choosing which slice to remove on scale-down. KEP-846 removes the highest indices, and this KEP keeps that.
4. Lifting the alpha rule that `spec.slices > 1` cannot be combined with an External role. This KEP keeps the rule and applies it to `/scale` too. Exposing one `DisaggregatedSetRoleScaler` per slice and role would lift it, which is a separate change to [KEP-849][kep849]; this KEP does not depend on that change and is updated if it lands.
5. Gang scheduling across the roles of a slice. That is [KEP-893][kep893].

## Proposal

Add the scale subresource to the `DisaggregatedSet` CRD:

```go
// +kubebuilder:subresource:scale:specpath=.spec.slices,statuspath=.status.slices,selectorpath=.status.selector
```

Add `status.slices` and `status.selector`, which the subresource needs and `DisaggregatedSetStatus` does not have today. Register a validating webhook for `disaggregatedsets/scale` that runs the existing update validation on the object the write would produce.

### User Stories

#### Story 1: Scale whole P/D copies on load

A team runs one prefill:decode topology per slice, for example `2P:1D`, and the ratio is tuned offline. When traffic grows they want another identical copy, not more of one role. They point a KEDA `ScaledObject` at the `DisaggregatedSet` and scale on request rate.

```yaml
apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata:
  name: llm
spec:
  scaleTargetRef:
    apiVersion: disaggregatedset.x-k8s.io/v1
    kind: DisaggregatedSet
    name: llm
  minReplicaCount: 1
  maxReplicaCount: 8
  triggers:
  - type: prometheus
    metadata:
      query: sum(rate(llm_requests_total{ds="llm"}[2m]))
      threshold: "50"
```

#### Story 2: A capacity planner owns the slice count

A platform runs a planner that decides how many copies each service gets from quota and cluster capacity. It already drives Deployments and StatefulSets through `/scale`, and wants to treat a `DisaggregatedSet` the same way, including `kubectl scale dset/llm --replicas=3` for manual overrides.

### Notes/Constraints/Caveats

- A `/scale` write changes only `spec.slices`. Revisions, rollout state, and role replicas are unchanged, and slice changes keep the existing `ScalingPolicy` behavior.
- The CRD already requires `spec.slices >= 1`, so `/scale` to 0 is refused by schema validation. Scale-to-zero is out of scope.
- A `DisaggregatedSet` with an External role cannot have more than one slice in alpha, so it cannot use this subresource to go above 1. Per-role scaling remains the scaling path for it.

### Risks and Mitigations

**Risk**: A `/scale` write bypasses the `DisaggregatedSet` webhook. Webhook rules match on resource and subresource, and the current rule only covers `disaggregatedsets`. A prototype on `main` (`40b8639`) with only the subresource added confirmed this:

| Write | Direct update of `spec.slices` | `/scale` without the new webhook | `/scale` with the new webhook |
|---|---|---|---|
| External role, slices 1 → 2 | rejected | **accepted** | rejected |
| Partial `Slices` canary, slices 4 → 6 | rejected | **accepted** | rejected |
| Static roles, slices 1 → 3 | accepted | accepted | accepted |
| Static roles, slices → 0 | rejected (schema) | rejected (schema) | rejected (schema) |

**Mitigation**: The `disaggregatedsets/scale` webhook described below. The prototype produced the last column.

**Risk**: A scaler and a GitOps tool both own `spec.slices` and fight.

**Mitigation**: The same as for any scalable workload: leave `spec.slices` out of the Git manifest, or let the GitOps tool ignore it, when a scaler owns it. The KEP documents this.

## Design Details

### API

No new spec fields. `spec.slices` is already the scaling knob. Two status fields are added:

```go
type DisaggregatedSetStatus struct {
	// ...existing fields...

	// Slices is the number of slice indices that currently have a live child
	// LeaderWorkerSet. It is the current count read through the /scale
	// subresource.
	// +optional
	Slices int32 `json:"slices"`

	// Selector is the label selector, in string form, read through the /scale
	// subresource.
	// +optional
	Selector string `json:"selector,omitempty"`
}
```

### Status Fields

- `status.slices` counts slice indices that have at least one child LWS, across all revisions. While slices are being added it lags `spec.slices`. On scale-down KEP-846 deletes the removed slices directly, so it follows quickly.
- `status.selector` is discussed in [Open Questions](#open-questions). The default proposal matches the leader pods of one slice anchor per slice, so a Pods or Resource metric averages over one pod per slice, in the same way `DisaggregatedSetRoleScaler` matches one leader per group.

Both are written by the existing status update. They do not change any condition.

### Admission for /scale Writes

A new handler is registered at `/validate-disaggregatedset-x-k8s-io-v1-disaggregatedset-scale` for `UPDATE` on `disaggregatedsets/scale`:

1. Decode the `autoscaling/v1` `Scale` from the request.
2. Read the current `DisaggregatedSet` with the API reader, not the cache, so the check is not made against a stale object.
3. Copy it, set `spec.slices` to `scale.spec.replicas`, and call the existing `ValidateUpdate(old, new)`.

Reusing `ValidateUpdate` keeps one source of truth: any later rule on `spec.slices` also applies to `/scale`. `failurePolicy: Fail` matches the existing webhook.

A mutating path is not needed because a `Scale` carries only the replica count.

`DisaggregatedSetRoleScaler` has a `/scale` subresource but no webhook rules, neither for the resource nor for the subresource. Nothing is bypassed today because there is no validation to bypass, but any validation added for it, including for the per-slice scalers in [Open Question 2](#open-questions), has to cover `/scale` explicitly for the same reason.

### Interaction with Other Features

- **KEP-849 (`DisaggregatedSetRoleScaler`)**: Different axes. A role scaler changes the replica count of one role; this subresource changes the number of slices. A `DisaggregatedSet` with an External role is limited to one slice in alpha (see Non-Goal 4), so the two do not act on the same object above one slice today. One scaler per slice and role, which would lift that limit, multiplies with the slice count: scaling slices up creates one scaler per role in each new slice, each needing a seeding rule. Whether those scalers may be driven independently is [Open Question 2](#open-questions).
- **Canary (`rolloutStrategy.canary`)**: A partial `Slices` canary forbids slice-count changes. The webhook enforces this on `/scale` too, so a scaler gets a clear rejection during the canary and can retry after it ends. A `Groups` canary does not restrict slice count.
- **`maxConcurrentSlices`**: Unchanged. New slices start at the target revision and do not use a concurrency slot (KEP-846).
- **KEP-893 (CompositePodGroup)**: KEP-893 creates one root CPG per slice and revision, so changing the slice count adds or removes whole roots and does not change any running `minGroupCount`.

### Open Questions

1. **Selector.** HPA divides a Pods or Resource metric by the number of pods the selector matches, and compares the result with `status.slices`. Options:
   - (a) Leader pods of group 0 of one role in every slice (`disaggregatedset.x-k8s.io/name=<ds>`, `disaggregatedset.x-k8s.io/role=<role>`, `leaderworkerset.sigs.k8s.io/worker-index=0`, `leaderworkerset.sigs.k8s.io/group-index=0`). One pod per slice, so the averaging is consistent. The role would be the first role in spec order, or a new optional `spec.scaleAnchorRole`. In Hash mode the `group-index` label holds the group key, not an ordinal, so there is no "group 0" to select and this needs another anchor.
   - (b) All leader pods of the set. Simple, but averages over groups, not slices, so Pods and Resource metrics give the wrong replica count. Users would have to use External or Object metrics.
   - (c) Leave `status.selector` empty and document External and Object metrics only. HPA then refuses Pods and Resource metrics.
2. **Per-slice, per-role scalers.** [KEP-849][kep849] exposes one `DisaggregatedSetRoleScaler` per role. Exposing one per slice and role instead would let each slice be driven on its own, with the slice count as a second axis on top. Two things need settling before the two can share an object above one slice: whether those scalers may drift to different role ratios per slice, which brings back the degenerate slice case from #949 that the fixed-ratio invariant is there to prevent, and what a scaler in a newly added slice is seeded with (KEP-849 seeds a fresh role at 1). This KEP addresses neither. It exposes the slice count as a single integer on the `DisaggregatedSet`, and it works with static roles today.

### Test Plan

[x] I/we understand the owners of the involved components may require updates to
existing tests to make this code solid enough prior to committing the changes necessary
to implement this enhancement.

##### Prerequisite testing updates

None.

##### Unit tests

- `scaleValidator.Handle`: decode errors, a missing `DisaggregatedSet`, allow, and deny with the same message as a direct update.
- Status computation for `status.slices` while slices are added and removed, and for `status.selector`.

##### Integration tests

Under `test/integration/webhooks` and `test/integration/controllers`:

- `/scale` on a static `DisaggregatedSet` updates `spec.slices` and the controller creates or deletes slices.
- `/scale` to 0 is rejected by schema validation.
- `/scale` above 1 with an External role is rejected with the same message as a direct update.
- `/scale` during a partial `Slices` canary is rejected, and allowed again after the canary ends.
- `status.slices` and `status.selector` are set and track the live slices.

##### e2e tests

- An HPA on an External metric targets a `DisaggregatedSet` and scales slices up and down.

### Graduation Criteria

Alpha:

- Subresource, status fields, and `/scale` webhook implemented.
- Integration tests above.
- Docs for the DisaggregatedSet concept page, including the GitOps note.

Beta:

- Selector question settled.
- Feedback from at least one HPA or KEDA user.

## Implementation History

- 2026-12-02: Issue #1394 opened.
- 2026-12-06: Provisional KEP drafted. Prototype on `40b8639` confirmed the `/scale` bypass and the webhook fix.
- 2026-12-10: The slice budget is recorded as a follow-up rather than a blocker, and the per-slice, per-role scaler is added as Open Question 2.

## Drawbacks

A third scaling surface: per-slice role replicas in the spec, per-role scaling through `DisaggregatedSetRoleScaler`, and now the slice count through `/scale`. Users need to know which knob a given tool owns.

## Alternatives

**Slice budget (#949).** `spec.sliceBudget` plus a per-role `budgetUsedPerReplica`, with the controller deriving the slice count from role replicas. It handles uneven role scaling better, but it is a larger API change and the budget unit is still open. It is a follow-up rather than a blocker, because `sliceCount` and `sliceBudget` are mutually exclusive: the subresource points at `spec.slices`, a field budget mode does not use, so a slice scaler is inert in budget mode, the same shape as today's "External + slices > 1" rejection. A budget could later change how the slice count is computed, and the `/scale` contract stays a single integer either way.

**A separate scaler CRD for slices, like `DisaggregatedSetRoleScaler`.** KEP-849 needed a separate CRD because a `/scale` subresource cannot be parameterized by role. The slice count is a single integer on the `DisaggregatedSet` itself, so a separate object adds lifecycle and ownership work without adding anything.

**No webhook, rely on the controller to ignore invalid counts.** The controller would have to hold an accepted spec it cannot act on, and users would see the problem only in status. Rejecting at admission matches what a direct update does today.

[kep846]: https://github.com/kubernetes-sigs/lws/tree/main/keps/846-disaggregatedset-slices
[kep849]: https://github.com/kubernetes-sigs/lws/tree/main/keps/849-DisaggregatedSet-HPA
[kep849-alt2]: https://github.com/kubernetes-sigs/lws/blob/main/keps/849-DisaggregatedSet-HPA/README.md#alternative-2-expose-scale-directly-on-disaggregatedset
[kep893]: https://github.com/kubernetes-sigs/lws/pull/1245
