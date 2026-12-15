---
title: "Volume Claim Templates Support"
linkTitle: "Volume Claim Templates"
weight: 50
description: >
  Configuring persistent storage for leader and worker pods using volumeClaimTemplates.
---

LeaderWorkerSet supports the use of `volumeClaimTemplates` for provisioning dedicated PersistentVolumeClaims (PVCs) for leader and worker pods within each replica.

## Defining `volumeClaimTemplates`

You can declare a list of `volumeClaimTemplates` inside `.spec.leaderWorkerTemplate`. These templates are used to dynamically provision persistent storage across all pods in the LWS replicas.

Containers in `leaderTemplate` and `workerTemplate` can then reference the claim templates by name in their `volumeMounts`:

{{< include file="examples/leaderworkerset/volume-claim-templates/volume-claim-templates.yaml" lang="yaml" >}}

## How It Works

1. **Independent PVC Provisioning:**
   Each pod created by LWS (both leader and workers) receives its own dedicated PVC instantiated from the template.
2. **Lifecycle Management:**
   PVCs created via `volumeClaimTemplates` follow standard Kubernetes volume lifecycle rules and are preserved across individual container restarts.
3. **Common Use Cases:**
   - **Local Model Weights Caching:** Caching large model weights, checkpoints, or tokenizer assets on high-performance block storage (e.g. SSDs) attached to each pod.
   - **Scratch Space:** Providing scratch space for distributed tensor serialization or intermediate KV cache storage.

## Copied Fields and Upgrades

LWS copies each claim template's `name`, `labels`, `annotations`, `accessModes`, `storageClassName`, `volumeMode`, `resources`, `selector`, `dataSource`, `dataSourceRef` and `volumeAttributesClassName` to the leader and worker StatefulSets. Like on a StatefulSet, these fields cannot be changed on an existing LeaderWorkerSet.

Earlier releases copied only `name`, `accessModes`, `storageClassName`, `volumeMode` and `resources`. `volumeClaimTemplates` are immutable on a StatefulSet, so a leader StatefulSet created by an earlier release keeps those templates for its whole life, while worker StatefulSets created after the upgrade (a new group, or a recreated one) get every field. Within one group, leader PVCs can then lack the labels, annotations, `selector`, `dataSource`, `dataSourceRef` or `volumeAttributesClassName` that worker PVCs carry.

Recreating the LeaderWorkerSet refreshes the StatefulSet templates, but it does not refresh existing claims: PVCs from `volumeClaimTemplates` are retained by default, and a recreated LeaderWorkerSet with the same name reuses them as they are, without restoring them from the newly copied data source. To get fresh claims, create the LeaderWorkerSet under a new name, or back up the data and replace the PVCs yourself. Deleting a PVC can delete its storage, depending on the reclaim policy of its PersistentVolume.

When a claim template sets both `dataSource` and `dataSourceRef`, they must point at the same object, as on a PersistentVolumeClaim; the LeaderWorkerSet is rejected on create otherwise.
