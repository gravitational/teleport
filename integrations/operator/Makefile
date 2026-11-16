# VERSION defines the project version for the bundle.
# Update this value when you upgrade the version of your project.
# To re-generate a bundle for another specific version without changing the standard setup, you can:
# - use the VERSION as arg of the bundle target (e.g make bundle VERSION=0.0.2)
# - use environment variables to overwrite this value (e.g export VERSION=0.0.2)
VERSION ?= 0.0.1

# Image URL to use all building/pushing image targets
IMG ?= teleport-operator:latest

# Include build.assets/versions.mk to get the latest same versions of tooling
# across all builds.
include ../../build.assets/versions.mk

# Setting SHELL to bash allows bash commands to be executed by recipes.
# This is a requirement for 'setup-envtest.sh' in the test target.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

# include BUILDBOX_VERSION, BUILDBOX and BUILDBOX_variant variables
include ../../build.assets/images.mk

# include setup-envtest binary
include ./envtest.mk

# Configure which compiler and buildbox to use
OS ?= $(shell go env GOOS)
# ARCH is the architecture of the current machine. For cross-compilation, use
# TARGETARCH instead.
ARCH ?= $(shell go env GOARCH)
# TARGETARCH is the architecture to build for, which may be different from the
# architecture of the current machine. Accepted values are: amd64, arm, arm64 and 386.
# For native builds ARCH == TARGETARCH.
TARGETARCH ?= $(ARCH)

ifeq ("$(OS)","linux")
ifeq ("$(TARGETARCH)","amd64")
COMPILER ?= x86_64-linux-gnu-gcc
PLATFORM_BUILDBOX ?= $(BUILDBOX)
else ifeq ("$(TARGETARCH)","386")
COMPILER ?= i686-linux-gnu-gcc
PLATFORM_BUILDBOX ?= $(BUILDBOX)
else ifeq ("$(TARGETARCH)","arm")
COMPILER ?= arm-linux-gnueabihf-gcc
PLATFORM_BUILDBOX ?= $(BUILDBOX_ARM)
else ifeq ("$(TARGETARCH)","arm64")
COMPILER ?= aarch64-linux-gnu-gcc
PLATFORM_BUILDBOX ?= $(BUILDBOX_ARM)
endif
endif

TEST_LOG_DIR ?= ${abspath ./test-logs}

.PHONY: all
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

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development


.PHONY: crd ## Single command to generate anything CRD-related (manifests and docs)
crd: crd-docs crd-manifests

.PHONY: generate
generate: generate-types crd ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.

generate-types: controller-gen
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./..."

crdgenfiles := $(wildcard crdgen/*.go)

.PHONY: crdgen ## Builds both crd and crd documentation protoc plugins.
crdgen: crdgen/build/protoc-gen-crd crdgen/build/protoc-gen-crd-docs

crdgen/build/%: crdgen/cmd/%/main.go crdgen/cmd/%/debug.go $(crdgenfiles)
	mkdir -p crdgen/build
	go build -o $@ github.com/gravitational/teleport/integrations/operator/crdgen/cmd/$*

# List of protos used for CRD generation.
# If you are adding a new resource, you will want to add your proto file here.
PROTOS = \
	teleport/loginrule/v1/loginrule.proto \
	teleport/accesslist/v1/accesslist.proto \
	teleport/legacy/types/types.proto \
	teleport/machineid/v1/bot.proto \
	teleport/workloadidentity/v1/resource.proto \
	teleport/autoupdate/v1/autoupdate.proto \
	teleport/summarizer/v1/summarizer.proto \
	teleport/accessmonitoringrules/v1/access_monitoring_rules.proto \
	teleport/crownjewel/v1/crownjewel.proto \
	teleport/scopes/joining/v1/token.proto \
	teleport/scopes/access/v1/role.proto \
	teleport/scopes/access/v1/assignment.proto

.PHONY: crd-manifests
crd-manifests: crdgen ## Generates CRD manifests using crdgen.
	@echo "## Generating CRD manifests"
# The wrappers.proto file needed for this generator exist only inside the go mod cache,
# so we retrieve the file path for the cached proto files with go mod tools.
	$(eval PROTOBUF_MOD_PATH := $(shell go mod download --json github.com/gogo/protobuf | awk -F: '/"Dir"/ { print $$2 }' | tr -d ' ",'))

	for proto in $(PROTOS); do \
		protoc \
			-I=../../api/proto \
			-I=$(PROTOBUF_MOD_PATH) \
			--plugin=./crdgen/build/protoc-gen-crd \
			--crd_out=:./config/crd/bases \
			"$${proto}"; \
	done

	rm -r ../../examples/chart/teleport-cluster/charts/teleport-operator/operator-crds/
	cp -r ./config/crd/bases/ ../../examples/chart/teleport-cluster/charts/teleport-operator/operator-crds

.PHONY: crd-docs
crd-docs: crdgen/build/protoc-gen-crd-docs ## Generate CRD reference docs.
	@echo "## Generating CRD documentation"
# The wrappers.proto file needed for this generator exist only inside the go mod cache,
# so we retrieve the file path for the cached proto files with go mod tools.
	$(eval PROTOBUF_MOD_PATH := $(shell go mod download --json github.com/gogo/protobuf | awk -F: '/"Dir"/ { print $$2 }' | tr -d ' ",'))

	for proto in $(PROTOS); do \
		protoc \
			-I=../../api/proto \
			-I=$(PROTOBUF_MOD_PATH) \
			--plugin=./crdgen/build/protoc-gen-crd-docs \
			--crd-docs_out=../../docs/pages/reference/infrastructure-as-code/operator-resources/ \
			"$${proto}"; \
	done

# crd-manifests-diff renders CRDs using crdgen in a temporary directory, then compares the rendered CRDs
# with the ones from the config/crd/base directory. Any difference causes a non-zero return code.
.PHONY: crd-manifests-diff
crd-manifests-diff: crdgen
	@echo "## Checking if CRD manifests changed"
	$(eval PROTOBUF_MOD_PATH := $(shell go mod download --json github.com/gogo/protobuf | awk -F: '/"Dir"/ { print $$2 }' | tr -d ' ",'))
	$(eval CRD_OUT_PATH := $(shell mktemp -d))

	for proto in $(PROTOS); do \
		protoc \
			-I=../../api/proto/ \
			-I=$(PROTOBUF_MOD_PATH) \
			--plugin=./crdgen/build/protoc-gen-crd \
			--crd_out=$(CRD_OUT_PATH) \
			"$${proto}"; \
	done

	diff -N config/crd/bases $(CRD_OUT_PATH);\
	EXIT_CODE=$$?;\
	rm -rf $(CRD_OUT_PATH) $(CUSTOM_IMPORTS_TMP_DIR);\
	exit $$EXIT_CODE

# This is a helper to dump a request sent to crdgen.
# See crdgen/DEBUG.md for instruction on how to use this target to replay crdgen with a debugger attached.
.PHONY: debug-dump-request
debug-dump-request:
	$(eval PROTOBUF_MOD_PATH := $(shell go mod download --json github.com/gogo/protobuf | awk -F: '/"Dir"/ { print $$2 }' | tr -d ' ",'))
	for proto in $(PROTOS); do \
		protoc \
			-I=../../api/proto/ \
			-I=$(PROTOBUF_MOD_PATH) \
			--plugin=./crdgen/hack/protoc-gen-dump \
			--dump_out="." \
			"$${proto}"; \
	done

$(TEST_LOG_DIR):
	mkdir -p $(TEST_LOG_DIR)

.PHONY: test
test: generate | $(TEST_LOG_DIR) ## Run tests.
	$(MAKE) --no-print-directory test-ci

# CI tests the committed generated code. Regenerating first costs minutes and nothing diffs the result, while Lint's
# crds-up-to-date already checks the CRDs.
.PHONY: test-ci
test-ci: $(ENVTEST) | $(TEST_LOG_DIR)
test-ci: export KUBEBUILDER_ASSETS=$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) -p path)
test-ci:
	gotestsum --junitfile $(TEST_LOG_DIR)/unit-tests-operator.xml --jsonfile $(TEST_LOG_DIR)/unit-tests-operator.json

.PHONY: echo-kubebuilder-assets
echo-kubebuilder-assets:
	@echo KUBEBUILDER_ASSETS=$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) -p path)

# Compiles exactly what test-ci builds. -exec true links the test binaries without running them, and go test never
# caches results of -exec runs.
.PHONY: warm-test-ci
warm-test-ci:
	go test -exec true ./...

##@ Build

.PHONY: build
build: generate ## Build manager binary.
	go build -trimpath -tags "kustomize_disable_go_plugin_support" -o bin/manager main.go namespace.go config.go

.PHONY: docker-build
docker-build: OS = linux
docker-build: ## Build docker image with the manager.
	docker buildx build --platform="$(OS)/$(ARCH)" \
		--build-arg GOLANG_VERSION=$(GOLANG_VERSION) \
		--build-arg PROTOC_VERSION=$(PROTOC_VERSION) \
		--build-arg BUILDARCH=$(ARCH) \
		--build-arg TARGETARCH=$(TARGETARCH) \
		--build-arg COMPILER_NAME=$(COMPILER) -t ${IMG} --load ../.. -f ./Dockerfile

.PHONY: docker-push
docker-push: ## Push docker image with the manager.
	docker push ${IMG}

##@ Build Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p $(LOCALBIN)

## Tool Binaries
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen

## Tool Versions
CONTROLLER_TOOLS_VERSION ?= v0.23.0

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN): $(LOCALBIN)
	GOBIN=$(LOCALBIN) go install sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_TOOLS_VERSION)

# The target below is used to create an operator build, a local test cluster and run it.
# This uses k3d, if you want to use kind, feel free to contribute an alternative taget.
# When running from scratch, run k3d cluster create k3s-default to first create your k3d cluster.
#
# By default, this uses a released Teleport image.
# To use it you must set `TELEPORT_VERSION=X.Y.Z`, with "X.Y.Z" being an existing release.
# To use a locally built Teleport image instead, override TELEPORT_IMAGE and TELEPORT_IMAGE_VERSION:
#   make k3d-deploy TELEPORT_IMAGE=teleport TELEPORT_IMAGE_VERSION=19.0.0-dev-arm64
#
# When TELEPORT_IMAGE is overridden from its default, a local build is assumed:
# the local image is imported into k3d and TELEPORT_UNSTABLE_SCOPES=true is set.
#
# For enterprise builds, also set ENTERPRISE=1:
#   make k3d-deploy ENTERPRISE=1 TELEPORT_IMAGE=teleport TELEPORT_IMAGE_VERSION=19.0.0-dev-arm64
#
# When using a local build, you must:
#   1. Build the teleport image first (make image from repo root)
#   2. For enterprise images, create the license secret before deploying:
#      kubectl -n test create secret generic license --from-file=license.pem=e/fixtures/license-all-features.pem
K3D_CLUSTER_NAME ?= k3s-default
GIT_HASH := $(shell git rev-parse --short HEAD)
GIT_DIRTY := $(shell git diff-index --quiet HEAD -- || echo "dirty")
TIMESTAMP := $(shell date +%Y%m%d%H%M%S)
TELEPORT_VERSION ?= 19.0.0-dev
TELEPORT_IMAGE_DEFAULT := public.ecr.aws/gravitational/teleport-distroless
TELEPORT_IMAGE ?= $(TELEPORT_IMAGE_DEFAULT)
TELEPORT_IMAGE_VERSION ?= 18.11.7
LOCAL_BUILD := $(if $(filter-out $(TELEPORT_IMAGE_DEFAULT),$(TELEPORT_IMAGE)),1,)
ARCH ?= $(shell go env GOARCH)

.PHONY: k3d-deploy
k3d-deploy: VERSION := $(TELEPORT_VERSION)-$(GIT_HASH)$(if $(GIT_DIRTY),-$(TIMESTAMP))
k3d-deploy: IMG := public.ecr.aws/gravitational-staging/teleport-operator:$(VERSION)
k3d-deploy: export KUBECONFIG := $(shell mktemp)
k3d-deploy: generate docker-build
	echo "Using KUBECONFIG: $(KUBECONFIG)"
	# check that the cluster exists and build a kubeconfig
	k3d kubeconfig get $(K3D_CLUSTER_NAME) > "$(KUBECONFIG)"
	#
	cat "$(KUBECONFIG)"
	# Import container images
ifeq ($(LOCAL_BUILD),1)
	k3d image import -c $(K3D_CLUSTER_NAME) $(IMG) $(TELEPORT_IMAGE):$(TELEPORT_IMAGE_VERSION) --mode direct
else
	k3d image import -c $(K3D_CLUSTER_NAME) $(IMG) --mode direct
endif
	kubectl create namespace test --dry-run=client -o yaml | kubectl apply -f -

	$(if $(ENTERPRISE), kubectl -n test create secret generic license --from-file=/var/lib/teleport/license.pem --dry-run=client -o yaml | kubectl replace --force -f -)
	
	# deploy a teleport cluster with the operator
	# To add feature flags, append --set "extraEnv[N].name=..." lines below.
	KUBECONFIG=$(KUBECONFIG) helm upgrade \
		--install --create-namespace --namespace=test \
		teleport-cluster ../../examples/chart/teleport-cluster \
		--set "clusterName=test" \
		--set "operator.enabled=true" \
		--set "teleportVersionOverride=$(TELEPORT_IMAGE_VERSION)" \
		--set "operator.teleportVersionOverride=$(VERSION)" \
		--set "operator.image=$(subst :$(VERSION),,$(IMG))" \
		--set "extraEnv[0].name=TELEPORT_UNSTABLE_SCOPES" \
		--set "extraEnv[0].value=yes" \
		$(if $(LOCAL_BUILD),--set "image=$(TELEPORT_IMAGE)") \
		$(if $(ENTERPRISE),--set "enterprise=true") \
		$(if $(and $(ENTERPRISE),$(LOCAL_BUILD)),--set "enterpriseImage=$(TELEPORT_IMAGE)")

	rm $$KUBECONFIG
