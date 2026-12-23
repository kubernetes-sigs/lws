# KEP-1493: Suspend Support for LeaderWorkerSet and DisaggregatedSet

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [User Stories](#user-stories)
    - [Story 1: Quiescing a serving workload without losing replica configuration](#story-1-quiescing-a-serving-workload-without-losing-replica-configuration)
    - [Story 2: Pre-staging workloads before model or quota readiness](#story-2-pre-staging-workloads-before-model-or-quota-readiness)
    - [Story 3: Suspending a DisaggregatedSet using External scalers or Canary holds](#story-3-suspending-a-disaggregatedset-using-external-scalers-or-canary-holds)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [API](#api)
    - [LeaderWorkerSet](#leaderworkerset)
    - [DisaggregatedSet](#disaggregatedset)
  - [LeaderWorkerSet Controller Behavior](#leaderworkerset-controller-behavior)
    - [Workload Scaling and Teardown](#workload-scaling-and-teardown)
    - [ControllerRevisions and Restart Accounting](#controllerrevisions-and-restart-accounting)
    - [Workload-Aware Scheduling and ComputeDomain](#workload-aware-scheduling-and-computedomain)
    - [Conditions and Status](#conditions-and-status)
  - [DisaggregatedSet Controller Behavior](#disaggregatedset-controller-behavior)
    - [Propagation and Rollout Interaction](#propagation-and-rollout-interaction)
    - [Conditions and RoleStatuses](#conditions-and-rolestatuses)
  - [Webhook Validation](#webhook-validation)
  - [Test Plan](#test-plan)
      - [Prerequisite testing updates](#prerequisite-testing-updates)
      - [Unit tests](#unit-tests)
      - [Integration tests](#integration-tests)
      - [e2e tests](#e2e-tests)
  - [Graduation Criteria](#graduation-criteria)
    - [Alpha](#alpha)
    - [Beta](#beta)
    - [Stable](#stable)
- [Implementation History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
<!-- /toc -->

## Summary

This KEP adds an optional `spec.suspend` boolean field to `LeaderWorkerSet` and
`DisaggregatedSet`. Setting `suspend: true` directs the controller to scale all
managed replica groups down to zero running Pods while preserving `spec.replicas`,
role and sub-role replica targets, `ControllerRevision` history, and rollout/canary
state. Setting `suspend: false` (or omitting the field) resumes reconciliation back
to the configured desired replicas.

## Motivation

Standard Kubernetes workload APIs (`batch/v1.Job`, `jobset.x-k8s.io.JobSet`,
`apps/v1.CronJob`) provide `spec.suspend` so cluster operators, GitOps pipelines,
and higher-level controllers can pause execution without deleting the object or
overwriting its sizing fields.

Today, neither `LeaderWorkerSet` nor `DisaggregatedSet` has a suspend toggle. Users
who need to temporarily vacate GPUs for node maintenance, quota shifting, or staged
deployments have to set `spec.replicas: 0` (or scale every role to `0` in a
`DisaggregatedSet`). That workaround causes several problems:

1. **Destructive replica mutations:** Overwriting `spec.replicas` destroys the
   previous desired replica count. Resuming requires remembering and restoring
   previous sizing across every role or sub-role.
2. **Conflict with external autoscalers:** On `DisaggregatedSet` roles with
   `scaling.mode: External`, inline `spec.replicas` is forbidden and replica counts
   live in `DisaggregatedSetRoleScaler` CRs. Operators cannot pause the workload via
   the `DisaggregatedSet` spec without modifying external scaler resources.
3. **Incompatible with `LeaderWorkerSet` HPA:** Patching `spec.replicas: 0` fights
   HorizontalPodAutoscaler unless the HPA is also paused or deleted.
4. **Spurious state loss during pause:** Operators want `Suspended=True` visibility
   rather than mistaking an intentional pause for a zero-replica steady state.

### Goals

- Add an optional `spec.suspend` (`*bool`) field to both `LeaderWorkerSetSpec` and
  `DisaggregatedSetSpec`, defaulting to `false`.
- Scale active pods to zero cleanly when `suspend: true` (for both `Ordinal` and
  `Hash` group identities) while keeping `spec.replicas`, `ControllerRevision`s,
  and canary/placement state intact.
- Preserve existing behavior for workloads where `spec.suspend` is unset or `false`.
- Surface suspension progress and completion through `Suspended` status
  conditions on both CRDs.

### Non-Goals

- Checkpointing or live-migrating in-memory Pod state prior to termination (covered
  separately by snapshot/restore proposals).
- Pod-level scheduling gate management inside third-party queue controllers
  (such as Kueue suspending individual PodGroups without tearing down Pods).
- Automatic time-based resume schedules.

## Proposal

When `spec.suspend` is `true`:
- `LeaderWorkerSetReconciler` treats the effective replica count for runtime group
  creation as `0`, scaling down the leader `StatefulSet` (`Ordinal`) or leader
  `Deployment` (`Hash`) without altering `lws.Spec.Replicas` or creating a new
  template revision.
- Existing pods terminate according to `spec.podTerminationPolicy`, and restart
  counters tracked for `maxGroupRestarts` / `restartBackoff` are not wiped solely
  because the workload is suspended.
- `DisaggregatedSetReconciler` pauses reconciliation of new rollout steps/slices and
  propagates suspension down to its child `LeaderWorkerSet` resources, keeping role,
  sub-role, `DisaggregatedSetRoleScaler`, and canary baseline state unchanged.

When `spec.suspend` transitions back to `false` (or `nil`):
- Runtime group creation resumes toward the existing `spec.replicas` / role targets.

### User Stories

#### Story 1: Quiescing a serving workload without losing replica configuration

An inference platform operator needs to drain a multi-node GPU pool for firmware or
driver upgrades. Instead of recording `spec.replicas` for every `LeaderWorkerSet`
and patching each down to `0`, the operator patches `spec.suspend=true`. Existing
groups drain cleanly using each workload's configured `podTerminationPolicy`. Once
maintenance finishes, setting `spec.suspend=false` restores every LWS to its exact
pre-maintenance replica count.

#### Story 2: Pre-staging workloads before model or quota readiness

A GitOps workflow applies a `LeaderWorkerSet` with `replicas: 8` and `suspend: true`
so RBAC, headless services, `ControllerRevision`s, and `spec.scheduling` workload
metadata exist before model weights or GPU reservations become available. Flipping
`suspend: false` starts the 8 groups immediately.

#### Story 3: Suspending a DisaggregatedSet using External scalers or Canary holds

A `DisaggregatedSet` runs prefill and decode roles backed by `External` scalers
and is holding a partial canary (`rolloutStrategy.canary.percent: 25`). Setting
`spec.suspend=true` on the `DisaggregatedSet` stops all pods and frees GPUs
without editing `DisaggregatedSetRoleScaler` specs or losing the recorded canary
baseline revision. When unsuspended, the controller restores the suspended split.

### Notes/Constraints/Caveats

- Because `getPatch` in `pkg/utils/revision/revision_utils.go` serializes only
  `spec.networkConfig`, `spec.leaderWorkerTemplate`, and effective
  `spec.placementPolicy`, toggling `spec.suspend` never changes the template hash or
  creates a new `ControllerRevision`.
- Suspending a workload deletes its Pods (and worker `StatefulSet`s); any ephemeral
  Pod state is lost. Persistent volumes bound via `volumeClaimTemplates` follow the
  configured `persistentVolumeClaimRetentionPolicy`.

### Risks and Mitigations

- **Accidental pruning of `ControllerRevision`s or restart counters while suspended:**
  If `updateDone` or scale-down pruning treats `effectiveReplicas == 0` like a permanent
  scale-to-zero, historical revisions needed for an in-flight rollout or restart
  accounting could be deleted. Mitigation: gate `TruncateRevisions` and restart-count
  pruning on `!isSuspended(lws)` and use `max(activeReplicas, *lws.Spec.Replicas)`
  limits as `pruneScaledDownGroupRestartCounts` already does.
- **Unintended HPA / autoscaler scale reactions during suspension:**
  While `status.replicas` drops to `0`, an external HPA targeting the LWS `/scale`
  subresource sees zero ready pods. Document that autoscalers (or `External` scaler
  controllers) should check `Suspended=True` or avoid driving scale changes on
  suspended workloads, matching upstream `Deployment` / `JobSet` operational
  guidance.
- **Worker `StatefulSet` teardown with `PodTerminationPolicy: Parallel`:**
  Scaling a leader `StatefulSet` or `Deployment` to `0` deletes all leader pods, which
  cascades worker teardown cleanly. Ensuring `spec.suspend` shares the existing
  scale-to-zero teardown code paths avoids introducing a separate deletion path.

## Design Details

### API

#### LeaderWorkerSet

Add `Suspend` to `LeaderWorkerSetSpec` and `LeaderWorkerSetSuspended` to
`LeaderWorkerSetConditionType` in `api/leaderworkerset/v1/leaderworkerset_types.go`:

```go
type LeaderWorkerSetSpec struct {
    // ... existing fields ...

    // suspend indicates whether the controller should suspend reconciling
    // replica groups. When true, running groups are scaled down to zero while
    // preserving spec.replicas, ControllerRevisions, and rollout state.
    // +optional
    Suspend *bool `json:"suspend,omitempty"`
}

const (
    // LeaderWorkerSetSuspended indicates that the LeaderWorkerSet is suspended
    // and its replica groups are scaled down or scaling down to zero.
    LeaderWorkerSetSuspended LeaderWorkerSetConditionType = "Suspended"
)
```

Existing `kubebuilder:printcolumn` columns remain unchanged (`Suspended` condition
status can be inspected via `status.conditions`).

#### DisaggregatedSet

Add `Suspend` to `DisaggregatedSetSpec` and `DisaggregatedSetSuspended` to
`DisaggregatedSetConditionType` in `api/disaggregatedset/v1/disaggregatedset_types.go`:

```go
type DisaggregatedSetSpec struct {
    // ... existing fields ...

    // Suspend pauses the DisaggregatedSet when true by suspending all managed
    // child LeaderWorkerSets while preserving role and sub-role replica targets,
    // DisaggregatedSetRoleScaler targets, and rollout/canary state.
    // +optional
    Suspend *bool `json:"suspend,omitempty"`
}

const (
    // DisaggregatedSetSuspended indicates that the DisaggregatedSet is suspended.
    DisaggregatedSetSuspended DisaggregatedSetConditionType = "Suspended"
)
```

### LeaderWorkerSet Controller Behavior

#### Workload Scaling and Teardown

Define helper `isSuspended(lws) bool` (`ptr.Deref(lws.Spec.Suspend, false)`):

- **Ordinal mode (`Reconcile` in `pkg/controllers/leaderworkerset_controller.go`):**
  When `isSuspended(lws)` is `true`:
  - `planRollingUpdate` is bypassed for pod growth and computes target `replicas = 0`
    while retaining the current leader `StatefulSet` `partition` (or `0` when newly
    created), with no stale-leader rollout deletions needed beyond scaling the leader
    `StatefulSet` to `0`.
  - If `leaderSts == nil`, the controller still applies the leader `StatefulSet` with
    `Spec.Replicas = 0` (keeping `/scale` selectors populated and ensuring
    `status.replicas` stays `0`); if `leaderSts != nil`, it updates `Spec.Replicas` to
    `0`.
  - `r.pendingDeletes` rollout gating and `deleteStaleOrdinalLeaders` are skipped for
    rollout pacing; existing `PodTerminationPolicy` (`Parallel` vs `Sequential`) still
    governs pod controller teardown when leader pods are deleted.
- **Hash mode (`reconcileHash` in `pkg/controllers/leaderworkerset_hash.go`):**
  When `isSuspended(lws)` is `true`:
  - Target `replicas` passed to `applyLeaderDeployment` is `0` (creating the leader
    `Deployment` with `0` replicas if absent, or scaling it down to `0` if present),
    while `rolloutBaseline` tracking is preserved until converged.
- **Group restart budget (`pkg/controllers/pod_controller.go`):**
  Deleting pods as part of `StatefulSet` / `Deployment` scale-down sets
  `pod.DeletionTimestamp != nil`; checking `groupLws.Spec.Suspend` alongside existing
  deletion checks guarantees `chargeGroupRestart` will not charge a restart or mark
  `Degraded` on pods terminated while suspended.

#### ControllerRevisions and Restart Accounting

- `getOrCreateRevision` / `getUpdatedRevision` still track `ControllerRevision`s so
  template updates pushed while suspended are hashed cleanly.
- `TruncateRevisions` and `cleanupObsoleteGroupRestartCounts` MUST NOT run while
  `isSuspended(lws)` is `true` so mid-rollout history stays available upon resume.
- `pruneScaledDownGroupRestartCounts` uses `*lws.Spec.Replicas` as the floor; in
  `Hash` mode, `pruneHashGroupRestartCounts` returns early when `isSuspended(lws)` is
  `true` so unclaimed counters are not discarded while replicas are temporarily scaled
  to `0`.

#### Workload-Aware Scheduling and ComputeDomain

- When `spec.scheduling != nil` (`WorkloadAwareScheduling` gate enabled),
  `reconcileWorkloadScheduling(ctx, lws, effectiveReplicas, targetRevisionKey)` is
  called with `effectiveReplicas = 0` when suspended. In `KubernetesProvider`,
  `desiredPodGroups` produces zero active per-replica / whole-LWS PodGroups and
  cleans up obsolete PodGroups once their member pods terminate, while keeping the
  `Workload` object intact.
- `computedomain.CleanupLWSComputeDomains` continues cleaning up orphaned
  `ComputeDomain`s as pods terminate.

#### Conditions and Status

- `lws.Status.Replicas` and `lws.Status.ReadyReplicas` continue reflecting live
  groups (`0` once drained), while `lws.Spec.Replicas` retains the user's desired
  count.
- Condition `Suspended`:
  - When `isSuspended(lws)` is `true`:
    - `Status: True`, `Reason: "Suspending"` while `sts.Status.Replicas > 0` (or
      `deploy.Status.Replicas > 0` / any leader pod still exists), transitioning to
      `Reason: "Suspended"` once `0` pods remain.
    - `Available` is set to `False` (`Reason: "Suspended"`).
    - `Progressing` is set to `False` (`Reason: "Suspended"`).
  - When `isSuspended(lws)` is `false`:
    - `Suspended` is set to `False` (`Reason: "Resumed"` when transitioning out of
      suspension, or `"NotSuspended"` otherwise).

### DisaggregatedSet Controller Behavior

#### Propagation and Rollout Interaction

- `DisaggregatedSetReconciler` reads `ptr.Deref(ds.Spec.Suspend, false)`:
  - When `true`, `LWSManager` propagates `Suspend: ptr.To(true)` onto every managed
    child `LeaderWorkerSet` (keeping each child's `Spec.Replicas` and
    `LeaderWorkerTemplate` intact) and suppresses new slice creation, canary
    promotion steps, or old-revision deletion/finalization until unsuspended.
  - Because child `Spec.Replicas` and `DisaggregatedSetRoleScaler` specs remain
    unchanged, `External` scaling targets are preserved. If a user or scaler modifies
    targets while suspended, those desired counts take effect upon resume.
  - On canary hold (`rolloutStrategy.canary.percent` set in `1..99`), the baseline
    revision marker and split state remain preserved on child LWSs/annotations and
    resume from their recorded state when `ds.Spec.Suspend` is set to `false`.

#### Conditions and RoleStatuses

- `RoleStatuses[].DesiredReplicas` continues reporting the configured desired target
  for visibility while `RoleStatuses[].Replicas` and `ReadyReplicas` drain to `0`.
- `Conditions`:
  - `DisaggregatedSetSuspended` is `True` (`Reason: "Suspending"` until all child
    LWS `status.replicas == 0`, then `Reason: "Suspended"`).
  - `Available` becomes `False` (`Reason: "Suspended"`), `Progressing` becomes
    `False` (`Reason: "Suspended"`), and `MinimumReplicasAvailable` reflects live
    availability (`False` when floors are non-zero).

### Webhook Validation

- Both `LeaderWorkerSetWebhook` (`pkg/webhooks/leaderworkerset_webhook.go`) and
  `DisaggregatedSetWebhook` (`pkg/webhooks/disaggregatedset/disaggregatedset_webhook.go`)
  treat `spec.suspend` as mutable at any time (no immutability restriction).
- Existing immutability and template validation checks continue to run while
  suspended so invalid spec edits are still rejected at admission.

### Test Plan

[x] I/we understand the owners of the involved components may require updates to
existing tests to make this code solid enough prior to committing the changes necessary
to implement this enhancement.

##### Prerequisite testing updates

None. Existing unit test coverage (measured via `go test -cover` on `2026-12-23`, commit `422395a9`):
- `pkg/controllers`: `89.0%`
- `pkg/controllers/disaggregatedset`: `93.6%`
- `pkg/webhooks`: `93.1%`
- `pkg/webhooks/disaggregatedset`: `96.2%`
- `pkg/schedulerprovider`: `92.9%`

##### Unit tests

- `pkg/controllers/leaderworkerset_controller_test.go` and
  `pkg/controllers/leaderworkerset_hash_status_test.go`:
  - Suspend (`true`) scales leader `StatefulSet`/`Deployment` to `0` while
    preserving `lws.Spec.Replicas`, `ControllerRevision`s, and Hash restart counters.
  - `Suspending` -> `Suspended` transition as live leader pods drain, and resume
    (`false`) restores `replicas` without creating a new `ControllerRevision`.
- `pkg/controllers/pod_controller_test.go`:
  - Pods deleted while `lws.Spec.Suspend == true` do not charge restart budget.
- `pkg/controllers/disaggregatedset/`:
  - Propagating `ds.Spec.Suspend=true` suspends all child LWSs across multiple
    slices/roles/sub-roles, preserves `External` scaler targets and Canary hold
    state, and cleanly resumes on `false`.

##### Integration tests

- `test/integration/`:
  - Verify `LeaderWorkerSet` suspend/resume lifecycle against envtest API server,
    including scale subresource, `Suspended` condition, and `LeaderWorkerTemplate`
    edits while suspended followed by resume.
  - Verify `DisaggregatedSet` suspend/resume lifecycle with Static and External
    roles plus active Canary hold.

##### e2e tests

- `test/e2e/`:
  - End-to-end test verifying all leader and worker Pods terminate when
    `spec.suspend=true`, `status.replicas` reaches `0` while `spec.replicas` stays
    unchanged, and pods recreate cleanly when `spec.suspend=false`.

### Graduation Criteria

#### Alpha
- Feature implemented behind `Suspend` support on `LeaderWorkerSet` and
  `DisaggregatedSet` (with feature gate `SuspendWorkload` defaulting to `false` or
  direct alpha field per maintainer preference).
- Unit, integration, and e2e tests covering Ordinal, Hash, `WorkloadAwareScheduling`,
  and `DisaggregatedSet` suspend/resume paths.
- User documentation updated in `site/content/en/docs/`.

#### Beta
- Feature gate enabled by default (if gated) for at least one release cycle with no
  major regressions in rollout, restart budget, or scheduler provider integration.

#### Stable
- Broad production feedback; no open edge cases across `DisaggregatedSet` Canary,
  `External` scalers, or `WorkloadAwareScheduling`.

## Implementation History

- `2026-12-24`: Initial proposal drafted.

## Drawbacks

- Introduces an additional state axis (`Suspended`) that must be accounted for in
  status condition evaluation, `DisaggregatedSet` planner quiescing, and user
  dashboards / `kube-state-metrics` configurations.

## Alternatives

1. **Rely solely on `spec.replicas: 0`:**
   Already possible on `LeaderWorkerSet` and all-non-external `DisaggregatedSet`
   roles, but erases the user's desired replica counts, does not work directly when
   `DisaggregatedSet` uses `scaling.mode: External` or `subRoles`, and conflicts
   with HPA.
2. **Pause via annotation (e.g., `leaderworkerset.sigs.k8s.io/suspend`):**
   Avoids an API schema change initially, but diverges from standard Kubernetes
   workload conventions (`Job.spec.suspend`, `JobSet.spec.suspend`) and lacks
   OpenAPI schema validation and declarative `kubectl` / SSA clarity.
