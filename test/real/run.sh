#!/bin/sh
# Runs the gated real-tool tests of the node agent (PI_FW_REAL, PI_SSH_REAL) against the real ufw, nftables and
# sshd in throw-away ubuntu:24.04 containers. Usage: test/real/run.sh [ufw|nftables|ssh ...]; no argument runs all.
set -eu
cd "$(dirname "$0")/../.."
out=$(mktemp -d)
CGO_ENABLED=0 go test -c -o "$out/agent.test" ./internal/agent
[ $# -gt 0 ] || set -- ufw nftables ssh
status=0
for s in "$@"; do
  echo "=== $s"
  docker run --rm --cap-add NET_ADMIN --cap-add NET_RAW \
    -v "$out/agent.test:/agent.test:ro" -v "$PWD/test/real/inside.sh:/inside.sh:ro" \
    ubuntu:24.04 sh /inside.sh "$s" || status=1
done
rm -rf "$out"
exit $status
