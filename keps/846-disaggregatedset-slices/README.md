# KEP-846: DisaggregatedSet Slices

<!--
This KEP proposes adding a `slices` parameter to DisaggregatedSet that replicates the whole role topology into N independent copies, each rolling out independently.
-->

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [User Stories](#user-stories)
    - [Story 1: Scale identical deployments](#story-1-scale-identical-deployments)
    - [Story 2: One slice per accelerator domain](#story-2-one-slice-per-accelerator-domain)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [API](#api)
  - [Naming and Labels](#naming-and-labels)
  - [Slices Are Excluded From the Revision Hash](#slices-are-excluded-from-the-revision-hash)
  - [Per-Slice Reconciliation](#per-slice-reconciliation)
  - [Cross-Slice Rollout Pacing](#cross-slice-rollout-pacing)
    - [Validation and Resolution](#validation-and-resolution)
    - [Stateless Slice Admission and Slot Release](#stateless-slice-admission-and-slot-release)
    - [Waiting Slices, Scaling Policy, Sub-Roles, and ComputeDomain](#waiting-slices-scaling-policy-sub-roles-and-computedomain)
    - [Dynamic Mid-Rollout Changes](#dynamic-mid-rollout-changes)
    - [Composition with Canary Rollouts](#composition-with-canary-rollouts)
  - [Services](#services)
  - [Scale-Down](#scale-down)
  - [Backward Compatibility](#backward-compatibility)
  - [Object Cardinality](#object-cardinality)
  - [Test Plan](#test-plan)
    - [Unit tests](#unit-tests)
    - [Integration tests](#integration-tests)
  - [Graduation Criteria](#graduation-criteria)
- [Implementation History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
  - [Alternative 1: Use per-role replicas](#alternative-1-use-per-role-replicas)
  - [Alternative 2: Multiple DisaggregatedSet objects](#alternative-2-multiple-disaggregatedset-objects)
  - [Alternative 3: Include slices in the revision hash](#alternative-3-include-slices-in-the-revision-hash)
  - [Alternative 4: Revision before slice in names](#alternative-4-revision-before-slice-in-names)
<!-- /toc -->

## Summary

This KEP adds a `slices` field to the [DisaggregatedSet](/keps/766-DisaggregatedSet) API. `slices` is an integer that replicates the entire role topology into N independent copies. Each slice is a complete set of all roles (e.g. `prefill` and `decode`) that rolls out independently of the other slices.

A DisaggregatedSet today describes exactly one copy of a disaggregated-serving topology. Running K identical copies requires duplicating the YAML, which does not scale and offers no per-copy placement or rollout control. `slices` makes replication a single field and is the foundation for per-domain placement policy (tracked separately in [#848](https://github.com/kubernetes-sigs/lws/issues/848)).

## Motivation

DisaggregatedSet coordinates a set of roles as one version-synchronized unit, but it has no notion of replicating that whole unit. Operators who want several identical prefill/decode deployments must today:

1. **Duplicate YAML** per copy, with all the drift and review burden that implies.
2. **Manage each copy as a separate object**, with no shared spec and no single unit to scale.
3. **Lack a placement primitive**: there is no per-copy identity to pin a copy to an accelerator domain (e.g. an NVL72 rack), or at the very least have an affinity against sharing a domain with other copies, which disaggregated serving deployments need for durability.

A single replication count on the DisaggregatedSet solves the first two directly, and introduces the per-copy identity (the "slice") that placement policy will build on.

### Goals

1. Add `spec.slices` (integer, default 1, minimum 1) that replicates the whole role topology into N independent copies.
2. Make each slice an independent rolling-update domain: a template change rolls each slice on its own clock, always keeping a complete same-version set serving per slice.
3. Treat `slices` as a scale operation: changing it never triggers a rollout of existing slices.
4. Give each slice a stable identity (label + name segment) that placement policy can key on later.

### Non-Goals

1. **Placement policy / topology spreading.** Scheduling slices onto separate or shared domains is tracked in [#848](https://github.com/kubernetes-sigs/lws/issues/848). This KEP only provides the slice identity it will use.
2. **Failure rebalancing.** Maintaining a target ratio of replicas across roles when nodes fail is out of scope.
3. **Aggregate cross-slice Service / traffic routing.** This KEP keeps the existing per-revision-per-role Service model, scoped per slice. A single front-door Service across slices is not introduced.
4. **Heterogeneous slices.** All slices share the same spec; per-slice overrides are not supported.

## Proposal

Add a top-level `spec.slices` field to `DisaggregatedSetSpec`. The controller reconciles each slice index in `[0, slices)` independently, reusing the existing per-DisaggregatedSet logic (LWS creation, the N-dimensional rolling-update planner, and Service management) scoped to one slice. A new `disaggregatedset.x-k8s.io/slice` label and a slice segment in generated names distinguish the copies. Decreasing `slices` deletes the removed slices' resources directly.

### User Stories

#### Story 1: Scale identical deployments

An operator runs a prefill/decode deployment and needs four identical copies for capacity. Instead of maintaining four near-identical manifests, they set `spec.slices: 4` on one DisaggregatedSet and manage it as a single object. Scaling to six copies is a one-line edit; the controller stands up slices 4 and 5 at the current revision without touching the existing four.

#### Story 2: One slice per accelerator domain

A disaggregated-serving deployment wants each complete prefill+decode copy confined to a single low-latency accelerator domain (e.g. an NVL72 rack), so prefill can hand its KV cache to decode within the domain. `slices` delivers the prerequisite for this: each copy gets a stable identity and an independent rollout, making it a self-contained, individually-addressable unit that can be rolled or recovered on its own. Pinning each slice to a domain is out of scope here and is delivered by placement policy ([#848](https://github.com/kubernetes-sigs/lws/issues/848)), which builds on the slice identity introduced by this KEP.

### Notes/Constraints/Caveats

- Slices are identical copies of the spec. The only thing that differs between slice 0 and slice 1 is the slice index in their labels and names.
- A slice is the durable, outer identity; a revision is ephemeral. Within a slice, normally one revision is live, and two coexist transiently while that slice rolls.
- Because slices roll independently, different slices can momentarily be on different revisions during a rollout. This is intentional and is what lets a single slice (domain) be updated or recover on its own.

### Risks and Mitigations

**Risk (v0.10)**: Adding the slice segment changed the generated LWS names (`<ds>-<revision>-<role>` became `<ds>-<slice>-<revision>-<role>`). A naive rollout would have renamed, and therefore recreated, the LWS (and pods) of DisaggregatedSets that already existed in clusters running a pre-slices release.

**Mitigation (v0.10 and v0.11)**: The v0.10 and v0.11 controllers adopted a pre-slices LWS (one with no `disaggregatedset.x-k8s.io/slice` label) in place as slice 0 under its old name, so upgrading recreated nothing. New LWS used the slice-aware name, and an existing deployment converged to it on its next rollout. This transitional path was removed in v1.0.0; see [Backward Compatibility](#backward-compatibility).

**Risk**: More API objects exist (`slices x roles` LWS).

**Mitigation**: LWS is a lightweight coordination resource; the number of pods per copy is unchanged. The pod count scales with `slices` exactly as it would with duplicated manifests.

**Risk**: The independent per-slice rollout could leave slices on different revisions for an extended time if one slice is stuck.

**Mitigation**: Each slice runs the same per-slice rollout logic that already guarantees a complete same-version set is always serving within that slice; a stuck slice degrades only itself, not the others. The controller is stateless and can be inspected per slice via labels.

## Design Details

### API

A single optional field is added to `DisaggregatedSetSpec`:

```go
// DisaggregatedSetSpec defines the desired state of DisaggregatedSet
type DisaggregatedSetSpec struct {
    // Roles defines the list of roles (at least 2 required, maximum 10).
    // +kubebuilder:validation:MinItems=2
    // +kubebuilder:validation:MaxItems=10
    // +required
    Roles []DisaggregatedRoleSpec `json:"roles"`

    // Slices is the number of independent copies of the whole role topology.
    // Each slice is a complete set of all roles that rolls out independently.
    // Changing Slices scales copies up or down and does not trigger a rollout.
    // +optional
    // +kubebuilder:default=1
    // +kubebuilder:validation:Minimum=1
    Slices *int32 `json:"slices,omitempty"`
}
```

`slices` uses the JSON name `slices` (not `replicas`) to avoid confusion with the existing per-role `spec.roles[].spec.replicas`, which controls the number of groups within a single role.

### Naming and Labels

Managed LWS objects gain a slice segment:

- LWS name: `<ds>-<slice>-<revision>-<role>` (e.g. `my-ds-0-abc12345-prefill`).

A new label is added to every managed LWS and pod template:

- `disaggregatedset.x-k8s.io/slice`: the slice index.

The slice segment is placed **before** the revision because the slice is the durable identity (it maps to a placement domain and persists across rollouts) while the revision is ephemeral (created and drained on each template change). All controller logic keys off the labels, not the parsed name, so the name ordering is for human readability and uniqueness.

### Slices Are Excluded From the Revision Hash

The revision hash is computed only from each role's name and `LeaderWorkerTemplate` (the pod template). `slices` is a top-level field and is deliberately not part of the hash. Therefore changing `slices` never changes the revision and never triggers a rollout: adding a slice brings a new copy up at the current revision, and removing a slice tears one down, in both cases as a scale operation.

### Per-Slice Reconciliation

`Reconcile` computes the (DisaggregatedSet-wide) target revision once, then iterates slice indices `[0, slices)`. For each slice it runs the existing per-DisaggregatedSet logic scoped to that slice: drained-revision cleanup and the rolling-update-vs-simple decision.

All listing, creation, and rolling-update calls are scoped to the slice via the slice label.

Crucially, the **rolling-update planner is unchanged**. The N-dimensional algorithm ([KEP-766](/keps/766-DisaggregatedSet)) operates on the per-role replica vectors of a single slice; running it once per slice yields independent per-slice rollouts with no new algorithm. The controller aggregates the per-slice reconcile results (e.g. requeue) into a single result.

### Cross-Slice Rollout Pacing

By default, a template update rolls every slice in parallel. In a multi-slice `DisaggregatedSet`, parallel updates multiply surge capacity, unavailability, and blast radius across all slices.

To pace rollouts across slices, `DisaggregatedSetRolloutStrategy` adds an optional `maxConcurrentSlices` field alongside `canary` ([KEP-1264](/keps/1264-DisaggregatedSet-Percentage-Canary)):

```yaml
spec:
  slices: 4
  rolloutStrategy:
    maxConcurrentSlices: 2 # integer >= 1, or percentage "1%".."100%" of spec.slices
```

```go
type DisaggregatedSetRolloutStrategy struct {
    // Canary configures the new revision's requested share during a rollout.
    // +optional
    Canary *DisaggregatedSetCanary `json:"canary,omitempty"`

    // MaxConcurrentSlices limits how many slices can roll out in parallel.
    // Accepts an integer >= 1 or a percentage ("1%".."100%") of spec.slices,
    // rounded down with a minimum of 1. Omitted means unlimited, rolling all
    // slices in parallel.
    // +optional
    // +kubebuilder:validation:XIntOrString
    MaxConcurrentSlices *intstr.IntOrString `json:"maxConcurrentSlices,omitempty"`
}
```

#### Validation and Resolution

- When `maxConcurrentSlices` is omitted, the controller rolls all slices in parallel.
- The validating webhook rejects integers `<= 0`, `"0%"`, malformed percentage strings, and percentages above `100%`.
- The webhook accepts valid non-zero percentages that round down to `0` for the current slice count.
- The controller resolves a percentage against `spec.slices` with round-down division and raises results below `1` to `1`. For example, `"70%"` of 5 slices resolves to 3, and `"10%"` of 5 resolves to 1.
- The revision hash excludes `maxConcurrentSlices`. Changing `maxConcurrentSlices` or `spec.slices` never starts a rollout.

#### Stateless Slice Admission and Slot Release

The controller derives slice admission from live cluster state on each reconcile without persisted bookkeeping.

- Slices that are already mid-rollout keep their concurrency slots.
- The controller admits waiting slices in ascending slice index order while active rolling slices remain below the limit.
- Inside each admitted slice, per-role `maxSurge`, `maxUnavailable`, and cross-role coordination operate unchanged.
- In a normal rollout, a slice releases its slot after old revisions reach 0 replicas, the target revision is Ready, and `cleanupDrainedLWS` marks old LWS objects for deletion.
- Admission ignores terminating LWS objects (`DeletionTimestamp != nil`), so finalizers on drained objects do not block later slices.
- The in-memory `pendingWrites` ledger tracks unobserved rollout creations and scale mutations so a stale informer cache cannot over-admit slices during rapid updates such as `v0 -> v1 -> v2`.

#### Waiting Slices, Scaling Policy, Sub-Roles, and ComputeDomain

Waiting slices stay on their existing revision until admission.

- The controller does not create target-revision LWS objects or target-revision `ComputeDomain` objects for waiting slices. `CleanupDisaggregatedSetComputeDomains` also deletes stray unreferenced target-revision `ComputeDomain` objects on non-admitted slices.
- When `spec.scalingPolicy.scaleUpDuringRollout` is `Immediate`, the controller applies replica increases to waiting slices on their old revision. When `scaleDownDuringRollout` is `Immediate`, it applies replica decreases on their old revision.
- When either direction is `Deferred` (the default), the controller holds replica changes in that direction on waiting slices until admission. This prevents a combined template and replica edit from over-allocating the old template.
- When the new revision changes the `subRoles` layout of a role, the controller freezes that role on waiting slices until admission. It skips `syncSubRoles` and scaling on the old LWS so running old-revision Pods keep their labels.

#### Dynamic Mid-Rollout Changes

- **Stuck slice:** A stuck slice keeps its slot. The controller does not trigger an automatic rollback.
- **Revert:** When templates revert to an older revision, only slices that already started roll back. Waiting slices stay on that revision untouched.
- **Newer revision mid-rollout:** Slices that are already mid-rollout keep their slots and target the newest revision. Slices that already finished rejoin the waiting queue.
- **Changing `maxConcurrentSlices`:** Raising the limit admits more waiting slices immediately. Lowering the limit lets already-rolling slices finish without a pause.
- **Adding or removing `spec.slices`:** New slices start directly at the target revision and do not consume a concurrency slot. Slice removal deletes removed slices directly.

#### Composition with Canary Rollouts

`canary` and `maxConcurrentSlices` are orthogonal. `canary` defines the target state for the current step, and `maxConcurrentSlices` limits how many slices move toward that state at once.

During a partial canary (`percent < 100`), `cleanupDrainedLWS` retains `canary-stable` baseline LWS objects on settled slices. Admission therefore checks whether each slice has settled for the current step rather than checking only whether old and new LWS objects coexist. Set-wide `CanaryHeld` (`status.canary.settled: true`) stays false until every slice reaches the hold.

- **`dimension: Slices`:** Starting a canary (for example, `percent: 25` on 8 slices with `maxConcurrentSlices: 1`) rolls selected slices `0` and `1` one at a time while slices `2..7` stay on the baseline. Promoting `25 -> 50` leaves slices `0` and `1` at zero slots and rolls slices `2` and `3` one at a time. Finalizing `50 -> 100` (or omitting `percent`) cleans up zero-replica `canary-stable` LWS objects on slices `0..3` without holding slots, then rolls slices `4..7` one at a time. Replacing `B -> C` while held, or rolling back to `A`, also paces affected slices by `maxConcurrentSlices`.
- **`dimension: Groups`:** Initial rollout (`0 -> 25%`), promotion (`25 -> 50%`), finalization (`50 -> 100%`), `B -> C`, and rollback each move at most `maxConcurrentSlices` unsettled slices at once in ascending slice index order. Because all slices already hold both baseline and canary LWS objects on promotion and finalization steps, admission checks whether each slice has settled or is actively in transition.

### Services

The controller originally created one headless Service per `(slice, revision, role)`, named `<ds>-<slice>-<revision>-<role>-prv`, with the slice in both the labels and the selector. Those Services have since been removed (see [KEP-766](/keps/766-DisaggregatedSet#service-orchestration)); a consumer that needs the same scoping selects Pods directly on the `disaggregatedset.x-k8s.io/{name,slice,role,revision}` labels, which keeps role-to-role pairing within a slice for in-domain KV-cache handoff.

### Scale-Down

Decreasing `slices` from M to N directly deletes the LWS whose slice index is `>= N`. Their pods terminate via the normal pod grace period; no controller-orchestrated drain is performed.

This is intentional and differs from revision teardown. The existing multi-phase drain exists to preserve the cross-role, same-version invariant *within* a slice during a rollout. Slice removal has no cross-slice invariant to protect (slices are independent), so it is a plain scale operation, mirroring how reducing a role's `replicas` removes the highest-ordinal groups directly.

### Backward Compatibility

DisaggregatedSet first shipped in v0.9.0, before this feature, so v0.10 and v0.11 carried a temporary compatibility path for LWS objects that used the old `<ds>-<revision>-<role>` name and had no slice label. It adopted those objects as slice 0 and migrated them to the slice-aware form on their next rollout.

That compatibility path was removed in v1.0.0. A DisaggregatedSet originally created by v0.9.x must complete at least one rollout while running v0.10.x or v0.11.x so its LWS and pods acquire slice-aware names and labels. If that rollout has not happened, users must first install either v0.10.x or v0.11.x, trigger and complete the rollout for every affected DisaggregatedSet, and only then upgrade to v1.0.0. Direct upgrades that leave pre-slices objects behind are not supported.

### Object Cardinality

For a DisaggregatedSet with R roles, S slices, and revision hash H when no revision transition is in progress:

- LWS: exactly one per `(slice, revision, role)`; `S x R` total, all labeled revision H.
- Pods: `replicas x size` per `(slice, role)`.

During a rollout, a slice that is mid-transition holds two revisions at once (old draining, new filling), so up to `2 x R` LWS exist for that slice until the old revision drains.

### Test Plan

[X] I/we understand the owners of the involved components may require updates to existing tests to make this code solid enough prior to committing the changes necessary to implement this enhancement.

#### Unit tests

- Name/label helpers: slice segment in names, slice label emitted.
- Controller: fan-out creates `slices x roles` LWS with correct slice labels; slice scale-down deletes only the removed slices' LWS and leaves lower slices intact.
- Executor: slice is threaded through rolling-update calls; the planner is exercised per slice (existing planner tests are unchanged).

#### Integration tests

- Creating a DisaggregatedSet with `slices: N` produces N independent copies (LWS, pods) with correct names and labels.
- A template change rolls each slice independently to the new revision while keeping a complete same-version set serving per slice, then garbage-collects the old revision.
- Increasing `slices` adds copies at the current revision without rolling existing slices.
- Decreasing `slices` deletes only the removed slices.

### Graduation Criteria

`slices` graduates together with DisaggregatedSet ([KEP-766](/keps/766-DisaggregatedSet)), as part of the same API and controller.

**Alpha**:
- `spec.slices` with validation (default 1, minimum 1).
- Per-slice fan-out, independent per-slice rollout, and slice scale-down.
- Unit and integration test coverage.
- Documentation and a sample manifest.

**Beta / Stable**: follows DisaggregatedSet graduation; incorporate production feedback and add metrics/observability for per-slice rollout state.

## Implementation History

- 2026-06-10: Initial KEP draft.
- 2026-06-10: Implementation submitted in [PR #873](https://github.com/kubernetes-sigs/lws/pull/873).
- 2026-09-23: Removed the v0.10/v0.11 legacy-object adoption path for v1.0.0.
- 2026-11-29: Amended with `spec.rolloutStrategy.maxConcurrentSlices` for cross-slice rollout pacing and KEP-1264 canary composition ([#1371](https://github.com/kubernetes-sigs/lws/issues/1371)).

## Drawbacks

1. **More objects.** `slices x roles` LWS exist instead of one set, increasing API-server and controller bookkeeping (though pod count per copy is unchanged).
2. **Transitional migration logic.** Because DisaggregatedSet shipped before slices, v0.10 and v0.11 carried temporary adoption logic for `<ds>-<revision>-<role>` objects. That code was removed in v1.0.0 after the transition window.

## Alternatives

### Alternative 1: Use per-role replicas

DisaggregatedSet already has a per-role `replicas` that controls the number of groups in a role.

**Rejected because** per-role replicas scales the groups *within* one role; it does not replicate the whole prefill+decode topology, does not give each copy a stable identity for placement, and does not keep role-to-role pairing within a copy. Slices replicate the entire role set as independent, individually-placeable, independently-rolling units.

### Alternative 2: Multiple DisaggregatedSet objects

Create one DisaggregatedSet per copy.

**Rejected because** there is no single object to manage or scale, the copies share no spec (inviting drift), and there is no built-in per-copy identity tying the copies together as one logical deployment. A replication count keeps one declarative unit.

### Alternative 3: Include slices in the revision hash

Fold `slices` into the template revision hash.

**Rejected because** it would treat scaling copies as a template change and re-roll every existing slice whenever `slices` changes. Keeping `slices` out of the hash makes adding or removing a copy a cheap scale operation, consistent with how per-role `replicas` is treated.

### Alternative 4: Revision before slice in names

Order the generated name as `<ds>-<revision>-<slice>-<role>`, putting the revision before the slice.

**Rejected because** the slice is the durable identity (it maps to a placement domain and survives rollouts) while the revision is ephemeral. Ordering the stable axis (slice) before the transient one (revision) reflects ownership: a slice cycles through revisions, not the reverse. Controller logic keys off labels regardless, but the slice-first ordering is the accurate human-facing model and aligns with the per-slice independent rollout design.
