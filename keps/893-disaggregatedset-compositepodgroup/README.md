# KEP-893: DisaggregatedSet Integration with CompositePodGroup

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [User Stories](#user-stories)
    - [Story 1: Admit a slice as a unit](#story-1-admit-a-slice-as-a-unit)
    - [Story 2: Per-role placement](#story-2-per-role-placement)
    - [Story 3: Roll out without deadlocking](#story-3-roll-out-without-deadlocking)
    - [Story 4: Per-role gang without CompositePodGroup](#story-4-per-role-gang-without-compositepodgroup)
  - [Scheduling Hierarchy](#scheduling-hierarchy)
  - [Who Owns What](#who-owns-what)
  - [One Root per Slice and Revision](#one-root-per-slice-and-revision)
  - [Without CompositePodGroup](#without-compositepodgroup)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [API](#api)
  - [Validation](#validation)
  - [Generated Objects](#generated-objects)
  - [Delegation to the Child LWS](#delegation-to-the-child-lws)
  - [Role and Slice Minimums](#role-and-slice-minimums)
  - [Rollouts](#rollouts)
  - [Interaction with Placement Policy](#interaction-with-placement-policy)
  - [Lifecycle and Garbage Collection](#lifecycle-and-garbage-collection)
  - [Observability](#observability)
  - [Feature Gate, Upgrade and Downgrade](#feature-gate-upgrade-and-downgrade)
  - [Example](#example)
  - [Open Questions](#open-questions)
  - [Test Plan](#test-plan)
    - [Prerequisite testing updates](#prerequisite-testing-updates)
    - [Unit Tests](#unit-tests)
    - [Integration Tests](#integration-tests)
    - [End-to-End Tests](#end-to-end-tests)
  - [Graduation Criteria](#graduation-criteria)
- [Implementation History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
<!-- /toc -->

## Summary

This KEP describes how [DisaggregatedSet][kep766] uses the upstream `CompositePodGroup` (CPG) API ([KEP-6012][kep6012]) so that each slice is gang-scheduled as one hierarchy: the slice, its roles, each replica of a role, and the leader and worker pods of that replica.

A DisaggregatedSet already owns one LeaderWorkerSet (LWS) per role, slice, and revision. [KEP-666][kep666] compiles a single LWS into a Workload and PodGroups, and leaves the slice level to a future DisaggregatedSet root controller. This KEP is that follow-up. It adds a `spec.scheduling` field to DisaggregatedSet, compiles it into one Workload per revision, creates the slice root CPGs, and delegates everything below the slice root to the child LWS through the [KEP-6089][kep6089] annotations. Each child LWS creates its own root CPG, which is the role level of the slice, plus its replica CPGs and leaves.

JobSet uses the same model for parent-owned Workloads ([JobSet KEP-969][jobset-kep969]). The parent compiles the Workload, and the child controller creates the runtime groups for its own pods.

The KEP targets Kubernetes 1.38 and later, where the `CompositePodGroup` API is Beta, `minGroupCount` is mutable, the Workload tree can be five levels deep, and the KEP-6089 controller building blocks are `v1`. Kubernetes 1.37 is not supported.

## Motivation

Today a disaggregated deployment gets per-role gang scheduling at best: each child LWS can set `spec.scheduling` and get one PodGroup per replica. Nothing ties the roles of a slice together, so the scheduler can admit prefill while decode waits for capacity, or the reverse. The GPUs held by the admitted role cannot serve anything until the other role lands.

That per-role path is still useful on its own and stays supported (see [Story 4](#story-4-per-role-gang-without-compositepodgroup)). What it cannot do is gang roles together, which is the gap this KEP fills.

A DisaggregatedSet-managed flat PodGroup cannot fix this. In KEP-666 delegated flat mode each child LWS creates its own groups from one template, so two LWS objects cannot join one PodGroup through the API this KEP would own, and one flat group per slice would also lose the per-replica gang and per-role topology that disaggregated serving needs. `CompositePodGroup` was built for this case. KEP-6012 lists "disaggregated serving under LeaderWorkerSet" as one of its user stories.

### Goals

1. Define the CPG hierarchy for one slice: slice root, one role CPG per role, one CPG per replica, and the leader and worker PodGroups.
2. Add an optional `spec.scheduling` field to DisaggregatedSet that compiles to that hierarchy. Users never write Workload or CPG objects by hand.
3. Keep DisaggregatedSet as the root controller that owns the Workload and slice roots, and delegate each role's subtree to its child LWS through the KEP-6089 annotations.
4. Keep the KEP-846 rule that changing `slices` never triggers a rollout, and make sure rollouts and External scaling cannot deadlock on a gang.

### Non-Goals

1. Weighted prefill-to-decode ratios. `minGroupCount` counts child groups and has no weights, so it cannot say "two prefill per decode".
2. Changing the slice or rollout model from [KEP-766][kep766], [KEP-846][kep846], or [KEP-1022][kep1022].
3. Bring-your-own Workload or CPG objects.
4. Defining the single-LWS `spec.scheduling` API. That belongs to KEP-666 and is reused here.
5. Any DisaggregatedSet scheduling support when the CPG API is not served. See [Without CompositePodGroup](#without-compositepodgroup).
6. Kubernetes 1.37.
7. Scheduler providers other than the upstream `kubernetes` provider.

## Proposal

When `spec.scheduling` is set, the DisaggregatedSet controller creates one Workload per revision and one slice root CPG per slice and revision. It then sets three annotations on each child LWS so the LWS builds its role subtree under the right slice root. When `spec.scheduling` is not set, nothing changes.

### User Stories

#### Story 1: Admit a slice as a unit

An operator runs vLLM with two prefill replicas and one decode replica per slice. They want the scheduler to admit a slice only when both roles fit in one zone, so a slice never holds prefill GPUs while decode is stuck Pending.

#### Story 2: Per-role placement

Prefill replicas need their workers inside one NVLink domain, and all prefill replicas of a slice should sit in the same block. Decode has looser needs. The operator wants to write those constraints once per role and have every slice pick them up.

#### Story 3: Roll out without deadlocking

The operator changes the pod template. The rollout planner from KEP-766 grows the new revision one replica at a time. The gang settings must let those first new replicas schedule, instead of waiting for a minimum the new revision has not reached yet.

#### Story 4: Per-role gang without CompositePodGroup

An operator does not need prefill and decode admitted together, often because the roles run on different accelerator types and scale independently. They want each multi-node replica gang-scheduled so a replica never holds a partial set of GPUs. They set `roles[].spec.scheduling`, and each child LWS creates its own Workload and PodGroups. This works today with no change from this KEP. See [Without CompositePodGroup](#without-compositepodgroup).

### Scheduling Hierarchy

One slice of one revision compiles to a four-level tree. Composite levels use `minGroupCount`, which counts child groups. Leaf PodGroups use `minCount`, which counts pods.

```text
CompositePodGroup  ds-0-rev1                     gang(minGroupCount=2)  topology=zone   # slice root, DisaggregatedSet
├── CompositePodGroup  <prefill LWS root>        gang(minGroupCount=2)  topology=block  # role, child LWS
│   ├── CompositePodGroup  <replica 0>           gang(minGroupCount=2)  topology=rack   # replica, child LWS
│   │   ├── PodGroup  <replica 0 leader>         gang(minCount=1)
│   │   └── PodGroup  <replica 0 workers>        gang(minCount=size-1)  topology=nvlink
│   └── CompositePodGroup  <replica 1>           ...
└── CompositePodGroup  <decode LWS root>         gang(minGroupCount=1)  topology=block
    └── CompositePodGroup  <replica 0>           ...
```

- The slice root has one child per role. Its `minGroupCount` is the number of roles that have at least one replica in this revision, so every running role must be admitted together.
- The role level is the child LWS's own root CPG from KEP-666 Phase 2. It has one child per replica, and its `minGroupCount` is the role minimum (see [Role and Slice Minimums](#role-and-slice-minimums)).
- A replica CPG and its leaves are the KEP-666 Phase 2 shape for one replica. The worker leaf template is always declared, because Workload templates cannot be added or removed once the Workload exists, but LWS only instantiates it when `size` is greater than 1, as in KEP-666 ([#1428][lws1428]).

The tree uses four of the five levels Kubernetes 1.38 allows ([kubernetes/kubernetes#144193][k8s144193]). The role CPG is the LWS root, so there is no extra level between a slice and its replicas, and one level is left for a parent above DisaggregatedSet or for a DisaggregatedSet-wide root (open question 7).

[Sub-roles][kep960] do not add a level. Sub-roles are routing pools inside one physical LWS per role, slice, and revision, so all of a role's replicas, across every sub-role, sit under the same role CPG.

### Who Owns What

Each object belongs to the controller that has the state it depends on:

| Object | Created and updated by | Why |
|---|---|---|
| Workload, one per revision | DisaggregatedSet | It compiles `spec.scheduling` and knows every role. |
| Slice root CPG, one per slice and revision | DisaggregatedSet | It knows which roles a slice has and when a role is at zero. |
| Role CPG (LWS root) | Child LWS | A role maps 1:1 to one LWS, which knows its own replica count. |
| Replica CPGs and leader/worker PodGroups | Child LWS | Same as KEP-666 Phase 2. |

JobSet KEP-969 splits it the same way in its delegated mode, and it is the CPG delegation direction WG Workload-Aware Scheduling agreed on. The parent compiles the Workload and creates the top of the tree. The child creates, syncs, and cleans up the groups for the pods it runs. DisaggregatedSet never has to follow a role's replica count, and each LWS subtree is managed by one controller.

### One Root per Slice and Revision

Each slice and revision gets its own root CPG. Slices share one configuration, not one object. This follows the direction agreed in [#894][api894] and keeps two DisaggregatedSet rules intact:

1. Changing `slices` adds or removes roots. It never edits an existing root, so it never triggers a rollout (KEP-846).
2. Each slice stays its own rollout and disruption domain. During a rollout the old and new revisions of a slice have separate roots, so the new revision's gang never depends on pods from the old one.

### Without CompositePodGroup

DisaggregatedSet's scheduling support needs the CPG API. If it is not served, an object that sets `spec.scheduling` is rejected. There is no DisaggregatedSet-owned Workload with flat PodGroups only:

- A cross-role gang needs prefill and decode pods in one group, and the KEP-666 delegated flat mode gives each child LWS its own groups. Supporting a shared flat group would need a new LWS linkage that the CPG path then replaces.
- One flat group for the whole slice would drop the per-replica gang and the per-role topology that the per-role path already gives.
- A second code path in the DisaggregatedSet controller and webhook would add complexity for a shape that cannot express the main use case.

Per-role gang scheduling keeps working without CPG and without any DisaggregatedSet code. `roles[].spec` embeds `LeaderWorkerSetSpec`, so `roles[].spec.scheduling` is copied to each child LWS as today. The child gets no delegation annotations, so it acts as its own root: it creates one Workload and its per-replica (or whole-LWS) PodGroups. Each role, slice, and revision gets per-replica gang scheduling on the `GenericWorkload` path. Once `spec.scheduling` is set, the two must not be mixed: the webhook rejects `roles[].spec.scheduling` on the same object (see [Validation](#validation)).

Because LWS passes a pre-set `pod.spec.schedulingGroup` through when its own `spec.scheduling` is unset, users can already point the prefill and decode LWS of a slice at one PodGroup they manage themselves. That is outside what LWS or DisaggregatedSet owns, has no per-replica gang or per-role topology, and is not an API of this KEP. The user docs can describe it as a workaround for clusters without CPG, with those caveats.

### Notes/Constraints/Caveats

- The upstream API caps each node of the template tree at 8 child templates. The slice root has one child template per role, so a DisaggregatedSet that sets `spec.scheduling` can have at most 8 roles, even though `spec.roles` allows 10. WG Workload-Aware Scheduling has offered to raise the cap in 1.39 if it limits this integration.
- kube-scheduler rejects a hierarchy whose groups have different priorities or preemption policies. Every role in a slice must therefore resolve to the same priority.
- kube-scheduler also rejects a `gang` parent with a `basic` child, and an `all` disruption parent with a `single` child. The webhook checks these combinations up front so users do not find out from a Pending pod.
- Upstream schedules sibling groups greedily. When a role minimum is lower than the role's replica count, an early replica can take capacity a later one needs. KEP-6012 accepts this because the common case requires every child. The default role minimum here follows that and requires every replica. For decode-heavy units, lowering the minimum on the larger role is the expected pattern, and the docs should show it next to this caveat.
- `startupPolicy: LeaderReady` cannot be combined with a gang that holds both leader and worker pods (KEP-666 non-goal), so roles using it are rejected when `spec.scheduling` is set.
- LWS-managed templates must not pre-set `pod.spec.schedulingGroup`, same as KEP-666.
- The `CompositePodGroup` feature gate is still off by default in Kubernetes 1.38 and must be enabled on the cluster.

### Risks and Mitigations

**Risk**: A gang that can never be satisfied leaves a slice Pending forever, and the rollout planner waits on it.

**Mitigation**: The minimums are derived from the replicas that actually exist in the revision (see [Role and Slice Minimums](#role-and-slice-minimums)), and the planner treats a slice root that reports `Unschedulable` the same way it treats scheduler-rejected pods today (see [Rollouts](#rollouts)).

**Risk**: The design depends on KEP-666 delegation changes that are not merged yet.

**Mitigation**: The changes are listed in [Delegation to the Child LWS](#delegation-to-the-child-lws) and are tracked in [#1428][lws1428]. They are the same contract JobSet implements for parent-owned Workloads, so LWS, JobSet, and Job follow one set of KEP-6089 rules.

**Risk**: An earlier attempt at this KEP (#920) was closed as premature.

**Mitigation**: The two conditions from that discussion, KEP-666 and the KEP-6012 Beta update, are now merged. This KEP stays provisional and gated.

## Design Details

### API

DisaggregatedSet gets one optional field. The slice root uses the KEP-6089 building blocks directly, and each role entry reuses the KEP-666 `LeaderWorkerSetScheduling` type, because the role level is the child LWS's root. A user who knows LWS scheduling already knows most of this.

```go
import schedulingv1 "k8s.io/api/scheduling/v1"

type DisaggregatedSetSpec struct {
    // ... existing fields ...

    // Scheduling configures workload-aware scheduling for every slice.
    // When set, roles[].spec.scheduling must not be set.
    // +optional
    Scheduling *DisaggregatedSetScheduling `json:"scheduling,omitempty"`
}

type DisaggregatedSetScheduling struct {
    // Slice root. minGroupCount is derived by the controller and must not be set.
    SchedulingPolicy      *schedulingv1.WorkloadCompositePodGroupSchedulingPolicy      `json:"schedulingPolicy,omitempty"`
    SchedulingConstraints *schedulingv1.WorkloadCompositePodGroupSchedulingConstraints `json:"schedulingConstraints,omitempty"`
    DisruptionMode        *schedulingv1.WorkloadCompositePodGroupDisruptionMode        `json:"disruptionMode,omitempty"`

    // Roles holds per-role settings. Each name must match an entry in spec.roles.
    // Roles without an entry get the defaults.
    // +listType=map
    // +listMapKey=name
    // +kubebuilder:validation:MaxItems=8
    // +optional
    Roles []DisaggregatedRoleScheduling `json:"roles,omitempty"`
}

type DisaggregatedRoleScheduling struct {
    // Name of the role in spec.roles.
    Name string `json:"name"`

    // Role level (the child LWS root) and the replica, leader and worker levels
    // below it. Same type and defaults as KEP-666. gang.minGroupCount on the
    // role level is the minimum number of complete replicas.
    leaderworkersetv1.LeaderWorkerSetScheduling `json:",inline"`
}
```

All settings live under `spec.scheduling`. This matches the root-only model that KEP-6089 recommends and that JobSet adopted, and avoids having two places to configure the same role. Role entries are keyed by name rather than selected with a `targetRoles` list, because each role maps to exactly one role CPG. A keyed list cannot target two roles from one entry or give one role two entries.

The building-block types are the `scheduling.k8s.io/v1` ones that KEP-6089 graduated in 1.38. KEP-666 currently embeds the 1.37 `v1alpha3` types. The two need to move together, which is part of the KEP-666 changes below.

`spec.scheduling` is part of the revision hash, except for role `minGroupCount` values. Changing topology, disruption, or policy therefore rolls out a new revision with a new Workload, which is how the controller deals with Workload templates being fixed in shape. Changing only a role minimum is applied in place (see [Role and Slice Minimums](#role-and-slice-minimums)).

### Validation

When `spec.scheduling` is set, the webhook rejects:

- `roles[].spec.scheduling` on any role.
- More than 8 roles.
- A `spec.scheduling.roles[].name` that does not match a role.
- An explicit `minGroupCount` on the slice root.
- A `gang` level with a `basic` level below it, or an `all` disruption level with a `single` level below it.
- Roles whose pod templates resolve to different `priorityClassName` values.
- Roles with `startupPolicy: LeaderReady`.
- A scheduler provider other than `kubernetes`.
- A slice root topology key that differs from `spec.placementPolicy.topology` (see [Interaction with Placement Policy](#interaction-with-placement-policy)).
- Any `spec.scheduling` when the served API does not include `CompositePodGroup`.

### Generated Objects

For each revision the controller creates one Workload, named `<ds>-<revision>` and owned by the DisaggregatedSet. Its template tree is fixed for the life of the revision:

```text
compositePodGroupTemplates:
  slice                       # slice root, instantiated by DisaggregatedSet
    <role>                    # LWS root template, one per role, at most 8
      <role>-replica          # KEP-666 replica template
        <role>-leader         # leaf
        <role>-worker         # leaf, always declared, instantiated only when size > 1
```

Template names are unique within the Workload, as the API requires. All slices of a revision share this Workload, because slices of a revision are identical (KEP-846). Every group in one slice's tree references the same Workload, which kube-scheduler also requires.

For each slice and revision the controller creates the slice root CPG `<ds>-<slice>-<revision>`, following the KEP-846 naming. The role CPG, replica CPGs, and leaves are created and named by the child LWS under KEP-666 rules. The child LWS is already named `<ds>-<slice>-<revision>-<role>`, so its root CPG carries the slice, revision, and role and never collides across slices or revisions.

### Delegation to the Child LWS

KEP-6089 hands work to a child controller through three annotations. The DisaggregatedSet controller sets all three on each child LWS:

- `scheduling.k8s.io/workload-name`: `<ds>-<revision>`.
- `scheduling.k8s.io/group-template-name`: `<role>`, the LWS root template.
- `scheduling.k8s.io/parent-compositepodgroup`: the slice root.

The child LWS creates its root CPG from the `<role>` template with its parent set to the slice root, then the replica CPGs and leader and worker leaves below it. It owns sync and cleanup for all of them. This is the contract JobSet uses in its delegated mode, with `group-template-name` on the LWS object instead of on each ReplicatedJob, because an LWS has a single pod-template pair.

This needs these KEP-666 changes, tracked in [#1428][lws1428], which should land with or before this KEP's alpha:

1. LWS finds the Workload from `scheduling.k8s.io/workload-name`, which KEP-6089 requires whenever `group-template-name` is set. It falls back to the owner walk only when the annotation is missing.
2. When `parent-compositepodgroup` is set, the LWS root sets `parentCompositePodGroupName` to it. #1428 already covers this.
3. The worker leaf rule #1428 adds for replica templates (declared, instantiated only when `size` is greater than 1) also applies to the replica template inside a delegated LWS root template.
4. In delegated mode LWS sets its root `minGroupCount` to the template value, capped at the number of replica CPGs that exist and never below 1. It patches the running CPG when either of those changes. Today delegated groups keep their old value when the parent's template changes ([#1162][lws1162]), while JobSet patches them.
5. LWS watches the parent's Workload. The DisaggregatedSet owns it, so `Owns()` does not enqueue the LWS. LWS adds a field index on `scheduling.k8s.io/workload-name` and a `Watches(&Workload{}, EnqueueRequestsFromMapFunc(...))` that looks it up, as JobSet does. This reuses the existing Workload informer, so there is no extra list or watch on the API server.
6. The embedded building blocks move to `scheduling.k8s.io/v1`.

The replica-template shape in #1428 (the parent owns the role CPG and LWS creates only replica CPGs) is not needed by this KEP. Whether #1428 keeps it for other parents is up to that PR.

The annotations are controller-to-controller linkage, not user settings, and the existing KEP-666 rules apply: they are immutable once set, and pods stay blocked until the Workload and the parent CPG exist.

### Role and Slice Minimums

`minGroupCount` is mutable on running CPGs and on Workload templates in Kubernetes 1.38 ([kubernetes/kubernetes#141023][k8s141023]).

- DisaggregatedSet sets the slice root's `minGroupCount` to the number of roles with at least one replica in this revision. When a role scales to 0, the count goes down before the LWS removes its last replica. When the role comes back, it goes up once the LWS has a replica again. If every role is at 0 there is nothing to schedule, and the root is left alone.
- The role template's `minGroupCount` defaults to the role's `replicas`, and a user can set a lower value. The child LWS stores `min(template value, replica CPGs that exist)`, never less than 1, so a role that is still growing can be admitted with the replicas it has.
- When raising a minimum, the owning controller creates the new child first and then raises the count. When lowering, it lowers the count first and then removes the child. A minimum is never above the number of children that exist.

These are in-place updates. They do not recreate the tree or trigger a rollout. When a role's `replicas` changes through External scaling ([`DisaggregatedSetRoleScaler`][kep849] or HPA) and the role minimum is defaulted, DisaggregatedSet patches the role template's `minGroupCount` on the Workload, and the child LWS applies it to the running role CPG. An explicit role minimum is used as given and only clamped. Sub-role pools that scale to 0 change the LWS replica count, so they go through the same clamp.

The Workload is shared by every slice of a revision, so one template value applies to all slices. KEP-849 only allows External scaling with `slices: 1` today. The clamp keeps each slice's role CPG valid when slices of a revision temporarily have different replica counts, for example during a rollout.

Leaf `minCount` never changes within a revision. `ComputeRevisionV1` hashes each role's `LeaderWorkerTemplate`, so a `size` change rolls out a new revision with a new Workload.

### Rollouts

The KEP-766 planner grows the new revision a replica at a time, can create a single bootstrap replica for a role, and already detects target pods that the scheduler keeps marking Unschedulable (`targetUnschedulableRoles`).

The slice root of a new revision starts at the full role count, so the new revision's roles are admitted together as in Story 1. For that to converge, the planner must create one replica of every role in the new revision before it waits on readiness. The bootstrap replica does that for a role that is missing. Role minimums are clamped to the replicas that exist, so the first replica of each role is enough.

A 2P/1D template change with the default `maxSurge: 0` and `maxUnavailable: 1` in one slice:

1. The planner creates one new prefill replica and one new decode replica. DisaggregatedSet creates the new revision's Workload and slice root with `minGroupCount: 2`. Each child LWS creates its role CPG with `minGroupCount: 1`. The two replicas are admitted together.
2. The planner adds the second prefill replica. The prefill LWS creates the replica CPG and then raises its role minimum to 2, or to the configured value if it is lower.
3. The old revision drains, and its tree is removed as described in [Lifecycle and Garbage Collection](#lifecycle-and-garbage-collection).

KEP-6012 says new members of an already scheduled hierarchy are scheduled without re-checking the gang, and that `CompositePodGroupInitiallyScheduled` never goes back to False. We expect a raised minimum to leave admitted groups alone and only affect groups still waiting. That needs confirming with WG Workload-Aware Scheduling and is open question 1. Whether the KEP-1022 planner creates a replica of every role before waiting is open question 3.

If a new revision's root reports `Unschedulable`, the planner handles it the way it handles scheduler-rejected target pods today, including the existing availability fallback.

### Interaction with Placement Policy

[KEP-848][kep848] already keeps a slice inside one topology domain, by injecting pod affinity on `spec.placementPolicy.topology`. A slice root topology constraint does the same through the scheduler. Using two different keys for the same intent could conflict, so when both are set the slice root topology key must equal `spec.placementPolicy.topology`. The pod affinity and anti-affinity from KEP-848, including `ExclusiveTopology`, keeps working as before. The CPG constraint does not replace it.

When prefill and decode use different accelerator types they usually live in different node pools, so a fine-grained slice root key may never be satisfiable. The docs should show a coarse slice root key, such as the network domain both roles share, with finer per-role keys.

### Lifecycle and Garbage Collection

The Workload and the slice root CPGs have the DisaggregatedSet as their controller owner. The role CPG, replica CPGs, and leaves are owned by the child LWS, as in KEP-666.

CPGs carry a deletion-protection finalizer that is only removed once no child group refers to them, so the hierarchy always goes away from the leaves up. When the controller removes a slice (`slices` scaled down) or a drained revision, it deletes the child LWS objects, which remove their own subtrees, and then the slice root. The Workload for a revision is deleted once no root of that revision is left. Deleting the DisaggregatedSet relies on ownerReferences and the same finalizers.

A child LWS never deletes or changes the Workload or the slice root.

### Observability

The Workload and every slice root carry the existing `disaggregatedset.x-k8s.io/{name,slice,role,revision}` labels. Child LWS objects and their pods already carry them, and the LWS root CPG gets the LWS labels, so `kubectl get compositepodgroups -l disaggregatedset.x-k8s.io/name=<ds>` shows the slice roots and the role subtrees.

The DisaggregatedSet gets a `WorkloadSchedulingCreated` condition, the same name KEP-666 uses for LWS. It is True once the Workload and every slice root exist and every child LWS reports its own `WorkloadSchedulingCreated`. The controller emits a Warning event when a slice root's `CompositePodGroupInitiallyScheduled` condition is False with reason `Unschedulable`, `SchedulerError`, or `Invalid`, and copies the message, so a stuck slice shows up on the DisaggregatedSet itself.

`CompositePodGroupInitiallyScheduled` only reports initial placement. Once True it stays True, even after a replica is recreated, so it is not a health signal. DisaggregatedSet readiness keeps coming from pod readiness, as today.

### Feature Gate, Upgrade and Downgrade

The feature needs the LWS `WorkloadAwareScheduling` gate, the separate default-off LWS gate KEP-666 plans for nested scheduling, and the Kubernetes `CompositePodGroup` gate. If the CPG API is not served, new objects that set `spec.scheduling` are rejected.

- Turning on `spec.scheduling` for an existing DisaggregatedSet rolls out a new revision. Old-revision LWS objects keep their own per-role Workloads from the pass-through path until they drain. KEP-666 forbids changing an LWS from flat to composite in place, and this never does, because the new revision uses new LWS objects.
- Removing `spec.scheduling` also rolls out a new revision, without CPGs.
- If the LWS gate is turned off, the controller stops creating CPGs for new revisions and leaves existing ones in place, so running pods are not disturbed.
- If the Kubernetes `CompositePodGroup` gate is turned off, existing CPGs stay in etcd and the control plane ignores them (KEP-6012).
- Downgrading LWS to a version without this field prunes `spec.scheduling` from the stored object on its next write. Existing CPGs are left behind until the DisaggregatedSet is deleted or a cleanup is run.

### Example

```yaml
apiVersion: disaggregatedset.x-k8s.io/v1
kind: DisaggregatedSet
metadata:
  name: serving
spec:
  slices: 2
  roles:
    - name: prefill
      spec:
        replicas: 2
        leaderWorkerTemplate:
          size: 4           # 1 leader + 3 workers
    - name: decode
      spec:
        replicas: 1
        leaderWorkerTemplate:
          size: 1           # leader only
  scheduling:
    schedulingPolicy: { gang: {} }
    schedulingConstraints: { topology: [{ key: topology.kubernetes.io/zone }] }
    disruptionMode: { single: {} }
    roles:
      - name: prefill
        schedulingPolicy: { gang: { minGroupCount: 2 } }
        schedulingConstraints: { topology: [{ key: topology.k8s.io/block }] }
        disruptionMode: { single: {} }
        replica:
          schedulingPolicy: { gang: {} }
          schedulingConstraints: { topology: [{ key: topology.k8s.io/rack }] }
          disruptionMode: { all: {} }
          worker:
            schedulingPolicy: { gang: {} }
            schedulingConstraints: { topology: [{ key: nvidia.com/nvlink-domain }] }
      - name: decode
        schedulingConstraints: { topology: [{ key: topology.k8s.io/block }] }
        # gang over every decode replica, KEP-666 replica defaults below
```

The controller compiles this to one Workload per revision. With revision hash `abc12345`:

```yaml
apiVersion: scheduling.k8s.io/v1beta1
kind: Workload
metadata:
  name: serving-abc12345
spec:
  controllerRef: { apiGroup: disaggregatedset.x-k8s.io, kind: DisaggregatedSet, name: serving }
  compositePodGroupTemplates:
    - name: slice
      schedulingPolicy: { gang: { minGroupCount: 2 } }
      schedulingConstraints: { topology: [{ key: topology.kubernetes.io/zone }] }
      disruptionMode: { single: {} }
      compositePodGroupTemplates:
        - name: prefill
          schedulingPolicy: { gang: { minGroupCount: 2 } }
          schedulingConstraints: { topology: [{ key: topology.k8s.io/block }] }
          disruptionMode: { single: {} }
          compositePodGroupTemplates:
            - name: prefill-replica
              schedulingPolicy: { gang: { minGroupCount: 2 } }
              schedulingConstraints: { topology: [{ key: topology.k8s.io/rack }] }
              disruptionMode: { all: {} }
              podGroupTemplates:
                - name: prefill-leader
                  schedulingPolicy: { gang: { minCount: 1 } }
                  disruptionMode: { all: {} }
                - name: prefill-worker
                  schedulingPolicy: { gang: { minCount: 3 } }
                  schedulingConstraints: { topology: [{ key: nvidia.com/nvlink-domain }] }
                  disruptionMode: { all: {} }
        - name: decode
          schedulingPolicy: { gang: { minGroupCount: 1 } }
          schedulingConstraints: { topology: [{ key: topology.k8s.io/block }] }
          compositePodGroupTemplates:
            - name: decode-replica
              # KEP-666 replica defaults. minGroupCount is 1 while size is 1.
              podGroupTemplates:
                - name: decode-leader
                - name: decode-worker   # declared, not instantiated while size is 1
```

At runtime, slice 0 has root `serving-0-abc12345`. The child LWS `serving-0-abc12345-prefill` creates its root CPG under it, plus two replica CPGs and their leaves, and carries:

```yaml
metadata:
  annotations:
    scheduling.k8s.io/workload-name: serving-abc12345
    scheduling.k8s.io/group-template-name: prefill
    scheduling.k8s.io/parent-compositepodgroup: serving-0-abc12345
```

Slice 1 has the same set with `1` in place of `0`.

### Open Questions

These need a maintainer and working-group decision before the KEP moves from provisional to implementable.

1. **Raising `minGroupCount` on a scheduled hierarchy.** The rollout steps assume a raised minimum does not touch groups that are already admitted. KEP-6012 only describes the effect of lowering it. To confirm with WG Workload-Aware Scheduling.
2. **Slice root disruption mode.** #894 proposed `single`, so a preemption can take one role of a slice and leave the other running and useless. `all` matches the "a slice serves only as a unit" goal, but the API then forces `all` on every level below, so losing one replica takes down the whole slice. This KEP keeps `single` as the default. The docs should recommend `all` for small, tightly coupled units such as 1P:1D, and say that it forces `all` on every level below.
3. **Rollout bootstrap.** The new revision's root starts at the full role count, which only converges if the KEP-1022 planner creates a replica of every role before it waits on readiness. To confirm against the planner, or change the planner to do so when `spec.scheduling` is set.
4. **Feature gate.** Ride the nested-scheduling gate KEP-666 plans, or add a DisaggregatedSet-specific one.
5. **Weighted ratios.** Out of scope here. Keep them for a DisaggregatedSet follow-up, as KEP-666 suggests.
6. **Placement of this KEP.** Standalone, or folded into KEP-766.
7. **A DisaggregatedSet-wide root.** With five levels available, a root above all slices could group slices. It would make changing `slices` edit an existing root and could join slices into one disruption domain, which this KEP avoids. Whether any use case needs it, for example a parent that admits a minimum number of slices together, is open.
8. **Shared delegation rules.** Should patching existing runtime objects, when a parent changes `minCount` or `minGroupCount`, be the common rule for Job, JobSet, and LWS (#1162)? JobSet KEP-969 asks the same question. To settle in WG Workload-Aware Scheduling.

Topology authoring for DisaggregatedSet ([#892][issue892]) is no longer open here: this KEP defines where constraints are written at each level, and #892 can build on these fields instead of adding a second place to write them.

### Test Plan

[ ] I/we understand the owners of the involved components may require updates to existing tests to make this code solid enough prior to committing the changes necessary to implement this enhancement.

#### Prerequisite testing updates

None. The KEP-666 changes listed in [Delegation to the Child LWS](#delegation-to-the-child-lws) need their own tests in LWS.

#### Unit Tests

- Compiling `spec.scheduling` into the Workload template tree, including defaults, the declared worker leaf when `size` is 1, and the role template minimum.
- Every webhook rule in [Validation](#validation).
- Slice root minimum for a role scaling to 0 and back.
- Revision hash: changing a role `minGroupCount` keeps the revision, changing anything else in `spec.scheduling` creates a new one.

#### Integration Tests

- A DisaggregatedSet with `spec.scheduling` produces one Workload per revision, one slice root per slice, and the three annotations on each child LWS.
- Each child LWS creates its root CPG under the slice root, and its replica CPGs and leaves below it.
- Changing `slices` adds or removes roots without touching existing ones.
- External scaling patches the role template minimum, and the child LWS updates its running root CPG.
- Deleting a slice or draining a revision removes the tree from the leaves up.
- Objects that set `spec.scheduling` are rejected when the gate is off or the CPG API is not served.

#### End-to-End Tests

With the CPG API enabled and kube-scheduler:

- A slice is admitted only when every role meets its minimum. A partial slice stays Pending and the DisaggregatedSet shows the event.
- A template rollout with `maxSurge: 0`, `maxUnavailable: 1` completes.
- Scaling `slices` up and down.
- An External scaler taking a role to 0 and back.

### Graduation Criteria

**Provisional to Implementable**

- The open questions are resolved.
- The KEP-666 changes in [Delegation to the Child LWS](#delegation-to-the-child-lws) are agreed.

**Alpha**

- Requires Kubernetes 1.38 or later with the `CompositePodGroup` feature gate enabled.
- Behind the nested-scheduling LWS gate, default off.
- Workload and slice root creation, delegation to child LWS, and the validation rules are implemented.
- Unit and integration tests above.

**Beta**

- End-to-end tests above.
- At least one release of alpha feedback with no open issues on rollout or scaling deadlocks.
- The LWS gate graduates only after the upstream Workload-Aware Scheduling APIs reach `v1` and every Kubernetes version LWS supports serves them.

## Implementation History

- 2026-10-23: Provisional KEP drafted from [#893][issue893], the Future DisaggregatedSet Integration section of [KEP-666][kep666], and the API proposal in [#894][api894].
- 2026-10-31: Revised after review. Targets the KEP-6012 Beta API, moves all settings under `spec.scheduling`, adds per-revision Workloads, the three KEP-6089 annotations, and the validation, lifecycle, and observability sections.
- 2026-12-17: Revised after review and the WG Workload-Aware Scheduling discussion on CPG delegation. Delegates the role CPG to the child LWS as its root, following the delegated mode in JobSet KEP-969. Requires Kubernetes 1.38 or later and drops the 1.37 behavior and any path without CPG. Declares the worker leaf at `size` 1 to match #1428, and starts a new revision's root at the full role count.

## Drawbacks

- It adds API surface on top of an upstream API that is Beta and off by default in Kubernetes 1.38.
- It needs Kubernetes 1.38 or later. Clusters on 1.37 only get per-role gang scheduling through `roles[].spec.scheduling`.
- The feature also needs changes to KEP-666 before it can be implemented.

## Alternatives

- **Flat Workload and PodGroups owned by DisaggregatedSet.** Rejected. Per-role gang scheduling already works through `roles[].spec.scheduling`, and flat groups cannot gang roles together. See [Without CompositePodGroup](#without-compositepodgroup).
- **DisaggregatedSet owns the role CPG, and the child LWS creates only replica CPGs from a replica template.** It saves a level, which mattered under the 1.37 depth limit of 4. Rejected because one LWS's subtree would be split across two controllers, DisaggregatedSet would have to track each role's replica count to keep the role minimum right, and KEP-666 would need a second delegated template shape. When the role CPG is the LWS root, no level is lost anyway.
- **Settings inside each role's LWS template (`roles[].spec.scheduling`) plus a slice block.** Rejected for the same reasons JobSet rejected KEP-6089 Option B: settings are split across two places, and the parent's API gets tied to the child's schema.
- **`rolePolicies` with a `targetRoles` selector**, as sketched in #894. A selector can match two roles or none, while the tree has exactly one role CPG per role. A list keyed by role name avoids both.
- **One root CPG shared by all slices.** Changing `slices` would change the root's child count and break the KEP-846 rule that it never triggers a rollout. It would also make all slices one disruption domain. See open question 7.
- **One Workload per DisaggregatedSet.** Workload templates cannot be added or removed after creation, so adding a role or changing topology would be impossible without replacing it. One Workload per revision fits the existing rollout model.

[kep666]: https://github.com/kubernetes-sigs/lws/tree/main/keps/666-gang-scheduling-in-lws
[kep766]: https://github.com/kubernetes-sigs/lws/tree/main/keps/766-DisaggregatedSet
[kep846]: https://github.com/kubernetes-sigs/lws/tree/main/keps/846-disaggregatedset-slices
[kep848]: https://github.com/kubernetes-sigs/lws/tree/main/keps/848-disaggregatedset-placement-policy
[kep849]: https://github.com/kubernetes-sigs/lws/tree/main/keps/849-DisaggregatedSet-HPA
[kep960]: https://github.com/kubernetes-sigs/lws/tree/main/keps/960-DisaggregatedSet-subroles
[kep1022]: https://github.com/kubernetes-sigs/lws/tree/main/keps/1022-DisaggregatedSet-Scaling-During-Rollout
[kep6012]: https://github.com/kubernetes/enhancements/tree/master/keps/sig-scheduling/6012-composite-podgroup-api
[kep6089]: https://github.com/kubernetes/enhancements/tree/master/keps/sig-scheduling/6089-was-controller-apis
[jobset-kep969]: https://github.com/kubernetes-sigs/jobset/pull/1367
[lws1428]: https://github.com/kubernetes-sigs/lws/pull/1428
[lws1162]: https://github.com/kubernetes-sigs/lws/pull/1162
[k8s141023]: https://github.com/kubernetes/kubernetes/pull/141023
[k8s144193]: https://github.com/kubernetes/kubernetes/pull/144193
[issue893]: https://github.com/kubernetes-sigs/lws/issues/893
[issue892]: https://github.com/kubernetes-sigs/lws/issues/892
[api894]: https://github.com/kubernetes-sigs/lws/issues/894#issuecomment-5244163695
