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
export K3SC_OLD="${K3SC_OLD:-v1.34.12+k3s1}" K3SC_NEW="${K3SC_NEW:-v1.34.13+k3s1}" K3SC_MINOR="${K3SC_MINOR:-v1.35.2+k3s1}"
cd "$repo"
# The datastore steps work on folders Docker made as root, so the test runs as root. It is built as the current user.
go test -c -tags k3scluster -o "$K3SC_DIR/proof.test" ./test/k3scluster/
run=("$K3SC_DIR/proof.test" -test.count=1 -test.timeout=40m -test.v)
if [ "$(id -u)" != 0 ]; then
  sudo env K3SC_DIR="$K3SC_DIR" K3SC_OLD="$K3SC_OLD" K3SC_NEW="$K3SC_NEW" K3SC_MINOR="$K3SC_MINOR" "${run[@]}"
else
  "${run[@]}"
fi
