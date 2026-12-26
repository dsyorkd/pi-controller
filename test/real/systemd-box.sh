#!/bin/sh
# Runs the gated real-systemd tests of the node agent (jobs and logs, locale, journal limits) in a throw-away
# privileged Ubuntu container that runs systemd as its init, like networkd.sh does. Nothing here touches the machine
# that started it. Needs docker.
set -eu
cd "$(dirname "$0")/../.."
out=$(mktemp -d)
name=pi-systemd-box-$$
trap 'docker rm -f "$name" >/dev/null 2>&1 || true; rm -rf "$out"' EXIT
cat >"$out/Dockerfile" <<'DF'
FROM ubuntu:24.04
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends systemd systemd-sysv dbus iproute2 cron locales kbd bsdutils && rm -rf /var/lib/apt/lists/*
RUN locale-gen en_US.UTF-8 en_GB.UTF-8 de_DE.UTF-8 && update-locale LANG=en_US.UTF-8
STOPSIGNAL SIGRTMIN+3
CMD ["/sbin/init"]
DF
docker build -q -t pi-systemd-box "$out" >/dev/null
CGO_ENABLED=0 go test -c -o "$out/agent.test" ./internal/agent
docker run -d --name "$name" --privileged --cgroupns=host -v /sys/fs/cgroup:/sys/fs/cgroup:rw --tmpfs /run --tmpfs /run/lock pi-systemd-box >/dev/null
for _ in $(seq 1 30); do
  case "$(docker exec "$name" systemctl is-system-running 2>/dev/null || true)" in running|degraded) break ;; esac
  sleep 1
done
docker cp "$out/agent.test" "$name:/agent.test"
status=0
for t in "PI_JOBS_REAL TestRealJobsAndLogsWithSystemd" "PI_LOCALE_REAL TestRealLocaleWithSystemd" "PI_JOURNALD_REAL TestRealJournaldLimits"; do
  set -- $t
  echo "=== $2"
  docker exec -e "$1=1" "$name" /agent.test -test.run "^$2\$" -test.v >"$out/$2.log" 2>&1 || status=1
  cat "$out/$2.log"
  # A test that skipped, or a name that matches nothing, did not test systemd: that is a failure
  if grep -E -- '^\s*--- SKIP|no tests to run' "$out/$2.log"; then
    echo "FAIL: $2 skipped or ran none" >&2
    status=1
  fi
done
exit $status
