---
title: "Argo CD Validation"
linkTitle: "Tested Versions"
weight: 20
description: >
  Live test coverage and version limitations for the Argo CD canary examples.
---

These results support the [Argo CD guide](_index.md). They describe the exact versions and configurations tested, not a guarantee for every older release.

## Live tests — November 30, 2026

**Stock Argo CD 3.4.15, 3.5.9 and 3.6.3 all passed** with Kubernetes **1.34.0** and LWS `main` at [`207689c`](https://github.com/kubernetes-sigs/lws/commit/207689c877d299720f1e2c12710b887ae0177bac). Tests used the nested `canary.percent` API, a real LWS controller, admission webhook and Pods; no status was simulated.

Each version covered:

- Git deployment and promotion `0 → 25`, then a parameterized action to `50`.
- Progressing → Healthy as Pods became Ready, and rejection of a percentage decrease.
- External ownership surviving Git sync, then Immediate scale-up and scale-down.
- Promotion to `100`, rejection of a new partial canary before cleanup, and completed old-revision cleanup.

The initial external-ownership configuration failed: server-side diff dry-ran Git's older percentage and hit LWS's decrease validation. Explicit **`ServerSideDiff=false`**, together with server-side apply and `RespectIgnoreDifferences`, passed on all three releases. Use the [tested ownership configuration](advanced.md#preserve-an-externally-owned-percentage).

At the test date, these were the latest patches of Argo CD's [three maintained minor versions](https://github.com/argoproj/argo-cd/blob/v3.6.3/SECURITY.md#supported-versions). Kubernetes 1.34 was within [all three lines' tested ranges](https://github.com/argoproj/argo-cd/blob/v3.6.3/docs/operator-manual/tested-kubernetes-versions.md).

## Older versions: local checks, not live-server validation

**201 local health/action checks passed** with official CLI binaries for **3.0.0, 3.1.0, 3.2.0, 3.3.0, 3.4.1, 3.5.0 and 3.6.0**. They evaluated the current Lua examples against fixtures, including stale status, finalization and rejection of decreases. They do not establish live-server compatibility or a supported production setup.

**3.0 lacks parameterized custom actions.** The setter rejects a missing percentage without mutation. Use Git or the parameter-free Promote All Roles action. [Action parameters arrived in 3.1](https://github.com/argoproj/argo-cd/releases/tag/v3.1.0).

The 3.0–3.3 lines are no longer maintained as of the test date. Current [LWS requires Kubernetes 1.34 or newer](../../../installation/_index.md#before-you-begin), outside Argo CD 3.0–3.2's published Kubernetes test ranges. Prefer a maintained release for new installations.
