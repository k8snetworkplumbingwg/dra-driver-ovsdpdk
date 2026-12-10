#!/usr/bin/env bash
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
# CI entrypoint: the Prow job runs this and nothing else. Every phase is a make
# target from test/Makefile. See test/README.md for the variables it reads.

set -euo pipefail

# This passes the test tier to run the make command
E2E_TARGET=${E2E_TARGET:-test-all}

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
MAKE_TEST=(make -C "${REPO_ROOT}/test")
PHASES=${PHASES:-cluster images deploy test}
ARTIFACTS=${ARTIFACTS:-${REPO_ROOT}/_artifacts}
export ARTIFACTS

# A run that did not bring the cluster up does not own it: that is the local
# "re-run just the specs" case.
if [[ " ${PHASES} " == *" cluster "* ]]; then
	SKIP_CLUSTER_DOWN=${SKIP_CLUSTER_DOWN:-false}
else
	SKIP_CLUSTER_DOWN=${SKIP_CLUSTER_DOWN:-true}
fi

log() { echo "[e2e] $*"; }

# The Prow bootstrap image ships no Go; a local run with a current toolchain
# installs nothing.
"${REPO_ROOT}/test/cluster/install-go.sh" "${REPO_ROOT}/bin"
if [[ -x ${REPO_ROOT}/bin/go/bin/go ]]; then
	export PATH="${REPO_ROOT}/bin/go/bin:${PATH}"
fi
log "go: $(go version)"

phase_cluster() { "${MAKE_TEST[@]}" cluster-up; }
phase_images() { "${MAKE_TEST[@]}" push-ovs-image push-driver-image; }
phase_deploy() { "${MAKE_TEST[@]}" deploy-ovs deploy-driver; }
phase_test() { "${MAKE_TEST[@]}" "${E2E_TARGET}" GINKGO_ARGS="${GINKGO_ARGS:-} --ginkgo.fail-on-empty"; }

# Runs on every exit path, including the test failure we want diagnosed.
cleanup() {
	local rc=$?
	set +e
	log "collecting artifacts into ${ARTIFACTS}"
	"${MAKE_TEST[@]}" collect-artifacts
	if [[ ${SKIP_CLUSTER_DOWN} == true ]]; then
		log "leaving the cluster up (SKIP_CLUSTER_DOWN=true)"
	else
		log "tearing the cluster down"
		"${MAKE_TEST[@]}" cluster-down
	fi
	log "exit ${rc}"
	exit "${rc}"
}

mkdir -p "${ARTIFACTS}"
trap cleanup EXIT

for phase in ${PHASES}; do
	if ! declare -F "phase_${phase}" >/dev/null; then
		log "unknown phase: ${phase}"
		exit 1
	fi
	log "=== phase ${phase} ==="
	"phase_${phase}"
done
