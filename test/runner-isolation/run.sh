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
#   4. Firewall rules by user id (the job user's own and its whole sub-id range) keep a job off the node itself on any
#      of its addresses, every private, loopback, link-local and VPN range and all of IPv6, while the git server's
#      address and the internet stay reachable. Tested with Podman's own networking, with none, and on the host
#      network as root and as another user inside the container.
#   5. The start check refuses when the rule table is missing or changed.
set -u
SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
fail=0
ok()   { echo "PASS  $*"; }
bad()  { echo "FAIL  $*"; fail=1; }
check() {
  local what=$1
  shift
  if "$@"; then
    ok "${what}"
  else
    bad "${what}"
    # What the last job printed, so a failure says why and not only that.
    if [[ -s /tmp/job.last ]]; then sed 's/^/        job said: /' /tmp/job.last; fi
  fi
  return 0
}
not() { ! "$@"; }

HTTP_CODE='%{http_code}' # what curl is asked to print
JOB_USER=pi-ci-test
AGENT_DIR=/var/lib/pi-agent-isolation-test
# The git server sits on the node's own address, as a Git server on a node does. (A throwaway address on lo would not do:
# Docker's rewrite of the connection to the container only works with a real interface address.)
GIT_ADDR=$(ip -4 route get 192.0.2.1 | awk '{for (i=1;i<NF;i++) if ($i=="src") {print $(i+1); exit}}')
cleanup() {
  nft delete table inet pi_ci 2>/dev/null
  pkill -u "${JOB_USER}" 2>/dev/null
  pkill -f "http.server 8000 --bind" 2>/dev/null
  docker rm -f pi-ci-git pi-ci-git2 pi-ci-other >/dev/null 2>&1
  pkill -f "SOCK_DGRAM" 2>/dev/null
  loginctl disable-linger "${JOB_USER}" 2>/dev/null
  userdel -r "${JOB_USER}" 2>/dev/null
  rm -rf "${AGENT_DIR}" /tmp/pi_ci.nft /tmp/oom-*.out /tmp/job.last
  return 0
}
trap cleanup EXIT

# --- 1 -----------------------------------------------------------------------------------------------------------
check "cgroups v2 is in use" test "$(stat -fc %T /sys/fs/cgroup)" = cgroup2fs

# --- set up -------------------------------------------------------------------------------------------------------
# The job user gets its own home, config and storage. Nothing of the runner's home is opened up for it.
id "${JOB_USER}" >/dev/null 2>&1 || useradd -m -s /bin/bash "${JOB_USER}"
grep -q "^${JOB_USER}:" /etc/subuid || echo "${JOB_USER}:200000:65536" >> /etc/subuid
grep -q "^${JOB_USER}:" /etc/subgid || echo "${JOB_USER}:200000:65536" >> /etc/subgid
# The job user's sub-id range as the node has it (useradd may have made one): the rules must judge all of it.
IFS=: read -r _ SUB_START SUB_COUNT < <(grep "^${JOB_USER}:" /etc/subuid | head -n 1)
SUB_END=$((SUB_START + SUB_COUNT - 1))
loginctl enable-linger "${JOB_USER}"
JOB_UID=$(id -u "${JOB_USER}")
JOB_HOME=/home/${JOB_USER}
export XDG_RUNTIME_DIR=/run/user/${JOB_UID}
for _ in $(seq 1 30); do
  if [[ -S "${XDG_RUNTIME_DIR}/bus" ]]; then break; fi
  sleep 1
done
cd "${JOB_HOME}" || exit 1
# A clean environment: the runner's own variables (its home, config folders) must not reach the job user's tools.
asjob() {
  sudo -u "${JOB_USER}" env -i PATH=/usr/sbin:/usr/bin:/sbin:/bin HOME="${JOB_HOME}" USER="${JOB_USER}" \
    XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR}" XDG_CONFIG_HOME="${JOB_HOME}/.config" XDG_DATA_HOME="${JOB_HOME}/.local/share" \
    DBUS_SESSION_BUS_ADDRESS="unix:path=${XDG_RUNTIME_DIR}/bus" "$@"
}
# Pinned by digest (the index of alpine 3.20), so the check does not change under us. The same image is tried from three
# registries: each one rate-limits the shared addresses of CI runners now and then, and a digest names the same content
# wherever it is pulled from, so any one of them will do.
DIGEST=sha256:d9e853e87e55526f6b2917df91a2115c36dd7c696a35be12163d44e6e2a4b6bc
IMAGE=""
pull_image() {
  local round src
  for round in 1 2 3; do
    for src in public.ecr.aws/docker/library/alpine mirror.gcr.io/library/alpine docker.io/library/alpine; do
      if asjob podman pull -q "${src}@${DIGEST}" >/dev/null 2>&1; then
        IMAGE="${src}@${DIGEST}"
        return 0
      fi
    done
    sleep $((round * 20))
  done
  return 1
}
pull_image || { bad "could not pull the test image from any of three registries"; exit 1; }
SAFE=(--read-only --tmpfs /tmp --cap-drop ALL --security-opt no-new-privileges)

# --- 2 -----------------------------------------------------------------------------------------------------------
mkdir -p "${AGENT_DIR}" && echo secret > "${AGENT_DIR}/token" && chmod -R go-rwx "${AGENT_DIR}"
out=$(asjob podman run --rm --network none "${SAFE[@]}" "${IMAGE}" sh -c '
  grep CapEff /proc/self/status
  ls /etc/alpine-release
  ls /var/run/docker.sock /var/lib/pi-agent-isolation-test 2>&1
  touch /x 2>&1
  touch /tmp/ok && echo tmp-writable
  cat /proc/self/uid_map' 2>&1)
# Positive controls: the same job can run its own tools, so "no such file" and "read-only" mean something.
check "the job ran and answered"                       grep -q 'CapEff' <<<"${out}"
check "the job can see its own files (control)"        grep -q '/etc/alpine-release' <<<"${out}"
check "the job can write where it is allowed (control)" grep -q 'tmp-writable' <<<"${out}"
check "the job has no capabilities"                    grep -q 'CapEff:.0000000000000000' <<<"${out}"
check "the job sees no Docker socket"                  grep -q 'docker.sock: No such file' <<<"${out}"
check "the job does not see the agent's folder"        grep -q 'pi-agent-isolation-test: No such file' <<<"${out}"
check "the job's root filesystem is read-only"         grep -q 'Read-only file system' <<<"${out}"
check "the job's root is a mapped user, not the node's root" grep -Eq '^ +0 +[0-9]+ +1$' <<<"${out}"
check "the agent's folder can be read by the node's root (control)" test "$(cat "${AGENT_DIR}/token")" = secret
check "the job user cannot read the agent's folder on the node" not sudo -u "${JOB_USER}" cat "${AGENT_DIR}/token"

# --- 3 -----------------------------------------------------------------------------------------------------------
lim=$(asjob podman run --rm --network none "${SAFE[@]}" --memory 64m --memory-swap 64m --pids-limit 20 --cpus 0.5 "${IMAGE}" sh -c 'cat /sys/fs/cgroup/memory.max /sys/fs/cgroup/pids.max /sys/fs/cgroup/cpu.max' 2>&1)
check "the memory limit is in force (64 MiB)"  grep -qx 67108864 <<<"${lim}"
check "the process limit is in force (20)"      grep -qx 20 <<<"${lim}"
check "the cpu limit is in force (half a cpu)"  grep -q '^50000 100000' <<<"${lim}"
eat='x=$(head -c 200000000 /dev/zero | tr "\0" a); echo survived'
asjob podman run --rm --network none "${SAFE[@]}" --memory 64m --memory-swap 64m "${IMAGE}" sh -c "${eat}" >/tmp/oom-limited.out 2>&1
asjob podman run --rm --network none "${SAFE[@]}" --memory 1g --memory-swap 1g "${IMAGE}" sh -c "${eat}" >/tmp/oom-roomy.out 2>&1
check "the same job with enough memory finishes (control)" grep -q survived /tmp/oom-roomy.out
check "a job over its memory is killed"                    not grep -q survived /tmp/oom-limited.out

# --- 4 -----------------------------------------------------------------------------------------------------------
# 198.51.100.7 and 2001:db8:1::5 are in none of the listed ranges: they stand for the node's own public IPv4 address and
# global IPv6 address, which only the "everything that is local" and "all of IPv6" rules can refuse.
for a in 10.99.0.1 192.168.77.5 172.20.5.5 172.31.255.9 100.64.1.1 169.254.9.9 198.51.100.7; do ip addr add "${a}/32" dev lo; done
for a in fd00::5 fd7a:115c:a1e0::5 fe80::99 2001:db8:1::5; do ip -6 addr add "${a}/128" dev lo nodad; done
for a in 127.0.0.1 10.99.0.1 192.168.77.5 172.20.5.5 172.31.255.9 100.64.1.1 169.254.9.9 198.51.100.7 fd00::5 fd7a:115c:a1e0::5 2001:db8:1::5; do
  (python3 -m http.server 8000 --bind "${a}" >/dev/null 2>&1 &)
done
# The git server is a container whose port Docker publishes on its address, as the Git server project does: the node
# rewrites the destination of a job's connection to the container's own private address, and the rules must still let
# it through (they judge the address the job asked for).
docker_image=""
for round in 1 2 3; do
  for src in public.ecr.aws/docker/library/alpine mirror.gcr.io/library/alpine docker.io/library/alpine; do
    if docker pull -q "${src}@${DIGEST}" >/dev/null 2>&1; then docker_image="${src}@${DIGEST}"; break 2; fi
  done
  sleep $((round * 20))
done
[[ -n "${docker_image}" ]] || { bad "could not pull the test image for Docker from any of three registries"; exit 1; }
# Alpine has no web server, so each container answers every connection with a short HTTP reply through nc.
SERVE='while true; do printf "HTTP/1.1 200 OK\r\nContent-Length: 3\r\nConnection: close\r\n\r\nok\n" | nc -l -p 80 >/dev/null; done'
start_container() {
  local name=$1
  shift
  docker run -d --name "${name}" "$@" "${docker_image}" sh -c "${SERVE}" >/dev/null || { bad "could not start the container ${name}"; exit 1; }
}
start_container pi-ci-git -p "${GIT_ADDR}:8000:80"
# Lookalikes that the rules must keep refused: the same address on another port, and a second container.
start_container pi-ci-git2 -p "${GIT_ADDR}:8001:80"
start_container pi-ci-other
# UDP to the git server's own address and port, which only a listener of ours answers.
(python3 -c "
import socket
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.bind(('${GIT_ADDR}', 8000))
while True:
    d, p = s.recvfrom(100)
    s.sendto(b'pong', p)" >/dev/null 2>&1 &)
sleep 2
ctr_addr() {
  local name=$1
  docker inspect -f '{{.NetworkSettings.IPAddress}}' "${name}"
  return 0
}
GIT_CONTAINER="$(ctr_addr pi-ci-git):80/"
OTHER_CONTAINER="$(ctr_addr pi-ci-other):80/"
SECOND_PORT="${GIT_ADDR}:8001/"
echo "git server containers: $(docker ps --filter name=pi-ci- --format '{{.Names}} {{.Status}} {{.Ports}}' | tr '\n' ';')"
check "the git server container answers the node itself (control)" test "$(curl -s -m 4 -o /dev/null -w "${HTTP_CODE}" "${GIT_ADDR}:8000/")" = 200
# Local addresses are given as host:port, without a scheme: curl and busybox wget then speak plain HTTP to our own
# throwaway listeners, which is all they are.
GIT_URL="${GIT_ADDR}:8000/"
PRIVATE=(127.0.0.1:8000/ 10.99.0.1:8000/ 192.168.77.5:8000/ 172.20.5.5:8000/ 172.31.255.9:8000/ 100.64.1.1:8000/ 169.254.9.9:8000/ 198.51.100.7:8000/ '[fd00::5]:8000/' '[fd7a:115c:a1e0::5]:8000/' '[2001:db8:1::5]:8000/')
reach() {
  local target=$1
  asjob curl -s -m 4 -o /dev/null -w "${HTTP_CODE}" "${target}" 2>/dev/null
  return 0
}
job() {
  local target=$1
  : > /tmp/job.last
  asjob podman run --rm "${SAFE[@]}" --memory 128m --pids-limit 50 "${IMAGE}" sh -c 'cat /etc/resolv.conf; wget -T 4 -O /dev/null "$1"' sh "${target}" > /tmp/job.last 2>&1
}
# True when the other end answered at all. A public site may turn away a shared runner address with an HTTP error (it
# did, with 403, for api.github.com); that answer still proves the job got out, which is all this asks.
job_gets_an_answer() {
  local target=$1
  job "${target}" && return 0
  grep -q 'server returned error: HTTP/' /tmp/job.last
}
# Positive controls: before any rule exists, the job user and a job with a network reach every one of these, so a
# "refused" below can only come from the rules and not from a listener that was never there.
for u in "${PRIVATE[@]}" "${GIT_URL}"; do
  check "before the rules the job user reaches ${u} (control)" test "$(reach "${u}")" = 200
done
for u in 10.99.0.1:8000/ 192.168.77.5:8000/ 172.20.5.5:8000/ 100.64.1.1:8000/ 198.51.100.7:8000/; do
  check "before the rules a job with a network reaches ${u} (control)" job "${u}"
done
# A job on the host network whose processes run as a user other than root inside the container: their host id comes from
# the job user's sub-id range, not from its own id, so a rule on the job user's id alone would never judge them.
hostjob() {
  local inside_user=$1 target=$2
  : > /tmp/job.last
  asjob podman run --rm --network host --user "${inside_user}" "${SAFE[@]}" --memory 128m --pids-limit 50 "${IMAGE}" wget -T 4 -O /dev/null "${target}" > /tmp/job.last 2>&1
}
for iu in 0:0 1000:1000; do
  for u in 10.99.0.1:8000/ 198.51.100.7:8000/ 127.0.0.1:8000/; do
    check "before the rules a host-network job as ${iu} reaches ${u} (control)" hostjob "${iu}" "${u}"
  done
done

# What a job must still be refused although the git server's address and port are open: another port on the same
# address, the container's own private address, another container's, and UDP to the same address and port.
rootget() {
  local target=$1
  curl -s -m 4 -o /dev/null -w "${HTTP_CODE}" "${target}"
  return 0
}
LOOKALIKES=("${SECOND_PORT}" "${GIT_CONTAINER}" "${OTHER_CONTAINER}")
udp_answers() { # the output of a command that sent "ping" to ${GIT_ADDR} port 8000 over UDP
  local said=$1
  grep -q pong <<<"${said}"
}
udp_host() { udp_answers "$("$@" sh -c 'printf ping | nc -u -w 2 "$1" 8000' sh "${GIT_ADDR}" 2>/dev/null)"; }
udp_job() { udp_answers "$(asjob podman run --rm "${SAFE[@]}" "${IMAGE}" sh -c 'printf ping | nc -u -w 2 "$1" 8000' sh "${GIT_ADDR}" 2>/dev/null)"; }
for u in "${LOOKALIKES[@]}"; do
  check "before the rules root reaches ${u} (control)"          test "$(rootget "${u}")" = 200
  check "before the rules the job user reaches ${u} (control)"  test "$(reach "${u}")" = 200
  check "before the rules a job with a network reaches ${u} (control)" job "${u}"
done
check "before the rules root reaches the git address over UDP (control)"     udp_host env
check "before the rules the job user reaches the git address over UDP (control)" udp_host asjob
check "before the rules a job with a network reaches the git address over UDP (control)" udp_job

# The rules are the agent's own file, filled in the same way (internal/agent/cirules renders it too).
RULES_TEMPLATE="${SCRIPT_DIR}/../../internal/agent/cirules/pi_ci.nft"
# The node's own name servers, as the agent lists them (CIGuard.usableNameServers): the stub resolver when listed, then
# at most three others, IPv4, once each. Left out: this node's own addresses (a node running its own resolver would
# otherwise open that to jobs), loopback other than the stub, 0.0.0.0, multicast and link-local. Jobs may ask these on
# port 53 and nothing else of theirs.
OWN_ADDRS=$(ip -o -4 addr show | awk '{for (i=1;i<NF;i++) if ($i=="inet") {split($(i+1),a,"/"); print a[1]}}')
DNS_ADDRS="127.0.0.53"
others=0
for f in /run/systemd/resolve/resolv.conf /etc/resolv.conf; do
  while read -r ns; do
    case " ${DNS_ADDRS//,/} " in
      *" ${ns} "*) continue ;;
      *) ;;
    esac
    case "${ns}" in
      127.*|0.*|169.254.*|22[4-9].*|23[0-9].*) continue ;;
      *) ;;
    esac
    if grep -qxF "${ns}" <<<"${OWN_ADDRS}"; then continue; fi
    if [[ "${others}" -ge 3 ]]; then continue; fi
    others=$((others + 1))
    DNS_ADDRS="${DNS_ADDRS}, ${ns}"
  done < <(awk '$1=="nameserver" && $2 ~ /^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$/ {print $2}' "${f}" 2>/dev/null)
done
echo "name servers jobs may ask: ${DNS_ADDRS}"
sed -e "s/@DNS_ADDRS@/{ ${DNS_ADDRS} }/g" -e "s/@JOB_UIDS@/{ ${JOB_UID}, ${SUB_START}-${SUB_END} }/g" -e "s/@GIT_ADDR@/${GIT_ADDR}/g" -e 's/@GIT_PORT@/8000/g' "${RULES_TEMPLATE}" > /tmp/pi_ci.nft
if nft -c -f /tmp/pi_ci.nft && nft -f /tmp/pi_ci.nft; then ok "the rule set loads"; else bad "the rule set does not load"; exit 1; fi
EXPECTED=$(nft list table inet pi_ci | sha256sum)

check "other users still reach the node's own listener" test "$(curl -s -m 4 -o /dev/null -w "${HTTP_CODE}" 127.0.0.1:8000/)" = 200
check "the job user reaches the git server address"      test "$(reach "${GIT_URL}")" = 200
for u in "${PRIVATE[@]}"; do
  check "the job user is refused ${u}" test "$(reach "${u}")" != 200
done
check "the job user resolves names (the host resolver answers on 127.0.0.53 port 53 only)" asjob getent hosts api.github.com
check "the job user reaches the internet" test "$(reach https://api.github.com/)" != 000

# the same from inside a job with Podman's own networking on
check "a job with a network reaches the git server address" job "${GIT_URL}"
check "a job with a network reaches the internet"           job_gets_an_answer https://api.github.com/
for u in 10.99.0.1:8000/ 192.168.77.5:8000/ 172.20.5.5:8000/ 100.64.1.1:8000/; do
  check "a job with a network is refused ${u}" not job "${u}"
done

# A host-network job as root, and as a user other than root, inside the container: judged by the sub-id range.
for iu in 0:0 1000:1000; do
  check "a host-network job as ${iu} still reaches the git server address" hostjob "${iu}" "${GIT_URL}"
  for u in 10.99.0.1:8000/ 198.51.100.7:8000/ 127.0.0.1:8000/ 172.20.5.5:8000/; do
    check "a host-network job as ${iu} is refused ${u}" not hostjob "${iu}" "${u}"
  done
done

# The Docker-run git server's neighbours stay refused: the rule that lets the rewritten connection through names the
# one address, the one port and TCP, so none of these gets in. Root (not the job user) still reaches them all.
for u in "${LOOKALIKES[@]}"; do
  check "root still reaches ${u} with the rules loaded"              test "$(rootget "${u}")" = 200
  check "the job user is refused ${u}"                               test "$(reach "${u}")" != 200
  check "a job with a network is refused ${u}"                       not job "${u}"
  for iu in 0:0 1000:1000; do
    check "a host-network job as ${iu} is refused ${u}"              not hostjob "${iu}" "${u}"
  done
done
check "root still reaches the git address over UDP with the rules loaded" udp_host env
check "the job user is refused the git address over UDP"             not udp_host asjob
check "a job with a network is refused the git address over UDP"     not udp_job

# --- 5 -----------------------------------------------------------------------------------------------------------
rules_ok() {
  [[ "$(nft list table inet pi_ci 2>/dev/null | sha256sum)" == "${EXPECTED}" ]]
  return $?
}
check "the start check passes with the rules in place" rules_ok
nft delete table inet pi_ci
check "the start check refuses when the table is gone" not rules_ok
nft -f /tmp/pi_ci.nft && nft add rule inet pi_ci out ip daddr 1.2.3.4 accept
check "the start check refuses when the table was changed" not rules_ok

exit "${fail}"
