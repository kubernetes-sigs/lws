---
title: "Adopters"
linkTitle: "Adopters"
weight: 30
# This page stays current across all documentation versions.
github_branch: main
menu:
  main:
    weight: 30
description: >
  Where LWS is used and integrated in
aliases:
- /adopters
---

# Adopters, Integrations and Presentations

## Adopters

*This is based on public documentations, please open an issue if you would like to be added or removed the list.*

**AWS**:
   * Amazon EKS supports to run *superpod* with LeaderWorkerSet to server large LLMs, see blog [here](https://aws.amazon.com/blogs/hpc/scaling-your-llm-inference-workloads-multi-node-deployment-with-tensorrt-llm-and-triton-on-amazon-eks/).
   * A Terraform based EKS Blueprints pattern can be found [here](https://aws-ia.github.io/terraform-aws-eks-blueprints/patterns/machine-learning/multi-node-vllm/). This pattern demonstrates an Amazon EKS Cluster with an EFA-enabled nodegroup that support multi-node inference using vLLM and LeaderWorkerSet.

**DaoCloud**: LeaderWorkerSet is the default deployment method to run large models crossing multiple nodes on Kubernetes.

**Google Cloud**:
   * GKE leverages LeaderWorkerSet to deploy and serve multi-host gen AI large open models, see blog [here](https://cloud.google.com/blog/products/ai-machine-learning/deploy-and-serve-open-models-over-google-kubernetes-engine?e=48754805).
   * A guide to serve DeepSeek-R1 671B or Llama 3.1 405B on GKE, see guide [here](https://cloud.google.com/kubernetes-engine/docs/tutorials/serve-multihost-gpu)

**Nvidia**: LeaderWorkerSet deployments are the recommended method for deploying Multi-Node models with NIM, see document [here](https://docs.nvidia.com/nim/large-language-models/1.5.0/deploy-helm.html#multi-node-models).

**Red Hat**: LeaderWorkerSet is available in Red Hat OpenShift by installing the Leader Worker Set Operator from OperatorHub, see document [here](https://docs.redhat.com/en/documentation/openshift_container_platform/latest/html-single/ai_workloads/index#leader-worker-set-operator).

## Integrations

*Feel free to submit a PR if you use LeaderWorkerSet in your project and want to be added here.*

[**Axlearn**](https://github.com/apple/axlearn): Axlearn is a library built on top of JAX and XLA to support the development of large-scale deep learning models. It uses LeaderWorkerSet to deploy multi-host
inference workloads to use during training workflows.

[**KServe**](https://github.com/kserve/kserve): KServe is a Kubernetes-native platform for serving predictive and generative AI models.
Its LLMInferenceService, built on the llm-d framework, uses LeaderWorkerSet and DisaggregatedSet
to deploy and manage multi-node and disaggregated LLM inference workloads. See the
[documentation](https://kserve.github.io/website/docs/model-serving/generative-inference/llmisvc/llmisvc-dependencies).

[**Kubeflow Trainer**](https://github.com/kubeflow/trainer): Kubeflow Trainer is a Kubernetes-native
project designed for scalable LLMs fine-tuning and distributed AI model training. Kubeflow Trainer
uses the LeaderWorkerSet API to orchestrate an in-memory,
[distributed data cache](https://github.com/kubeflow/trainer/tree/master/pkg/data_cache) that
optimizes performance for AI workloads. This capability enables efficient streaming of distributed
data directly to GPU nodes, allowing seamless loading of large-scale datasets for TrainJobs and
OptimizationJobs.

[**llm-d**](https://github.com/llm-d/llm-d): llm-d is a Kubernetes-native, high-performance distributed LLM inference framework. It integrates open technologies such as vLLM for model serving and [Gateway API Inference extension (GIE)](https://github.com/kubernetes-sigs/gateway-api-inference-extension) for request scheduling and load balancing, and uses LeaderWorkerSet for scalable multi-node deployments. Key features include P/D Disaggregated serving and prefix caching.

{{% alert title="Tip" color="info" %}}
For first-party multi-role (prefill/decode) orchestration on Kubernetes, see the
[DisaggregatedSet concepts](/docs/concepts/disaggregatedset/),
[installation notes](/docs/installation/#disaggregatedset), and
[examples](/docs/examples/disaggregatedset/).
{{% /alert %}}

[**llmaz**](https://github.com/InftyAI/llmaz): llmaz, serving as an easy to use and advanced inference platform, uses LeaderWorkerSet as the underlying workload to support both single-host and multi-host inference scenarios.

[**NVIDIA Dynamo**](https://github.com/ai-dynamo/dynamo): NVIDIA Dynamo is a high-throughput low-latency inference framework designed for serving generative AI and reasoning models in multi-node distributed environments especially the disaggregated prefill & decode inference. It uses LeaderWorkerSet to support multi-node deployment on Kubernetes.

[**OME**](https://github.com/sgl-project/ome): OME is a Kubernetes operator for enterprise-grade management and serving of LLMs.
it leverages LWS for multi-node inference, see documentation [here](https://ome-project.org/docs/concepts/serving/inference-services#multi-node-serving)

[**SGLang**](https://github.com/sgl-project/sglang): SGLang, a fast serving framework for large language models and vision language models. It can be deployed with LWS on Kubernetes for
distributed model serving, see documentation [here](https://docs.sglang.ai/references/multi_node_deployment/deploy_on_k8s.html)

[**vLLM**](https://github.com/vllm-project/vllm): vLLM is a fast and easy-to-use library for LLM inference, it can be deployed with LWS on Kubernetes for distributed model serving, see documentation [here](https://docs.vllm.ai/en/stable/deployment/frameworks/lws.html).


## Talks and Presentations

- KubeCon NA 2024: [Distributed Multi-Node Model Inference Using the LeaderWorkerSet API](https://www.youtube.com/watch?v=Al51wafTrRE) by @ahg-g @liurupeng
- KubeCon EU 2025: [Speed up Your ML Workloads With Kubernetes Powered In-memory Data Caching](https://youtu.be/s4KAe7AtN7s) by @akshaychitneni @bigsur0
- KubeCon EU 2025: [Project Lighting Talk: Sailing Multi-Host Inference with LWS](https://www.youtube.com/watch?v=PJ8qgKEwDyM) by @kerthcet
- KubeCon HK 2025: [More Than Model Sharding: LWS & Distributed Inference](https://www.youtube.com/watch?v=Yzk30z_exIs)(In Chinese) by @panpan0000 @nicole-lihui
- KubeCon HK 2025: [New Pattern for Sailing Multi-host LLM Inference](https://youtu.be/Jou7j-X_VJA) by @kerthcet
- KubeCon JP 2025: [Sailing Multi-host Inference for LLM on Kubernetes](https://youtu.be/PBJk2UqF_-k) by @yankay
