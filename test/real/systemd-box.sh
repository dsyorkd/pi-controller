#!/bin/sh
# Runs the gated real-systemd tests of the node agent (jobs and logs, locale, journal limits, NetworkManager changes,
# swap) in throw-away privileged containers that run systemd as their init, like networkd.sh does. Nothing here touches
# the machine that started it. Needs docker.
# Usage: test/real/systemd-box.sh [image ...]   (default: ubuntu:24.04 debian:12; Raspberry Pi OS is Debian)
set -eu
cd "$(dirname "$0")/../.."
out=$(mktemp -d)
name=pi-systemd-box-$$
trap 'docker rm -f "$name" >/dev/null 2>&1 || true; rm -rf "$out"' EXIT
CGO_ENABLED=0 go test -c -o "$out/agent.test" ./internal/agent
[ $# -gt 0 ] || set -- ubuntu:24.04 debian:12
status=0
for image in "$@"; do
  echo "##### $image"
  cat >"$out/Dockerfile" <<'DF'
ARG BASE
FROM ${BASE}
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends systemd systemd-sysv dbus udev iproute2 cron locales kbd bsdutils network-manager e2fsprogs util-linux && rm -rf /var/lib/apt/lists/*
RUN sed -i 's/^# *\(en_US.UTF-8\|en_GB.UTF-8\|de_DE.UTF-8\)/\1/' /etc/locale.gen && locale-gen && update-locale LANG=en_US.UTF-8
STOPSIGNAL SIGRTMIN+3
CMD ["/sbin/init"]
DF
  docker build -q --build-arg "BASE=$image" -t pi-systemd-box "$out" >/dev/null
  docker rm -f "$name" >/dev/null 2>&1 || true
  docker run -d --name "$name" --privileged --cgroupns=host -v /sys/fs/cgroup:/sys/fs/cgroup:rw --tmpfs /run --tmpfs /run/lock pi-systemd-box >/dev/null
  for _ in $(seq 1 30); do
    case "$(docker exec "$name" systemctl is-system-running 2>/dev/null || true)" in running|degraded) break ;; esac
    sleep 1
  done
  docker cp "$out/agent.test" "$name:/agent.test"
  # swapon refuses a file on the container's overlay file system: give /var/lib/pi-controller a loop-mounted ext4
  docker exec "$name" sh -c 'mkdir -p /var/lib/pi-controller && truncate -s 256M /swap-fs.img && mkfs.ext4 -q -F /swap-fs.img && mount -o loop /swap-fs.img /var/lib/pi-controller' || status=1
  # Ubuntu's NetworkManager leaves every device but Wi-Fi unmanaged until this file is masked (Debian has none)
  docker exec "$name" sh -c ': > /etc/NetworkManager/conf.d/10-globally-managed-devices.conf && systemctl restart NetworkManager' || status=1
  sleep 3
  for t in "PI_JOBS_REAL TestRealJobsAndLogsWithSystemd" "PI_LOCALE_REAL TestRealLocaleWithSystemd" "PI_JOURNALD_REAL TestRealJournaldLimits" "PI_NM_REAL TestRealNetworkManagerConfirmRollBackAndRestart" "PI_NM_REAL TestNetworkManagerForReal" "PI_SWAP_REAL TestRealASwapFileIsMadeAndRolledBack"; do
    set -- $t
    echo "=== $2 ($image)"
    log="$out/$2.log"
    docker exec -e "$1=1" "$name" /agent.test -test.run "^$2\$" -test.v >"$log" 2>&1 || status=1
    cat "$log"
    # A test that skipped, or a name that matches nothing, did not test systemd: that is a failure
    if grep -E -- '^\s*--- SKIP|no tests to run' "$log"; then
      echo "FAIL: $2 skipped or ran none" >&2
      status=1
    fi
  done
done
exit $status
