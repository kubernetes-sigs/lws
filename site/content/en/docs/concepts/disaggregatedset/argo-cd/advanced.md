---
title: "Manual Actions and External Automation"
linkTitle: "Optional Integrations"
weight: 10
description: >
  Promote outside Git without letting Argo CD overwrite the canary percentage.
---

The [main guide](_index.md) uses Git-owned promotion. These options are only needed when a person or another tool changes the live percentage.

{{% alert title="Choose one owner for promotion" color="warning" %}}
Manual actions change the live DisaggregatedSet, **not Git**. If Git says 25 after a live promotion to 50, sync or self-heal tries to restore 25 and LWS rejects the decrease. Configure the ownership handoff below before promoting outside Git; do not let multiple tools compete over the percentage.
{{% /alert %}}

## Preserve an externally owned percentage

1. Let Git sync the new templates and their initial percentage hold.
2. Add the following to the Argo CD Application, replacing the resource name and namespace.
3. Only then let manual actions or the external controller advance the percentage.

```yaml
metadata:
  annotations:
    argocd.argoproj.io/compare-options: ServerSideDiff=false
spec:
  syncPolicy:
    syncOptions:
      - ServerSideApply=true
      - RespectIgnoreDifferences=true
  ignoreDifferences:
    - group: disaggregatedset.x-k8s.io
      kind: DisaggregatedSet
      name: canary
      namespace: inference
      jsonPointers:
        - /spec/rolloutStrategy/canary/percent
```

`RespectIgnoreDifferences` preserves the live percentage during sync, not just during comparison. Ignore only that field; keep templates and role layout fixed during the automated sequence unless your integration handles concurrent changes. This is not a lock.

**Keep `ServerSideDiff=false`, even if server-side diff is enabled globally.** Otherwise Argo CD dry-runs Git's older percentage before ignoring it. LWS rejects the decrease and Argo CD reports a comparison error. Actual sync still uses server-side apply. This configuration passed the [live version checks](validation.md).

Do not use this ignore rule for Git-owned promotion: Git must be able to apply each percentage change. Enabling it before the initial hold can also prevent Git from establishing that hold on an existing resource.

## Add manual promotion actions

Save this merge patch as `argocd-canary-actions.yaml`. It adds **Set Canary Percentage** and **Promote All Roles** to the resource menu:

```yaml
data:
  resource.customizations.actions.disaggregatedset.x-k8s.io_DisaggregatedSet: |
    discovery.lua: |
      local roles = obj.spec and obj.spec.roles or {}
      local strategy = obj.spec and obj.spec.rolloutStrategy
      local percent = strategy and strategy.canary and strategy.canary.percent
      return {
          ["promote-full"] = {
              ["disabled"] = #roles == 0 or percent == nil or percent == 100,
              ["displayName"] = "Promote All Roles",
          },
          ["set-canary-percent"] = {
              ["disabled"] = #roles == 0,
              ["displayName"] = "Set Canary Percentage",
              ["params"] = {{["name"] = "percent"}},
          },
      }
    definitions:
      - name: set-canary-percent
        action.lua: |
          local params = actionParams or {}
          local percent = tonumber(params.percent)
          if percent == nil or percent < 0 or percent > 100 or percent % 1 ~= 0 then
              error("percent must be an integer between 0 and 100", 0)
          end
          if obj.spec == nil or obj.spec.roles == nil or #obj.spec.roles == 0 then
              error("a DisaggregatedSet must contain roles", 0)
          end
          obj.spec.rolloutStrategy = obj.spec.rolloutStrategy or {}
          obj.spec.rolloutStrategy.canary = obj.spec.rolloutStrategy.canary or {}
          local current = obj.spec.rolloutStrategy.canary.percent
          if current ~= nil and current < 100 and percent < current then
              error("cannot decrease percent; roll back by restoring templates in Git", 0)
          end
          obj.spec.rolloutStrategy.canary.percent = percent
          return obj
      - name: promote-full
        action.lua: |
          if obj.spec and obj.spec.rolloutStrategy and obj.spec.rolloutStrategy.canary and obj.spec.rolloutStrategy.canary.percent ~= nil then
              obj.spec.rolloutStrategy.canary.percent = 100
          end
          return obj
```

```sh
kubectl --context YOUR_CONTEXT -n argocd patch configmap argocd-cm \
  --type merge --patch-file argocd-canary-actions.yaml
```

This replaces the action customization for this kind. If Git or Helm manages `argocd-cm`, update that source instead. Users need permission to run the respective resource action.

The setter accepts an integer from 0 to 100 and rejects decreases during a partial canary. **Promote All Roles** sets an existing percentage to 100. Neither bypasses admission or availability budgets; rollback still uses [restored templates in Git](_index.md#roll-back-through-git).

Use the UI for the parameterized action. In the tested releases, `argocd app actions run` has no parameter flag; API parameters require Argo CD 3.1 or newer.

## Connect release automation

Kargo can commit template and percentage changes to Git, then ask Argo CD to sync; this keeps Git in charge and needs no ignore rule. See [Robert Shaw's demo](https://github.com/robertgshaw2-redhat/disaggset-argo-demo). Serialize promotions targeting the same environment.

Argo Rollouts is separate from Argo CD. Using its pauses or analysis requires an external integration that updates the percentage and verifies the [current LWS status and desired counts](../rollout-strategy/_index.md#canary-status-and-completion). This guide installs no such integration: `setWeight` does not update DisaggregatedSet, and there is no native `workloadRef` or traffic-routing support. Failed analysis does not roll back templates automatically.
