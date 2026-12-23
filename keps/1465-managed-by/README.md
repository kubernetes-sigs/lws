# KEP-1465: ManagedBy for LeaderWorkerSet

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [User Stories](#user-stories)
    - [Story 1: Dispatching a LeaderWorkerSet with MultiKueue](#story-1-dispatching-a-leaderworkerset-with-multikueue)
    - [Story 2: A custom controller for LeaderWorkerSet](#story-2-a-custom-controller-for-leaderworkerset)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [API](#api)
  - [Validation](#validation)
  - [Controller Behavior](#controller-behavior)
  - [Interaction With DisaggregatedSet](#interaction-with-disaggregatedset)
  - [Upgrade and Downgrade](#upgrade-and-downgrade)
  - [Test Plan](#test-plan)
      - [Prerequisite testing updates](#prerequisite-testing-updates)
      - [Unit tests](#unit-tests)
      - [Integration tests](#integration-tests)
      - [e2e tests](#e2e-tests)
  - [Graduation Criteria](#graduation-criteria)
- [Implementation History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
  - [Alternative 1: Keep pausing pods with scheduling gates](#alternative-1-keep-pausing-pods-with-scheduling-gates)
  - [Alternative 2: An annotation instead of a field](#alternative-2-an-annotation-instead-of-a-field)
  - [Alternative 3: A mutable field](#alternative-3-a-mutable-field)
<!-- /toc -->

## Summary

Add an optional, immutable `spec.managedBy` field to LeaderWorkerSet. When it
names a controller other than the built-in one, the LeaderWorkerSet controller
skips the object entirely: it creates no StatefulSets, Deployments, Services or
pods for it and never writes its status. This is the same contract that
`batch/v1` Job ([KEP-4368]), JobSet and RayJob already offer, and it lets a
multi-cluster dispatcher such as MultiKueue keep a LeaderWorkerSet on a manager
(hub) cluster while the workload runs on a worker (spoke) cluster.

## Motivation

Services such as Deployment, StatefulSet, LeaderWorkerSet and DisaggregatedSet
are dispatched today by letting their controller run on the manager cluster and
holding the pods back with scheduling gates. The manager cluster still creates
every StatefulSet, Service and pod, only to keep them gated. That costs API
server and etcd capacity, pollutes the manager cluster with objects nobody runs,
and couples the manager cluster to the pod templates (for example, admission
webhooks and resource quota on the manager cluster see pods that never run
there).

Batch workloads solved this with `managedBy`: the built-in controller ignores an
object owned by another controller, and the dispatcher mirrors the object to a
worker cluster and copies its status back. LeaderWorkerSet has the same needs
and the same shape of solution.

### Goals

- Let users and dispatchers mark a LeaderWorkerSet as managed by a controller
  other than the built-in LeaderWorkerSet controller.
- Make the built-in controller skip such objects entirely, so the manager
  cluster holds only the LeaderWorkerSet object.
- Leave status ownership to the managing controller, so it can copy the status
  from the worker cluster.
- Keep the semantics aligned with `batch/v1` Job and JobSet, so dispatchers can
  share code paths.

### Non-Goals

- Implementing the MultiKueue integration for LeaderWorkerSet. That lives in
  Kueue.
- `managedBy` for DisaggregatedSet. It is tracked in
  [#1466](https://github.com/kubernetes-sigs/lws/issues/1466) and follows this
  KEP.
- Handing a running LeaderWorkerSet over between controllers. The field is
  immutable.

## Proposal

### User Stories

#### Story 1: Dispatching a LeaderWorkerSet with MultiKueue

As a platform operator, I run Kueue with MultiKueue. A user creates a
LeaderWorkerSet on the manager cluster. The Kueue webhook sets
`spec.managedBy: kueue.x-k8s.io/multikueue`. The LeaderWorkerSet controller on
the manager cluster ignores it. Once the workload is admitted, MultiKueue
creates a copy without `managedBy` on the selected worker cluster, where the
LeaderWorkerSet controller runs it, and MultiKueue copies the status back to
the manager cluster object.

#### Story 2: A custom controller for LeaderWorkerSet

As a developer, I want to test an alternative implementation of the
LeaderWorkerSet API without uninstalling the built-in controller. I set
`spec.managedBy: example.com/my-lws-controller` on my objects, and the built-in
controller leaves them alone.

### Notes/Constraints/Caveats

- The managing controller is responsible for everything the built-in controller
  would otherwise do for the object, including status. A LeaderWorkerSet whose
  managing controller is not running makes no progress, by design.
- The scale subresource keeps working, so an HPA or a user can still change
  `spec.replicas` on the manager cluster. Propagating that change is up to the
  managing controller.

### Risks and Mitigations

- **A typo in the value silently orphans the object.** The value must be a
  domain-prefixed path, which rejects most accidental values. Beyond that, this
  is the same tradeoff Job and JobSet accept.
- **A user removes the field to take the object back.** The field is immutable,
  so the built-in controller never adopts an object halfway through another
  controller's lifecycle.

## Design Details

### API

```go
// LeaderWorkerSetControllerName is the reserved value for the managedBy field
// for the built-in LeaderWorkerSet controller.
const LeaderWorkerSetControllerName = "leaderworkerset.sigs.k8s.io/lws-controller"

type LeaderWorkerSetSpec struct {
	...
	// managedBy is used to indicate the controller or entity that manages a
	// LeaderWorkerSet. The built-in LeaderWorkerSet controller reconciles
	// LeaderWorkerSets which don't have this field at all or the field value
	// is the reserved string `leaderworkerset.sigs.k8s.io/lws-controller`,
	// but skips reconciling LeaderWorkerSets with a custom value for this
	// field. A skipped LeaderWorkerSet gets no StatefulSets, Deployments,
	// Services or pods, and its status is left to the managing controller.
	//
	// The value must be a valid domain-prefixed path (e.g. acme.io/foo) -
	// all characters before the first "/" must be a valid subdomain as defined
	// by RFC 1123. All characters trailing the first "/" must be valid HTTP Path
	// characters as defined by RFC 3986. The value cannot exceed 63 characters.
	// This field is immutable.
	// +optional
	ManagedBy *string `json:"managedBy,omitempty"`
}
```

The field is not defaulted. Leaving it unset and setting it to the reserved
value are equivalent.

### Validation

The LeaderWorkerSet validating webhook:

- on create and update, rejects a value that is not a domain-prefixed path
  (`k8s.io/apimachinery/pkg/util/validation.IsDomainPrefixedPath`) or that is
  longer than 63 characters;
- on update, rejects any change to the field, including setting it on an
  existing object and removing it.

These are the rules of `batch/v1` Job and JobSet.

### Controller Behavior

The LeaderWorkerSet reconciler checks the field right after reading the object.
When `spec.managedBy` is set to a value other than
`leaderworkerset.sigs.k8s.io/lws-controller`, it returns without:

- creating the ControllerRevision, the leader StatefulSet or Deployment, the
  headless Service or any other child;
- writing status or conditions;
- recording metric series for the object.

This applies to both group identities, and to objects being deleted: an
externally managed LeaderWorkerSet never got children from the built-in
controller, so there is nothing for it to clean up.

The pod reconciler and the pod webhook act only on pods created from the leader
StatefulSet or Deployment, which the built-in controller never creates for an
externally managed LeaderWorkerSet, so they need no change.

### Interaction With DisaggregatedSet

The DisaggregatedSet controller creates its child LeaderWorkerSets without
`managedBy`, so they keep being reconciled by the built-in controller.
`managedBy` on the DisaggregatedSet itself is tracked in
[#1466](https://github.com/kubernetes-sigs/lws/issues/1466).

### Upgrade and Downgrade

Objects without the field behave exactly as before. On downgrade to a release
without the field, the API server prunes it and the older controller starts
reconciling the object, as for Job before KEP-4368. Users should drain
externally managed LeaderWorkerSets before downgrading.

### Test Plan

[x] I/we understand the owners of the involved components may require updates
to existing tests to make this code solid enough prior to committing the
changes necessary to implement this enhancement.

##### Prerequisite testing updates

None.

##### Unit tests

- `pkg/webhooks`: format and length validation on create, immutability on
  update.
- `pkg/controllers`: reconciling an externally managed LeaderWorkerSet, in both
  group identities, creates no StatefulSets, Deployments or ControllerRevisions
  and writes no status; the reserved value and an unset field are reconciled as
  usual.

##### Integration tests

- An externally managed LeaderWorkerSet gets no children and no status
  conditions.
- Changing `spec.managedBy` is rejected by the webhook.

##### e2e tests

Not needed beyond integration coverage; the MultiKueue end-to-end flow is
covered in Kueue.

### Graduation Criteria

The field ships as part of the v1 API, with no feature gate, matching JobSet.

## Implementation History

- 2026-12-15: KEP and implementation proposed.

## Drawbacks

A LeaderWorkerSet can now sit on a cluster without any controller acting on it.
That is the point of the feature, but it can confuse users who set the field by
mistake.

## Alternatives

### Alternative 1: Keep pausing pods with scheduling gates

This works today, but the manager cluster still creates every StatefulSet,
Service and pod, which is the cost this KEP removes.

### Alternative 2: An annotation instead of a field

An annotation would avoid an API change, but it is harder to validate, and Job,
JobSet and RayJob all use a `spec.managedBy` field. Dispatchers already handle
that shape.

### Alternative 3: A mutable field

A mutable field would let a controller hand an object over mid-lifecycle, but
neither side could tell which children and status belong to which controller.
Job and JobSet made the field immutable for the same reason.

[KEP-4368]: https://github.com/kubernetes/enhancements/tree/master/keps/sig-apps/4368-support-managed-by-for-batch-jobs
