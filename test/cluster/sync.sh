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
# Checks out kubevirtci at the pinned ref. Variables come from cluster/pin.mk.

set -euo pipefail

: "${KUBEVIRTCI_DIR:?}"
: "${KUBEVIRTCI_REPO:?}"
: "${KUBEVIRTCI_REF:?}"

# Discard local edits in the checkout instead of refusing to move it.
KUBEVIRTCI_ALLOW_DIRTY=${KUBEVIRTCI_ALLOW_DIRTY:-false}

log() { echo "[kubevirtci-sync] $*"; }

sync_checkout() {
	if [[ ! -d ${KUBEVIRTCI_DIR}/.git ]]; then
		log "cloning ${KUBEVIRTCI_REPO} into ${KUBEVIRTCI_DIR}"
		mkdir -p "${KUBEVIRTCI_DIR}"
		git -C "${KUBEVIRTCI_DIR}" init -q
		git -C "${KUBEVIRTCI_DIR}" remote add origin "${KUBEVIRTCI_REPO}"
	fi

	local head
	head=$(git -C "${KUBEVIRTCI_DIR}" rev-parse --verify --quiet HEAD || echo none)
	if [[ ${head} == "${KUBEVIRTCI_REF}" ]]; then
		log "already at ${KUBEVIRTCI_REF}"
		return
	fi

	if [[ ${head} != none ]] && ! git -C "${KUBEVIRTCI_DIR}" diff --quiet HEAD; then
		if [[ ${KUBEVIRTCI_ALLOW_DIRTY} != true ]]; then
			log "ERROR: ${KUBEVIRTCI_DIR} has local changes and the pin moved to ${KUBEVIRTCI_REF}."
			log "Upstream them, or re-run with KUBEVIRTCI_ALLOW_DIRTY=true to discard them."
			exit 1
		fi
		log "discarding local changes (KUBEVIRTCI_ALLOW_DIRTY=true)"
	fi

	# From the URL, not through "origin": the directory may be someone's working
	# clone, whose remotes are theirs to manage.
	log "fetching ${KUBEVIRTCI_REF} from ${KUBEVIRTCI_REPO}"
	git -C "${KUBEVIRTCI_DIR}" fetch --depth 1 "${KUBEVIRTCI_REPO}" "${KUBEVIRTCI_REF}"
	git -C "${KUBEVIRTCI_DIR}" checkout -q --force --detach FETCH_HEAD
}

sync_checkout
