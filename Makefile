# Use go.mod go version as a single source of truth of GO version.
GO_VERSION := $(shell awk '/^go /{print $$2}' go.mod|head -n1)

# ENVTEST_K8S_VERSION refers to the version of kubebuilder assets to be downloaded by envtest binary.
ENVTEST_K8S_VERSION = 1.37.0

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

GO_CMD ?= go
GO_FMT ?= gofmt
# CONTAINER_TOOL defines the container tool to be used for building images.
# Be aware that the target commands are only tested with Docker which is
# scaffolded by default. However, you might want to replace it to use other
# tools. (i.e. podman)
CONTAINER_TOOL ?= docker

GIT_TAG ?= $(shell date -u +"v%Y%m%d")-g$(shell git describe --tags --dirty --always --match="")
GIT_TAG := $(shell echo "$(GIT_TAG)" | sed -E 's/^(v[0-9]{8})-(.*-[0-9]+-g|g?)([0-9a-f]+(-dirty)?)$$/\1-g\3/')
# PLATFORMS defines the target platforms for the manager image be built to provide support to multiple
# architectures. (i.e. make docker-buildx IMG=myregistry/mypoperator:0.0.1). To use this option you need to:
# - be able to use docker buildx. More info: https://docs.docker.com/build/buildx/
# - have enabled BuildKit. More info: https://docs.docker.com/develop/develop-images/build_enhancements/
# - be able to push the image to your registry (i.e. if you do not set a valid value via IMG=<myregistry/image:<tag>> then the export will fail)
# To adequately provide solutions that are compatible with multiple platforms, you should consider using this option.
PLATFORMS ?= linux/arm64,linux/amd64,linux/s390x,linux/ppc64le
# Image URL to use all building/pushing image targets
DOCKER_BUILDX_CMD ?= docker buildx
IMAGE_BUILD_CMD ?= $(DOCKER_BUILDX_CMD) build
IMAGE_BUILD_EXTRA_OPTS ?=
STAGING_IMAGE_REGISTRY := us-central1-docker.pkg.dev/k8s-staging-images
IMAGE_REGISTRY ?= ${STAGING_IMAGE_REGISTRY}/lws
IMAGE_NAME := lws
IMAGE_REPO := $(IMAGE_REGISTRY)/$(IMAGE_NAME)
IMG ?= $(IMAGE_REPO):$(GIT_TAG)
# Output type of docker buildx build
OUTPUT_TYPE ?= image
HELM_CHART_REPO := ${STAGING_IMAGE_REGISTRY}/lws/charts
# Use distroless as minimal base image to package the manager binary
# Refer to https://github.com/GoogleContainerTools/distroless for more details
BASE_IMAGE ?= gcr.io/distroless/static:nonroot
BUILDER_IMAGE ?= golang:$(GO_VERSION)
CGO_ENABLED ?= 0

ifdef EXTRA_TAG
IMAGE_EXTRA_TAG ?= $(IMAGE_REPO):$(EXTRA_TAG)
endif
ifdef IMAGE_EXTRA_TAG
IMAGE_BUILD_EXTRA_OPTS += -t $(IMAGE_EXTRA_TAG)
endif

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

BUILD_DATE ?= $(shell date -u +"%Y-%m-%dT%H:%M:%SZ")
GIT_COMMIT ?= $(shell git rev-parse HEAD 2>/dev/null || echo "$(GIT_TAG)" | sed -E 's/^v[0-9]{8}-g([0-9a-f]+).*$$/\1/')

version_pkg = sigs.k8s.io/lws/pkg/version
LD_FLAGS += -X '$(version_pkg).GitVersion=$(GIT_TAG)'
LD_FLAGS += -X '$(version_pkg).GitCommit=$(GIT_COMMIT)'
LD_FLAGS += -X '$(version_pkg).BuildDate=$(BUILD_DATE)'

PROJECT_DIR := $(shell dirname $(abspath $(lastword $(MAKEFILE_LIST))))
ARTIFACTS ?= $(PROJECT_DIR)/bin
IMAGE_BUILD_METADATA ?= $(ARTIFACTS)/image-build-metadata.json

INTEGRATION_TARGET ?= ./test/integration/...

E2E_KIND_VERSION ?= kindest/node:v1.37.0
CERT_MANAGER_VERSION ?= v1.17.0
USE_EXISTING_CLUSTER ?= false
# Newest released tag to upgrade from; falls back to v0.9.0 on shallow clones
# without tags. Override to pin a specific version.
LWS_UPGRADE_FROM_VERSION ?= $(shell git tag -l 'v[0-9]*.[0-9]*.[0-9]*' | sort -V | tail -1 | grep . || echo v0.9.0)
UPGRADE_KIND_CLUSTER_NAME ?= lws-upgrade
PERFORMANCE_KIND_CLUSTER_NAME ?= lws-performance

# For local testing, we should allow user to use different kind cluster name
# Default will delete default kind cluster
KIND_CLUSTER_NAME ?= kind

# Setting SED allows macos users to install GNU sed and use the latter
# instead of the default BSD sed.
ifeq ($(shell command -v gsed 2>/dev/null),)
    SED ?= $(shell command -v sed)
else
    SED ?= $(shell command -v gsed)
endif
ifeq ($(shell ${SED} --version 2>&1 | grep -q GNU; echo $$?),1)
    $(error !!! GNU sed is required. If on OS X, use 'brew install gnu-sed'.)
endif

# Update these variables when preparing a new release or a release branch.
# Then run `make prepare-release-branch`
RELEASE_VERSION=v1.1.0
RELEASE_BRANCH=main
# Version used form Helm which is not using the leading "v"
CHART_VERSION := $(shell echo $(RELEASE_VERSION) | cut -c2-)

.PHONY: all
all: build

##@ General

# The help target prints out all targets with their descriptions organized
# beneath their categories. The categories are represented by '##@' and the
# target descriptions by '##'. The awk command is responsible for reading the
# entire set of makefiles included in this invocation, looking for lines of the
# file as xyz: ## something, and then pretty-format the target and help. Then,
# if there's a line with ##@ something, that gets pretty-printed as a category.
# More info on the usage of ANSI control characters for terminal formatting:
# https://en.wikipedia.org/wiki/ANSI_escape_code#SGR_parameters
# More info on the awk command:
# http://linuxcommand.org/lc3_adv_awk.php

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

include Makefile-deps.mk

##@ Development
.PHONY: manifests
manifests: controller-gen ## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.
	$(CONTROLLER_GEN) \
		rbac:roleName=manager-role output:rbac:artifacts:config=config/rbac \
		crd:generateEmbeddedObjectMeta=true output:crd:artifacts:config=config/crd/bases \
		webhook output:webhook:artifacts:config=config/webhook \
		paths="{./api/..., ./pkg/...}"

YAML_PROCESSOR_LOG_LEVEL ?= info
HELM_RBAC_DIR := $(PROJECT_DIR)/charts/lws/templates/rbac
HELM_RBAC_GENERATED_FILES := \
	$(HELM_RBAC_DIR)/leader_election_role.yaml \
	$(HELM_RBAC_DIR)/leader_election_role_binding.yaml \
	$(HELM_RBAC_DIR)/role.yaml \
	$(HELM_RBAC_DIR)/role_binding.yaml \
	$(HELM_RBAC_DIR)/service_account.yaml

# Use module mode to be compatible with checkouts that vendor their
# dependencies: vendor mode fails with "inconsistent vendoring" for
# modules not listed in vendor/modules.txt.
.PHONY: update-helm
update-helm: manifests ## Generate Helm RBAC templates from config/rbac.
	rm -f $(HELM_RBAC_GENERATED_FILES)
	$(GO_CMD) run -mod=mod -modfile=$(PROJECT_DIR)/hack/tools/yaml-processor/go.mod \
		sigs.k8s.io/kueue/hack/tools/yaml-processor \
		-zap-log-level=$(YAML_PROCESSOR_LOG_LEVEL) $(PROJECT_DIR)/hack/processing-plan.yaml
	@for file in $(HELM_RBAC_GENERATED_FILES); do \
		test -s $$file \
			|| { echo "ERROR: expected generated Helm RBAC file $$file is missing"; exit 1; }; \
		grep -q 'Code generated by yaml-processor. DO NOT EDIT.' $$file \
			|| { echo "ERROR: expected generated marker is missing from $$file"; exit 1; }; \
	done
	@test "$$(grep -l 'Code generated by yaml-processor. DO NOT EDIT.' $(HELM_RBAC_DIR)/*.yaml | wc -l | tr -d ' ')" -eq 5 \
		|| { echo "ERROR: unexpected generated files found in $(HELM_RBAC_DIR)"; exit 1; }

.PHONY: generate
generate: controller-gen code-generator generate-apiref crds ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations and client-go libraries.
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./api/..."
	./hack/update-codegen.sh $(GO_CMD) $(PROJECT_DIR)/bin

.PHONY: fmt
fmt: ## Run go fmt against code.
	$(GO_CMD) fmt ./...

.PHONY: fmt-verify
fmt-verify:
	@out=`$(GO_FMT) -w -l -d $$(find . -name '*.go' | grep -v /vendor/)`; \
	if [ -n "$$out" ]; then \
	    echo "$$out"; \
	    exit 1; \
	fi

.PHONY: gomod-verify
gomod-verify:
	$(GO_CMD) mod tidy
	cd hack/tools/yaml-processor && $(GO_CMD) mod tidy
	git --no-pager diff --exit-code go.mod go.sum hack/tools/yaml-processor/go.mod hack/tools/yaml-processor/go.sum

.PHONY: vet
vet: ## Run go vet against code.
	$(GO_CMD) vet ./...

.PHONY: test
test: manifests fmt vet envtest gotestsum ## Run tests.
	KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" \
	$(GOTESTSUM) --junitfile $(ARTIFACTS)/junit.xml -- -timeout 20m $(GO_TEST_FLAGS) ./api/... ./pkg/... ./cmd/... ./test/examples/... ./test/disaggregatedset_harness/... ./test/performance/... -coverprofile  $(ARTIFACTS)/cover.out

.PHONY: disaggset-test-harness-small
disaggset-test-harness-small: ## Run the small DisaggregatedSet harness in an isolated kind cluster.
	./test/disaggregatedset_harness/run.sh all --auto

.PHONY: disaggset-test-harness-large
disaggset-test-harness-large: ## Run the large DisaggregatedSet harness in an isolated kind cluster.
	./test/disaggregatedset_harness/run.sh large-all --auto

KIND = $(shell pwd)/bin/kind
.PHONY: kind
kind:
	@GOBIN=$(PROJECT_DIR)/bin GO111MODULE=on $(GO_CMD) install sigs.k8s.io/kind@v0.32.0

.PHONY: kind-image-build
kind-image-build: PLATFORMS=linux/amd64
kind-image-build: IMAGE_BUILD_EXTRA_OPTS=--load
kind-image-build: kind image-build

.PHONY: test-integration
test-integration: manifests fmt vet envtest ginkgo helm kustomize ## Run integration tests.
	KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" \
	HELM="$(HELM)" KUSTOMIZE="$(KUSTOMIZE)" \
	$(GINKGO) --junit-report=junit.xml --output-dir=$(ARTIFACTS) -v $(INTEGRATION_TARGET)

.PHONY: test-e2e
test-e2e: kustomize manifests fmt vet envtest ginkgo kind-image-build
	E2E_KIND_VERSION=$(E2E_KIND_VERSION) KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) KIND=$(KIND) KUBECTL=$(KUBECTL) KUSTOMIZE=$(KUSTOMIZE) GINKGO=$(GINKGO) USE_EXISTING_CLUSTER=$(USE_EXISTING_CLUSTER) IMAGE_TAG=$(IMG) ARTIFACTS=$(ARTIFACTS) ./hack/e2e-test.sh

.PHONY: test-e2e-fake-gpu
test-e2e-fake-gpu: KIND_CLUSTER_NAME = lws-fake-gpu
test-e2e-fake-gpu: helm ## Run E2E tests with fake GPUs on CPU-only Kind nodes.
	$(MAKE) test-e2e USE_FAKE_GPU_OPERATOR=true KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME)

.PHONY: test-performance
test-performance: kustomize manifests kind-image-build ## Run the scalability test on a kind cluster with simulated KWOK nodes.
	PERFORMANCE_TEST=true E2E_KIND_VERSION=$(E2E_KIND_VERSION) KIND_CLUSTER_NAME=$(PERFORMANCE_KIND_CLUSTER_NAME) KIND=$(KIND) KUBECTL=$(KUBECTL) KUSTOMIZE=$(KUSTOMIZE) GO_CMD=$(GO_CMD) USE_EXISTING_CLUSTER=$(USE_EXISTING_CLUSTER) IMAGE_TAG=$(IMG) ARTIFACTS=$(ARTIFACTS)/performance ./hack/e2e-test.sh

.PHONY: test-e2e-upgrade
test-e2e-upgrade: test-e2e-upgrade-manifests

.PHONY: test-e2e-upgrade-manifests
test-e2e-upgrade-manifests: kustomize manifests fmt vet ginkgo kind-image-build
	LWS_UPGRADE_FROM_VERSION=$(LWS_UPGRADE_FROM_VERSION) E2E_KIND_VERSION=$(E2E_KIND_VERSION) KIND_CLUSTER_NAME=$(UPGRADE_KIND_CLUSTER_NAME) KIND=$(KIND) KUBECTL=$(KUBECTL) KUSTOMIZE=$(KUSTOMIZE) GINKGO=$(GINKGO) USE_EXISTING_CLUSTER=false IMAGE_TAG=$(IMG) ARTIFACTS=$(ARTIFACTS)/upgrade-manifests ./hack/e2e-test.sh

.PHONY: test-e2e-upgrade-helm
test-e2e-upgrade-helm: test-e2e-upgrade-helm-current test-e2e-upgrade-helm-legacy

.PHONY: test-e2e-upgrade-helm-current
test-e2e-upgrade-helm-current: kustomize manifests fmt vet ginkgo helm kind-image-build
	LWS_UPGRADE_METHOD=helm LWS_UPGRADE_FROM_VERSION=$(LWS_UPGRADE_FROM_VERSION) E2E_KIND_VERSION=$(E2E_KIND_VERSION) KIND_CLUSTER_NAME=$(UPGRADE_KIND_CLUSTER_NAME) KIND=$(KIND) KUBECTL=$(KUBECTL) KUSTOMIZE=$(KUSTOMIZE) GINKGO=$(GINKGO) HELM=$(HELM) USE_EXISTING_CLUSTER=false IMAGE_TAG=$(IMG) ARTIFACTS=$(ARTIFACTS)/upgrade-helm ./hack/e2e-test.sh

.PHONY: test-e2e-upgrade-helm-legacy
test-e2e-upgrade-helm-legacy: kustomize manifests fmt vet ginkgo helm kind-image-build ## Helm upgrade from the last chart that shipped the CRD inside the release (v0.7.0).
	LWS_UPGRADE_METHOD=helm LWS_UPGRADE_LEGACY_CRD=true LWS_UPGRADE_FROM_VERSION=v0.7.0 E2E_KIND_VERSION=$(E2E_KIND_VERSION) KIND_CLUSTER_NAME=$(UPGRADE_KIND_CLUSTER_NAME) KIND=$(KIND) KUBECTL=$(KUBECTL) KUSTOMIZE=$(KUSTOMIZE) GINKGO=$(GINKGO) HELM=$(HELM) USE_EXISTING_CLUSTER=false IMAGE_TAG=$(IMG) ARTIFACTS=$(ARTIFACTS)/upgrade-helm-legacy ./hack/e2e-test.sh

.PHONY: test-e2e-cert-manager
test-e2e-cert-manager: kustomize manifests fmt vet envtest ginkgo kind-image-build
	USE_CERT_MANAGER=true CERT_MANAGER_VERSION=$(CERT_MANAGER_VERSION) E2E_KIND_VERSION=$(E2E_KIND_VERSION) KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) KIND=$(KIND) KUBECTL=$(KUBECTL) KUSTOMIZE=$(KUSTOMIZE) GINKGO=$(GINKGO) USE_EXISTING_CLUSTER=$(USE_EXISTING_CLUSTER) IMAGE_TAG=$(IMG) ARTIFACTS=$(ARTIFACTS) ./hack/e2e-test.sh

# Gang scheduling E2E tests with different schedulers
VOLCANO_VERSION ?= v1.12.1

.PHONY: test-e2e-gang-scheduling
# TODO: Include WAS after the Volcano Prow job uses its dedicated target.
test-e2e-gang-scheduling: test-e2e-gang-scheduling-volcano ## Run all gang scheduling E2E tests

.PHONY: test-e2e-gang-scheduling-volcano
test-e2e-gang-scheduling-volcano: kustomize manifests fmt vet envtest ginkgo kind-image-build ## Run gang scheduling E2E tests with Volcano
	SCHEDULER_PROVIDER=volcano VOLCANO_VERSION=$(VOLCANO_VERSION) E2E_KIND_VERSION=$(E2E_KIND_VERSION) KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) KIND=$(KIND) KUBECTL=$(KUBECTL) KUSTOMIZE=$(KUSTOMIZE) GINKGO=$(GINKGO) USE_EXISTING_CLUSTER=$(USE_EXISTING_CLUSTER) IMAGE_TAG=$(IMG) ARTIFACTS=$(ARTIFACTS) ./hack/e2e-test.sh

.PHONY: test-e2e-gang-scheduling-was
test-e2e-gang-scheduling-was: kustomize manifests fmt vet ginkgo kind-image-build ## Run native Kubernetes workload-aware scheduling E2E tests
	SCHEDULER_PROVIDER=kubernetes E2E_KIND_VERSION=$(E2E_KIND_VERSION) KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) KIND=$(KIND) KUBECTL=$(KUBECTL) KUSTOMIZE=$(KUSTOMIZE) GINKGO=$(GINKGO) USE_EXISTING_CLUSTER=$(USE_EXISTING_CLUSTER) IMAGE_TAG=$(IMG) ARTIFACTS=$(ARTIFACTS) ./hack/e2e-test.sh

.PHONY: lint
lint: golangci-lint ## Run golangci-lint linter & yamllint
	$(GOLANGCI_LINT) run --timeout 15m0s

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	$(GOLANGCI_LINT) run --fix

.PHONY: lint-api
lint-api: golangci-lint-kal
	$(GOLANGCI_LINT_KAL) run -v --config $(PROJECT_DIR)/.golangci-kal.yml
	
.PHONY: lint-api-fix
lint-api-fix: golangci-lint-kal
	$(GOLANGCI_LINT_KAL) run -v --config $(PROJECT_DIR)/.golangci-kal.yml --fix

PATHS_TO_VERIFY := config/components api client-go site/ charts/
.PHONY: verify
verify: gomod-verify lint lint-api fmt-verify toc-verify manifests generate prepare-release-branch update-helm helm-verify
	git --no-pager diff --exit-code $(PATHS_TO_VERIFY)
	if git ls-files --exclude-standard --others $(PATHS_TO_VERIFY) | grep -q . ; then exit 1; fi

##@ Build
.PHONY: build
build: manifests fmt vet ## Build manager binary.
	$(GO_BUILD_ENV) $(GO_CMD) build -ldflags="$(LD_FLAGS)" -o bin/manager cmd/main.go

.PHONY: run
run: manifests fmt vet ## Run a controller from your host.
	$(GO_CMD) run ./cmd/main.go

.PHONY: image-build
image-build:
	$(if $(PUSH),mkdir -p "$(dir $(IMAGE_BUILD_METADATA))")
	$(IMAGE_BUILD_CMD) -t $(IMG) \
		--platform=$(PLATFORMS) \
		--build-arg BASE_IMAGE=$(BASE_IMAGE) \
		--build-arg BUILDER_IMAGE=$(BUILDER_IMAGE) \
		--build-arg CGO_ENABLED=$(CGO_ENABLED) \
		--build-arg GIT_TAG=$(GIT_TAG) \
		--build-arg GIT_COMMIT=$(GIT_COMMIT) \
		--output=type=$(OUTPUT_TYPE) \
		$(PUSH) \
		$(if $(PUSH),--metadata-file "$(IMAGE_BUILD_METADATA)") \
		$(IMAGE_BUILD_EXTRA_OPTS) ./

.PHONY: image-push
image-push: PUSH=--push
image-push: image-build

.PHONY: docker-buildx
docker-buildx: ## Build and push docker image for the manager for cross-platform support
	- $(CONTAINER_TOOL) buildx create --name project-v3-builder --use
	- $(MAKE) image-build PUSH=$(PUSH)
	- $(CONTAINER_TOOL) buildx rm project-v3-builder

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

clean-manifests = (cd config/manager && $(KUSTOMIZE) edit set image controller=$(STAGING_IMAGE_REGISTRY)/lws/$(IMAGE_NAME):$(RELEASE_BRANCH))

.PHONY: install
install: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	$(KUSTOMIZE) build config/crd | $(KUBECTL) create -f -

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	$(KUSTOMIZE) build config/crd | $(KUBECTL) delete --ignore-not-found=$(ignore-not-found) -f -

.PHONY: deploy
deploy: manifests kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	cd config/manager && $(KUSTOMIZE) edit set image controller=${IMG}
	$(KUSTOMIZE) build config/default | $(KUBECTL) apply --server-side --force-conflicts -f -

.PHONY: undeploy
undeploy: ## Undeploy controller from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	$(KUSTOMIZE) build config/default | $(KUBECTL) delete --ignore-not-found=$(ignore-not-found) -f -

.PHONY: helm-chart-push
helm-chart-push: yq helm crds oras
	EXTRA_TAG="$(EXTRA_TAG)" GIT_TAG="$(GIT_TAG)" IMAGE_BUILD_METADATA="$(IMAGE_BUILD_METADATA)" IMAGE_REGISTRY="$(IMAGE_REGISTRY)" HELM_CHART_REPO="$(HELM_CHART_REPO)" IMAGE_REPO="$(IMAGE_REPO)" HELM="$(HELM)" YQ="$(YQ)" ORAS="$(ORAS)" ./hack/push-chart.sh

##@ Build Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p $(LOCALBIN)

## Tool Binaries
KUBECTL ?= kubectl
KUSTOMIZE ?= $(LOCALBIN)/kustomize
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest

## Tool Versions
KUSTOMIZE_VERSION ?= v5.2.1
CONTROLLER_TOOLS_VERSION ?= v0.22.0
HELM_VERSION ?= v3.19.0
HELM_UNITTEST_VERSION ?= v1.2.1
# Use go.mod go version as a single source of truth of Ginkgo version.
GINKGO_VERSION ?= $(shell go list -m -f '{{.Version}}' github.com/onsi/ginkgo/v2)

.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Download kustomize locally if necessary. If wrong version is installed, it will be removed before downloading.
$(KUSTOMIZE): $(LOCALBIN)
	@if test -x $(LOCALBIN)/kustomize && ! $(LOCALBIN)/kustomize version | grep -q $(KUSTOMIZE_VERSION); then \
		echo "$(LOCALBIN)/kustomize version is not expected $(KUSTOMIZE_VERSION). Removing it before installing."; \
		rm -rf $(LOCALBIN)/kustomize; \
	fi
	test -s $(LOCALBIN)/kustomize || GOBIN=$(LOCALBIN) GO111MODULE=on $(GO_CMD) install sigs.k8s.io/kustomize/kustomize/v5@$(KUSTOMIZE_VERSION)

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary. If wrong version is installed, it will be overwritten.
$(CONTROLLER_GEN): $(LOCALBIN)
	test -s $(LOCALBIN)/controller-gen && $(LOCALBIN)/controller-gen --version | grep -q $(CONTROLLER_TOOLS_VERSION) || \
	GOBIN=$(LOCALBIN) $(GO_CMD) install sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_TOOLS_VERSION)

.PHONY: envtest
envtest: $(ENVTEST) ## Download envtest-setup locally if necessary.
$(ENVTEST): $(LOCALBIN)
	test -s $(LOCALBIN)/setup-envtest || GOBIN=$(LOCALBIN) $(GO_CMD) install sigs.k8s.io/controller-runtime/tools/setup-envtest@latest

GINKGO = $(shell pwd)/bin/ginkgo
.PHONY: ginkgo
ginkgo: ## Download ginkgo locally if necessary.
	test -s $(LOCALBIN)/ginkgo || \
	GOBIN=$(LOCALBIN) $(GO_CMD) install github.com/onsi/ginkgo/v2/ginkgo@$(GINKGO_VERSION)

GOLANGCI_LINT_KAL = $(shell pwd)/bin/golangci-lint-kube-api-linter
.PHONY: golangci-lint-kal
golangci-lint-kal: golangci-lint ## Build golangci-lint-kal from custom configuration.
	cd $(PROJECT_DIR)/hack; GOTOOLCHAIN=go1.27.0 $(GOLANGCI_LINT) custom; mv bin/golangci-lint-kube-api-linter $(PROJECT_DIR)/bin/

GOTESTSUM = $(shell pwd)/bin/gotestsum
.PHONY: gotestsum
gotestsum: ## Download gotestsum locally if necessary.
	test -s $(LOCALBIN)/gotestsum || \
	GOBIN=$(LOCALBIN) $(GO_CMD) install gotest.tools/gotestsum@v1.8.2

# Use same code-generator version as k8s.io/api
CODEGEN_VERSION := $(shell $(GO_CMD) list -m -f '{{.Version}}' k8s.io/api)
CODEGEN = $(shell pwd)/bin/code-generator
CODEGEN_ROOT = $(shell $(GO_CMD) env GOMODCACHE)/k8s.io/code-generator@$(CODEGEN_VERSION)
.PHONY: code-generator
code-generator:
	@GOBIN=$(PROJECT_DIR)/bin GO111MODULE=on $(GO_CMD) install k8s.io/code-generator/cmd/client-gen@$(CODEGEN_VERSION)
	cp -f $(CODEGEN_ROOT)/generate-groups.sh $(PROJECT_DIR)/bin/
	cp -f $(CODEGEN_ROOT)/generate-internal-groups.sh $(PROJECT_DIR)/bin/
	cp -f $(CODEGEN_ROOT)/kube_codegen.sh $(PROJECT_DIR)/bin/

.PHONY: site-snapshots
site-snapshots: ## Generate versioned docs from release branches; see site/README.md.
	python3 hack/releasing/snapshot-docs.py $(DOCS_SNAPSHOT_ARGS)

.PHONY: site-server
site-server: hugo site-snapshots
	(cd site; PATH="$(PROJECT_DIR)/site/node_modules/.bin:$$PATH" $(HUGO) server --source _generated --destination ../public --cleanDestinationDir)

.PHONY: site-build
site-build: hugo site-snapshots
	(cd site; PATH="$(PROJECT_DIR)/site/node_modules/.bin:$$PATH" $(HUGO) --source _generated --destination ../public --cleanDestinationDir --gc --minify)

.PHONY: site-test
site-test: ## Test docs snapshots without network access or Hugo.
	python3 hack/releasing/test_snapshot_docs.py

##@ Release
.PHONY: artifacts
artifacts: kustomize helm yq
	cd config/manager && $(KUSTOMIZE) edit set image controller=${IMG}
	if [ -d artifacts ]; then rm -rf artifacts; fi
	mkdir -p artifacts
	$(KUSTOMIZE) build config/default -o artifacts/manifests.yaml
	@$(call clean-manifests)
	# Package the Helm chart from a temporary copy to avoid mutating charts/lws/values.yaml
	tmpdir=$$(mktemp -d); \
	trap 'rm -rf "$$tmpdir"' EXIT; \
	cp -R charts/lws "$$tmpdir/lws"; \
	$(YQ) e '.image.manager.repository = "$(IMAGE_REPO)" | .image.manager.tag = "$(GIT_TAG)" | .image.manager.pullPolicy = "IfNotPresent"' -i "$$tmpdir/lws/values.yaml"; \
	$(HELM) package --version $(GIT_TAG) --app-version $(GIT_TAG) "$$tmpdir/lws" -d artifacts/; \
	mv artifacts/lws-$(GIT_TAG).tgz artifacts/lws-chart-$(GIT_TAG).tgz

.PHONY: prepare-release-branch
prepare-release-branch: yq kustomize ## Prepare the release branch with the release version.
	$(SED) -r 's/v[0-9]+\.[0-9]+\.[0-9]+/$(RELEASE_VERSION)/g' -i README.md -i site/hugo.toml
	$(SED) -r 's/(githubbranch = ")[^"]*/\1$(RELEASE_BRANCH)/' -i site/hugo.toml
	$(SED) -r 's/--version="v?[0-9]+\.[0-9]+\.[0-9]+/--version="$(CHART_VERSION)/g' -i charts/lws/README.md
	$(YQ) e '.appVersion = "$(RELEASE_VERSION)"' -i charts/lws/Chart.yaml
	@$(call clean-manifests)
	# Refresh snapshots after updating the chart appVersion.
	$(MAKE) helm-update-snapshots

.PHONY: prometheus
prometheus:
	$(KUBECTL) apply --server-side -k config/prometheus

.PHONY: toc-update
toc-update:
	./hack/update-toc.sh

.PHONY: toc-verify
toc-verify:
	./hack/update-toc.sh --dryrun

.PHONY: generate-apiref
generate-apiref: genref
	cd $(PROJECT_DIR)/hack/genref/ && $(GENREF) -o $(PROJECT_DIR)/site/content/en/docs/reference --include leaderworkerset,disaggregatedset

HELM = $(PROJECT_DIR)/bin/helm
.PHONY: helm
helm: ## Download helm locally if necessary.
	GOBIN=$(PROJECT_DIR)/bin GO111MODULE=on $(GO_CMD) install helm.sh/helm/v3/cmd/helm@$(HELM_VERSION)

HELM_PLUGINS_DIR = $(PROJECT_DIR)/bin/helm-plugins
HELM_CACHE_DIR = $(PROJECT_DIR)/bin/helm-cache
HELM_ENV = HELM_PLUGINS=$(HELM_PLUGINS_DIR) HELM_CACHE_HOME=$(HELM_CACHE_DIR)
.PHONY: helm-unittest-plugin
helm-unittest-plugin: helm
	@if [ "$$($(HELM_ENV) $(HELM) plugin list 2>/dev/null | awk '$$1=="unittest"{print "v"$$2}')" != "$(HELM_UNITTEST_VERSION)" ]; then \
		$(HELM_ENV) $(HELM) plugin uninstall unittest >/dev/null 2>&1 || true; \
		$(HELM_ENV) $(HELM) plugin install https://github.com/helm-unittest/helm-unittest.git --version $(HELM_UNITTEST_VERSION) || \
			{ $(HELM_ENV) $(HELM) plugin uninstall unittest >/dev/null 2>&1; exit 1; }; \
	fi

.PHONY: helm-unittest
helm-unittest: update-helm helm-unittest-plugin ## Run Helm chart unit tests (helm-unittest plugin).
	$(HELM_ENV) $(HELM) unittest charts/lws --strict

.PHONY: helm-update-snapshots
helm-update-snapshots: update-helm helm-unittest-plugin ## Update Helm chart unit test snapshots.
	$(HELM_ENV) $(HELM) unittest charts/lws --strict --update-snapshot

.PHONY: helm-verify
helm-verify: update-helm helm helm-unittest ## Verify the Helm chart and generated RBAC templates.
	$(HELM) lint charts/lws --kube-version $(ENVTEST_K8S_VERSION)
	$(HELM) template charts/lws --kube-version $(ENVTEST_K8S_VERSION) >/dev/null

YQ = $(PROJECT_DIR)/bin/yq
.PHONY: yq
yq: ## Download yq locally if necessary.
	GOBIN=$(PROJECT_DIR)/bin GO111MODULE=on $(GO_CMD) install github.com/mikefarah/yq/v4@v4.45.1


HUGO = $(PROJECT_DIR)/bin/hugo
.PHONY: hugo
hugo:
	@GOBIN=$(PROJECT_DIR)/bin CGO_ENABLED=1 $(GO_CMD) install -tags extended github.com/gohugoio/hugo@v0.152.2

.PHONY: crds
crds: kustomize yq # update helm CRD files
	$(KUSTOMIZE) build config/default \
	| $(YQ) 'select(.kind == "CustomResourceDefinition" and .metadata.name == "leaderworkersets.leaderworkerset.x-k8s.io")' \
	> charts/lws/crds/leaderworkerset.x-k8s.io_leaderworkersets.yaml
	@test -s charts/lws/crds/leaderworkerset.x-k8s.io_leaderworkersets.yaml \
		|| { echo "ERROR: leaderworkerset CRD missing from kustomize output"; exit 1; }
	$(KUSTOMIZE) build config/default \
	| $(YQ) 'select(.kind == "CustomResourceDefinition" and .metadata.name == "disaggregatedsets.disaggregatedset.x-k8s.io")' \
	> charts/lws/crds/disaggregatedset.x-k8s.io_disaggregatedsets.yaml
	@test -s charts/lws/crds/disaggregatedset.x-k8s.io_disaggregatedsets.yaml \
		|| { echo "ERROR: disaggregatedset CRD missing from kustomize output"; exit 1; }
	$(KUSTOMIZE) build config/default \
	| $(YQ) 'select(.kind == "CustomResourceDefinition" and .metadata.name == "disaggregatedsetrolescalers.disaggregatedset.x-k8s.io")' \
	> charts/lws/crds/disaggregatedset.x-k8s.io_disaggregatedsetrolescalers.yaml
	@test -s charts/lws/crds/disaggregatedset.x-k8s.io_disaggregatedsetrolescalers.yaml \
		|| { echo "ERROR: disaggregatedsetrolescaler CRD missing from kustomize output"; exit 1; }
