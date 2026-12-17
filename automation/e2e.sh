#!/usr/bin/env bash
#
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

log() { echo "[e2e] $*"; }

# --- Time limits, all in minutes ---------------------------------------
# The whole run -- phases, artifact collection and teardown -- finishes
# within E2E_TOTAL_TIMEOUT_MIN. It must stay below the CI job timeout
# (CI_JOB_TIMEOUT_MIN, set by the CI job): past that the pod is hard-
# killed and the cleanup below never runs. Unset locally = no check.
E2E_TOTAL_TIMEOUT_MIN=${E2E_TOTAL_TIMEOUT_MIN:-90}
CI_JOB_TIMEOUT_MIN=${CI_JOB_TIMEOUT_MIN:-0}
COLLECT_TIMEOUT_MIN=${COLLECT_TIMEOUT_MIN:-5}
TEARDOWN_TIMEOUT_MIN=${TEARDOWN_TIMEOUT_MIN:-10}
SAFETY_MARGIN_MIN=${SAFETY_MARGIN_MIN:-15}

# All time limits are positive integers in minutes; CI_JOB_TIMEOUT_MIN
# also accepts 0 (no CI check). Reject anything else upfront: a zero or
# garbage value would silently strip a deadline from a cleanup command.
require_positive_int() {
	local name=$1 value=$2
	if [[ ! ${value} =~ ^[0-9]+$ ]] || (( value == 0 )); then
		log "${name} must be a positive integer (minutes), got: ${value}"
		exit 1
	fi
}
require_positive_int E2E_TOTAL_TIMEOUT_MIN "${E2E_TOTAL_TIMEOUT_MIN}"
require_positive_int COLLECT_TIMEOUT_MIN "${COLLECT_TIMEOUT_MIN}"
require_positive_int TEARDOWN_TIMEOUT_MIN "${TEARDOWN_TIMEOUT_MIN}"
require_positive_int SAFETY_MARGIN_MIN "${SAFETY_MARGIN_MIN}"
if [[ ! ${CI_JOB_TIMEOUT_MIN} =~ ^[0-9]+$ ]]; then
	log "CI_JOB_TIMEOUT_MIN must be a non-negative integer (minutes), got: ${CI_JOB_TIMEOUT_MIN}"
	exit 1
fi

# The phases get what is left after reserving the cleanup tail.
if (( E2E_TOTAL_TIMEOUT_MIN <= COLLECT_TIMEOUT_MIN + TEARDOWN_TIMEOUT_MIN + SAFETY_MARGIN_MIN )); then
	log "E2E_TOTAL_TIMEOUT_MIN (${E2E_TOTAL_TIMEOUT_MIN}m) does not exceed the reserved cleanup time (${COLLECT_TIMEOUT_MIN}m + ${TEARDOWN_TIMEOUT_MIN}m + ${SAFETY_MARGIN_MIN}m)"
	exit 1
fi

if (( CI_JOB_TIMEOUT_MIN > 0 && E2E_TOTAL_TIMEOUT_MIN > CI_JOB_TIMEOUT_MIN )); then
	log "refusing to start: total timeout ${E2E_TOTAL_TIMEOUT_MIN}m exceeds the CI job timeout ${CI_JOB_TIMEOUT_MIN}m"
	exit 1
fi

# Phases end early enough to leave the cleanup tail inside the total.
DEADLINE=$(( $(date +%s) + (E2E_TOTAL_TIMEOUT_MIN - COLLECT_TIMEOUT_MIN - TEARDOWN_TIMEOUT_MIN - SAFETY_MARGIN_MIN) * 60 ))

# Run one phase under a time limit: the first argument (minutes), never
# more than the time left for the whole run. timeout(1) kills a phase
# that exceeds its limit, so the script always exits normally and the
# EXIT trap can still collect artifacts and tear the cluster down.
run_with_limit() {
	local limit=$1; shift
	local left=$(( DEADLINE - $(date +%s) ))
	if (( left <= 0 )); then
		log "out of time before: $*"
		return 124
	fi
	if (( left > limit * 60 )); then
		left=$(( limit * 60 ))
	fi
	log "time limit: $(( (left + 59) / 60 ))m for: $*"
	timeout --kill-after=60s "${left}s" "$@"
}

# A run that enters this phase owns the cluster; one that does not (the
# local re-run case) leaves it up. Claim before startup so a partial
# failure still tears down; an explicit SKIP_CLUSTER_DOWN overrides.
phase_cluster() {
	SKIP_CLUSTER_DOWN=${SKIP_CLUSTER_DOWN:-false}
	run_with_limit 40 "${MAKE_TEST[@]}" cluster-up
	run_with_limit 10 "${MAKE_TEST[@]}" cluster-verify
}

# Runs on every exit path, including the failure we want diagnosed.
cleanup() {
	local rc=$?
	set +e
	log "collecting artifacts into ${ARTIFACTS}"
	if ! timeout --kill-after=60s "${COLLECT_TIMEOUT_MIN}m" "${MAKE_TEST[@]}" collect-artifacts; then
		log "artifact collection failed or exceeded the ${COLLECT_TIMEOUT_MIN}m deadline"
	fi
	if [[ ${SKIP_CLUSTER_DOWN:-true} == true ]]; then
		log "leaving the cluster up (SKIP_CLUSTER_DOWN=true)"
	else
		log "tearing the cluster down"
		if ! timeout --kill-after=60s "${TEARDOWN_TIMEOUT_MIN}m" "${MAKE_TEST[@]}" cluster-down; then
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
