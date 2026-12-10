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
# kubevirtci plumbing and cluster lifecycle. Configuration lives in pin.mk
# and topology.mk.

KUBEVIRTCI_DIR         := $(CLUSTER_DIR)/kubevirtci
KUBEVIRTCI_PATH        := $(KUBEVIRTCI_DIR)/cluster-up/
KUBEVIRTCI_CONFIG_PATH := $(CLUSTER_DIR)/_ci-configs

KUBECONFIG ?= $(KUBEVIRTCI_CONFIG_PATH)/$(KUBEVIRT_PROVIDER)/.kubeconfig
export KUBECONFIG

# cluster-up copies the node's own kubectl here, so it always matches the
# cluster. Whatever is on PATH does not: the Prow image carries a kubectl of
# its own
KUBECTL ?= $(or $(wildcard $(KUBEVIRTCI_CONFIG_PATH)/$(KUBEVIRT_PROVIDER)/.kubectl),kubectl)

# kubevirtci reaches podman over a socket; under docker-in-docker, as CI runs,
# the variable must stay unset.
ifeq ($(CONTAINER_TOOL),podman)
CONTAINER_HOST ?= unix:///run/podman/podman.sock
else
CONTAINER_HOST :=
endif

KUBEVIRTCI_ENV_VARS = \
	KUBEVIRTCI_CONFIG_PATH=$(KUBEVIRTCI_CONFIG_PATH) \
	KUBEVIRTCI_TAG=$(KUBEVIRTCI_TAG) \
	KUBEVIRT_PROVIDER=$(KUBEVIRT_PROVIDER) \
	KUBEVIRT_NUM_NODES=$(KUBEVIRT_NUM_NODES) \
	KUBEVIRT_MEMORY_SIZE=$(KUBEVIRT_MEMORY_SIZE) \
	KUBEVIRT_HUGEPAGES_2M=$(KUBEVIRT_HUGEPAGES_2M) \
	KUBEVIRT_NUM_VCPU=$(KUBEVIRT_NUM_VCPU) \
	KUBEVIRT_NUM_NUMA_NODES=$(KUBEVIRT_NUM_NUMA_NODES) \
	KUBEVIRT_TOPOLOGY_MANAGER_POLICY=$(KUBEVIRT_TOPOLOGY_MANAGER_POLICY) \
	KUBEVIRT_RESERVED_SYSTEM_CPUS=$(KUBEVIRT_RESERVED_SYSTEM_CPUS) \
	KUBEVIRT_NUM_SECONDARY_NICS=$(KUBEVIRT_NUM_SECONDARY_NICS) \
	$(if $(CONTAINER_HOST),CONTAINER_HOST=$(CONTAINER_HOST))

KUBEVIRTCI_ENV = export $(KUBEVIRTCI_ENV_VARS)

.PHONY: kubevirtci-sync cluster-up cluster-down \
        cluster-kubeconfig install-kubevirt podman-check

kubevirtci-sync:
	KUBEVIRTCI_DIR=$(KUBEVIRTCI_DIR) \
	KUBEVIRTCI_REPO=$(KUBEVIRTCI_REPO) \
	KUBEVIRTCI_REF=$(KUBEVIRTCI_REF) \
		$(CLUSTER_DIR)/sync.sh

podman-check:
ifeq ($(CONTAINER_TOOL),podman)
	@podman --remote info >/dev/null 2>&1 \
		|| (echo "ERROR: rootful podman is not reachable." >&2; \
		    echo "" >&2; \
		    echo "kubevirtci requires rootful podman with a listening socket." >&2; \
		    echo "See: https://github.com/kubevirt/kubevirtci/blob/main/PODMAN.md" >&2; \
		    echo "" >&2; \
		    exit 1)
endif

cluster-up: podman-check kubevirtci-sync
	$(KUBEVIRTCI_ENV) && $(KUBEVIRTCI_PATH)up.sh
ifeq ($(DEPLOY_KUBEVIRT),true)
	$(MAKE) install-kubevirt
endif

install-kubevirt:
	KUBEVIRT_RELEASE=$(KUBEVIRT_RELEASE) $(CLUSTER_DIR)/install-kubevirt.sh

cluster-down: podman-check kubevirtci-sync
	$(KUBEVIRTCI_ENV) && $(KUBEVIRTCI_PATH)down.sh

cluster-kubeconfig:
	@echo $(KUBECONFIG)
