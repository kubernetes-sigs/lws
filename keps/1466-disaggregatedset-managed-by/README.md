# KEP-1466: ManagedBy for DisaggregatedSet

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [User Stories](#user-stories)
    - [Story 1: Dispatching a disaggregated inference service with MultiKueue](#story-1-dispatching-a-disaggregated-inference-service-with-multikueue)
    - [Story 2: A custom controller for DisaggregatedSet](#story-2-a-custom-controller-for-disaggregatedset)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [API](#api)
  - [Validation](#validation)
  - [Controller Behavior](#controller-behavior)
  - [Interaction With Child LeaderWorkerSets](#interaction-with-child-leaderworkersets)
  - [Interaction With Per-Role Autoscaling](#interaction-with-per-role-autoscaling)
  - [Upgrade and Downgrade](#upgrade-and-downgrade)
  - [Test Plan](#test-plan)
    - [Unit tests](#unit-tests)
    - [Integration tests](#integration-tests)
    - [e2e tests](#e2e-tests)
  - [Graduation Criteria](#graduation-criteria)
- [Implementation History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
  - [Alternative 1: Keep pausing pods with scheduling gates](#alternative-1-keep-pausing-pods-with-scheduling-gates)
  - [Alternative 2: Rely on managedBy of the child LeaderWorkerSets](#alternative-2-rely-on-managedby-of-the-child-leaderworkersets)
  - [Alternative 3: A mutable field](#alternative-3-a-mutable-field)
<!-- /toc -->

## Summary

Add an optional, immutable `spec.managedBy` field to DisaggregatedSet. When it
names a controller other than the built-in one, the DisaggregatedSet controller
skips the object entirely: it creates no LeaderWorkerSets, Services,
DisaggregatedSetRoleScalers or ComputeDomains for it, records no revision, and
never writes its status. This is the same contract as `batch/v1` Job
([KEP-4368]), JobSet and the LeaderWorkerSet field proposed in
[#1465](https://github.com/kubernetes-sigs/lws/issues/1465). It lets a
multi-cluster dispatcher such as MultiKueue keep a DisaggregatedSet on a
manager (hub) cluster while the prefill and decode roles run on a worker
(spoke) cluster.

## Motivation

A DisaggregatedSet fans out into one LeaderWorkerSet per role and slice, plus
Services, role scalers and optional ComputeDomains. Dispatching it today means
letting the DisaggregatedSet controller run on the manager cluster and holding
the resulting pods back with scheduling gates. The manager cluster then
creates every child LeaderWorkerSet, StatefulSet, Service and pod only to keep
them gated, which costs API server and etcd capacity, couples the manager
cluster to the pod templates and accelerator setup of every role, and makes
rollouts and canaries progress on a cluster where nothing runs.

With `managedBy`, the dispatcher owns the object on the manager cluster,
mirrors it without the field to the selected worker cluster, where the
built-in controller runs it as usual, and copies the status back.

### Goals

- Let users and dispatchers mark a DisaggregatedSet as managed by a controller
  other than the built-in DisaggregatedSet controller.
- Make the built-in controller skip such objects entirely, so the manager
  cluster holds only the DisaggregatedSet object.
- Leave status ownership, including rollout and canary progress, to the
  managing controller.
- Keep the semantics identical to LeaderWorkerSet `managedBy` and `batch/v1`
  Job, so dispatchers can share code paths.

### Non-Goals

- Implementing the MultiKueue integration for DisaggregatedSet. That lives in
  Kueue.
- `managedBy` for LeaderWorkerSet. It is covered by
  [#1465](https://github.com/kubernetes-sigs/lws/issues/1465).
- Handing a running DisaggregatedSet over between controllers. The field is
  immutable.
- Managing individual roles or slices with different controllers. The field
  applies to the whole DisaggregatedSet.

## Proposal

### User Stories

#### Story 1: Dispatching a disaggregated inference service with MultiKueue

As a platform operator, I run Kueue with MultiKueue across several GPU
clusters. A user creates a DisaggregatedSet with prefill and decode roles on
the manager cluster. The Kueue webhook sets
`spec.managedBy: kueue.x-k8s.io/multikueue`. The DisaggregatedSet controller on
the manager cluster ignores it, so no LeaderWorkerSets or gated pods appear
there. Once the workload is admitted, MultiKueue creates a copy without
`managedBy` on the selected worker cluster, where the DisaggregatedSet
controller creates the role LeaderWorkerSets and runs the rollout, and
MultiKueue copies the status back to the manager cluster object.

#### Story 2: A custom controller for DisaggregatedSet

As a developer, I want to try an alternative rollout strategy for the
DisaggregatedSet API without uninstalling the built-in controller. I set
`spec.managedBy: example.com/my-ds-controller` on my objects, and the built-in
controller leaves them alone.

### Notes/Constraints/Caveats

- The managing controller is responsible for everything the built-in
  controller would otherwise do for the object, including status. A
  DisaggregatedSet whose managing controller is not running makes no progress,
  by design.
- Changes to `spec.roles`, canary settings or slices on the manager cluster
  are not acted on by the built-in controller. Propagating them is up to the
  managing controller.

### Risks and Mitigations

- **A typo in the value silently orphans the object.** The value must be a
  domain-prefixed path, which rejects most accidental values. Beyond that, this
  is the same tradeoff Job, JobSet and LeaderWorkerSet accept.
- **A user removes the field to take the object back.** The field is immutable,
  so the built-in controller never adopts an object halfway through another
  controller's rollout.

## Design Details

### API

```go
// DisaggregatedSetControllerName is the reserved value for the managedBy field
// for the built-in DisaggregatedSet controller.
const DisaggregatedSetControllerName = "disaggregatedset.sigs.k8s.io/disaggregatedset-controller"

type DisaggregatedSetSpec struct {
	...
	// managedBy is used to indicate the controller or entity that manages a
	// DisaggregatedSet. The built-in DisaggregatedSet controller reconciles
	// DisaggregatedSets which don't have this field at all or the field value
	// is the reserved string `disaggregatedset.sigs.k8s.io/disaggregatedset-controller`,
	// but skips reconciling DisaggregatedSets with a custom value for this
	// field. A skipped DisaggregatedSet gets no LeaderWorkerSets, Services,
	// DisaggregatedSetRoleScalers or ComputeDomains, and its status is left to
	// the managing controller.
	// ...
	// This field is immutable.
	// +optional
	ManagedBy *string `json:"managedBy,omitempty"`
}
```

The field is not defaulted. Leaving it unset and setting it to the reserved
value are equivalent. The reserved value follows the naming of the
LeaderWorkerSet one, `leaderworkerset.sigs.k8s.io/lws-controller`.

### Validation

The DisaggregatedSet validating webhook:

- on create and update, rejects a value that is not a domain-prefixed path
  (`k8s.io/apimachinery/pkg/util/validation.IsDomainPrefixedPath`) or that is
  longer than 63 characters;
- on update, rejects any change to the field, including setting it on an
  existing object and removing it.

These are the rules of `batch/v1` Job, JobSet and LeaderWorkerSet.

### Controller Behavior

The DisaggregatedSet reconciler checks the field right after reading the
object. When `spec.managedBy` is set to a value other than the reserved one,
it returns without:

- writing the revision marker or creating any child LeaderWorkerSet, Service,
  DisaggregatedSetRoleScaler or ComputeDomain;
- advancing rollouts, canaries or slices;
- writing status or conditions.

When the object is not found, the reconciler still clears its per-object
caches, as today. An externally managed DisaggregatedSet never got children
from the built-in controller, so deletion needs no extra cleanup.

### Interaction With Child LeaderWorkerSets

The built-in controller creates the role LeaderWorkerSets without `managedBy`,
so on the worker cluster they keep being reconciled by the built-in
LeaderWorkerSet controller.

`roles[].spec` embeds a LeaderWorkerSetSpec. Once LeaderWorkerSet gets its own
`managedBy` field (#1465), a value set there would be copied to a child
LeaderWorkerSet and orphan it. The DisaggregatedSet webhook will reject
`roles[].spec.managedBy`, so the whole DisaggregatedSet is managed by a single
controller. That check is added together with, or right after, the
LeaderWorkerSet field.

### Interaction With Per-Role Autoscaling

The DisaggregatedSetRoleScalers from [KEP-849](../849-DisaggregatedSet-HPA)
are children of the DisaggregatedSet, so an externally managed object has
none on the manager cluster. An HPA or KEDA object for a role belongs on the
cluster that runs the role, next to the scaler the built-in controller creates
there.

### Upgrade and Downgrade

Objects without the field behave exactly as before. On downgrade to a release
without the field, the API server prunes it and the older controller starts
reconciling the object, as for Job before KEP-4368. Users should drain
externally managed DisaggregatedSets before downgrading.

### Test Plan

[x] I/we understand the owners of the involved components may require updates
to existing tests to make this code solid enough prior to committing the
changes necessary to implement this enhancement.

#### Unit tests

- `pkg/webhooks/disaggregatedset`: format and length validation on create
  (unset, reserved, external, empty, not domain-prefixed, invalid domain, 63
  and 64 characters), immutability on update.
- `pkg/controllers/disaggregatedset`: reconciling an externally managed
  DisaggregatedSet with several slices creates no LeaderWorkerSets, role
  scalers or revision marker and writes no status; the reserved value is
  reconciled as usual.

#### Integration tests

- An externally managed DisaggregatedSet gets no children and no status
  conditions.
- Changing `spec.managedBy` is rejected by the webhook.

#### e2e tests

Not needed beyond integration coverage; the MultiKueue end-to-end flow is
covered in Kueue.

### Graduation Criteria

The field ships as part of the v1 API, with no feature gate, matching
LeaderWorkerSet and JobSet.

## Implementation History

- 2026-12-15: implementation proposed in
  [#1468](https://github.com/kubernetes-sigs/lws/pull/1468).
- 2026-12-16: KEP added.

## Drawbacks

A DisaggregatedSet can now sit on a cluster without any controller acting on
it. That is the point of the feature, but it can confuse users who set the
field by mistake.

## Alternatives

### Alternative 1: Keep pausing pods with scheduling gates

This works today, but the manager cluster still creates every role
LeaderWorkerSet, StatefulSet, Service and pod, which is the cost this KEP
removes.

### Alternative 2: Rely on managedBy of the child LeaderWorkerSets

A dispatcher could let the DisaggregatedSet controller run on the manager
cluster and set `managedBy` on each child LeaderWorkerSet. The manager cluster
would still run rollouts, canaries and role scalers against LeaderWorkerSets
that never report real progress, and the dispatcher would have to split one
workload into several. Dispatching the DisaggregatedSet as a whole keeps one
admission unit and one source of status.

### Alternative 3: A mutable field

A mutable field would let a controller hand an object over mid-rollout, but
neither side could tell which children, revisions and status belong to which
controller. Job, JobSet and LeaderWorkerSet made the field immutable for the
same reason.

[KEP-4368]: https://github.com/kubernetes/enhancements/tree/master/keps/sig-apps/4368-support-managed-by-for-batch-jobs
