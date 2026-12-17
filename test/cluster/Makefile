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

# Entrypoint of the kubevirtci cluster lifecycle. The root Makefile's
# cluster-up / cluster-down / cluster-verify / install-kubevirt /
# cluster-kubeconfig delegate here rather than including the fragments
# themselves:
# kubevirtci.mk exports KUBECONFIG pointing at the kubevirtci cluster, and
# a sub-make keeps that export scoped to the cluster recipes, so the root
# Makefile's own deploy and undeploy targets keep the caller's
# configuration. The e2e suite's Makefile, added by the automation PR,
# includes the same fragments for its orchestrating targets.

CONTAINER_TOOL ?= podman

CLUSTER_DIR := $(abspath $(dir $(lastword $(MAKEFILE_LIST))))

include $(CLUSTER_DIR)/pin.mk
include $(CLUSTER_DIR)/topology.mk
include $(CLUSTER_DIR)/kubevirtci.mk

# e2e run output for CI: automation/e2e.sh owns it. The e2e PRs grow the
# dumps as the driver, OVS and the specs land.
ARTIFACTS ?=

# Best effort: it runs after a failure, when parts of the cluster may
# already be unreachable, and must not mask the failure that triggered
# it. --request-timeout cuts a single stalled request so the remaining
# dumps still run; automation/e2e.sh bounds the phase as a whole.
.PHONY: collect-artifacts
collect-artifacts:
	@test -n "$(ARTIFACTS)" || { echo "ARTIFACTS must be set"; exit 1; }
	@mkdir -p "$(ARTIFACTS)/cluster"
	-$(KUBECTL) get nodes --request-timeout=30s -o wide >"$(ARTIFACTS)/cluster/nodes.txt" 2>&1
	-$(KUBECTL) cluster-info dump --all-namespaces --request-timeout=30s \
		--output-directory="$(ARTIFACTS)/cluster/dump" >/dev/null 2>&1
