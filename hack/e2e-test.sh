#!/usr/bin/env bash

# Copyright 2024 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

set -o errexit
set -o nounset
set -o pipefail

SCHEDULER_PROVIDER=${SCHEDULER_PROVIDER:-""}
USE_FAKE_GPU_OPERATOR=${USE_FAKE_GPU_OPERATOR:-"false"}
FAKE_GPU_OPERATOR_VERSION=${FAKE_GPU_OPERATOR_VERSION:-"0.0.72"}
LWS_UPGRADE_FROM_VERSION=${LWS_UPGRADE_FROM_VERSION:-""}
# LWS_UPGRADE_METHOD selects how the old release is installed and upgraded:
# "manifests" (default, kustomize) or "helm".
LWS_UPGRADE_METHOD=${LWS_UPGRADE_METHOD:-"manifests"}
# LWS_UPGRADE_LEGACY_CRD=true runs the documented one-time migration for releases
# up to v0.7.0, whose chart rendered the LeaderWorkerSet CRD from templates/crds/.
# Without it the first helm upgrade across the v0.8.0 boundary deletes the CRD
# (#880). It skips the pre-upgrade DisaggregatedSet checks, since that CRD only
# exists from v0.9.0.
LWS_UPGRADE_LEGACY_CRD=${LWS_UPGRADE_LEGACY_CRD:-"false"}
HELM=${HELM:-"./bin/helm"}
HELM_CHART_REPO=${HELM_CHART_REPO:-"registry.k8s.io/lws/charts"}
HELM_RELEASE_NAME=${HELM_RELEASE_NAME:-"lws"}
LWS_NAMESPACE=${LWS_NAMESPACE:-"lws-system"}
export CWD=$(pwd)
# PERFORMANCE_TEST=true runs the scalability test in test/performance instead of
# the e2e suites, on simulated KWOK nodes. See test/performance/README.md.
PERFORMANCE_TEST=${PERFORMANCE_TEST:-"false"}
PERFORMANCE_GENERATOR_CONFIG=${PERFORMANCE_GENERATOR_CONFIG:-"$CWD/test/performance/configs/baseline/generator.yaml"}
# An empty PERFORMANCE_RANGESPEC skips the limit check.
PERFORMANCE_RANGESPEC=${PERFORMANCE_RANGESPEC-"$CWD/test/performance/configs/baseline/rangespec.yaml"}
KWOK_VERSION=${KWOK_VERSION:-"v0.8.0"}
KWOK_NODES=${KWOK_NODES:-20}
# Simulated DRA devices each KWOK node publishes in a ResourceSlice, at most 128.
KWOK_DEVICES_PER_NODE=${KWOK_DEVICES_PER_NODE:-128}
GO_CMD=${GO_CMD:-"go"}

KUBECONFIG_PATH=""
OLD_MANIFEST=""
CLUSTER_CREATED=false

if [ "$USE_FAKE_GPU_OPERATOR" == "true" ]; then
    if [ -n "$LWS_UPGRADE_FROM_VERSION" ] || [ -n "$SCHEDULER_PROVIDER" ] || [ "${USE_CERT_MANAGER:-false}" == "true" ]; then
        echo "Fake GPU tests cannot be combined with upgrade, scheduler, or certificate overrides." >&2
        exit 1
    fi
    if [ "$USE_EXISTING_CLUSTER" == "true" ] && [ -z "${KUBECONFIG:-}" ]; then
        echo "Fake GPU tests require an explicit, dedicated KUBECONFIG for an existing cluster." >&2
        exit 1
    fi
    if [ "${KUBECONFIG:-}" == "$HOME/.kube/config" ] || [[ "${KUBECONFIG:-}" == *:* ]]; then
        echo "Fake GPU tests require a single dedicated kubeconfig file." >&2
        exit 1
    fi
fi

if [ -n "$LWS_UPGRADE_FROM_VERSION" ]; then
    OLD_CONTROLLER_IMAGE="registry.k8s.io/lws/lws:${LWS_UPGRADE_FROM_VERSION}"
    OLD_MANIFEST_URL="https://github.com/kubernetes-sigs/lws/releases/download/${LWS_UPGRADE_FROM_VERSION}/manifests.yaml"
    PAUSE_IMAGE="registry.k8s.io/pause:3.10"
    TEST_NAMESPACE="lws-upgrade-test"
    SNAPSHOT_PATH="${ARTIFACTS}/upgrade-snapshot.json"
fi

function save_controller_logs {
    local output="$1"
    $KUBECTL logs -n "$LWS_NAMESPACE" deployment/lws-controller-manager \
        --all-pods=true --prefix=true > "$output" 2>&1 || true
}

function cleanup {
    if [ "$CLUSTER_CREATED" == "true" ]
    then
        if [ ! -d "$ARTIFACTS" ]; then
            mkdir -p "$ARTIFACTS"
        fi
        $KUBECTL logs -n "$LWS_NAMESPACE" deployment/lws-controller-manager > "$ARTIFACTS"/lws-controller-manager.log || true
        $KUBECTL describe pods -n "$LWS_NAMESPACE" > "$ARTIFACTS"/"${LWS_NAMESPACE}"-pods.log || true
        
        if [ "$SCHEDULER_PROVIDER" == "volcano" ]; then
            $KUBECTL logs -n volcano-system deployment/volcano-scheduler > "$ARTIFACTS"/volcano-scheduler.log || true
            $KUBECTL logs -n volcano-system deployment/volcano-controllers > "$ARTIFACTS"/volcano-controller-manager.log || true
            $KUBECTL describe pods -n volcano-system > "$ARTIFACTS"/volcano-system-pods.log || true
        fi
        if [ "$SCHEDULER_PROVIDER" == "kubernetes" ]; then
            $KUBECTL get workloads.scheduling.k8s.io,podgroups.scheduling.k8s.io,pods -A -o yaml > "$ARTIFACTS"/was-objects.yaml || true
            $KUBECTL get events -A --sort-by=.lastTimestamp > "$ARTIFACTS"/events.log || true
        fi

        if [ -n "$LWS_UPGRADE_FROM_VERSION" ]; then
            $KUBECTL get events -A --sort-by=.lastTimestamp > "$ARTIFACTS"/events.log 2>&1 || true
            local workload_types="leaderworkersets,pods,statefulsets,services"
            if $KUBECTL get crd disaggregatedsets.disaggregatedset.x-k8s.io > /dev/null 2>&1; then
                workload_types="leaderworkersets,disaggregatedsets,pods,statefulsets,services"
            fi
            $KUBECTL get $workload_types \
                -n "$TEST_NAMESPACE" -o yaml > "$ARTIFACTS"/upgrade-workloads.yaml 2>&1 || true
        fi

        $KIND export logs "$ARTIFACTS" --name "$KIND_CLUSTER_NAME" || true
        $KIND delete cluster --name $KIND_CLUSTER_NAME
    fi

    if [ -n "$KUBECONFIG_PATH" ]; then
        rm -f "$KUBECONFIG_PATH"
    fi
    if [ -n "$OLD_MANIFEST" ]; then
        rm -f "$OLD_MANIFEST"
    fi
    if [ -z "$LWS_UPGRADE_FROM_VERSION" ]; then
        (cd $CWD/config/manager && $KUSTOMIZE edit set image controller=us-central1-docker.pkg.dev/k8s-staging-images/lws:main)
    fi
}

function pull_upgrade_images {
    if [ -n "$LWS_UPGRADE_FROM_VERSION" ]; then
        docker pull --platform=linux/amd64 "$OLD_CONTROLLER_IMAGE"
        docker pull --platform=linux/amd64 "$PAUSE_IMAGE"
    fi
}

function startup {
    if [ $USE_EXISTING_CLUSTER == 'false' ]
    then
        if [ ! -d "$ARTIFACTS" ]; then
            mkdir -p "$ARTIFACTS"
        fi

        if [ -n "$LWS_UPGRADE_FROM_VERSION" ] || [ "$PERFORMANCE_TEST" == "true" ] || {
            [ -z "${KUBECONFIG:-}" ] && { [ "$SCHEDULER_PROVIDER" == "kubernetes" ] || [ "$USE_FAKE_GPU_OPERATOR" == "true" ]; }
        }; then
            KUBECONFIG_PATH="$(mktemp)"
            export KUBECONFIG="$KUBECONFIG_PATH"
        fi

        local kind_args=()
        if [ "$SCHEDULER_PROVIDER" == "kubernetes" ]; then
            kind_args+=(--config "${KIND_CONFIG:-$CWD/test/e2e/config/kind-was.yaml}")
        elif [ "$USE_FAKE_GPU_OPERATOR" == "true" ]; then
            kind_args+=(--config "${KIND_CONFIG:-$CWD/test/e2e/config/fake-gpu/kind.yaml}")
        fi
        $KIND create cluster --name $KIND_CLUSTER_NAME --image $E2E_KIND_VERSION --wait 1m "${kind_args[@]}"
        CLUSTER_CREATED=true
        $KUBECTL get nodes > $ARTIFACTS/kind-nodes.log || true
        $KUBECTL describe pods -n kube-system > $ARTIFACTS/kube-system-pods.log || true
    fi
}
function deploy_fake_gpu_operator() {
    if [ "$USE_FAKE_GPU_OPERATOR" == "true" ]; then
        if [ "$USE_EXISTING_CLUSTER" == "true" ]; then
            # Existing clusters are caller-owned; never install or upgrade their backend.
            $HELM status fake-gpu -n fake-gpu > /dev/null
        else
            $HELM install fake-gpu oci://ghcr.io/run-ai/fake-gpu-operator/fake-gpu-operator \
                --version "$FAKE_GPU_OPERATOR_VERSION" \
                --namespace fake-gpu --create-namespace \
                -f "$CWD/test/e2e/config/fake-gpu/values.yaml" \
                --wait --timeout 5m
        fi
    fi
}
function deploy_cert_manager() {
    if [ "${USE_CERT_MANAGER:-false}" == "true" ]; then
      $KUBECTL apply -f https://github.com/cert-manager/cert-manager/releases/download/${CERT_MANAGER_VERSION}/cert-manager.yaml
      $KUBECTL -n cert-manager wait --for condition=ready pod -l app.kubernetes.io/instance=cert-manager --timeout=5m
    fi
}
function deploy_gang_scheduler() {
    if [ "$SCHEDULER_PROVIDER" == "volcano" ]; then
        echo "Deploying Volcano ${VOLCANO_VERSION}..."
        $KUBECTL apply -f https://raw.githubusercontent.com/volcano-sh/volcano/${VOLCANO_VERSION}/installer/volcano-development.yaml
        $KUBECTL -n volcano-system wait --for condition=ready pod -l app=volcano-scheduler --timeout=5m
        $KUBECTL -n volcano-system wait --for condition=ready pod -l app=volcano-controller --timeout=5m
        $KUBECTL -n volcano-system wait --for condition=ready pod -l app=volcano-admission --timeout=5m
        echo "Volcano deployed successfully"
    fi
}

# Avoid kind's --all-platforms import path for multi-arch release images.
function kind_load_image {
    (
        local image="$1"
        local archive
        archive="$(mktemp)"
        trap 'rm -f "$archive"' EXIT
        docker save "$image" -o "$archive"

        while IFS= read -r node; do
            docker exec -i "$node" ctr --namespace=k8s.io images import \
                --digests --snapshotter=overlayfs - < "$archive"
        done < <($KIND get nodes --name "$KIND_CLUSTER_NAME")
    )
}

function kind_load {
    $KIND load docker-image $IMAGE_TAG --name $KIND_CLUSTER_NAME

    if [ -n "$LWS_UPGRADE_FROM_VERSION" ]; then
        kind_load_image "$OLD_CONTROLLER_IMAGE"
        kind_load_image "$PAUSE_IMAGE"
    fi
}

function install_old_release {
    OLD_MANIFEST="$(mktemp)"
    curl --fail --location --silent --show-error \
        --connect-timeout 10 --max-time 120 \
        --retry 5 --retry-delay 2 \
        --output "$OLD_MANIFEST" "$OLD_MANIFEST_URL"

    if [ "$LWS_NAMESPACE" != "lws-system" ]; then
        sed -i "s|namespace: lws-system|namespace: $LWS_NAMESPACE|g" "$OLD_MANIFEST"
        $KUBECTL create namespace "$LWS_NAMESPACE" --dry-run=client -o yaml | $KUBECTL apply -f -
    fi

    $KUBECTL apply --server-side -f "$OLD_MANIFEST"
    $KUBECTL rollout status deployment/lws-controller-manager \
        -n "$LWS_NAMESPACE" --timeout=5m
}

function install_old_release_helm {
    # Install the previous released chart from the OCI registry. The old chart
    # pins its controller image to the release tag with pullPolicy IfNotPresent,
    # and that image is already loaded into kind by kind_load, so nothing is
    # pulled from inside the cluster.
    $HELM install "$HELM_RELEASE_NAME" "oci://${HELM_CHART_REPO}/lws" \
        --version "$LWS_UPGRADE_FROM_VERSION" \
        --namespace "$LWS_NAMESPACE" --create-namespace \
        --set enableDisaggregatedSet=true \
        --wait --timeout 5m
    $KUBECTL rollout status deployment/lws-controller-manager \
        -n "$LWS_NAMESPACE" --timeout=5m
}

function upgrade_to_current_helm {
    # Follow the documented Helm upgrade procedure: reconcile CRDs explicitly
    # (helm upgrade never touches crds/), then upgrade the release in place with
    # the locally built, kind-loaded controller image.
    if [ "$LWS_UPGRADE_LEGACY_CRD" == "true" ]; then
        # charts/lws/README.md, "Upgrading from v0.7.0 or earlier": keep the CRD
        # when it leaves the Helm release manifest.
        $KUBECTL annotate crd leaderworkersets.leaderworkerset.x-k8s.io \
            helm.sh/resource-policy=keep --overwrite
    fi
    $KUBECTL apply --server-side --force-conflicts -f "$CWD/charts/lws/crds"

    local image_repo="${IMAGE_TAG%:*}"
    local image_tag="${IMAGE_TAG##*:}"

    $HELM upgrade "$HELM_RELEASE_NAME" "$CWD/charts/lws" \
        --namespace "$LWS_NAMESPACE" \
        --set image.manager.repository="$image_repo" \
        --set image.manager.tag="$image_tag" \
        --set image.manager.pullPolicy=IfNotPresent \
        --wait --timeout 5m
    $KUBECTL rollout status deployment/lws-controller-manager \
        -n "$LWS_NAMESPACE" --timeout=5m
}

function run_upgrade_phase {
    local phase="$1"
    LWS_UPGRADE_PHASE="$phase" \
    LWS_UPGRADE_LEGACY_CRD="$LWS_UPGRADE_LEGACY_CRD" \
    LWS_UPGRADE_SNAPSHOT_PATH="$SNAPSHOT_PATH" \
    IMAGE_TAG="$IMAGE_TAG" \
    LWS_NAMESPACE="$LWS_NAMESPACE" \
        $GINKGO \
        --junit-report="junit-upgrade-${phase}.xml" \
        --output-dir="$ARTIFACTS" \
        -v "$CWD/test/e2e/upgrade"
}

function upgrade_to_current {
    (
        # Set the canonical image name before parent kustomizations transform it.
        local manager_kustomization="$CWD/config/manager/kustomization.yaml"
        local manager_kustomization_backup
        manager_kustomization_backup="$(mktemp)"
        cp "$manager_kustomization" "$manager_kustomization_backup"
        trap 'cp "$manager_kustomization_backup" "$manager_kustomization"; rm -f "$manager_kustomization_backup"' EXIT

        (
            cd "$CWD/config/manager"
            $KUSTOMIZE edit set image controller="$IMAGE_TAG"
        )
        $KUSTOMIZE build "$CWD/test/e2e/config" \
            | sed "s|namespace: lws-system|namespace: $LWS_NAMESPACE|g" \
            | $KUBECTL apply --server-side --force-conflicts -f -
    )

    $KUBECTL rollout status deployment/lws-controller-manager \
        -n "$LWS_NAMESPACE" --timeout=5m
}

function upgrade_test_flow {
    echo "Upgrade test ($LWS_UPGRADE_METHOD): $LWS_UPGRADE_FROM_VERSION -> current"
    if [ "$LWS_UPGRADE_METHOD" == "helm" ]; then
        install_old_release_helm
        run_upgrade_phase before
        save_controller_logs "$ARTIFACTS/old-controller.log"
        upgrade_to_current_helm
    else
        install_old_release
        run_upgrade_phase before
        save_controller_logs "$ARTIFACTS/old-controller.log"
        upgrade_to_current
    fi
}

function lws_deploy {
    if [ -n "$LWS_UPGRADE_FROM_VERSION" ]; then
        upgrade_test_flow
        return
    fi

    pushd "$CWD/config/manager"
    $KUSTOMIZE edit set image controller=$IMAGE_TAG
    # Base configuration
    config_content="apiVersion: config.lws.x-k8s.io/v1
kind: Configuration
leaderElection:
  leaderElect: true"
    # Add cert manager configuration if enabled
    if [ "${USE_CERT_MANAGER:-false}" == "true" ]; then
        config_content="$config_content
internalCertManagement:
  enable: false"
    fi
    # Add gang scheduling configuration if scheduler provider is specified
    if [ -n "$SCHEDULER_PROVIDER" ]; then
        config_content="$config_content
gangSchedulingManagement:
  schedulerProvider: $SCHEDULER_PROVIDER"
    fi
    if [ "$SCHEDULER_PROVIDER" == "kubernetes" ] || [ "$SCHEDULER_PROVIDER" == "volcano" ]; then
        config_content="$config_content
featureGates:
  WorkloadAwareScheduling: true"
    fi
    echo "$config_content" > controller_manager_config.yaml
    popd
    # Add Volcano clusterrole permissions
    if [ "$SCHEDULER_PROVIDER" == "volcano" ]; then
        if ! grep -q "scheduling.volcano.sh" "$CWD/config/rbac/role.yaml"; then
            cat >> "$CWD/config/rbac/role.yaml" << 'EOF'
- apiGroups:
  - scheduling.volcano.sh
  resources:
  - podgroups
  verbs:
  - create
  - get
  - list
  - watch
EOF
        fi
    fi
    if [ "${USE_CERT_MANAGER:-false}" == "true" ]; then
      pushd "$CWD/config/crd"
        $KUSTOMIZE edit add patch --path "patches/cainjection_in_leaderworkersets.yaml"
      popd
      pushd "$CWD/config/default"
        $KUSTOMIZE edit add patch --path "webhookcainjection_patch.yaml"
        $KUSTOMIZE edit add patch --path "cert_metrics_manager_patch.yaml" --kind Deployment
        $KUSTOMIZE edit add resource "../certmanager"
        $KUSTOMIZE edit remove resource "../internalcert"
        $KUSTOMIZE build $CWD/test/e2e/config/certmanager | $KUBECTL apply --server-side -f -
      popd
    elif [ "$USE_FAKE_GPU_OPERATOR" == "true" ]; then
      $KUSTOMIZE build "$CWD/test/e2e/config/fake-gpu" | $KUBECTL apply --server-side -f -
    else
      $KUSTOMIZE build $CWD/test/e2e/config | $KUBECTL apply --server-side -f -
    fi
    $KUBECTL rollout status deployment/lws-controller-manager \
        -n "$LWS_NAMESPACE" --timeout=5m
}

# Installs the KWOK controller and the simulated nodes. With the stage-fast
# stages, pods bound to these nodes become Running and Ready without a kubelet.
function deploy_kwok {
    if [ "$PERFORMANCE_TEST" != "true" ]; then
        return
    fi
    local release="https://github.com/kubernetes-sigs/kwok/releases/download/${KWOK_VERSION}"
    $KUBECTL apply -f "$release/kwok.yaml"
    $KUBECTL apply -f "$release/stage-fast.yaml"
    # stage-fast's pod-ready stage sets readiness gate conditions itself, which
    # would skip the group-ready gate. pod-stages.yaml replaces it.
    $KUBECTL delete stage pod-ready
    $KUBECTL apply -f "$CWD/test/performance/kwok/pod-stages.yaml"
    $KUBECTL -n kube-system rollout status deployment/kwok-controller --timeout=5m
    for i in $(seq 0 $((KWOK_NODES - 1))); do
        sed "s/INDEX/$i/g" "$CWD/test/performance/kwok/node.yaml.tmpl"
        echo "---"
    done | $KUBECTL apply -f -
    $KUBECTL wait --for=condition=Ready node -l type=kwok --timeout=2m
    # Only configs whose pods have ResourceClaims need devices, so the others
    # still run on a cluster without the DRA API.
    if grep -Eq '^[^#]*devicesPerPod: *[1-9]' "$PERFORMANCE_GENERATOR_CONFIG"; then
        deploy_kwok_devices
    fi
}

# Publishes KWOK_DEVICES_PER_NODE simulated devices of the DeviceClass in
# kwok/deviceclass.yaml on each KWOK node.
function deploy_kwok_devices {
    local driver=gpu.performance.lws.x-k8s.io
    $KUBECTL apply -f "$CWD/test/performance/kwok/deviceclass.yaml"
    # Slices left on an existing cluster by an earlier run may cover more nodes
    # or devices than this one asks for.
    $KUBECTL delete resourceslices --field-selector "spec.driver=$driver" --ignore-not-found
    for i in $(seq 0 $((KWOK_NODES - 1))); do
        cat <<EOT
apiVersion: resource.k8s.io/v1
kind: ResourceSlice
metadata:
  name: kwok-node-$i-$driver
spec:
  driver: $driver
  nodeName: kwok-node-$i
  pool:
    name: kwok-node-$i
    generation: 1
    resourceSliceCount: 1
  devices:
EOT
        for d in $(seq 0 $((KWOK_DEVICES_PER_NODE - 1))); do
            echo "  - name: gpu-$d"
        done
        echo "---"
    done | $KUBECTL apply -f -
}

function run_performance_test {
    $KUBECTL rollout status deployment/lws-controller-manager -n "$LWS_NAMESPACE" --timeout=5m
    local args=(--config "$PERFORMANCE_GENERATOR_CONFIG" --output-dir "$ARTIFACTS" \
        --lws-namespace "$LWS_NAMESPACE" --kubectl "$KUBECTL")
    if [ -n "$PERFORMANCE_RANGESPEC" ]; then
        args+=(--rangespec "$PERFORMANCE_RANGESPEC")
    fi
    $GO_CMD run "$CWD/test/performance/runner" "${args[@]}"
}

function run_tests() {
    if [ "$PERFORMANCE_TEST" == "true" ]; then
        run_performance_test
        return
    fi
    if [ -n "$LWS_UPGRADE_FROM_VERSION" ]; then
        run_upgrade_phase after
        return
    fi

    if [ "$USE_FAKE_GPU_OPERATOR" == "true" ]; then
        $GINKGO --junit-report=junit.xml --json-report=fake-gpu.json \
            --output-dir="$ARTIFACTS" -v --fail-on-empty --label-filter=FakeGPU "$CWD/test/e2e"
    elif [ "$SCHEDULER_PROVIDER" == "kubernetes" ]; then
        $GINKGO --junit-report=junit.xml --output-dir="$ARTIFACTS" -v --fail-on-empty --label-filter=WorkloadAwareScheduling "$CWD/test/e2e"
    elif [ -n "$SCHEDULER_PROVIDER" ]; then
        # Run gang scheduling tests
        $GINKGO --junit-report=junit.xml --output-dir=$ARTIFACTS -v --skip-package=upgrade --label-filter='!WorkloadAwareScheduling' --focus="leaderWorkerSet e2e gang scheduling tests" $CWD/test/e2e/...
    else
        # Run normal tests, skip gang scheduling tests
        $GINKGO --junit-report=junit.xml --output-dir=$ARTIFACTS -v --skip-package=upgrade --label-filter='!FakeGPU' --skip="leaderWorkerSet e2e gang scheduling tests" $CWD/test/e2e/...
    fi
}

trap cleanup EXIT
startup
pull_upgrade_images
kind_load
deploy_fake_gpu_operator
deploy_cert_manager
deploy_gang_scheduler
deploy_kwok
lws_deploy
run_tests
