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
# CI entrypoint: the Prow job runs this and nothing else. Every phase is a
# make target. The phases grow with the e2e stack: this first stage brings
# the cluster up and verifies it; the later PRs add images, deployment and
# the spec lanes.

set -euo pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
MAKE_TEST=(make -C "${REPO_ROOT}/test/cluster")
PHASES=${PHASES:-cluster}
ARTIFACTS=${ARTIFACTS:-${REPO_ROOT}/_artifacts}
if [[ ${ARTIFACTS} != /* ]]; then
	ARTIFACTS="${PWD}/${ARTIFACTS}"
fi
export ARTIFACTS

COLLECT_TIMEOUT=${COLLECT_TIMEOUT:-5m}

log() { echo "[e2e] $*"; }

# A run that enters this phase owns the cluster; one that does not (the
# local re-run case) leaves it up. Claim before startup so a partial
# failure still tears down; an explicit SKIP_CLUSTER_DOWN overrides.
phase_cluster() {
	SKIP_CLUSTER_DOWN=${SKIP_CLUSTER_DOWN:-false}
	"${MAKE_TEST[@]}" cluster-up
	"${MAKE_TEST[@]}" cluster-verify
}

# Runs on every exit path, including the failure we want diagnosed.
cleanup() {
	local rc=$?
	set +e
	log "collecting artifacts into ${ARTIFACTS}"
	if ! timeout "${COLLECT_TIMEOUT}" "${MAKE_TEST[@]}" collect-artifacts; then
		log "artifact collection failed or exceeded the ${COLLECT_TIMEOUT} deadline"
	fi
	if [[ ${SKIP_CLUSTER_DOWN:-true} == true ]]; then
		log "leaving the cluster up (SKIP_CLUSTER_DOWN=true)"
	else
		log "tearing the cluster down"
		if ! "${MAKE_TEST[@]}" cluster-down; then
			log "cluster-down failed"
			# Do not mask a test failure with the teardown status, but
			# a green run that leaves the cluster up is not a success.
			if [[ ${rc} -eq 0 ]]; then
				rc=1
			fi
		fi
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
