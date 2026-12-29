#!/usr/bin/env bash
# Starts a real controller (with the web UI embedded) and a real agent on this machine, joins the agent to the
# controller, and runs node-page.mjs in a browser against them. The agent runs as root, because the one change the test
# makes is to /etc/hosts (the line it adds is marked and the test removes it again).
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

WORK="$(mktemp -d)"
mkdir -p "$WORK/c" "$WORK/a/data"
PIDS=()
cleanup() {
	status=$?
	[[ -z "${EDIT_FILE:-}" ]] || $SUDO rm -f "$EDIT_FILE" || true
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
