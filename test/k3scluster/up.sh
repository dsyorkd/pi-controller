#!/usr/bin/env bash
# Starts three K3s servers with embedded etcd as containers on their own Docker
# network, on one machine. Nothing here touches anything outside Docker.
#
#   K3SC_DIR   where to put the files the test reads (default: a fresh temp dir, printed)
#   K3SC_OLD   K3s version the cluster starts on (default v1.34.12+k3s1)
#   K3SC_NEW   K3s version the test upgrades to (default v1.34.13+k3s1)
#
# Prints K3SC_DIR on the last line. Take it down with down.sh.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo="$(cd "$here/../.." && pwd)"
old="${K3SC_OLD:-v1.34.12+k3s1}"
new="${K3SC_NEW:-v1.34.13+k3s1}"
dir="${K3SC_DIR:-$(mktemp -d)}"
old_image="rancher/k3s:${old//+/-}"
new_image="rancher/k3s:${new//+/-}"
net=pc-k3s-net
token=pcproof
mkdir -p "$dir"

docker network inspect "$net" >/dev/null 2>&1 || docker network create --subnet 172.29.0.0/24 "$net" >/dev/null
docker pull -q "$old_image" >/dev/null
docker pull -q "$new_image" >/dev/null

# The etcd check the agent runs, as a static binary to run beside each server.
(cd "$repo" && CGO_ENABLED=0 go build -o "$dir/etcdprobe" ./test/k3scluster/etcdprobe)

# The new K3s binary the test swaps in, taken from the new image.
cid="$(docker create "$new_image")"
docker cp "$cid:/bin/k3s" "$dir/k3s-new"
docker rm "$cid" >/dev/null

common=(--disable traefik --disable servicelb --disable metrics-server --disable local-storage)
for i in 1 2 3; do
  name="pc-k3s-$i"
  docker rm -f "$name" >/dev/null 2>&1 || true
  if [ "$i" = 1 ]; then
    args=(server --cluster-init --token "$token" "${common[@]}")
  else
    args=(server --server https://pc-k3s-1:6443 --token "$token" "${common[@]}")
  fi
  docker run -d --name "$name" --hostname "$name" --privileged --network "$net" --ip "172.29.0.1$i" \
    -p "127.0.0.1:1644$i:6443" "$old_image" "${args[@]}" >/dev/null
  # The first server must be up before the others join it.
  if [ "$i" = 1 ]; then
    for _ in $(seq 1 90); do
      docker exec "$name" kubectl get nodes 2>/dev/null | grep -q ' Ready' && break
      sleep 2
    done
  fi
done

# Wait for three Ready servers, with no fixed sleeps.
for _ in $(seq 1 120); do
  ready="$(docker exec pc-k3s-1 kubectl get nodes --no-headers 2>/dev/null | awk '$2=="Ready"' | wc -l)"
  [ "$ready" = 3 ] && break
  sleep 3
done
[ "${ready:-0}" = 3 ] || { echo "only ${ready:-0} servers became Ready" >&2; docker logs pc-k3s-1 --tail 30 >&2; exit 1; }

# Each server's own binary, for the upgrade code to work on, and the kubeconfig.
for i in 1 2 3; do
  mkdir -p "$dir/n$i/bin" "$dir/n$i/data/server/db/etcd" "$dir/n$i/restore"
  docker cp "pc-k3s-$i:/bin/k3s" "$dir/n$i/bin/k3s"
  : > "$dir/n$i/k3s.service"
done
docker cp pc-k3s-1:/etc/rancher/k3s/k3s.yaml "$dir/kubeconfig.yaml"
echo "$old_image" > "$dir/old-image"
echo "$dir"
