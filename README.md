# The LeaderWorkerSet and DisaggregatedSet APIs

[![Latest Release](https://img.shields.io/github/v/release/kubernetes-sigs/lws?include_prereleases)](https://github.com/kubernetes-sigs/lws/releases/latest)
[![Coverage Status](https://coveralls.io/repos/github/kubernetes-sigs/lws/badge.svg?branch=main)](https://coveralls.io/github/kubernetes-sigs/lws?branch=main)

<img src="site/static/images/lws-ds-logos.svg" width="300" alt="lws logo">


**LeaderWorkerSet (LWS):** An API for deploying a group of pods as a unit of replication. It aims to address common deployment patterns of AI/ML inference workloads, especially multi-host inference workloads where the LLM will be sharded and run across multiple devices on multiple nodes.

**[DisaggregatedSet (DS)](keps/766-DisaggregatedSet):** An API to support advanced multi-node inference. LWS forms the core API for multi-node while DisaggregatedSet builds on it to add advanced disaggregated workload deployment with support for autoscaling, rollouts and failure handling.

Both APIs are being co-designed with <a href="https://github.com/llm-d/llm-d"><picture><source media="(prefers-color-scheme: dark)" srcset="https://llm-d.ai/img/llm-d-logotype-and-icon-dark.svg"><source media="(prefers-color-scheme: light)" srcset="https://llm-d.ai/img/llm-d-logotype-and-icon.svg"><img src="https://llm-d.ai/img/llm-d-logotype-and-icon.svg" width="80" alt="llm-d"></picture></a> (CNCF sandbox project). llm-d is a high-performance distributed inference serving stack optimized for production deployments. This collaboration ensures that the APIs are optimized for real-world serving frameworks and disaggregated architectures, helping achieve state-of-the-art performance across hardware accelerators.

Read the [documentation](https://lws.sigs.k8s.io/docs/) or watch the [related talks & presentations](https://lws.sigs.k8s.io/docs/adoption/#talks-and-presentations) to learn more.

## Feature overview

### Core Features: LeaderWorkerSet
- **Group of Pods as a unit:** Supports a tightly managed group of pods that represent a “super pod”
  - **Unique pod identity:** Each pod in the group has a unique index from 0 to n-1.
  - **Parallel creation:** Pods in the group will have the same lifecycle and be created in parallel.
  - **Gang Scheduling:** Each replica with a group of pods can be scheduled in an all-or-nothing manner (Alpha level, API may change in the future).
- **Dual-template, one for leader and one for the workers:** A replica is a group of a single leader and a set of workers, and allow to specify a template for the workers and optionally use a second one for the leader pod.
- **Multiple groups with identical specifications:** Supports creating multiple “replicas” of the above mentioned group. Each group is a single unit for rolling update, scaling, and maps to a single exclusive topology for placement.
- **A scale subresource:** A scale endpoint is exposed for HPA to dynamically scale the number replicas (aka number of groups)
- **Rollout and Rolling update:** Supports performing rollout and rolling update at the group level, which means the groups are upgraded one by one as a unit (i.e. the pods within a group are updated together).
- **Topology-aware placement:** Opt-in support for pods in the same group to be co-located in the same topology.
- **All-or-nothing restart for failure handling:** Opt-in support for all pods in the group to be recreated if one pod in the group failed or one container in the pods is restarted.

<p align="center">
  <img src="site/static/images/lws-concept.svg" width="550" alt="LWS Concept">
</p>

### Advanced Features: DisaggregatedSet
- **Disaggregated Architecture Support:** Specifically designed for workloads where different phases (e.g., prefill and decode) run on separate infrastructure.
- **Coordinated N-Dimensional Rollouts:** Updates multiple roles (2-10) in lockstep, preserving capacity ratios throughout the update process.
- **Unified Lifecycle Management:** Manages multiple underlying LeaderWorkerSets as a single logical unit.
- **Automatic Service Orchestration:** Automatically creates and manages headless services for each role to facilitate discovery and revision-aware routing.
- **Advanced Failure Handling:** Coordinated drain and restart policies across all roles in the disaggregated set.

<p align="center">
  <img src="site/static/images/ds-concept.svg" width="700" alt="DisaggregatedSet Concept">
</p>

## Compatibility

LeaderWorkerSet maintains support for the latest Kubernetes minor versions (currently tested on Kubernetes 1.34 through 1.37).

### Test Coverage

- Unit Tests: [TestGrid](https://testgrid.k8s.io/sig-apps-lws-presubmits#pull-lws-test-unit-main)
- Integration Tests: [TestGrid](https://testgrid.k8s.io/sig-apps-lws-presubmits#pull-lws-test-integration-main)
- E2E Tests:
  - Kubernetes [1.34](https://testgrid.k8s.io/sig-apps-lws-presubmits#pull-lws-test-e2e-main-1-34) on KIND
  - Kubernetes [1.35](https://testgrid.k8s.io/sig-apps-lws-presubmits#pull-lws-test-e2e-main-1-35) on KIND
  - Kubernetes [1.36](https://testgrid.k8s.io/sig-apps-lws-presubmits#pull-lws-test-e2e-main-1-36) on KIND
  - Kubernetes [1.37](https://testgrid.k8s.io/sig-apps-lws-presubmits#pull-lws-test-e2e-main-1-37) on KIND

## Installation

**Officially supported and tested on Kubernetes 1.34 or newer.**

Read the [installation guide](https://lws.sigs.k8s.io/docs/installation/) to learn more.

## Examples

Read the [examples](https://lws.sigs.k8s.io/docs/examples/) to learn more.

Also discover adopters, integrations, and talks [here](https://lws.sigs.k8s.io/docs/adoption/#talks-and-presentations).

## Community, discussion, contribution, and support

Learn how to engage with the Kubernetes community on the [community page](http://kubernetes.io/community/).

LWS and DisaggregatedSet can both be used independently of llm-d. Much of the
current API design and use-case discussion happens with the llm-d community, so
we use one shared channel to keep users and contributors in the same conversation.
You are welcome to join regardless of the serving stack you use.

You can reach the maintainers and other contributors at:

- **Slack:** [#sig-lws-disaggregatedset](https://lws.sigs.k8s.io/docs/community/) in the llm-d workspace
  ([join llm-d Slack](https://llm-d.ai/slack)).
- [Mailing List](https://groups.google.com/g/kubernetes-sig-apps)

### Code of conduct

Participation in the Kubernetes community is governed by the [Kubernetes Code of Conduct](code-of-conduct.md).
