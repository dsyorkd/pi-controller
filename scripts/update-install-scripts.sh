#!/usr/bin/env bash
# Refreshes the vendored K3s and Docker install scripts that the agent runs.
#
#   scripts/update-install-scripts.sh <k3s-commit-or-tag> <docker-install-commit>
#
# Either argument may be "-" to keep the current pin. Review the diff before committing:
# the scripts run as root on every node.
set -euo pipefail
cd "$(dirname "$0")/../internal/agent/installscripts"
k3s_ref="${1:--}"
docker_ref="${2:--}"
tmp="$(mktemp)"
trap 'rm -f "$tmp"' EXIT
while read -r name url _; do
	case "$name" in "" | \#*) continue ;; esac
	case "$name" in
	k3s-install.sh) ref="$k3s_ref"; url="$(sed -E "s#(k3s-io/k3s/)[^/]+#\\1${ref}#" <<<"$url")" ;;
	docker-install.sh) ref="$docker_ref"; url="$(sed -E "s#(docker/docker-install/)[^/]+#\\1${ref}#" <<<"$url")" ;;
	esac
	if [[ "$ref" == "-" ]]; then
		url="$(awk -v n="$name" '$1==n {print $2}' sources.txt)"
	fi
	curl -fsSL "$url" -o "$name.new"
	sh -n "$name.new"
	mv "$name.new" "$name"
	printf '%s %s %s\n' "$name" "$url" "$(sha256sum "$name" | cut -d' ' -f1)" >>"$tmp"
done < <(grep -v '^#' sources.txt)
{ grep '^#' sources.txt; cat "$tmp"; } >sources.txt.new
mv sources.txt.new sources.txt
echo "updated; run: go test ./internal/agent/ -run InstallScript"
