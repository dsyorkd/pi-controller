#!/usr/bin/env bash
# The three-server rollout proof: starts three K3s servers (Docker), runs the
# test against them, and takes them down again. Needs Docker and Go; runs the same
# on a laptop and in CI. It does not touch any real node.
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo="$(cd "$here/../.." && pwd)"
trap '"$here/down.sh"' EXIT
export K3SC_DIR
K3SC_DIR="$("$here/up.sh" | tail -n 1)"
export K3SC_OLD="${K3SC_OLD:-v1.34.12+k3s1}" K3SC_NEW="${K3SC_NEW:-v1.34.13+k3s1}"
cd "$repo"
go test -tags k3scluster -count=1 -timeout 40m -v ./test/k3scluster/
