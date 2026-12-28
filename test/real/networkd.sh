#!/bin/sh
# Runs the gated real systemd-networkd test (PI_NETWORKD_REAL) in a throw-away privileged Ubuntu container that runs
# systemd as its init. The test makes its own veth pair in that container's network namespace, so the machine that
# runs this script (and its network) is not touched. Needs docker.
set -eu
cd "$(dirname "$0")/../.."
out=$(mktemp -d)
name=pi-networkd-real-$$
trap 'docker rm -f "$name" >/dev/null 2>&1 || true; rm -rf "$out"' EXIT
cat >"$out/Dockerfile" <<'DF'
FROM ubuntu:24.04
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends systemd systemd-sysv dbus iproute2 && rm -rf /var/lib/apt/lists/*
STOPSIGNAL SIGRTMIN+3
CMD ["/sbin/init"]
DF
docker build -q -t pi-networkd-real "$out" >/dev/null
CGO_ENABLED=0 go test -c -o "$out/agent.test" ./internal/agent
docker run -d --name "$name" --privileged --cgroupns=host -v /sys/fs/cgroup:/sys/fs/cgroup:rw --tmpfs /run --tmpfs /run/lock pi-networkd-real >/dev/null
for _ in $(seq 1 30); do
  case "$(docker exec "$name" systemctl is-system-running 2>/dev/null || true)" in running|degraded) break ;; esac
  sleep 1
done
docker cp "$out/agent.test" "$name:/agent.test"
status=0
docker exec -e PI_NETWORKD_REAL=1 "$name" /agent.test -test.run '^TestRealNetworkdChange$' -test.v >"$out/net.log" 2>&1 || status=1
cat "$out/net.log"
# A test that skipped, or a name that matches nothing, did not test networkd: that is a failure
if grep -E -- '^\s*--- SKIP|no tests to run' "$out/net.log"; then
  echo "FAIL: the test skipped or ran none" >&2
  status=1
fi
exit $status
