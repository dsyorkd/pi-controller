#!/bin/sh
# First-boot join for a Raspberry Pi. `pi boot-config` puts this script and
# pi-join.conf on the SD card's boot partition and cloud-init runs it once, with
# the network up. It installs the pi client, joins the control plane, and then
# deletes pi-join.conf (it holds the join token) and itself.
#
# Safe to run by hand as root; with no pi-join.conf next to it, it does nothing.
set -u

DIR=$(cd "$(dirname "$0")" && pwd)
CONF="$DIR/pi-join.conf"
LOG="${PI_JOIN_LOG:-/var/log/pi-join.log}"
ATTEMPTS="${PI_JOIN_ATTEMPTS:-20}"
DELAY="${PI_JOIN_RETRY_DELAY:-15}"

[ -f "$CONF" ] || { echo "pi-join: $CONF not found; nothing to do"; exit 0; }

exec >>"$LOG" 2>&1
echo "pi-join: starting at $(date)"

SERVER="" TOKEN="" PIN="" NAME="" INSECURE=""
CR=$(printf '\r')
# Read as data, never sourced: the file sits on a partition anyone can edit.
while IFS= read -r line; do
	# Split at the first "=" by hand: read with IFS='=' would also strip the
	# "=" that ends a base64 pin.
	key="${line%%=*}"
	value="${line#*=}"
	value="${value%"$CR"}"
	case "$key" in
	server) SERVER="$value" ;;
	token) TOKEN="$value" ;;
	pin) PIN="$value" ;;
	name) NAME="$value" ;;
	insecure) INSECURE="$value" ;;
	*) ;; # comments and unknown keys
	esac
done <"$CONF"

if [ -z "$SERVER" ] || [ -z "$TOKEN" ]; then
	echo "pi-join: $CONF needs server= and token="
	exit 1
fi

SCRIPT=$(mktemp) || exit 1
trap 'rm -f "$SCRIPT"' EXIT

# The install script's own arguments, then curl's.
# The token goes in the environment, not the arguments, so it is not in `ps`.
set -- --server "$SERVER"
[ -z "$PIN" ] || set -- "$@" --pin "$PIN"
[ -z "$NAME" ] || set -- "$@" --name "$NAME"
[ "$INSECURE" != "true" ] || set -- "$@" --insecure

attempt=1
while [ "$attempt" -le "$ATTEMPTS" ]; do
	echo "pi-join: attempt $attempt of $ATTEMPTS"
	if [ -n "$PIN" ]; then
		curl -fsSL -k --pinnedpubkey "$PIN" -o "$SCRIPT" "$SERVER/install.sh"
	else
		curl -fsSL -o "$SCRIPT" "$SERVER/install.sh"
	fi && PI_JOIN_TOKEN="$TOKEN" sh "$SCRIPT" "$@" && {
		echo "pi-join: joined $SERVER"
		# The token is spent; do not leave it on the card.
		rm -f "$CONF" "$DIR/pi-join.sh"
		exit 0
	}
	attempt=$((attempt + 1))
	sleep "$DELAY"
done

echo "pi-join: giving up; $CONF is left in place. Fix the problem and run: sudo sh $DIR/pi-join.sh"
exit 1
