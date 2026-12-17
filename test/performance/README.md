# Scalability test

Measures how the LWS controller handles creating and scaling many
LeaderWorkerSets, to give a performance baseline and catch regressions
(kubernetes-sigs/lws#1146). The scope is the controller and the control plane,
not inference throughput.

## How it works

- **Cluster**: `make test-performance` uses the e2e setup in
  `hack/e2e-test.sh`, a kind cluster running the controller built from the
  checkout, and adds simulated nodes from [KWOK](https://kwok.sigs.k8s.io). The
  API server, scheduler and LWS controller are real. KWOK reports the pods on
  its nodes Running and Ready, so thousands of pods need no kubelets and no
  images. `kwok/pod-stages.yaml` replaces KWOK's pod-ready stage so that, as
  with a kubelet, a pod is Ready only while its readiness gates are True. The
  group-ready gate of Hash identity is then set by the controller, not by KWOK.
- **Runner** (`runner/`): generates LeaderWorkerSets from a generator config,
  runs the phases below, reads the controller metrics, and writes
  `summary.yaml`. With a range spec it fails when a measurement is above its
  limit.
- **Configs** (`configs/`): `baseline` is the workload the limits are set for:
  many small LeaderWorkerSets and a few large ones, in both group identity
  modes. `dra` has the same shapes with a ResourceClaim in every pod (see
  [DRA](#dra)). `smoke` has 20 small ones, for checking the harness itself.

| Phase | Operation | A LeaderWorkerSet is done when |
| --- | --- | --- |
| `create` | Create every LeaderWorkerSet. | Its status for the current generation shows all replicas ready and `Available`. |
| each entry of `scale` | Set `spec.replicas` of the listed classes. | The same, with the new number of replicas and none left over. |

After each phase the runner checks that every LeaderWorkerSet has exactly
`replicas * size` pods, all Running and Ready, and that there are no others.
With classes that set `devicesPerPod`, it also checks that each of their pods
has its ResourceClaim allocated and reserved for it, and that no other
ResourceClaims are left.

## DRA

A class with `devicesPerPod` gets a ResourceClaimTemplate that the runner
creates, requesting that many devices of `deviceClassName`. Its leader and
worker templates reference it, so kube-controller-manager creates a
ResourceClaim for every pod, and the scheduler allocates the claims before
binding the pods. That load is part of the phase latency.

No DRA driver runs on the KWOK nodes. When the config sets `devicesPerPod`,
`hack/e2e-test.sh` applies the DeviceClass in `kwok/deviceclass.yaml` and
replaces the ResourceSlices of its driver with one per KWOK node, each with
`KWOK_DEVICES_PER_NODE` devices. The scheduler
allocates from these slices, and since KWOK reports the pods Running, no
kubelet plugin has to prepare the devices.

```bash
PERFORMANCE_GENERATOR_CONFIG=$PWD/test/performance/configs/dra/generator.yaml \
PERFORMANCE_RANGESPEC=$PWD/test/performance/configs/dra/rangespec.yaml \
make test-performance
```

## Results

`summary.yaml` has an entry per phase with:

- `leaderWorkerSets`, `groups` and `pods`: what the phase created or removed.
- `wallTimeMs` and `groupsPerSecond`: from the first write until the last
  LeaderWorkerSet was done.
- `p50Ms`, `p90Ms`, `p99Ms` and `maxMs`: latency over the LeaderWorkerSets, each
  from the moment the API server stored its write, so the runner's own
  client-side throttling is not counted. The runner polls an informer cache
  every 100ms, which is the resolution, and adds no load to the API server.
  Polling starts with the first write, so a LeaderWorkerSet that is done
  before the last write is not timed until then.
- `controller`: CPU seconds, peak resident memory and API requests by method of
  the controller pods during the phase, from `process_cpu_seconds_total`,
  `process_resident_memory_bytes` and `rest_client_requests_total`. The runner
  reads the metrics endpoint of each pod through `kubectl port-forward`, with a
  token of the controller service account, like the e2e metrics test.

The range spec sets upper bounds per phase, by the names above, for example
`wallTimeMs`, `p90Ms` or `controller.apiRequests`. A bound on a phase or a
measurement the run did not produce fails the check as well. The numbers depend
on the machine, so compare runs from the same environment.

## Usage

```bash
make test-performance
```

creates a kind cluster with its own kubeconfig, deploys KWOK and the
controller, runs the baseline workload, checks it against
`configs/baseline/rangespec.yaml`, and deletes the cluster. `summary.yaml` and
the cluster logs are written to `bin/performance/`.

| Variable | Default | Meaning |
| --- | --- | --- |
| `PERFORMANCE_GENERATOR_CONFIG` | `configs/baseline/generator.yaml` | Workload to generate. |
| `PERFORMANCE_RANGESPEC` | `configs/baseline/rangespec.yaml` | Limits to check. Empty skips the check. |
| `KWOK_NODES` | `20` | Simulated nodes, with room for 250 pods each. |
| `KWOK_DEVICES_PER_NODE` | `128` | Simulated DRA devices per node, at most 128. |
| `KWOK_VERSION` | `v0.8.0` | KWOK release to install. |
| `USE_EXISTING_CLUSTER` | `false` | `true` uses the current kubeconfig context and keeps the cluster. |

To check the harness quickly:

```bash
PERFORMANCE_GENERATOR_CONFIG=$PWD/test/performance/configs/smoke/generator.yaml make test-performance
```

The runner also works on its own against a cluster that runs the controller
and has KWOK nodes, or real nodes once `nodeSelector` and `tolerations` are
removed from the config:

```bash
go run ./test/performance/runner --config test/performance/configs/smoke/generator.yaml --output-dir /tmp/lws-performance
```

## Generator config

```yaml
namespace: lws-performance   # created by the runner and deleted at the end
timeout: 15m                 # per phase, writes included
nodeSelector: {type: kwok}   # set on every pod, with the tolerations below
tolerations:
- {key: kwok.x-k8s.io/node, operator: Exists, effect: NoSchedule}
deviceClassName: gpu.performance.lws.x-k8s.io  # required with devicesPerPod
classes:                     # workload shapes
- name: small-hash
  count: 80                  # LeaderWorkerSets of this class
  replicas: 2                # groups in each
  size: 2                    # pods in each group
  groupIdentity: Hash        # Ordinal when unset
  devicesPerPod: 1           # a ResourceClaim per pod for this many devices
scale:                       # scaling phases, run in order after creation
- name: scale-up
  replicas: {small-hash: 4}
```

## Not covered yet

- Rolling updates, group recreation after a member failure, and deletion.
- LeaderWorkerSets with auto-compute-domain (KEP-1259), which need a stand-in
  for the NVIDIA ComputeDomain controller.
- A periodic CI job. The limits in `configs/baseline/rangespec.yaml` stay loose
  until that job has produced enough runs to set them from data.
