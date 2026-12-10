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
# Installs the Go toolchain from go.mod into <destination>/go. The Prow
# bootstrap image the e2e job runs on ships no Go at all, so automation/e2e.sh
# calls this before anything else. Nothing outside the e2e flow uses it.
#
#   test/cluster/install-go.sh bin && export PATH=$PWD/bin/go/bin:$PATH

set -euo pipefail

destination=${1:?usage: install-go.sh <destination>}
go_mod=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)/go.mod

want=$(awk '$1 == "go" { print $2; exit }' "${go_mod}")
[[ -n ${want} ]] || {
	echo "[install-go] ERROR: no go directive in ${go_mod}" >&2
	exit 1
}

log() { echo "[install-go] $*"; }

# Anything at or past the go directive builds this tree, so an already current
# toolchain on PATH is left alone and nothing is downloaded.
version_ok() {
	local have
	have=$("$1" env GOVERSION 2>/dev/null | sed 's/^go//') || return 1
	[[ -n ${have} ]] || return 1
	[[ $(printf '%s\n%s\n' "${want}" "${have}" | sort -V | head -1) == "${want}" ]]
}

if version_ok "${destination}/go/bin/go"; then
	log "${destination}/go is already at or past go${want}"
	exit 0
fi

if version_ok go; then
	log "PATH already has $(go env GOVERSION), at or past go${want}"
	exit 0
fi

arch=$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')
tarball="go${want}.linux-${arch}.tar.gz"

# sha256 of the toolchain tarballs, from https://go.dev/dl/. Bump together
# with the go directive in go.mod: an unknown version fails the install
# instead of trusting the download.
go_sha256() {
	case "$1" in
	go1.26.0.linux-amd64.tar.gz) echo "aac1b08a0fb0c4e0a7c1555beb7b59180b05dfc5a3d62e40e9de90cd42f88235" ;;
	go1.26.0.linux-arm64.tar.gz) echo "bd03b743eb6eb4193ea3c3fd3956546bf0e3ca5b7076c8226334afe6b75704cd" ;;
	*) return 1 ;;
	esac
}
expected=$(go_sha256 "${tarball}") || {
	echo "[install-go] ERROR: no pinned sha256 for ${tarball}; add it from https://go.dev/dl/ after bumping go.mod" >&2
	exit 1
}

log "installing go${want} (${arch}) into ${destination}/go"
mkdir -p "${destination}"
rm -rf "${destination:?}/go"
curl -fsSL "https://dl.google.com/go/${tarball}" -o "${destination}/${tarball}"
actual=$(sha256sum "${destination}/${tarball}" | cut -d' ' -f1)
if [[ ${actual} != "${expected}" ]]; then
	echo "[install-go] ERROR: sha256 mismatch for ${tarball}: got ${actual}, want ${expected}" >&2
	exit 1
fi
tar -xf "${destination}/${tarball}" -C "${destination}"
rm -f "${destination}/${tarball}"

"${destination}/go/bin/go" version
