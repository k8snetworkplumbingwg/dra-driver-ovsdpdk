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
# Shape of the kubevirtci cluster. Versions live in pin.mk.

# 1 control plane + 2 workers: the suite needs two workers, several specs place
# claims on different nodes.
KUBEVIRT_NUM_NODES    ?= 3
KUBEVIRT_MEMORY_SIZE  ?= 12288M
# gocli's --hugepages-2m counts 2MiB pages, not megabytes: 2048 pages give
# the 4GiB the suite claims.
KUBEVIRT_HUGEPAGES_2M ?= 2048

# KUBEVIRT_RESERVED_SYSTEM_CPUS needs one existing CPU id per NUMA cell:
# 12 vCPUs over 2 cells = 0-5 and 6-11, hence 0,6. For a flat cluster:
#   make cluster-up KUBEVIRT_NUM_NUMA_NODES=1 KUBEVIRT_TOPOLOGY_MANAGER_POLICY= \
#                   KUBEVIRT_RESERVED_SYSTEM_CPUS=0
KUBEVIRT_NUM_VCPU                ?= 12
KUBEVIRT_NUM_NUMA_NODES          ?= 2
KUBEVIRT_TOPOLOGY_MANAGER_POLICY ?= single-numa-node
KUBEVIRT_RESERVED_SYSTEM_CPUS    ?= 0,6

# Enough for the bridge uplinks plus the spares the topology specs claim.
KUBEVIRT_NUM_SECONDARY_NICS ?= 6
