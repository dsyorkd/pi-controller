#!/usr/bin/env bash
# Starts a real controller (with the web UI embedded) and a real agent on this machine, joins the agent to the
# controller, and runs node-page.mjs in a browser against them. The agent runs as root, because the one change the test
# makes is to /etc/hosts (the line it adds is marked and the test removes it again).
#
# The cluster, network and node-history pages are tried after the Updates page, on the same K3s (clusters.mjs).
#
# The Updates page is tried before them, against a real K3s and a second agent, both in throw-away Docker containers (so Docker is
# needed; PI_SKIP_UPDATES=1 leaves it out). That agent's machine is a container whose only package source is a small local
# archive with one demo package, so the test can only ever change that package, on a container, never on this machine,
# whatever updates this machine has waiting.
#
# Needs: the web UI built into internal/webui/dist (make ui), Go, Node 22, a Chrome or Chromium (PI_BROWSER), curl,
# openssl, and root or passwordless sudo.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
HERE="$ROOT/test/browser"
API_PORT="${PI_TEST_API_PORT:-18080}"
GRPC_PORT="${PI_TEST_GRPC_PORT:-19090}"
AGENT_PORT="${PI_TEST_AGENT_PORT:-19100}"
URL="https://127.0.0.1:$API_PORT"

[[ -f "$ROOT/internal/webui/dist/index.html" ]] || { echo "run.sh: the web UI is not built into internal/webui/dist; run 'make ui' first" >&2; exit 2; }

SUDO=""
[[ "$(id -u)" == 0 ]] || SUDO="sudo"

if [[ "${PI_SKIP_UPDATES:-}" != 1 ]]; then
	command -v docker >/dev/null || { echo "run.sh: Docker is needed for the Updates page test (a real K3s runs in it); set PI_SKIP_UPDATES=1 to leave that test out" >&2; exit 2; }
	command -v dpkg-deb >/dev/null || { echo "run.sh: dpkg-deb is needed for the Updates page test; set PI_SKIP_UPDATES=1 to leave it out" >&2; exit 2; }
fi
K3S_NAME="pictl-browser-k3s"
K3S_IMAGE="${PI_K3S_IMAGE:-rancher/k3s:v1.34.13-k3s1}" # keep equal to DefaultK3sVersion (internal/services/k3s.go), as the e2e job does
DEMO_PKG="pictl-browser-demo"
AGENT_NAME="pictl-browser-agent"
AGENT_IMAGE="${PI_AGENT_IMAGE:-ubuntu:24.04}"

WORK="$(mktemp -d)"
mkdir -p "$WORK/c" "$WORK/a/data"
PIDS=()
cleanup() {
	status=$?
	[[ -z "${EDIT_FILE:-}" ]] || $SUDO rm -f "$EDIT_FILE" || true
	if [[ -n "${UPDATES_SET_UP:-}" ]]; then
		docker rm -f "$K3S_NAME" "$AGENT_NAME" >/dev/null 2>&1 || true
		[[ -z "${REPO:-}" ]] || rm -rf "$REPO" || true
	fi
	for p in "${PIDS[@]:-}"; do
		if [[ -n "$p" ]]; then $SUDO kill "$p" 2>/dev/null || true; fi
	done
	if [[ "$status" != 0 ]]; then
		echo "---- controller log (tail)"; tail -n 40 "$WORK/c/log" 2>/dev/null || true
		echo "---- agent log (tail)"; tail -n 40 "$WORK/a/log" 2>/dev/null || true
	fi
	$SUDO rm -rf "$WORK" 2>/dev/null || true
	exit "$status"
}
trap cleanup EXIT

# No proxy for the processes: the controller dials the agent on this machine's own address.
clean_env=(env -u HTTPS_PROXY -u HTTP_PROXY -u https_proxy -u http_proxy -u ALL_PROXY -u all_proxy NO_PROXY='*' no_proxy='*')

echo "build"
(cd "$ROOT" && CGO_ENABLED=0 go build -o "$WORK/pi-controller" ./cmd/pi-controller && CGO_ENABLED=0 go build -o "$WORK/pi-agent" ./cmd/pi-agent)

cat > "$WORK/c/config.yaml" <<EOF
local_node: false
app: {data_dir: $WORK/c/data, environment: production}
database: {path: $WORK/c/data/pi.db, max_open_conns: 1, max_idle_conns: 1, conn_max_lifetime: 5m, log_level: error}
api: {host: 127.0.0.1, port: $API_PORT, auth_enabled: true}
grpc: {host: 127.0.0.1, port: $GRPC_PORT}
agent_client: {port: $AGENT_PORT}
log: {level: info, format: text, output: stdout}
discovery: {enabled: false}
EOF
cat > "$WORK/a/config.yaml" <<EOF
app: {data_dir: $WORK/a/data, environment: production}
log: {level: info, format: text, output: stdout}
grpc_client: {server_address: "127.0.0.1:$GRPC_PORT", node_id: browser-node, node_name: browser-node}
agent_server: {enable_gpio: true, address: 0.0.0.0, port: $AGENT_PORT, auth_token_file: $WORK/a/data/agent.token}
EOF

echo "start the controller"
"${clean_env[@]}" "$WORK/pi-controller" -c "$WORK/c/config.yaml" --log-format text > "$WORK/c/log" 2>&1 &
PIDS+=("$!")
for _ in $(seq 1 60); do
	# Something else may already answer on the port; the controller started here must be the one that is alive.
	kill -0 "${PIDS[0]}" 2>/dev/null || { echo "the controller exited at start-up (is port $API_PORT in use?)" >&2; exit 1; }
	curl -fsk --noproxy '*' "$URL/health" >/dev/null 2>&1 && break
	sleep 1
done
curl -fsk --noproxy '*' "$URL/health" >/dev/null || { echo "the controller did not come up" >&2; exit 1; }
sleep 2 # a controller that cannot bind its port exits within moments
kill -0 "${PIDS[0]}" 2>/dev/null || { echo "the controller exited at start-up (is port $API_PORT in use?)" >&2; exit 1; }
PASSWORD="$(tr -d '\n' < "$WORK/c/data/initial-admin-password")"

# The file the node page opens and edits. It is owned by the user running the test, so the test can also change it
# from outside; /srv is a place the editor treats as harmless, so saving needs no tick.
WANT_EDIT_FILE="${PI_EDIT_FILE:-/srv/pictl-browser-test.txt}"
# The test overwrites this file and deletes it when it ends, so it must not be a file that is already there.
if $SUDO test -e "$WANT_EDIT_FILE" || $SUDO test -L "$WANT_EDIT_FILE"; then
	echo "run.sh: $WANT_EDIT_FILE already exists; the test would overwrite and delete it. Set PI_EDIT_FILE to a path that does not exist." >&2
	exit 2
fi
EDIT_FILE="$WANT_EDIT_FILE" # set only now, so the clean-up never deletes a file that was already there
$SUDO mkdir -p "$(dirname "$EDIT_FILE")"
$SUDO install -m 0666 -o "$(id -u)" -g "$(id -g)" /dev/null "$EDIT_FILE"
printf 'first text\n' > "$EDIT_FILE"

api() { curl -fsk --noproxy '*' "$@"; }
json_field() {
	local key="$1"
	python3 -c 'import json,sys; print(json.load(sys.stdin)[sys.argv[1]])' "$key"
}
TOKEN="$(api -X POST "$URL/api/v1/auth/login" -H 'Content-Type: application/json' -d "{\"username\":\"admin\",\"password\":\"$PASSWORD\"}" | json_field access_token)"
JOIN="$(api -X POST "$URL/api/v1/join-tokens" -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' -d '{"node_name":"browser-node"}' | json_field token)"
PIN="sha256//$(openssl x509 -in "$WORK/c/data/tls/server.crt" -pubkey -noout | openssl pkey -pubin -outform der | openssl dgst -sha256 -binary | base64)"

echo "join and start the agent"
"${clean_env[@]}" "$WORK/pi-agent" join -c "$WORK/a/config.yaml" --controller "$URL" --pin "$PIN" --token "$JOIN" --name browser-node
$SUDO "${clean_env[@]}" "$WORK/pi-agent" -c "$WORK/a/config.yaml" --log-format text > "$WORK/a/log" 2>&1 &
PIDS+=("$!")

echo "wait for the node page's data"
for _ in $(seq 1 60); do
	api -o /dev/null "$URL/api/v1/nodes/1/system" -H "Authorization: Bearer $TOKEN" 2>/dev/null && break
	sleep 1
done
api -o /dev/null "$URL/api/v1/nodes/1/system" -H "Authorization: Bearer $TOKEN" || { echo "the controller cannot read the agent's system view" >&2; exit 1; }

echo "run the browser"
[[ -d "$HERE/node_modules/playwright-core" ]] || (cd "$HERE" && npm ci --ignore-scripts --no-audit --no-fund)
cd "$HERE"
# The first-run path and the certificate path change nothing on the node, so they go first; node-page.mjs then makes its one change and takes it away.
PI_URL="$URL" PI_ADMIN_PASSWORD="$PASSWORD" PI_NODE_NAME=browser-node PI_SCREENSHOT="$HERE/browser-failure.png" node first-run.mjs
PI_URL="$URL" PI_ADMIN_PASSWORD="$PASSWORD" PI_NODE_NAME=browser-node PI_SCREENSHOT="$HERE/browser-failure.png" node certificates.mjs
PI_URL="$URL" PI_ADMIN_PASSWORD="$PASSWORD" PI_NODE_ID=1 PI_EDIT_FILE="$EDIT_FILE" PI_SCREENSHOT="$HERE/browser-failure.png" node node-page.mjs

if [[ "${PI_SKIP_UPDATES:-}" == 1 ]]; then
	echo "the Updates page test is left out (PI_SKIP_UPDATES=1)"
	exit 0
fi

echo "updates: a throw-away machine whose only package archive holds one security update"
UPDATES_SET_UP=1 # from here the clean-up also removes the K3s and agent containers
# apt reads the archive as its own unprivileged user, so the directory must be readable by anyone.
REPO="$(mktemp -d)"
chmod 755 "$REPO"
make_deb() { # version
	local d="$WORK/deb-$1"
	mkdir -p "$d/DEBIAN"
	printf 'Package: %s\nVersion: %s\nArchitecture: all\nMaintainer: test <test@example.invalid>\nDescription: a package for the Updates page test\n' "$DEMO_PKG" "$1" > "$d/DEBIAN/control"
	dpkg-deb --build "$d" "$REPO/${DEMO_PKG}_$1_all.deb" >/dev/null
}
index_repo() {
	# The index is written by hand (a flat archive needs only a Packages file and a Release file), so no archive tool is needed.
	(
		cd "$REPO"
		: > Packages
		for f in ./*.deb; do
			{
				dpkg-deb -f "$f"
				printf 'Filename: %s\nSize: %s\nSHA256: %s\n\n' "$f" "$(stat -c %s "$f")" "$(sha256sum "$f" | cut -d' ' -f1)"
			} >> Packages
		done
		# The suite ends in -security, which is how the agent tells a security update from another one.
		{
			printf 'Origin: pictl-browser-test\nSuite: pictl-security\nCodename: pictl-security\nArchitectures: all\nComponents: main\nDescription: the Updates page test\n'
			printf 'Date: %s\nSHA256:\n %s %s Packages\n' "$(date -Ru)" "$(sha256sum Packages | cut -d' ' -f1)" "$(stat -c %s Packages)"
		} > Release
		chmod 644 Packages Release ./*.deb
	)
	# The test machine has only this archive as a source, so refreshing it reads nothing from the network.
	if docker inspect "$AGENT_NAME" >/dev/null 2>&1; then
		docker exec "$AGENT_NAME" apt-get update -qq >/dev/null
	fi
}
make_deb 1.0
make_deb 2.0
index_repo
# The agent that the Updates page talks to runs in a container with only this archive as a package source. The host agent
# (used for the node page above) is stopped first, because the container takes over its port and identity.
$SUDO kill "${PIDS[1]}" 2>/dev/null || true
PIDS[1]=""
sleep 2
docker rm -f "$AGENT_NAME" >/dev/null 2>&1 || true
docker run -d --name "$AGENT_NAME" --network host -v "$WORK:$WORK" -v "$REPO:$REPO:ro" "$AGENT_IMAGE" sleep infinity >/dev/null
in_agent() { docker exec "$AGENT_NAME" "$@"; }
in_agent sh -c "rm -rf /etc/apt/sources.list /etc/apt/sources.list.d/* && echo 'deb [trusted=yes] file:$REPO ./' > /etc/apt/sources.list.d/demo.list && apt-get update -qq >/dev/null"
in_agent apt-get install -y -qq "$DEMO_PKG=1.0" >/dev/null
installed() { in_agent dpkg-query -W -f='${Version}' "$DEMO_PKG"; }
# Nothing but the demo package may be upgradable there.
[[ "$(in_agent sh -c "apt list --upgradable 2>/dev/null | grep -c upgradable")" == "1" ]] || { echo "the test machine has updates waiting other than the demo package" >&2; exit 1; }
docker exec -d "$AGENT_NAME" sh -c "exec $WORK/pi-agent -c $WORK/a/config.yaml --log-format text > $WORK/a/log 2>&1"
[[ "$(installed)" == "1.0" ]] || { echo "the demo package is at $(installed), not 1.0" >&2; exit 1; }

echo "updates: a real K3s with the agent's node in it"
docker rm -f "$K3S_NAME" >/dev/null 2>&1 || true
# K3s gets its own network (only its API port is published, on 127.0.0.1), not this machine's: with `--network host` its pod
# network interfaces (cni0, flannel.1, a veth per pod) came and went on the runner while the browser ran, and Chromium
# fails a request with net::ERR_NETWORK_CHANGED whenever the machine's interfaces change under it.
docker run -d --name "$K3S_NAME" --privileged -p 127.0.0.1:6443:6443 "$K3S_IMAGE" server --disable=metrics-server --node-name browser-node >/dev/null
# A fresh K3s node reports Ready, can go NotReady again within seconds, and the controller refuses to start an update on a node
# that is not Ready, so wait until it has stayed Ready for 16 seconds in a row.
steady=0
for _ in $(seq 1 120); do
	if docker exec "$K3S_NAME" kubectl get nodes 2>/dev/null | grep -q ' Ready'; then steady=$((steady + 1)); else steady=0; fi
	[[ "$steady" -ge 8 ]] && break
	sleep 2
done
[[ "$steady" -ge 8 ]] || { echo "K3s did not come up and stay Ready" >&2; docker logs --tail 30 "$K3S_NAME" >&2; exit 1; }
docker cp "$K3S_NAME:/etc/rancher/k3s/k3s.yaml" "$WORK/kubeconfig.yaml"
(cd "$ROOT" && CGO_ENABLED=0 go build -o "$WORK/seed" ./test/browser/seed)
"$WORK/seed" -db "$WORK/c/data/pi.db" -kubeconfig "$WORK/kubeconfig.yaml" -endpoint https://127.0.0.1:6443 -node browser-node -name browser-cluster

updates_env=(PI_URL="$URL" PI_ADMIN_PASSWORD="$PASSWORD" PI_NODE_NAME=browser-node PI_CLUSTER=browser-cluster PI_PACKAGE="$DEMO_PKG" PI_SCREENSHOT="$HERE/browser-failure.png")
echo "updates: plan and update from the page"
env "${updates_env[@]}" PI_PHASE=plan node updates.mjs
env "${updates_env[@]}" PI_PHASE=update node updates.mjs
[[ "$(installed)" == "2.0" ]] || { echo "after the update the demo package is at $(installed), not 2.0" >&2; exit 1; }
[[ -z "$(docker exec "$K3S_NAME" kubectl get node browser-node -o jsonpath='{.spec.unschedulable}')" ]] || { echo "the node is still cordoned after the update" >&2; exit 1; }
echo "updates: a newer version of the package is waiting; stop that update part way and roll back from the page"
make_deb 3.0
index_repo
env "${updates_env[@]}" PI_PHASE=rollback node updates.mjs
[[ "$(installed)" == "2.0" ]] || {
	echo "after the rollback the demo package is at $(installed), not 2.0" >&2
	api "$URL/api/v1/updates/rollouts" -H "Authorization: Bearer $TOKEN" >&2 || true
	exit 1
}
[[ -z "$(docker exec "$K3S_NAME" kubectl get node browser-node -o jsonpath='{.spec.unschedulable}')" ]] || { echo "the node is still cordoned after the rollback" >&2; exit 1; }
echo "updates: update once more, then roll the finished update back from the page"
env "${updates_env[@]}" PI_PHASE=update node updates.mjs
[[ "$(installed)" == "3.0" ]] || { echo "after the second update the demo package is at $(installed), not 3.0" >&2; exit 1; }
env "${updates_env[@]}" PI_PHASE=undo node updates.mjs
[[ "$(installed)" == "2.0" ]] || {
	echo "after rolling the finished update back the demo package is at $(installed), not 2.0" >&2
	api "$URL/api/v1/updates/rollouts" -H "Authorization: Bearer $TOKEN" >&2 || true
	exit 1
}
[[ -z "$(docker exec "$K3S_NAME" kubectl get node browser-node -o jsonpath='{.spec.unschedulable}')" ]] || { echo "the node is still cordoned after rolling back the finished update" >&2; exit 1; }
echo "updates: the page worked against a real controller, agent and K3s"
echo "clusters: the cluster, network and node pages against the same K3s"
PI_URL="$URL" PI_ADMIN_PASSWORD="$PASSWORD" PI_NODE_NAME=browser-node PI_CLUSTER=browser-cluster PI_SCREENSHOT="$HERE/browser-failure.png" node clusters.mjs
