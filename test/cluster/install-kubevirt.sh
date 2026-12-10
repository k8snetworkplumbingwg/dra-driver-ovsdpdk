#!/bin/bash
#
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
# Deploys the KubeVirt operator. Release pinned in cluster/pin.mk.

set -euo pipefail

RELEASE=${KUBEVIRT_RELEASE:?must be set, see cluster/pin.mk}
BASE="https://github.com/kubevirt/kubevirt/releases/download/$RELEASE"
kubectl apply --server-side -f "$BASE/kubevirt-operator.yaml"
kubectl wait --for=condition=Established crd/kubevirts.kubevirt.io --timeout=120s
kubectl apply --server-side -f "$BASE/kubevirt-cr.yaml"
kubectl -n kubevirt wait --for=condition=Available kubevirt/kubevirt --timeout=10m
kubectl -n kubevirt get pods
