---
title: "Slices in DisaggregatedSet"
linkTitle: "Slices"
weight: 20
description: >
  Replicating multi-role serving topologies with DisaggregatedSet slices.
---

A **Slice** in DisaggregatedSet (introduced in [KEP-846](https://github.com/kubernetes-sigs/lws/tree/main/keps/846-disaggregatedset-slices)) represents a complete, self-contained replica of the entire multi-role serving topology (e.g., a full pair of `prefill` and `decode` roles).

Configured via the top-level `spec.slices` field, slices allow you to scale and duplicate an entire disaggregated inference architecture as a single declarative unit.

{{< ds-explorer kind="slices" >}}

---

## Why Use Slices?

### 1. Scaling Identical Topologies Without YAML Duplication
Running multiple identical copies of a multi-role serving setup previously required duplicating manifests or creating multiple `DisaggregatedSet` resources. With `spec.slices`, scaling from 1 to *N* identical copies is a single-line configuration change:

{{< include file="examples/disaggregatedset/slices/three-slices.yaml" lang="yaml" >}}

### 2. Accelerator Domain Confinement & Fault Isolation
Disaggregated inference architectures (such as vLLM or SGLang with KV-cache transfer) benefit when prefill and decode pods communicating with each other are confined to the same physical domain (e.g., an NVLink rack or high-bandwidth switch).
- Each slice provides a stable unit of identity that can be pinned or spread across physical topology domains.
- On NVIDIA Multi-Node NVLink (MNNVL) systems, LWS can also automatically provision and inject a shared per-slice DRA `ComputeDomain` across enrolled roles; see [Automatic ComputeDomain Management](../../accelerators/auto-compute-domain/).
- A failure or network disruption in one domain affects only that slice, while other slices continue serving traffic uninterrupted.

### 3. Independent Rolling Updates per Slice
Each slice operates as an independent rolling update domain:
- When a pod template or image is updated, the controller rolls out updates across slices independently.
- Each slice maintains a version-synchronized serving topology (e.g., prefill and decode are updated in lockstep within the slice).
- Transient version differences between separate slices during a rollout do not break intra-slice KV cache transfer.
- To limit how many slices roll out at once, set `spec.rolloutStrategy.maxConcurrentSlices`.

### 4. Zero-Downtime Scaling
Modifying `spec.slices` is treated strictly as a scale operation:
- **Scale-Up:** Adding a slice (e.g., increasing `slices` from 2 to 3) creates the new slice at the current active revision without restarting or modifying existing slices.
- **Scale-Down:** Reducing `slices` deletes the highest-indexed slice and gracefully terminates its child LeaderWorkerSets.

---

## Pacing Rollouts Across Slices

By default, a template update rolls all slices in parallel. Set `spec.rolloutStrategy.maxConcurrentSlices` to cap how many slices roll out at the same time:

```yaml
spec:
  slices: 4
  rolloutStrategy:
    maxConcurrentSlices: 2 # integer >= 1, or percentage "1%".."100%" of spec.slices
```

- **Values:** Accept an integer of at least `1`, or a percentage from `"1%"` to `"100%"`. Omit the field to roll all slices in parallel.
- **Percentage rounding:** The controller resolves percentages against `spec.slices` by rounding down with a minimum of `1`. For example, `"70%"` of 5 slices allows 3 concurrent slices, and `"10%"` of 5 allows 1.
- **Ordered admission:** The controller admits waiting slices in ascending slice index order while active rolling slices remain below the limit. Slices already in progress keep their slots.
- **Within-slice budgets:** Per-role `maxSurge`, `maxUnavailable`, and cross-role coordination operate unchanged inside each active slice.
- **Waiting slices:** Waiting slices stay on the old revision without target-revision LeaderWorkerSet or `ComputeDomain` objects until admission. Replica changes follow `spec.scalingPolicy`. `Immediate` scales the old revision in that direction, and `Deferred` holds the change until admission. When the new revision changes the `subRoles` layout of a role, the controller freezes that role on waiting slices until admission.
- **Dynamic changes:** Changing `maxConcurrentSlices` never starts a new rollout. Raising it admits more waiting slices immediately, and lowering it lets already-rolling slices finish without a pause. Adding new slices starts them directly on the target revision without consuming a rollout slot.
- **Composition with `canary`:** `spec.rolloutStrategy.canary` defines the target state for the current step, and `maxConcurrentSlices` caps how many slices move toward that state at once. In both `Groups` and `Slices` dimensions, a slice releases its slot once it settles at the canary hold, and set-wide `CanaryHeld` waits until all slices settle.

---

## Naming and Identification

Child resources belonging to a slice include the slice index in their name and labels:

### Resource Naming Format
`<DisaggregatedSet-name>-<slice-index>-<revision-hash>-<role-name>`

Example for `slices: 2`:
- `my-inference-0-7f9b8c21-prefill`
- `my-inference-0-7f9b8c21-decode`
- `my-inference-1-7f9b8c21-prefill`
- `my-inference-1-7f9b8c21-decode`

### Kubernetes Labels
Every child resource is labeled with:
- `disaggregatedset.x-k8s.io/name`: Name of the parent DisaggregatedSet
- `disaggregatedset.x-k8s.io/slice`: Slice index (`"0"`, `"1"`, ...)
- `disaggregatedset.x-k8s.io/role`: Role name (`"prefill"`, `"decode"`)
- `disaggregatedset.x-k8s.io/revision`: Revision hash of the resource

---

## Observing Slice Rollout Progress

`DisaggregatedSet.status` exposes three scalar fields for slice rollout progress:

- `status.targetRevision`: Revision hash computed from the desired templates.
- `status.updatedSlices`: Number of slices where every current role has a live target-revision `LeaderWorkerSet` and no active old revision remains.
- `status.updatingSlices`: Number of slices in mid-rollout.

Slices outside those two counts (`spec.slices - status.updatedSlices - status.updatingSlices`) wait on an earlier revision or await initial creation.
Replica readiness stays separate in `status.roleStatuses` and the `Available` condition.
During a settled `Slices` canary, selected slices retain `canary-stable` baseline workloads at zero replicas and count in `status.updatedSlices`.

Run `kubectl get disaggregatedset` (or `kubectl get dset`) to view slice progress:

```bash
kubectl get dset
# NAME           SLICES   UPDATED   UPDATING   AVAILABLE   AGE
# my-inference   4        2         1          False       10m

kubectl get dset -o wide
# NAME           SLICES   UPDATED   UPDATING   AVAILABLE   REVISION   AGE
# my-inference   4        2         1          False       7f9b8c21   10m
```

Combine `status.targetRevision` with the `disaggregatedset.x-k8s.io/slice` and `disaggregatedset.x-k8s.io/revision` labels on child `LeaderWorkerSet` objects to inspect one slice.
