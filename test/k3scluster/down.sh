#!/usr/bin/env bash
# Removes what up.sh started.
set -uo pipefail
for i in 1 2 3; do docker rm -f "pc-k3s-$i" >/dev/null 2>&1; done
docker network rm pc-k3s-net >/dev/null 2>&1
exit 0
