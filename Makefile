# Version to use for building/releasing artifacts
VERSION ?= dev
# Image URL to use all building/pushing image targets
IMG_NAME ?= docker.io/syntasso/kratix-platform
QUICKSTART_TAG ?= docker.io/syntasso/kratix-platform-quickstart:latest
IMG_VERSION ?= ${VERSION}
IMG_TAG ?= ${IMG_NAME}:${IMG_VERSION}
IMG_MIRROR ?= syntassodev/kratix-platform:${VERSION}
# Version of the worker-resource-builder binary to build and release
WRB_VERSION ?= 0.0.0
# Produce CRDs that work back to Kubernetes 1.11 (no version conversion)
CRD_OPTIONS ?= "crd:ignoreUnexportedFields=true"
# Enable buildkit for docker
DOCKER_BUILDKIT ?= 1
export DOCKER_BUILDKIT

# Recreate Kind Clusters by default
RECREATE ?= true
export RECREATE

# Only pass --recreate when RECREATE=true
RECREATE_FLAG := $(if $(filter true,$(RECREATE)),--recreate,)

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

PROJECT_DIR := $(shell dirname $(abspath $(lastword $(MAKEFILE_LIST))))

all: build

##@ General

# The help target prints out all targets with their descriptions organized
# beneath their categories. The categories are represented by '##@' and the
# target descriptions by '##'. The awk commands is responsible for reading the
# entire set of makefiles included in this invocation, looking for lines of the
# file as xyz: ## something, and then pretty-format the target and help. Then,
# if there's a line with ##@ something, that gets pretty-printed as a category.
# More info on the usage of ANSI control characters for terminal formatting:
# https://en.wikipedia.org/wiki/ANSI_escape_code#SGR_parameters
# More info on the awk command:
# http://linuxcommand.org/lc3_adv_awk.php

help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Kubebuilder

manifests: controller-gen yq ## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.
	$(CONTROLLER_GEN) $(CRD_OPTIONS) rbac:roleName=manager-role webhook paths="./..." output:crd:artifacts:config=config/crd/bases
	# Keep null-valued metadata keys visible to CEL instead of pruning them before validation.
	$(YQ) -i '(.spec.versions[].schema.openAPIV3Schema.properties.spec.properties.resource.properties.metadata.additionalProperties) |= (.nullable = true | .additionalProperties.nullable = true)' config/crd/bases/platform.kratix.io_dryruns.yaml

generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./..."

generate-fakes:
	go generate ./...

##@ Environment

teardown: ## Delete all Kratix resources from the Platform cluster
	./scripts/teardown

fast-quick-start: teardown ## Install Kratix without recreating the local clusters
	RECREATE=false make quick-start

quick-start: generate distribution ## Recreates the clusters and install Kratix
	VERSION=dev DOCKER_BUILDKIT=1 ./scripts/quick-start.sh $(RECREATE_FLAG)  --local --git-and-bucket

prepare-platform-as-destination: ## Installs flux onto platform cluster and registers as a destination
	./scripts/register-destination --with-label environment=platform --context kind-platform --name platform-cluster

single-cluster: distribution ## Deploys Kratix on a single cluster
	VERSION=dev DOCKER_BUILDKIT=1 ./scripts/quick-start.sh $(RECREATE_FLAG)  --local --single-cluster

dev-env: quick-start prepare-platform-as-destination ## Quick-start + prepare-platform-as-destination

install-cert-manager: ## Install cert-manager on the platform cluster; used in the helm test
	kubectl apply -f https://github.com/cert-manager/cert-manager/releases/download/v1.15.0/cert-manager.yaml
	kubectl wait --for condition=available -n cert-manager deployment/cert-manager --timeout 120s
	kubectl wait --for condition=available -n cert-manager deployment/cert-manager-cainjector --timeout 120s
	kubectl wait --for condition=available -n cert-manager deployment/cert-manager-webhook --timeout 120s

s5cmd-cli: ## Install the s5cmd S3 CLI into ./bin, preconfigured for the local bucket
	mkdir -p bin
	$(call get-s5cmd-cli)

bucket-env: ## Print the bucket env vars for other S3 tools. Apply with: eval "$(make -s bucket-env)"
	@./scripts/s5cmd print-env

##@ Container Images

kind-load-image: docker-build ## Load locally built image into KinD
	kind load docker-image ${IMG_TAG} --name platform
	kind load docker-image ${IMG_MIRROR} --name platform

build-and-load-kratix: kind-load-image ## Build kratix container image and reloads
	kubectl rollout restart deployment -n kratix-platform-system -l control-plane=controller-manager

##@ Build

# Generate manifests for distributed installation
build: generate fmt vet ## Build manager binary.
	CGO_ENABLED=0 go build -o bin/manager cmd/main.go

run: manifests generate fmt vet ## Run a controller from your host.
	go run ./cmd/main.go

debug-run: manifests generate fmt vet ## Run a controller in debug mode from your host
	dlv --listen=:2345 --headless=true --api-version=2 --accept-multiclient debug ./main.go

docker-build: ## Build docker image with the manager.
	@if [ "$${CI:-false}" = "true" ] && docker image inspect ${IMG_TAG} >/dev/null 2>&1; then \
		echo "CI: image already loaded in the runner, re-tagging and skipping build"; \
	else \
		docker build -t ${QUICKSTART_TAG} -t ${IMG_MIRROR} -t ${IMG_TAG} -t ${IMG_NAME}:latest . ; \
	fi

export-image: docker-build ## Export image to filesystem.
	@IMAGE_EXPORT_PATH="$${IMAGE_EXPORT_PATH:-$$(mktemp -t kratix-XXXXXX.tar)}"; \
	docker save ${QUICKSTART_TAG} ${IMG_MIRROR} ${IMG_TAG} ${IMG_NAME}:latest -o "$${IMAGE_EXPORT_PATH}"; \
	echo "$${IMAGE_EXPORT_PATH}"

docker-build-and-push: ## Push multi-arch docker image with the manager.
	if ! docker buildx ls | grep -q "kratix-image-builder"; then \
		docker buildx create --name kratix-image-builder; \
	fi;
	docker buildx build --builder kratix-image-builder --push --platform linux/arm64,linux/amd64 -t ${QUICKSTART_TAG} -t ${IMG_TAG} -t ${IMG_NAME}:latest .
	docker buildx build --builder kratix-image-builder --push --platform linux/arm64,linux/amd64 -t ${IMG_MIRROR} .

# If not installed, use: go install github.com/goreleaser/goreleaser@latest
build-worker-resource-builder-binary: ## Uses the goreleaser config to generate binaries
	WRB_VERSION=${WRB_VERSION} WRB_ON_BRANCH=${WRB_ON_BRANCH} ./scripts/release-worker-resource-builder

.PHONY: install-mockgen
install-mockgen:
	@which mockgen > /dev/null || go install go.uber.org/mock/mockgen@latest

.PHONY: generate-mocks
generate-mocks: install-mockgen ## Generate mocks for testing
	go generate ./...



##@ Deployment

install: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	$(KUSTOMIZE) build config/crd | kubectl apply -f -

uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config.
	$(KUSTOMIZE) build config/crd | kubectl delete -f -

deploy: manifests kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	cd config/manager && $(KUSTOMIZE) edit set image controller=${IMG_TAG}
	echo "PIPELINE_ADAPTER_IMG=${IMG_TAG}" > config/manager/pipeline-adapter-config.properties
	$(KUSTOMIZE) build config/default | kubectl apply -f -

distribution: manifests kustomize ## Create a deployment manifest in /distribution/kratix.yaml
	cd config/manager && $(KUSTOMIZE) edit set image controller=${IMG_TAG}
	mkdir -p distribution
	echo "PIPELINE_ADAPTER_IMG=${IMG_TAG}" > config/manager/pipeline-adapter-config.properties
	$(KUSTOMIZE) build config/default --output distribution/kratix.yaml

release: distribution docker-build-and-push ## Create a release. Set VERSION env var to "vX.Y.Z-n".

undeploy: ## Undeploy controller from the K8s cluster specified in ~/.kube/config.
	$(KUSTOMIZE) build config/default | kubectl delete -f -

# go-get-tool will 'go get' any package $2 and install it to $1.
define go-get-tool
@[ -f $(1) ] || { \
set -e ;\
TMP_DIR=$$(mktemp -d) ;\
cd $$TMP_DIR ;\
go mod init tmp ;\
echo "Downloading $(2)" ;\
GOBIN=$(PROJECT_DIR)/bin go install $(2) ;\
rm -rf $$TMP_DIR ;\
}
endef

PLATFORM=$(shell uname -s | tr '[:upper:]' '[:lower:]')
GITEA_PLATFORM=$(PLATFORM)
ifeq ($(GITEA_PLATFORM),darwin)
	GITEA_PLATFORM=darwin-10.12
endif
ARCH=$(shell uname -m)
ifeq ($(PLATFORM),linux)
	ARCH=$(shell dpkg --print-architecture)
endif

define get-gitea-cli
@[ -f $(PROJECT_DIR)/bin/gitea ] || { \
curl --silent --output $(PROJECT_DIR)/bin/gitea https://dl.gitea.com/gitea/1.21.10/gitea-1.21.10-$(GITEA_PLATFORM)-$(ARCH); \
chmod +x $(PROJECT_DIR)/bin/gitea; \
}
endef
gitea-cli:
	mkdir -p bin
	$(call get-gitea-cli)

S5CMD_VERSION ?= v2.3.0-acb67716
# Release assets are named <os>-<arch>.tar.gz in s5cmd's own spelling: macOS/Linux,
# and 64bit for x86.
S5CMD_OS=Linux
ifeq ($(PLATFORM),darwin)
	S5CMD_OS=macOS
endif
S5CMD_ARCH=$(ARCH)
ifneq (,$(filter $(ARCH),x86_64 amd64))
	S5CMD_ARCH=64bit
endif

# bin/s5cmd is the wrapper in scripts/; the binary itself goes to bin/.s5cmd.
# Extracting via a temp dir keeps tar from following that symlink and overwriting
# the wrapper with the binary.
define get-s5cmd-cli
@[ -f $(PROJECT_DIR)/bin/.s5cmd ] || { \
tmp=$$(mktemp -d); \
curl --silent --location https://github.com/coreweave/s5cmd/releases/download/$(S5CMD_VERSION)/s5cmd_$(S5CMD_VERSION:v%=%)_$(S5CMD_OS)-$(S5CMD_ARCH).tar.gz \
| tar --extract --gzip --directory $$tmp s5cmd; \
mv $$tmp/s5cmd $(PROJECT_DIR)/bin/.s5cmd; \
rm -rf $$tmp; \
chmod +x $(PROJECT_DIR)/bin/.s5cmd; \
}
@ln -sf ../scripts/s5cmd $(PROJECT_DIR)/bin/s5cmd
endef

.PHONY: list
list:
	@$(MAKE) -pRrq -f $(lastword $(MAKEFILE_LIST)) : 2>/dev/null | awk -v RS= -F: '/^# File/,/^# Finished Make data base/ {if ($$1 !~ "^[#.]") {print $$1}}' | sort | egrep -v -e '^[^[:alnum:]]' -e '^$@$$'

##@ Tests
system-test: ## Recreate the clusters and run system tests
	make quick-start
	make -j4 run-system-test

fast-system-test: fast-quick-start ## Run the system tests without recreating the clusters
	make -j4 run-system-test

# kubebuilder-tools does not yet support darwin/arm64. The following is a workaround (see https://github.com/kubernetes-sigs/controller-runtime/issues/1657)
ARCH_FLAG =
ifeq ($(shell uname -sm),Darwin arm64)
	ARCH_FLAG = --arch=amd64
endif

.PHONY: test
# Four matches CI's runners. Some suites start an API server per process, so -p is heavy on a laptop.
test: GINKGO_PROCS = --procs=4
test: manifests generate fmt vet envtest ## Run unit tests.
	go test -tags=perf -run '^$$' ./test/system/v1
	KUBEBUILDER_ASSETS="$$($(ENVTEST) use -p path $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN))" go run ${GINKGO} ${GINKGO_FLAGS} ${GINKGO_PROCS} -r --coverprofile cover.out --skip-package=system,core,git

PLATFORM_CLUSTER_NAME ?= platform
core-test: quick-start run-core-test

run-core-test:
	cd test/core/assets/workflows/ && docker build -t syntasso/test-bundle-image:v0.1.0 .
	kind load docker-image syntasso/test-bundle-image:v0.1.0 --name ${PLATFORM_CLUSTER_NAME}
	go run ${GINKGO} ${GINKGO_FLAGS} test/core/

build-and-push-core-test-image: # for non-kind environment where images cannot be loaded
	cd test/core/assets/workflows/ && docker buildx build --builder kratix-image-builder --push --platform linux/arm64,linux/amd64 -t syntasso/test-bundle-image:v0.1.0 -t syntasso/test-bundle-image:v0.1.0 .

# Parallel ginkgo procs for the system suite. -p (one per CPU) overloads the
# kind apiserver on machines with many cores; override with GINKGO_PROCS=--procs=N.
GINKGO_PROCS ?= -p

RUN_SYSTEM_TESTS = PATH="$(PROJECT_DIR)/bin:${PATH}" PLATFORM_DESTINATION_IP=`docker inspect ${PLATFORM_CLUSTER_NAME}-control-plane | grep '"IPAddress": "172' | awk -F '"' '{print $$4}'` go run ${GINKGO} -v ${GINKGO_FLAGS} --coverprofile cover.out ${GINKGO_PROCS} --output-interceptor-mode=none

.PHONY: run-system-test
run-system-test: fmt vet ## Run the v1 and v1alpha1 system tests against clusters that are already up
	$(RUN_SYSTEM_TESTS) -r ./test/system/

.PHONY: run-system-test-v1
run-system-test-v1: fmt vet ## Run only the v1 system tests against clusters that are already up
	$(RUN_SYSTEM_TESTS) ./test/system/v1/

.PHONY: perf-test
perf-test: PLATFORM_CLUSTER_NAME = $(patsubst kind-%,%,$(or $(PLATFORM_CONTEXT),kind-platform))
perf-test: GINKGO_PROCS = --procs=1
perf-test: fmt vet ## Measure a manifests-only Promise rollout on an existing Kind cluster (PERF_N=100)
	$(RUN_SYSTEM_TESTS) --tags=perf --timeout=30m --label-filter=perf ./test/system/v1/

.PHONY: run-system-test-v1alpha1
run-system-test-v1alpha1: fmt vet ## Run only the v1alpha1 system tests against clusters that are already up
	$(RUN_SYSTEM_TESTS) ./test/system/

.PHONY: run-git-integration-test
run-git-integration-test: fmt vet ## Runs the integration test suite for the Git client
	@if [ "$${CI:-false}" != "true" ]; then \
		export TEST_GIT_WRITER_GITHUB_SSH_PRIVATE_KEY="$${TEST_GIT_WRITER_GITHUB_SSH_PRIVATE_KEY:-$$(lpass show 'Shared-Product Development /git-writer-test-rsa-rw' --field='Private Key' | base64)}"; \
		export TEST_GIT_WRITER_GITHUB_HTTP_PAT="$${TEST_GIT_WRITER_GITHUB_HTTP_PAT:-$$(lpass show 'Shared-Product Development /syntassodev ghcr read/write' --notes)}"; \
		export TEST_GIT_WRITER_GITHUB_APP_PRIVATE_KEY="$${TEST_GIT_WRITER_GITHUB_APP_PRIVATE_KEY:-$$(lpass show 'Shared-Product Development /GitHub App testing-git-writer' --notes | tail -n +6 | base64)}"; \
		export TEST_GIT_WRITER_GITHUB_APP_ID="$${TEST_GIT_WRITER_GITHUB_APP_ID:-2625348}"; \
		export TEST_GIT_WRITER_GITHUB_APP_INSTALLATION_ID="$${TEST_GIT_WRITER_GITHUB_APP_INSTALLATION_ID:-103412574}"; \
	fi; \
	go run ${GINKGO} ${GINKGO_FLAGS} -r --coverprofile cover.out ./test/git/

fmt: ## Run go fmt against code.
	go fmt ./...

vet: ## Run go vet against code.
	go vet ./...
	go vet -tags=perf ./test/system/v1

lint: golangci-lint # Lint with required config
	$(GOLANGCI_LINT) run --config=.golangci-required.yml

lint-all: # Lint with full config
	golangci-lint run --config=.golangci.yml

##@ Deprecated: will be deleted soon

# build-and-reload-kratix is deprecated in favor of build-and-load-kratix
build-and-reload-kratix: DEPRECATED ## Build and reload Kratix on local KinD cluster
	make kind-load-image
	kubectl rollout restart deployment -n kratix-platform-system kratix-platform-controller-manager

.SILENT: DEPRECATED
DEPRECATED:
	@echo
	@echo [WARN] Target has been deprecated. See Makefile for more information.
	@echo
	read -p 'Press any key to continue...'
	@echo


##@ Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p $(LOCALBIN)

## Tool Binaries
KUBECTL ?= kubectl
GINKGO = github.com/onsi/ginkgo/v2/ginkgo
KUSTOMIZE ?= $(LOCALBIN)/kustomize
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
GOLANGCI_LINT ?= $(LOCALBIN)/golangci-lint
YQ ?= $(LOCALBIN)/yq

## Tool Versions
KUSTOMIZE_VERSION ?= v5.8.3
CONTROLLER_TOOLS_VERSION ?= v0.23.0
GOLANGCI_LINT_VERSION ?= v2.14.0
YQ_VERSION ?= v4.55.1
ENVTEST_VERSION ?= release-0.24
ENVTEST_K8S_VERSION ?= 1.36.x

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))


.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Download kustomize locally if necessary.
$(KUSTOMIZE): $(LOCALBIN)
	$(call go-install-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v5,$(KUSTOMIZE_VERSION))

.PHONY: envtest
envtest: $(ENVTEST) ## Download setup-envtest locally if necessary.
$(ENVTEST): $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: yq
yq: $(YQ)
$(YQ): $(LOCALBIN)
	$(call go-install-tool,$(YQ),github.com/mikefarah/yq/v4,$(YQ_VERSION))

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint locally if necessary.
$(GOLANGCI_LINT): $(LOCALBIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))


# go-install-tool will 'go install' any package with custom target and name of binary, if it doesn't exist
# $1 - target path with name of binary
# $2 - package url which can be installed
# $3 - specific version of package
define go-install-tool
@[ -x "$(1)-$(3)" ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
rm -f $(1) || true ;\
GOBIN=$(LOCALBIN) go install $${package} ;\
mv $(1) $(1)-$(3) ;\
} ;\
ln -sf $(1)-$(3) $(1)
endef
