---
title: Adding nodes
---

# Adding a node with one command

One command installs `pi` on a Linux machine, joins it to the control plane and
runs it as the `pi-client` systemd service. It supports amd64, arm64 (64-bit
Raspberry Pi) and armv7 (32-bit Raspberry Pi 2 and later). The Pi Zero and Pi 1
(armv6) are not supported.

## Once, on the control plane

1. Put the node binaries where the control plane serves them from:

   ```bash
   make build-node-binaries
   ```

   This writes `data/binaries/pi-linux-{amd64,arm64,armv7}`. The control plane
   looks in `api.binary_dir`, which defaults to `binaries` under `app.data_dir`.

   **Checksums.** To use binaries someone else built, such as a release, put the
   release's `SHA256SUMS` file in the same directory. The control plane then
   compares each binary with it and refuses to serve one that is not listed or
   does not match, with an error that names the file. Without that file it serves
   what is there, as before, and logs that the binary is unverified.

   Every download carries the binary's SHA-256 (the `X-Pi-Sha256` header, or
   `/download/pi-linux-<arch>.sha256` as one line of `sha256sum` output). The
   install script and `pi upgrade` compare what they downloaded with it and stop
   if it differs; against an older control plane that gives none, they continue
   and print a warning. This checksum comes from the same control plane as the
   binary, so it guards against a damaged or partial download, not against a
   control plane someone has taken over. Signing the checksum list is not done
   yet.

2. Set `api.public_url` (or `PI_CONTROLLER_PUBLIC_URL`) to the address nodes
   reach the control plane at, for example `https://pi-controller.lan:8080`.
   Without it, the address your own API request used goes into the command.

## For each node

Ask for a join token as an admin:

```bash
curl -X POST https://pi-controller.lan:8080/api/v1/join-tokens \
  -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H "Content-Type: application/json" -d '{}'
```

Paste the `install_command` from the response into a shell on the new machine.
The token works once and expires after an hour.

Without TLS no command is returned unless the request body is
`{"insecure": true}`, because the token and the binary could then be read or
replaced on the network.

### The certificate on a fresh install

`pi install-server` writes no certificate settings, and the defaults point at
`/etc/pi-controller/tls/server.{crt,key}`, which nothing creates. A node whose
settings are still those defaults and whose files are missing makes a
self-signed certificate under `<data_dir>/tls` and serves HTTPS with it (a
browser warns until you trust it, or until you install one from the fleet CA,
see `ca.md`). Files already at the default paths, such as ones a playbook put
there, are used as they are and are never replaced, so a saved pin stays valid.
If you set `api.tls_cert_file` and `api.tls_key_file` yourself and a file is
missing, the node stops with an error that names it; it never falls back to
plain HTTP. Versions before this fix stopped at start-up on a fresh install
unless the files were put there by hand.

With TLS on, the command pins the control plane's public key, so a self-signed
certificate is safe to use. If a proxy in front of the control plane presents a
different certificate, leave TLS off on the control plane itself (no
`api.tls_cert_file`) so no pin is added.

## Joining from an SD card, with no shell

For a Raspberry Pi you never log in to: put a join file on the SD card and the
board installs `pi` and joins on its first boot.

This needs Raspberry Pi OS **Trixie or later**, which runs cloud-init on first
boot and reads `user-data` from the boot partition. Older images (Bookworm)
are not supported.

1. Flash the card with Raspberry Pi Imager and set Wi-Fi, SSH and so on as usual.
   Leave the card mounted when it finishes (the boot partition is called
   `bootfs`). The Pi needs a network that reaches the control plane.
2. Create a join token. Add `"node_name": "rack-1"` to the request body to name
   the node, and a longer `"ttl"` (at most `24h`) if the card will sit a while.
3. On your own computer, with the card mounted:

   ```bash
   pi boot-config --boot /Volumes/bootfs \
     --controller https://pi-controller.lan:8080 \
     --token pij_... --pin sha256//...   # --pin only for a self-signed certificate
   ```

   The token response also carries `boot_files` (`pi-join.conf` and
   `pi-join.sh`) with the address and pin already filled in. You would still need
   to add a `runcmd: [[sh, /boot/firmware/pi-join.sh]]` entry to `user-data`, so
   `pi boot-config` is the easier route.
4. Eject the card and boot the board. The first boot downloads `pi`, joins, starts
   the `pi-client` service and deletes `pi-join.conf`. Progress is in
   `/var/log/pi-join.log`. If it cannot finish in about five minutes it keeps the
   file, and you can run `sudo sh /boot/firmware/pi-join.sh` once the problem is
   fixed.

`pi-join.conf` holds the join token until first boot, so treat the card like a
password. The token works once, whatever happens to the card.

## On the node

| What | Where |
| --- | --- |
| Binary | `/usr/local/bin/pi` |
| Config | `/etc/pi/pi.yaml` |
| Agent token | `/var/lib/pi/agent.token` |
| Logs | `journalctl -u pi-client` |

Running a new install command on the same machine re-joins it and updates the
binary.

Traffic from the control plane to the node agent (port 9091) is TLS. The agent
makes its own certificate, and the control plane pins it when the node joins. See
[Controller-to-agent security](rest.md#controller-to-agent-security).

## Re-flashing a node that is already registered

Nodes are matched by MAC address, and anyone on the network can read a MAC address, so joining with a MAC that is already registered is refused unless it is confirmed on the control plane:

- With a token: create the token with `"allow_replace": true` (`POST /api/v1/join-tokens`). A token without it cannot take over an existing node, and the refusal does not use up the token.
- With approval in the UI: the request list shows `replaces_node` (the registered node's name, role and cluster, and whether its pinned agent certificate differs). Approve with `{"replace": true}` to confirm.

A node that is a server of a cluster cannot be replaced; remove it from the cluster first. When a node offers its agent certificate fingerprint (`pi join` does), the controller pins it at join time.

## A node whose MAC address changed

A new network card, or a cloned virtual machine, gives a registered node a different MAC address. When it asks to join under its old name it is refused ("a node named ... is already registered with another MAC address"), because a name alone proves nothing. A join token cannot take a node over by its name either.

Ask to join with a request instead. The request list shows `replaces_node` with `by_name: true` and the node's current `mac_address`, so the admin sees exactly which node it would take over. Approve with `{"replace": true}`: the node keeps its record (cluster and role), takes the new MAC address, is reached over TLS only, gets a new agent token, and the agent certificate pinned for the old MAC address is dropped. The same limits apply as for a re-flash: a server of a cluster has to be removed from the cluster first. If the machine is really another one, give it another name instead.

While the fleet shares its state (replication on), this move is refused: a node on an older build would apply it as something else. Remove the old node first, then approve the request as a new node.

## Serving the UI from a node

Any Linux node can also serve the API and UI. On the machine, run as root:

    sudo pi install-server

This installs the `pi-controller` systemd service, which runs as root like the
`pi-client` agent service does. The agent inside it drives GPIO and installs K3s
and apps, which need root. If the machine already runs `pi-client`, that service
is stopped and removed, because the agent now runs inside `pi-controller`; the
machine keeps its node identity. An existing `/etc/pi/pi.yaml` is left alone.
