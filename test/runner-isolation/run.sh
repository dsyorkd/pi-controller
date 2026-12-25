#!/usr/bin/env bash
# Checks, on a real machine, what keeps a CI job apart from the node it runs on. Run as root on Linux with Podman,
# nftables and systemd (a GitHub ubuntu runner has them). Nothing here touches anything but its own throwaway user,
# folder and firewall table, and everything is removed at the end.
#
# What it shows:
#   1. cgroups v2 is in use (the runner refuses to start without it).
#   2. A job runs as an unprivileged user in a user namespace, with no capabilities, no Docker socket, a read-only
#      root, and cannot see or read the agent's folder.
#   3. The job's memory, process and cpu limits are really in force (read back inside the job, and a job over its
#      memory is killed).
#   4. Firewall rules by user id keep a job off every private, loopback, link-local and VPN range, in both IP
#      families, while the git server's address and the internet stay reachable. Tested with and without Podman's
#      own networking.
#   5. The start check refuses when the rule table is missing or changed.
set -u
fail=0
ok()   { echo "PASS  $*"; }
bad()  { echo "FAIL  $*"; fail=1; }
check() { local what=$1; shift; if "$@"; then ok "$what"; else bad "$what"; fi; }
not() { ! "$@"; }

JOB_USER=pi-ci-test
AGENT_DIR=/var/lib/pi-agent-isolation-test
GIT_ADDR=10.99.0.2
cleanup() {
  nft delete table inet pi_ci 2>/dev/null
  pkill -u "$JOB_USER" 2>/dev/null
  pkill -f "http.server 8000 --bind" 2>/dev/null
  loginctl disable-linger "$JOB_USER" 2>/dev/null
  userdel -r "$JOB_USER" 2>/dev/null
  rm -rf "$AGENT_DIR" /tmp/pi_ci.nft
}
trap cleanup EXIT

# --- 1 -----------------------------------------------------------------------------------------------------------
check "cgroups v2 is in use" test "$(stat -fc %T /sys/fs/cgroup)" = cgroup2fs

# --- set up -------------------------------------------------------------------------------------------------------
id "$JOB_USER" >/dev/null 2>&1 || useradd -m -s /bin/bash "$JOB_USER"
grep -q "^$JOB_USER:" /etc/subuid || echo "$JOB_USER:200000:65536" >> /etc/subuid
grep -q "^$JOB_USER:" /etc/subgid || echo "$JOB_USER:200000:65536" >> /etc/subgid
loginctl enable-linger "$JOB_USER"
JOB_UID=$(id -u "$JOB_USER")
export XDG_RUNTIME_DIR=/run/user/$JOB_UID
for _ in $(seq 1 30); do [ -S "$XDG_RUNTIME_DIR/bus" ] && break; sleep 1; done
asjob() { sudo -u "$JOB_USER" env XDG_RUNTIME_DIR="$XDG_RUNTIME_DIR" DBUS_SESSION_BUS_ADDRESS="unix:path=$XDG_RUNTIME_DIR/bus" HOME="/home/$JOB_USER" "$@"; }
IMAGE=docker.io/library/alpine:3.20
asjob podman pull -q "$IMAGE" >/dev/null || { bad "could not pull $IMAGE"; exit 1; }
SAFE="--read-only --cap-drop ALL --security-opt no-new-privileges"

# --- 2 -----------------------------------------------------------------------------------------------------------
mkdir -p "$AGENT_DIR" && echo secret > "$AGENT_DIR/token" && chmod -R go-rwx "$AGENT_DIR"
out=$(asjob podman run --rm --network none $SAFE "$IMAGE" sh -c 'grep CapEff /proc/self/status; ls /var/run/docker.sock /var/lib/pi-agent-isolation-test 2>&1; touch /x 2>&1; cat /proc/self/uid_map' 2>&1)
check "the job has no capabilities"            grep -q 'CapEff:.0000000000000000' <<<"$out"
check "the job sees no Docker socket"          grep -q 'docker.sock: No such file' <<<"$out"
check "the job does not see the agent's folder" grep -q 'pi-agent-isolation-test: No such file' <<<"$out"
check "the job's root filesystem is read-only"  grep -q 'Read-only file system' <<<"$out"
check "the job's root is a mapped user, not the node's root" grep -Eq '^ +0 +[0-9]+ +1$' <<<"$out"
check "the job user cannot read the agent's folder on the node" not sudo -u "$JOB_USER" cat "$AGENT_DIR/token"

# --- 3 -----------------------------------------------------------------------------------------------------------
lim=$(asjob podman run --rm --network none $SAFE --memory 64m --memory-swap 64m --pids-limit 20 --cpus 0.5 "$IMAGE" sh -c 'cat /sys/fs/cgroup/memory.max /sys/fs/cgroup/pids.max /sys/fs/cgroup/cpu.max' 2>&1)
check "the memory limit is in force (64 MiB)"  grep -qx 67108864 <<<"$lim"
check "the process limit is in force (20)"      grep -qx 20 <<<"$lim"
check "the cpu limit is in force (half a cpu)"  grep -q '^50000 100000' <<<"$lim"
asjob podman run --rm --network none $SAFE --memory 64m --memory-swap 64m "$IMAGE" sh -c 'x=$(head -c 200000000 /dev/zero | tr "\0" a); echo survived' >/tmp/oom.out 2>&1
check "a job over its memory is killed" not grep -q survived /tmp/oom.out

# --- 4 -----------------------------------------------------------------------------------------------------------
for a in 10.99.0.1 $GIT_ADDR 192.168.77.5 100.64.1.1 169.254.9.9; do ip addr add "$a/32" dev lo; done
for a in fd00::5 fd7a:115c:a1e0::5 fe80::99; do ip -6 addr add "$a/128" dev lo nodad; done
for a in 127.0.0.1 10.99.0.1 $GIT_ADDR 192.168.77.5 100.64.1.1 169.254.9.9 fd00::5 fd7a:115c:a1e0::5; do
  (python3 -m http.server 8000 --bind "$a" >/dev/null 2>&1 &)
done
sleep 2
cat > /tmp/pi_ci.nft <<RULES
table inet pi_ci {
  chain out {
    type filter hook output priority 0; policy accept;
    meta skuid != $JOB_UID accept
    ip daddr $GIT_ADDR tcp dport 8000 accept
    ip daddr { 0.0.0.0/8, 10.0.0.0/8, 100.64.0.0/10, 127.0.0.0/8, 169.254.0.0/16, 172.16.0.0/12, 192.0.0.0/24, 192.168.0.0/16, 198.18.0.0/15, 224.0.0.0/4, 240.0.0.0/4 } reject with icmp type admin-prohibited
    ip6 daddr { ::1/128, fc00::/7, fe80::/10, fd7a:115c:a1e0::/48, ff00::/8, ::ffff:0:0/96, 64:ff9b::/96 } reject with icmpv6 type admin-prohibited
  }
}
RULES
nft -c -f /tmp/pi_ci.nft && nft -f /tmp/pi_ci.nft && ok "the rule set loads" || { bad "the rule set does not load"; exit 1; }
EXPECTED=$(nft list table inet pi_ci | sha256sum)

reach() { asjob curl -s -m 4 -o /dev/null -w '%{http_code}' "$1" 2>/dev/null; }
check "other users still reach the node's own listener" test "$(curl -s -m 4 -o /dev/null -w '%{http_code}' http://127.0.0.1:8000/)" = 200
check "the job user reaches the git server address"      test "$(reach http://$GIT_ADDR:8000/)" = 200
for u in http://127.0.0.1:8000/ http://10.99.0.1:8000/ http://192.168.77.5:8000/ http://100.64.1.1:8000/ http://169.254.9.9:8000/ 'http://[fd00::5]:8000/' 'http://[fd7a:115c:a1e0::5]:8000/'; do
  check "the job user is refused $u" test "$(reach "$u")" != 200
done
check "the job user reaches the internet" test "$(reach https://api.github.com/)" != 000

# the same from inside a job with Podman's own networking on
job() { asjob podman run --rm $SAFE --memory 128m --pids-limit 50 "$IMAGE" wget -q -T 4 -O /dev/null "$1"; }
check "a job with a network reaches the git server address" job http://$GIT_ADDR:8000/
check "a job with a network reaches the internet"           job https://api.github.com/
for u in http://10.99.0.1:8000/ http://192.168.77.5:8000/ http://100.64.1.1:8000/; do
  check "a job with a network is refused $u" not job "$u"
done

# --- 5 -----------------------------------------------------------------------------------------------------------
rules_ok() { [ "$(nft list table inet pi_ci 2>/dev/null | sha256sum)" = "$EXPECTED" ]; }
check "the start check passes with the rules in place" rules_ok
nft delete table inet pi_ci
check "the start check refuses when the table is gone" not rules_ok
nft -f /tmp/pi_ci.nft && nft add rule inet pi_ci out ip daddr 1.2.3.4 accept
check "the start check refuses when the table was changed" not rules_ok

exit $fail
