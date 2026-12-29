#!/usr/bin/env bash
# The three-server rollout proof: starts three K3s servers (Docker), runs the
# test against them, and takes them down again. Needs Docker and Go; runs the same
# on a laptop and in CI. It does not touch any real node.
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo="$(cd "$here/../.." && pwd)"
# On a failure, print what each server said before down.sh removes the containers.
cleanup() {
  status=$?
  if [ "$status" -ne 0 ]; then
    for n in pc-k3s-1 pc-k3s-2 pc-k3s-3; do
      echo "::group::$n (last 80 lines)"; docker logs --tail 80 "$n" 2>&1 || true; echo "::endgroup::"
    done
  fi
  "$here/down.sh"
  exit "$status"
}
trap cleanup EXIT
export K3SC_DIR
K3SC_DIR="$("$here/up.sh" | tail -n 1)"
export K3SC_OLD="${K3SC_OLD:-v1.34.12+k3s1}" K3SC_NEW="${K3SC_NEW:-v1.34.13+k3s1}"
cd "$repo"
go test -tags k3scluster -count=1 -timeout 40m -v ./test/k3scluster/
