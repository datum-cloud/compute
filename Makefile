# Image URL to use all building/pushing image targets
IMG ?= controller:latest
# ENVTEST_K8S_VERSION refers to the version of kubebuilder assets to be downloaded by envtest binary.
ENVTEST_K8S_VERSION = 1.31.0

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

# CONTAINER_TOOL defines the container tool to be used for building images.
# Be aware that the target commands are only tested with Docker which is
# scaffolded by default. However, you might want to replace it to use other
# tools. (i.e. podman)
CONTAINER_TOOL ?= docker

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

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

##@ Development

.PHONY: manifests
manifests: controller-gen ## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.
	$(CONTROLLER_GEN) rbac:roleName=compute crd:generateEmbeddedObjectMeta=true webhook paths="./..." output:crd:artifacts:config=config/base/crd/bases output:rbac:artifacts:config=config/components/controller_rbac output:webhook:artifacts:config=config/base/webhook

.PHONY: generate
generate: controller-gen defaulter-gen
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./..."
	$(DEFAULTER_GEN) ./internal/config --output-file=zz_generated.defaults.go

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: test
test: manifests generate fmt vet envtest interpreter-test ## Run tests.
	KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" go test $$(go list ./... | grep -v /e2e) -coverprofile cover.out

.PHONY: test-race
test-race: envtest ## Run the controller tests with the race detector.
	KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" go test -race ./internal/controller/...

.PHONY: test-console
test-console: ## Run the console session client's tests with the race detector, and the browser build's tests under Node.
	go test -race ./internal/consoleclient/... ./internal/cmd/compute/exec/...
	PATH="$$(go env GOROOT)/lib/wasm:$$PATH" GOOS=js GOARCH=wasm go test ./cmd/console-wasm/...

.PHONY: interpreter-test
interpreter-test: karmadactl ## Validate Karmada resource interpreter customizations.
	$(KARMADACTL) interpret -f config/components/federation/workloaddeployment-interpreter.yaml --check
	KARMADACTL=$(KARMADACTL) test/interpreter/instanceconsolesession.sh
	@out="$$($(KARMADACTL) interpret -f config/components/federation/workloaddeployment-interpreter.yaml --operation retain --desired-file test/interpreter/workloaddeployment-retain-desired.yaml --observed-file test/interpreter/workloaddeployment-retain-observed.yaml)"; \
	if ! grep -q "replicas: 1" <<<"$$out"; then \
	  printf '%s\n' "$$out"; \
	  printf '%s\n' "expected manual WorkloadDeployment replicas to be 1"; \
	  exit 1; \
	fi
	@out="$$($(KARMADACTL) interpret -f config/components/federation/workloaddeployment-interpreter.yaml --operation retain --desired-file test/interpreter/workloaddeployment-retain-observed.yaml --observed-file test/interpreter/workloaddeployment-retain-desired.yaml)"; \
	if ! grep -q "replicas: 5" <<<"$$out"; then \
	  printf '%s\n' "$$out"; \
	  printf '%s\n' "expected manual WorkloadDeployment replicas to scale up to 5"; \
	  exit 1; \
	fi
	@out="$$($(KARMADACTL) interpret -f config/components/federation/workloaddeployment-interpreter.yaml --operation retain --desired-file test/interpreter/workloaddeployment-autoscaled-desired.yaml --observed-file test/interpreter/workloaddeployment-retain-observed.yaml)"; \
	if ! grep -q "replicas: 5" <<<"$$out"; then \
	  printf '%s\n' "$$out"; \
	  printf '%s\n' "expected autoscaled WorkloadDeployment replicas to remain 5"; \
	  exit 1; \
	fi
	@$(MAKE) --no-print-directory interpreter-test-dependency

# The dependency hook decides what the federation engine ships to cells, so it
# is exercised against karmadactl's own Lua sandbox rather than reviewed by eye.
# Each case asserts both what must be delivered and what must not be.
.PHONY: interpreter-test-dependency
interpreter-test-dependency: karmadactl
	@set -e; \
	customization=config/components/federation/workloaddeployment-interpreter.yaml; \
	run() { $(KARMADACTL) interpret -f $$customization --operation interpretDependency --observed-file "test/interpreter/dependency/$$1"; }; \
	expect_present() { \
	  if ! grep -q "$$2" <<<"$$3"; then \
	    printf '%s\n' "$$3"; \
	    printf 'case %s: expected %s in the interpreted dependencies\n' "$$1" "$$2"; \
	    exit 1; \
	  fi; \
	}; \
	expect_absent() { \
	  if grep -q "$$2" <<<"$$3"; then \
	    printf '%s\n' "$$3"; \
	    printf 'case %s: %s must not appear in the interpreted dependencies\n' "$$1" "$$2"; \
	    exit 1; \
	  fi; \
	}; \
	out="$$(run case-both.yaml)"; \
	for want in "name: app-config" "name: app-secret" "name: registry-creds" "namespace: ns-1c1f3c2a-1111-2222-3333-444455556666"; do \
	  expect_present case-both.yaml "$$want" "$$out"; \
	done; \
	for name in case-empty-array.yaml case-no-anno.yaml case-malformed.yaml; do \
	  out="$$(run $$name)"; \
	  expect_present "$$name" "\[\]" "$$out"; \
	done; \
	out="$$(run case-disallowed-kind.yaml)"; \
	expect_present case-disallowed-kind.yaml "name: ok" "$$out"; \
	expect_absent case-disallowed-kind.yaml "kind: Pod" "$$out"; \
	expect_absent case-disallowed-kind.yaml "kind: ServiceAccount" "$$out"; \
	out="$$(run case-dupes.yaml)"; \
	if [ "$$(grep -c 'name: dup' <<<"$$out")" != "1" ]; then \
	  printf '%s\n' "$$out"; \
	  printf 'case case-dupes.yaml: a repeated token must be interpreted once\n'; \
	  exit 1; \
	fi; \
	out="$$(run case-degenerate.yaml)"; \
	expect_present case-degenerate.yaml "name: good" "$$out"; \
	expect_absent case-degenerate.yaml "name: name-only" "$$out"; \
	expect_absent case-degenerate.yaml "name: noslash" "$$out"; \
	printf 'dependency interpretation: 7 cases OK\n'

# TODO(user): To use a different vendor for e2e tests, modify the setup under 'tests/e2e'.
# The default setup assumes Kind is pre-installed and builds/loads the Manager Docker image locally.
# Prometheus and CertManager are installed by default; skip with:
# - PROMETHEUS_INSTALL_SKIP=true
# - CERT_MANAGER_INSTALL_SKIP=true
.PHONY: test-e2e
test-e2e: manifests generate fmt vet ## Run the e2e tests. Expected an isolated environment using Kind.
	# @command -v kind >/dev/null 2>&1 || { \
	# 	echo "Kind is not installed. Please install Kind manually."; \
	# 	exit 1; \
	# }
	# @kind get clusters | grep -q 'kind' || { \
	# 	echo "No Kind cluster is running. Please start a Kind cluster before running the e2e tests."; \
	# 	exit 1; \
	# }
	# go test ./test/e2e/ -v -ginkgo.v

.PHONY: lint
lint: golangci-lint ## Run golangci-lint linter
	$(GOLANGCI_LINT) run

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	$(GOLANGCI_LINT) run --fix

##@ Build

.PHONY: build
build: manifests generate fmt vet ## Build manager binary.
	go build -o bin/manager cmd/main.go

CONSOLE_WASM ?= bin/console-session.wasm
CONSOLE_WASM_EXEC ?= bin/console-session-wasm_exec.js

.PHONY: build-console-wasm
build-console-wasm: ## Build the browser console session client and report its size.
	GOOS=js GOARCH=wasm go build -trimpath -ldflags="-s -w" -o $(CONSOLE_WASM) ./cmd/console-wasm
	install -m 0644 "$$(go env GOROOT)/lib/wasm/wasm_exec.js" $(CONSOLE_WASM_EXEC)
	@echo "$(CONSOLE_WASM): $$(wc -c < $(CONSOLE_WASM) | tr -d ' ') bytes raw," \
		"$$(gzip -9c $(CONSOLE_WASM) | wc -c | tr -d ' ') gzip," \
		"$$(if command -v brotli >/dev/null; then brotli -c $(CONSOLE_WASM) | wc -c | tr -d ' '; else echo n/a; fi) brotli"

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host.
	go run ./cmd/main.go -health-probe-bind-address 0 --server-config ./config/overlays/dev/config.yaml

# If you wish to build the manager image targeting other platforms you can use the --platform flag.
# (i.e. docker build --platform linux/arm64). However, you must enable docker buildKit for it.
# More info: https://docs.docker.com/develop/develop-images/build_enhancements/
.PHONY: docker-build
docker-build: ## Build docker image with the manager.
	$(CONTAINER_TOOL) build -t ${IMG} .

.PHONY: docker-push
docker-push: ## Push docker image with the manager.
	$(CONTAINER_TOOL) push ${IMG}

# PLATFORMS defines the target platforms for the manager image be built to provide support to multiple
# architectures. (i.e. make docker-buildx IMG=myregistry/mypoperator:0.0.1). To use this option you need to:
# - be able to use docker buildx. More info: https://docs.docker.com/build/buildx/
# - have enabled BuildKit. More info: https://docs.docker.com/develop/develop-images/build_enhancements/
# - be able to push the image to your registry (i.e. if you do not set a valid value via IMG=<myregistry/image:<tag>> then the export will fail)
# To adequately provide solutions that are compatible with multiple platforms, you should consider using this option.
PLATFORMS ?= linux/arm64,linux/amd64,linux/s390x,linux/ppc64le
.PHONY: docker-buildx
docker-buildx: ## Build and push docker image for the manager for cross-platform support
	# copy existing Dockerfile and insert --platform=${BUILDPLATFORM} into Dockerfile.cross, and preserve the original Dockerfile
	sed -e '1 s/\(^FROM\)/FROM --platform=\$$\{BUILDPLATFORM\}/; t' -e ' 1,// s//FROM --platform=\$$\{BUILDPLATFORM\}/' Dockerfile > Dockerfile.cross
	- $(CONTAINER_TOOL) buildx create --name network-services-operator-builder
	$(CONTAINER_TOOL) buildx use network-services-operator-builder
	- $(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) --tag ${IMG} -f Dockerfile.cross .
	- $(CONTAINER_TOOL) buildx rm network-services-operator-builder
	rm Dockerfile.cross

.PHONY: build-installer
build-installer: manifests generate kustomize ## Generate a consolidated YAML with CRDs and deployment.
	mkdir -p dist
	cd config/base/manager && $(KUSTOMIZE) edit set image controller=${IMG}
	$(KUSTOMIZE) build config/overlays/single-cluster > dist/install.yaml

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	$(KUSTOMIZE) build config/overlays/dev | $(KUBECTL) apply -f -

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	$(KUSTOMIZE) build config/base/crd | $(KUBECTL) delete --ignore-not-found=$(ignore-not-found) -f -

.PHONY: deploy
deploy: manifests kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	cd config/base/manager && $(KUSTOMIZE) edit set image controller=${IMG}
	$(KUSTOMIZE) build config/overlays/single-cluster | $(KUBECTL) apply -f -

.PHONY: undeploy
undeploy: kustomize ## Undeploy controller from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	$(KUSTOMIZE) build config/overlays/single-cluster | $(KUBECTL) delete --ignore-not-found=$(ignore-not-found) -f -

##@ Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p $(LOCALBIN)

## Tool Binaries
KUBECTL ?= kubectl
KUSTOMIZE ?= $(LOCALBIN)/kustomize
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
DEFAULTER_GEN ?= $(LOCALBIN)/defaulter-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
KARMADACTL ?= $(LOCALBIN)/karmadactl
GOLANGCI_LINT = $(LOCALBIN)/golangci-lint
CRDOC ?= $(LOCALBIN)/crdoc

## Tool Versions
KUSTOMIZE_VERSION ?= v5.5.0
CONTROLLER_TOOLS_VERSION ?= v0.16.4
DEFAULTER_GEN_VERSION ?= v0.32.3
ENVTEST_VERSION ?= release-0.19
KARMADA_VERSION ?= v1.18.1
GOLANGCI_LINT_VERSION ?= v2.15.0

# renovate: datasource=go depName=fybrik.io/crdoc
CRDOC_VERSION ?= v0.6.4

.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Download kustomize locally if necessary.
$(KUSTOMIZE): $(LOCALBIN)
	$(call go-install-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v5,$(KUSTOMIZE_VERSION))

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: defaulter-gen
defaulter-gen: $(DEFAULTER_GEN) ## Download defaulter-gen locally if necessary.
$(DEFAULTER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(DEFAULTER_GEN),k8s.io/code-generator/cmd/defaulter-gen,$(DEFAULTER_GEN_VERSION))

.PHONY: envtest
envtest: $(ENVTEST) ## Download setup-envtest locally if necessary.
$(ENVTEST): $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: karmadactl
karmadactl: $(KARMADACTL) ## Download karmadactl locally if necessary.
$(KARMADACTL): $(LOCALBIN)
	$(call go-install-tool,$(KARMADACTL),github.com/karmada-io/karmada/cmd/karmadactl,$(KARMADA_VERSION))

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint locally if necessary.
$(GOLANGCI_LINT): $(LOCALBIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))

.PHONY: crdoc
crdoc: ## Download crdoc locally if necessary.
	$(call go-install-tool,$(CRDOC),fybrik.io/crdoc,$(CRDOC_VERSION))

# go-install-tool will 'go install' any package with custom target and name of binary, if it doesn't exist
# $1 - target path with name of binary
# $2 - package url which can be installed
# $3 - specific version of package
define go-install-tool
@[ -f "$(1)-$(3)" ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
rm -f $(1) || true ;\
GOBIN=$(LOCALBIN) go install $${package} ;\
mv $(1) $(1)-$(3) ;\
} ;\
ln -sf $(1)-$(3) $(1)
endef

.PHONY: api-docs
api-docs: crdoc kustomize
	@{ \
	set -e ;\
	TMP_MANIFEST_DIR=$$(mktemp -d) ; \
	cp -r config/base/crd/* $$TMP_MANIFEST_DIR; \
	$(MAKE) CRD_OPTIONS=$(CRD_OPTIONS),maxDescLen=1200 MANIFEST_DIR=$$TMP_MANIFEST_DIR/bases manifests ;\
	TMP_DIR=$$(mktemp -d) ; \
	$(KUSTOMIZE) build $$TMP_MANIFEST_DIR -o $$TMP_DIR ;\
	mkdir -p docs/api ;\
	for crdmanifest in $$TMP_DIR/*; do \
	  filename="$$(basename -s .compute.datumapis.com.yaml $$crdmanifest)" ;\
	  filename="$${filename#apiextensions.k8s.io_v1_customresourcedefinition_}" ;\
	  $(CRDOC) --resources $$crdmanifest --output docs/api/$$filename.md ;\
	done;\
	}
