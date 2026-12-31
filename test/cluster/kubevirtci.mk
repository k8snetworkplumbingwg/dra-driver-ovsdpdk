# Copyright 2026 The k8snetworkplumbingwg Authors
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
# and topology.mk. Include fragment, not a standalone entrypoint: it
# expects CLUSTER_DIR and CONTAINER_TOOL from the includer —
# test/cluster/Makefile (the root Makefile's cluster-* targets delegate
# to it) and, from the automation PR on, test/Makefile.

KUBEVIRTCI_DIR         := $(CLUSTER_DIR)/kubevirtci
KUBEVIRTCI_PATH        := $(KUBEVIRTCI_DIR)/cluster-up/
KUBEVIRTCI_CONFIG_PATH := $(CLUSTER_DIR)/_ci-configs

# Default to the kubevirtci kubeconfig: an inherited KUBECONFIG from the
# environment would silently point install-kubevirt at another cluster.
# A command-line override (make install-kubevirt KUBECONFIG=...) still
# wins over this assignment.
KUBECONFIG := $(KUBEVIRTCI_CONFIG_PATH)/$(KUBEVIRT_PROVIDER)/.kubeconfig
export KUBECONFIG

# cluster-up copies the node's own kubectl here, so it always matches the
# cluster. Whatever is on PATH does not: the Prow image carries a kubectl of
# its own
KUBECTL ?= $(or $(wildcard $(KUBEVIRTCI_CONFIG_PATH)/$(KUBEVIRT_PROVIDER)/.kubectl),kubectl)

# kubevirtci reaches podman through KUBEVIRTCI_PODMAN_SOCKET:
# ephemeral-provider-common.sh honors it from the environment (default
# /run/podman/podman.sock) and passes it explicitly (--url=unix://$socket)
# to every podman call. CONTAINER_HOST — what bare `podman --remote`
# resolves to — is derived from the same socket and exported, so
# podman-check, the kubevirtci scripts and any bare podman call cannot
# diverge. Under docker-in-docker, as CI runs, both must stay unset.
ifeq ($(CONTAINER_TOOL),podman)
KUBEVIRTCI_PODMAN_SOCKET ?= /run/podman/podman.sock
else
KUBEVIRTCI_PODMAN_SOCKET :=
endif
CONTAINER_HOST := $(if $(KUBEVIRTCI_PODMAN_SOCKET),unix://$(KUBEVIRTCI_PODMAN_SOCKET))
export CONTAINER_HOST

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
	$(if $(KUBEVIRTCI_PODMAN_SOCKET),KUBEVIRTCI_PODMAN_SOCKET=$(KUBEVIRTCI_PODMAN_SOCKET)) \
	$(if $(CONTAINER_TOOL),KUBEVIRTCI_RUNTIME=$(CONTAINER_TOOL))

KUBEVIRTCI_ENV = export $(KUBEVIRTCI_ENV_VARS)

.PHONY: kubevirtci-sync cluster-up cluster-down \
        cluster-kubeconfig cluster-verify install-kubevirt podman-check

kubevirtci-sync:
	KUBEVIRTCI_DIR=$(KUBEVIRTCI_DIR) \
	KUBEVIRTCI_REPO=$(KUBEVIRTCI_REPO) \
	KUBEVIRTCI_REF=$(KUBEVIRTCI_REF) \
		$(CLUSTER_DIR)/sync.sh

podman-check:
ifeq ($(CONTAINER_TOOL),podman)
	@podman --remote --url=unix://$(KUBEVIRTCI_PODMAN_SOCKET) info >/dev/null 2>&1 \
		|| (echo "ERROR: rootful podman is not reachable." >&2; \
		    echo "" >&2; \
		    echo "kubevirtci requires rootful podman with a listening socket." >&2; \
		    echo "See: https://github.com/kubevirt/kubevirtci/blob/main/PODMAN.md" >&2; \
		    echo "" >&2; \
		    exit 1)
endif

cluster-up: podman-check kubevirtci-sync
	@mkdir -p "$(KUBEVIRTCI_CONFIG_PATH)/$(KUBEVIRT_PROVIDER)" \
		&& chmod 700 "$(KUBEVIRTCI_CONFIG_PATH)/$(KUBEVIRT_PROVIDER)"
	$(KUBEVIRTCI_ENV) && $(KUBEVIRTCI_PATH)up.sh
ifeq ($(DEPLOY_KUBEVIRT),true)
	$(MAKE) install-kubevirt
endif

install-kubevirt:
	KUBEVIRT_RELEASE=$(KUBEVIRT_RELEASE) KUBECTL=$(KUBECTL) $(CLUSTER_DIR)/install-kubevirt.sh

cluster-down: podman-check
	@test -f $(KUBEVIRTCI_PATH)down.sh \
		|| (echo "ERROR: no kubevirtci checkout at $(KUBEVIRTCI_DIR)." >&2; \
		    echo "" >&2; \
		    echo "cluster-down uses the existing checkout and does not sync." >&2; \
		    echo "Run make cluster-up (or make kubevirtci-sync) first." >&2; \
		    echo "" >&2; \
		    exit 1)
	$(KUBEVIRTCI_ENV) && $(KUBEVIRTCI_PATH)down.sh

cluster-kubeconfig:
	@echo $(KUBECONFIG)

# CI gate: wait for the configured nodes to register, then for all of
# them to be Ready. Registration first: --all skips unregistered nodes.
# Bounded requests and a wall-clock deadline: a stalled API server
# cannot hang the loop or hide its timeout. The wait's --timeout bounds
# only the condition watch: the node list that resolves --all runs
# before it starts, so the wait also gets --request-timeout to bound
# every request it makes.
cluster-verify:
	@deadline=$$(( $$(date +%s) + 600 )); \
	until [ "$$($(KUBECTL) get nodes --no-headers --request-timeout=10s 2>/dev/null | wc -l)" -ge "$(KUBEVIRT_NUM_NODES)" ]; do \
		if [ $$(date +%s) -ge $$deadline ]; then \
			found=$$($(KUBECTL) get nodes --no-headers --request-timeout=10s 2>/dev/null | wc -l); \
			echo "ERROR: expected $(KUBEVIRT_NUM_NODES) registered nodes after 10m, found $$found." >&2; \
			exit 1; \
		fi; \
		sleep 5; \
	done
	$(KUBECTL) wait --for=condition=Ready nodes --all --timeout=10m --request-timeout=10s
	$(KUBECTL) get nodes --request-timeout=3m -o wide
