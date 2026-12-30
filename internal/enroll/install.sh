#!/bin/sh
# Installs the pi client on this Linux machine, joins it to a control plane and
# runs it as a systemd service. The control plane serves this script and the
# binary; the copy-paste command comes from POST /api/v1/join-tokens.
#
# Re-running it with a new token re-joins the machine and updates the binary.
set -eu

SERVER=""
TOKEN="${PI_JOIN_TOKEN:-}"
PIN=""
NAME=""
INSECURE=""

# Overridable so the script can be tested without touching the real system.
ROOT="${PI_INSTALL_ROOT:-}"

usage() {
	echo "usage: install.sh --server URL --token TOKEN [--pin sha256//...] [--name NODE] [--insecure]" >&2
	exit 2
}

die() {
	echo "pi install: $*" >&2
	exit 1
}

# fetch URL OUTFILE. The pin identifies the control plane's own key, so it stands
# in for certificate authority checks (the certificate is often self-signed).
fetch() {
	url="$1"
	out="$2"
	if [ -n "$PIN" ]; then
		curl -fsSL -k --pinnedpubkey "$PIN" -o "$out" "$url"
	else
		curl -fsSL -o "$out" "$url"
	fi
}

# fetch_code URL OUTFILE saves the answer whatever its status and prints the
# HTTP status, so a caller can tell "not found" from every other failure.
fetch_code() {
	url="$1"
	out="$2"
	if [ -n "$PIN" ]; then
		curl -sSL -k --pinnedpubkey "$PIN" -o "$out" -w '%{http_code}' "$url"
	else
		curl -sSL -o "$out" -w '%{http_code}' "$url"
	fi
}

# check_download DIGEST_URL FILE compares FILE with the SHA-256 the control plane
# gives. That checksum comes from the same place as the binary, so it catches a
# damaged or partial download, not a control plane someone has taken over. Only
# a 404 (an older control plane that has no checksum) is used with a warning;
# any other answer, or no answer, stops the install.
check_download() {
	digest_url="$1"
	file="$2"
	want_file="$file.sha256"
	code=$(fetch_code "$digest_url" "$want_file") || die "could not ask the control plane for the binary's checksum"
	case "$code" in
	200) ;;
	404)
		rm -f "$want_file"
		echo "Warning: the control plane gave no checksum (an older version), so this download could not be checked." >&2
		return 0
		;;
	*) die "the control plane answered HTTP $code when asked for the binary's checksum; nothing was installed" ;;
	esac
	want=$(cut -d' ' -f1 <"$want_file")
	rm -f "$want_file"
	case "$want" in
	*[!0-9a-f]* | "") die "the control plane's checksum is not a SHA-256" ;;
	*) ;;
	esac
	[ "${#want}" = 64 ] || die "the control plane's checksum is not a SHA-256"
	if command -v sha256sum >/dev/null 2>&1; then
		got=$(sha256sum "$file" | cut -d' ' -f1)
	elif command -v shasum >/dev/null 2>&1; then
		got=$(shasum -a 256 "$file" | cut -d' ' -f1)
	else
		echo "Warning: neither sha256sum nor shasum is installed, so this download could not be checked." >&2
		return 0
	fi
	[ "$got" = "$want" ] || die "the downloaded binary does not match the checksum the control plane gave (damaged or incomplete download); nothing was installed"
}

main() {
	while [ $# -gt 0 ]; do
		case "$1" in
		--server) [ $# -ge 2 ] || usage; SERVER="${2%/}"; shift 2 ;;
		--token) [ $# -ge 2 ] || usage; TOKEN="$2"; shift 2 ;;
		--pin) [ $# -ge 2 ] || usage; PIN="$2"; shift 2 ;;
		--name) [ $# -ge 2 ] || usage; NAME="$2"; shift 2 ;;
		--insecure) INSECURE=1; shift ;;
		*) usage ;;
		esac
	done
	[ -n "$SERVER" ] && [ -n "$TOKEN" ] || usage

	case "$SERVER" in
	https://*) ;;
	http://*) [ -n "$INSECURE" ] || die "refusing to use plain http without --insecure" ;;
	*) die "--server must start with https://" ;;
	esac

	[ "$(uname -s)" = "Linux" ] || die "only Linux is supported"
	[ "$(id -u)" = "0" ] || die "run as root (pipe to 'sudo sh')"
	command -v curl >/dev/null 2>&1 || die "curl is required"
	command -v systemctl >/dev/null 2>&1 || die "systemd is required"

	case "$(uname -m)" in
	x86_64 | amd64) ARCH=amd64 ;;
	aarch64 | arm64) ARCH=arm64 ;;
	armv7l | armv8l) ARCH=armv7 ;;
	*) die "unsupported CPU architecture: $(uname -m)" ;;
	esac

	BIN="$ROOT/usr/local/bin/pi"
	CONF="$ROOT/etc/pi/pi.yaml"
	DATA="$ROOT/var/lib/pi"
	UNIT="$ROOT/etc/systemd/system/pi-client.service"

	if [ -f "$CONF" ] && grep -q -e '^role: *"\{0,1\}control-plane' -e '^serve: *true' "$CONF"; then
		die "$CONF says this machine serves the API and UI; not overwriting it"
	fi

	mkdir -p "$(dirname "$BIN")" "$(dirname "$CONF")" "$DATA" "$(dirname "$UNIT")"
	chmod 700 "$DATA"

	# Staged next to their destinations, so nothing is replaced until the join
	# has succeeded.
	NEW_BIN="$BIN.new"
	NEW_CONF="$CONF.new"
	trap 'rm -f "$NEW_BIN" "$NEW_BIN.sha256" "$NEW_CONF"' EXIT

	echo "Downloading pi ($ARCH) from $SERVER"
	fetch "$SERVER/download/pi-linux-$ARCH" "$NEW_BIN" || die "could not download the binary from $SERVER"
	check_download "$SERVER/download/pi-linux-$ARCH.sha256" "$NEW_BIN"
	chmod 755 "$NEW_BIN"
	"$NEW_BIN" version >/dev/null || die "the downloaded binary does not run on this machine"

	# The control plane's host, without scheme, port or path.
	HOST="${SERVER#*://}"
	HOST="${HOST%%/*}"
	case "$HOST" in
	\[*) HOST="${HOST%%]*}]" ;;
	*) HOST="${HOST%%:*}" ;;
	esac

	cat >"$NEW_CONF" <<CONFIG
# Written by the pi installer.
serve: false
app:
  data_dir: "$DATA"
agent_server:
  auth_token_file: "$DATA/agent.token"
grpc_client:
  server_address: "$HOST"
CONFIG

	set -- join --config "$NEW_CONF" --controller "$SERVER" --token-file "$DATA/agent.token"
	[ -z "$PIN" ] || set -- "$@" --pin "$PIN"
	[ -z "$NAME" ] || set -- "$@" --name "$NAME"
	[ -z "$INSECURE" ] || set -- "$@" --insecure
	PI_JOIN_TOKEN="$TOKEN" "$NEW_BIN" "$@" || die "join failed"

	mv "$NEW_BIN" "$BIN"
	mv "$NEW_CONF" "$CONF"

	cat >"$UNIT" <<SERVICE
[Unit]
Description=Pi client node agent
Wants=network-online.target
After=network-online.target

[Service]
ExecStart=$BIN --config $CONF
WorkingDirectory=$DATA
Restart=always
RestartSec=5
# When the service stops only the agent is told to exit. An installer it started
# (apt, dpkg, the K3s or Docker installer) is left to finish its step instead of
# being killed in the middle of a package; systemd kills what is left only after
# TimeoutStopSec, the same wait the agent allows an installer.
KillMode=mixed
TimeoutStopSec=1800
# On a small node (a Pi Zero 2 W has 512 MB) the kernel's out-of-memory killer picks
# an app or a build before it picks the agent that manages them. The agent is also
# asked to collect garbage early rather than grow, which costs nothing at its size.
OOMScoreAdjust=-500
Environment=GOMEMLIMIT=256MiB
# Root, because the agent drives GPIO hardware.
NoNewPrivileges=yes
ProtectHome=yes
# No ProtectSystem: the agent installs software (K3s, Docker), which writes to
# /usr and /etc.
PrivateTmp=yes

[Install]
WantedBy=multi-user.target
SERVICE

	systemctl daemon-reload
	systemctl enable pi-client.service
	systemctl restart pi-client.service
	sleep 3
	systemctl is-active --quiet pi-client.service ||
		die "the service did not stay up; see: journalctl -u pi-client"

	echo "Done. This machine has joined $SERVER and pi-client.service is running."
}

# Everything runs from main so a truncated download does nothing.
main "$@"
