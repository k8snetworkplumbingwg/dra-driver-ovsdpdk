# Copyright 2026 Red Hat, Inc.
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

DRIVER_NAME := dra-driver-ovsdpdk
MODULE      := github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk

GOLANG_VERSION        ?= 1.26
GOLANGCI_LINT_VERSION ?= v2.7.2
CONTROLLER_GEN_VERSION ?= v0.21.0
MOCKERY_VERSION        ?= v2.53.6

CONTAINER_TOOL ?= podman
REGISTRY       ?= ghcr.io/k8snetworkplumbingwg
IMAGE_NAME     ?= $(REGISTRY)/$(DRIVER_NAME)
IMAGE_TAG      ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")

GOOS   ?= linux
GOARCH ?= amd64

BIN_DIR := $(CURDIR)/bin

APIS := ovsdpdkdra/v1alpha1

.PHONY: all build binary check vet lint test coverage vendor generate generate-deepcopy generate-crds generate-mocks build-image push-image deploy undeploy deploy-openshift undeploy-openshift

all: check test build

build:
	GOOS=$(GOOS) GOARCH=$(GOARCH) go build ./...

binary:
	GOOS=$(GOOS) GOARCH=$(GOARCH) \
		go build -ldflags "-s -w" \
		-o $(DRIVER_NAME) \
		$(MODULE)/cmd/$(DRIVER_NAME)

check: vet lint

GOLANGCI_LINT := $(BIN_DIR)/golangci-lint
lint: $(GOLANGCI_LINT)
	$(GOLANGCI_LINT) run ./...

$(GOLANGCI_LINT):
	GOBIN=$(BIN_DIR) go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)

vet:
	go vet ./...

test:
	go test -v -coverprofile=coverage.out ./cmd/... ./pkg/...

coverage: test
	go tool cover -func=coverage.out

vendor:
	go mod vendor

# ---- code generation ------------------------------------------------------

CONTROLLER_GEN := $(BIN_DIR)/controller-gen

generate: generate-deepcopy generate-crds generate-mocks

generate-deepcopy: $(CONTROLLER_GEN)
	for api in $(APIS); do \
		rm -f $(CURDIR)/pkg/api/$${api}/zz_generated.deepcopy.go; \
		$(CONTROLLER_GEN) \
			object:headerFile=$(CURDIR)/hack/boilerplate.generatego.txt \
			paths=$(CURDIR)/pkg/api/$${api}/; \
	done

generate-crds: $(CONTROLLER_GEN)
	@mkdir -p $(CURDIR)/deployments/crds/
	$(CONTROLLER_GEN) \
		crd \
		paths=$(CURDIR)/pkg/api/ovsdpdkdra/v1alpha1/ \
		output:crd:dir=$(CURDIR)/deployments/crds/

$(CONTROLLER_GEN):
	GOBIN=$(BIN_DIR) go install sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_GEN_VERSION)

MOCKERY := $(BIN_DIR)/mockery

generate-mocks: $(MOCKERY)
	$(MOCKERY)

$(MOCKERY):
	GOBIN=$(BIN_DIR) go install github.com/vektra/mockery/v2@$(MOCKERY_VERSION)

build-image:
	$(CONTAINER_TOOL) build \
		--platform $(GOOS)/$(GOARCH) \
		--build-arg GOLANG_VERSION=$(GOLANG_VERSION) \
		-t $(IMAGE_NAME):$(IMAGE_TAG) \
		-f $(CURDIR)/Dockerfile \
		$(CURDIR)

push-image: build-image
	$(CONTAINER_TOOL) push $(IMAGE_NAME):$(IMAGE_TAG)

# ---- cluster deployment ---------------------------------------------------

deploy: ## Deploy the driver (vanilla Kubernetes / kind)
	kubectl apply -f $(CURDIR)/deployments/crds/
	kubectl kustomize $(CURDIR)/deployments/k8s/ | \
		sed 's|IMAGE|$(IMAGE_NAME):$(IMAGE_TAG)|g' | \
		kubectl apply -f -

undeploy: ## Remove the driver (vanilla Kubernetes / kind)
	kubectl kustomize $(CURDIR)/deployments/k8s/ | \
		kubectl delete --ignore-not-found -f -
	kubectl delete --ignore-not-found -f $(CURDIR)/deployments/crds/

deploy-openshift: ## Deploy the driver on OpenShift
	kubectl apply -f $(CURDIR)/deployments/crds/
	kubectl kustomize $(CURDIR)/deployments/openshift/ | \
		sed 's|IMAGE|$(IMAGE_NAME):$(IMAGE_TAG)|g' | \
		kubectl apply -f -

undeploy-openshift: ## Remove the driver from OpenShift
	kubectl kustomize $(CURDIR)/deployments/openshift/ | \
		kubectl delete --ignore-not-found -f -
	kubectl delete --ignore-not-found -f $(CURDIR)/deployments/crds/

# ---- kubevirtci test cluster ----------------------------------------------

# Delegated to test/cluster/Makefile
# kubevirtci.mk exports KUBECONFIG pointing at the kubevirtci
# cluster, and a sub-make keeps that export scoped to the cluster
# recipes, so the targets above keep the caller's own configuration.
# Command-line overrides (e.g. KUBEVIRT_NUM_NUMA_NODES=1) propagate to
# the sub-make.

.PHONY: cluster-up cluster-down cluster-kubeconfig cluster-verify install-kubevirt

# Absolutize a command-line KUBECONFIG: -C test/cluster breaks relative paths.
KUBECONFIG_ARG := $(if $(filter command line,$(origin KUBECONFIG)),KUBECONFIG=$(abspath $(KUBECONFIG)))

cluster-up cluster-down cluster-verify install-kubevirt:
	$(MAKE) -C test/cluster $(KUBECONFIG_ARG) $@

# Recipe needed to silence the sub-make's directory announcements
cluster-kubeconfig:
	@$(MAKE) --no-print-directory -C test/cluster $(KUBECONFIG_ARG) $@
