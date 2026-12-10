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
#
# Cluster, images, deployment and test runs for the e2e suite. See README.md.

SHELL := /bin/bash

TEST_DIR    := $(CURDIR)
REPO_ROOT   := $(abspath $(CURDIR)/..)
E2E_DIR     := $(TEST_DIR)/e2e
CLUSTER_DIR := $(TEST_DIR)/cluster
OVS_DIR     := $(TEST_DIR)/ovs

DRIVER_NAME := dra-driver-ovsdpdk

CONTAINER_TOOL ?= podman

include $(CLUSTER_DIR)/pin.mk
include $(CLUSTER_DIR)/topology.mk
include $(CLUSTER_DIR)/kubevirtci.mk

# --- Registries --------------------------------------------------------------
#
# The kubevirtci registry answers to two names: a published port from the host,
# registry:5000 from inside the cluster. Push to the first, deploy the second.
REGISTRY_PORT  = $(shell $(CONTAINER_TOOL) port $(KUBEVIRT_PROVIDER)-registry 5000/tcp | cut -d: -f2)
PUSH_REGISTRY ?= localhost:$(REGISTRY_PORT)
PULL_REGISTRY ?= registry:5000

# The kubevirtci registry is plain HTTP.
PUSH_FLAGS ?= $(if $(filter podman,$(CONTAINER_TOOL)),--tls-verify=false,)

IMAGE_TAG ?= e2e

# OVS_IMAGE also goes to the suite: the specs that stop and start OVS re-apply
# the DaemonSet themselves.
OVS_IMAGE_NAME ?= ovs-dpdk-test
OVS_PUSH_IMAGE  = $(PUSH_REGISTRY)/$(OVS_IMAGE_NAME):$(IMAGE_TAG)
OVS_IMAGE      ?= $(PULL_REGISTRY)/$(OVS_IMAGE_NAME):$(IMAGE_TAG)

DRIVER_PUSH_IMAGE = $(PUSH_REGISTRY)/$(DRIVER_NAME)
DRIVER_IMAGE     ?= $(PULL_REGISTRY)/$(DRIVER_NAME)

OVS_MANIFESTS := $(E2E_DIR)/manifests/ovs-files

# --- Test --------------------------------------------------------------------
#
# The deadline is Ginkgo's, not "go test"'s (-timeout 0 below): an overrun then
# ends as a spec failure with a progress report instead of an opaque panic.
TIER1_TIMEOUT          ?= 30m
TIER2_TIMEOUT          ?= 90m
TIER2_NUMA_TIMEOUT     ?= 45m
TIER2_KUBEVIRT_TIMEOUT ?= 60m
ALL_TIERS_TIMEOUT      ?= 120m

E2E_TIMEOUT      ?= $(TIER1_TIMEOUT)
E2E_LABEL_FILTER ?=

GINKGO_FLAGS = --ginkgo.timeout=$(E2E_TIMEOUT)
ifneq ($(E2E_LABEL_FILTER),)
GINKGO_FLAGS += --ginkgo.label-filter="$(E2E_LABEL_FILTER)"
endif
# Set by Prow; junit.xml there is what the job page renders.
ifneq ($(ARTIFACTS),)
GINKGO_FLAGS += --ginkgo.junit-report=$(ARTIFACTS)/junit.xml
endif
ifneq ($(CI),)
GINKGO_FLAGS += --ginkgo.no-color
endif

.PHONY: test test-tier1 test-tier2 test-tier2-numa test-tier2-kubevirt-numa \
        test-all build-ovs-image push-ovs-image deploy-ovs build-driver-image \
        push-driver-image deploy-driver e2e-up e2e-down collect-artifacts help \
        registry-check verify verify-fmt verify-tidy verify-vet verify-lint \
        verify-specs

# An absent registry container leaves REGISTRY_PORT empty, which would surface
# as an unreadable "localhost:/image" reference.
registry-check:
	@[[ "$(PUSH_REGISTRY)" != *: ]] || { \
		echo "ERROR: registry container $(KUBEVIRT_PROVIDER)-registry not found." >&2; \
		echo "Bring the cluster up first, or set PUSH_REGISTRY by hand." >&2; \
		exit 1; }

# Expects the driver and OVS already deployed. README.md lists the env vars
# that steer node setup and device selection.
test:
	cd $(E2E_DIR) && OVS_IMAGE=$(OVS_IMAGE) KUBECTL=$(KUBECTL) \
		go test -count=1 -v -timeout 0 . -args $(GINKGO_FLAGS) $(GINKGO_ARGS)

test-tier1:
	$(MAKE) test E2E_LABEL_FILTER='tier1' E2E_TIMEOUT=$(TIER1_TIMEOUT)

test-tier2:
	$(MAKE) test E2E_LABEL_FILTER='tier2 && !kubevirt' E2E_TIMEOUT=$(TIER2_TIMEOUT)

test-tier2-numa:
	$(MAKE) test E2E_LABEL_FILTER='tier2 && numa && !kubevirt' E2E_TIMEOUT=$(TIER2_NUMA_TIMEOUT)

test-tier2-kubevirt-numa:
	$(MAKE) test E2E_LABEL_FILTER='tier2 && numa && kubevirt' E2E_TIMEOUT=$(TIER2_KUBEVIRT_TIMEOUT)

# The default labels to run all needed tests using $REPO_ROOT/automation/e2e.sh
# The numa label is needed to set all required environment variables (TOPOLOGY_PCI_NUMA1/NUMA2/BOND) from numa tests
test-all:
	$(MAKE) test E2E_LABEL_FILTER='tier1 || tier2 || numa || kubevirt' E2E_TIMEOUT=$(ALL_TIERS_TIMEOUT)

# --- OVS deployment ----------------------------------------------------------

build-ovs-image: registry-check
	$(CONTAINER_TOOL) build -t $(OVS_PUSH_IMAGE) -f $(OVS_DIR)/Containerfile.ovs $(OVS_DIR)

push-ovs-image: build-ovs-image
	$(CONTAINER_TOOL) push $(PUSH_FLAGS) $(OVS_PUSH_IMAGE)

# Reaches the DaemonSet as the "ovs-config" ConfigMap. The NICs and bridges are
# not here: the suite configures those on every worker before the first spec.
# 0x6 = pmd on vCPUs 1-2, leaving vCPU 0 to the kubelet.
OVS_HUGEPAGES    ?= true
OVS_PMD_CPU_MASK ?= 0x6

deploy-ovs:
	$(KUBECTL) create namespace $(DRIVER_NAME) --dry-run=client -o yaml | $(KUBECTL) apply -f -
	$(KUBECTL) -n $(DRIVER_NAME) create configmap ovs-config \
		--from-literal=HUGEPAGES=$(OVS_HUGEPAGES) \
		--from-literal=PMD_CPU_MASK=$(OVS_PMD_CPU_MASK) \
		--dry-run=client -o yaml | $(KUBECTL) apply -f -
	sed 's|OVS_IMAGE_PLACEHOLDER|$(OVS_IMAGE)|g' $(OVS_MANIFESTS)/ovs-daemonset.yaml \
		| $(KUBECTL) -n $(DRIVER_NAME) apply -f -
	if [ "$(OVS_HUGEPAGES)" = "true" ]; then \
		$(KUBECTL) -n $(DRIVER_NAME) patch daemonset ovs --patch-file \
			$(OVS_MANIFESTS)/ovs-daemonset-hugepages.json; \
	fi
	# A ConfigMap change alone does not restart the pods that read it at startup.
	$(KUBECTL) -n $(DRIVER_NAME) rollout restart daemonset/ovs
	$(KUBECTL) -n $(DRIVER_NAME) rollout status daemonset/ovs --timeout=5m

# --- Driver deployment -------------------------------------------------------

build-driver-image: registry-check
	$(MAKE) -C $(REPO_ROOT) build-image \
		CONTAINER_TOOL=$(CONTAINER_TOOL) \
		IMAGE_NAME=$(DRIVER_PUSH_IMAGE) IMAGE_TAG=$(IMAGE_TAG)

push-driver-image: build-driver-image
	$(CONTAINER_TOOL) push $(PUSH_FLAGS) $(DRIVER_PUSH_IMAGE):$(IMAGE_TAG)

deploy-driver: push-driver-image
	$(MAKE) -C $(REPO_ROOT) deploy IMAGE_NAME=$(DRIVER_IMAGE) IMAGE_TAG=$(IMAGE_TAG)
	$(KUBECTL) -n $(DRIVER_NAME) rollout status daemonset/$(DRIVER_NAME) --timeout=5m

# --- Static checks -----------------------------------------------------------
#
# e2e/ is a module of its own, so the repository's vet, test and lint targets
# never reach it. Nothing here needs a cluster.

GOLANGCI_LINT := $(REPO_ROOT)/bin/golangci-lint

verify: verify-fmt verify-tidy verify-vet verify-lint verify-specs

verify-fmt:
	@out=$$(cd $(E2E_DIR) && gofmt -l .); \
		[[ -z $$out ]] || { echo "gofmt needed:"; echo "$$out"; exit 1; }

verify-tidy:
	cd $(E2E_DIR) && go mod tidy -diff

verify-vet:
	cd $(E2E_DIR) && go vet ./...

# Built by the repository Makefile so both modules lint with one pinned version.
verify-lint:
	$(MAKE) -C $(REPO_ROOT) $(GOLANGCI_LINT)
	cd $(E2E_DIR) && $(GOLANGCI_LINT) run ./...

# The unit tests run for real; the Ginkgo suite only builds its spec tree.
verify-specs:
	cd $(E2E_DIR) && go test -count=1 -timeout 5m . \
		-args --ginkgo.dry-run --ginkgo.fail-on-pending --ginkgo.no-color

# --- Lifecycle ---------------------------------------------------------------

e2e-up: cluster-up push-ovs-image deploy-ovs deploy-driver

e2e-down: cluster-down

# --- Artifacts ---------------------------------------------------------------

ARTIFACTS ?=

# Best effort: it runs after a failure, when parts of the cluster may already
# be unreachable, and must not mask the failure that triggered it.
collect-artifacts:
	@test -n "$(ARTIFACTS)" || { echo "ARTIFACTS must be set"; exit 1; }
	@mkdir -p $(ARTIFACTS)/cluster
	-$(KUBECTL) get nodes -o wide >$(ARTIFACTS)/cluster/nodes.txt 2>&1
	-$(KUBECTL) -n $(DRIVER_NAME) get pods -o wide >$(ARTIFACTS)/cluster/pods.txt 2>&1
	-$(KUBECTL) get resourceslices -o yaml >$(ARTIFACTS)/cluster/resourceslices.yaml 2>&1
	-$(KUBECTL) get ovsdpdkconfigs,ovsdpdkresourcepolicies -A -o yaml \
		>$(ARTIFACTS)/cluster/ovsdpdk-crs.yaml 2>&1
	-$(KUBECTL) -n $(DRIVER_NAME) logs -l app=ovs --all-containers --prefix --tail=-1 \
		>$(ARTIFACTS)/cluster/ovs.log 2>&1
	-$(KUBECTL) -n $(DRIVER_NAME) logs -l app=$(DRIVER_NAME) --all-containers --prefix --tail=-1 \
		>$(ARTIFACTS)/cluster/driver.log 2>&1
	-for pod in $$($(KUBECTL) -n $(DRIVER_NAME) get pods -l app=ovs -o name 2>/dev/null); do \
		$(KUBECTL) -n $(DRIVER_NAME) exec $$pod -c ovsdb -- ovs-vsctl show \
			>$(ARTIFACTS)/cluster/$$(basename $$pod)-vsctl.txt 2>&1; \
	done
	-$(KUBECTL) cluster-info dump --all-namespaces \
		--output-directory=$(ARTIFACTS)/cluster/dump >/dev/null 2>&1

help:
	@echo "Cluster:  cluster-up cluster-down cluster-kubeconfig kubevirtci-sync install-kubevirt"
	@echo "Images:   build-ovs-image push-ovs-image build-driver-image push-driver-image"
	@echo "Deploy:   deploy-ovs deploy-driver e2e-up e2e-down"
	@echo "Tests:    test test-tier1 test-tier2 test-tier2-numa test-tier2-kubevirt-numa test-all"
	@echo "Checks:   verify  (fmt tidy vet lint specs; no cluster needed)"
	@echo "CI:       collect-artifacts  (see ../automation/e2e.sh)"
	@echo ""
	@echo "Configuration: cluster/pin.mk (versions), cluster/topology.mk (cluster shape)"
