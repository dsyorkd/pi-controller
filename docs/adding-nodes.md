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

With TLS on, the command pins the control plane's public key, so a self-signed
certificate is safe to use. If a proxy in front of the control plane presents a
different certificate, leave TLS off on the control plane itself (no
`api.tls_cert_file`) so no pin is added.

## On the node

| What | Where |
| --- | --- |
| Binary | `/usr/local/bin/pi` |
| Config | `/etc/pi/pi.yaml` |
| Agent token | `/var/lib/pi/agent.token` |
| Logs | `journalctl -u pi-client` |

Running a new install command on the same machine re-joins it and updates the
binary.

Traffic from the control plane to the node agent (port 9091) is not yet
encrypted, so keep nodes on a network you trust.
