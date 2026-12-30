# Proxmox on the network map

Pi Controller can read a Proxmox VE host or cluster and draw its virtual machines
and containers on the network map, next to the nodes. It only reads: nothing here
starts, stops, creates or changes a guest. It is off until an admin enters an
address and an API token.

## What it shows

- Each Proxmox host, with its bridges, bonds and VLAN interfaces and the address
  it is reached on.
- Each virtual machine and container on that host: running or stopped, and its
  network cards (bridge, VLAN tag, hardware address, and a container's static
  address).
- Which guests are nodes of the fleet. A guest is tied to a node by the hardware
  address of a network card, then by a shared IP address, then by the same name.
  A host is tied to a node when the node has its address.
- Which segment each card sits on: by address, by VLAN tag, or by the bridge it
  plugs into.

A virtual machine's own IP address is only known to its guest agent, which needs
more rights than this integration asks for, so it is not read. A virtual machine
that is also a node still shows its address through the node.

## Setting it up

1. In Proxmox, create a user for it under **Datacenter > Permissions > Users**,
   for example `pi-controller@pve`. It needs no password.
2. Under **API Tokens**, add a token for that user, for example `map`. Leave
   **Privilege Separation** ticked. Copy the secret: Proxmox shows it once.
3. Under **Permissions**, add an API Token Permission for that token, path `/`,
   role **PVEAuditor**, propagate on. PVEAuditor is read-only; it is the least
   that lets the token list hosts, guests and their network settings.
4. In Pi Controller open **Network**, then the Proxmox card. Enter the address
   (port 8006 is assumed), the token ID (`pi-controller@pve!map`) and the secret.
5. Choose **Check certificate**. Compare the fingerprint it shows with the one
   in Proxmox under **Datacenter > (node) > System > Certificates**, then choose
   **Trust this certificate**. Pi Controller keeps that fingerprint and refuses a
   server that presents anything else.
6. Choose **Save and test**.

## Certificates and the token

- The connection is always https. A plain `http://` address is refused.
- Proxmox makes its own certificate, which no certificate authority signed. Pi
  Controller does not switch checking off. Either the certificate chains to an
  authority the controller trusts (for example one your fleet CA signed), or you
  confirm its fingerprint once and it is pinned.
- If the server later presents a different certificate, the connection stops
  before the token is sent. Check why, and save the connection with the new
  fingerprint if the change was on purpose.
- The secret is sealed with the key kept next to the database, is never returned
  by the API, and stays with the address it was saved for: changing the address
  needs the secret entered again.

## Cost

While nobody has the Network page open, nothing is read. With it open, the list of
hosts and guests is one request every 20 seconds. A guest's network cards and a
host's bridges are read once and kept for 3 minutes, four requests at a time, so a
first look at a large cluster fills in over a few looks. At most 200 guests'
cards are read.

## API

All routes are admin only.

| Method   | Path                                           | Description |
|----------|------------------------------------------------|-------------|
| `GET`    | `/api/v1/network/integrations/proxmox`         | The saved address and token ID, whether a secret is stored, the pinned fingerprint. Never the secret. |
| `PUT`    | `/api/v1/network/integrations/proxmox`         | Save `{"url", "token_id", "secret", "fingerprint"}`. Leave `secret` out to keep the saved one; send `"fingerprint": ""` to go back to checking against trusted authorities. |
| `DELETE` | `/api/v1/network/integrations/proxmox`         | Remove the connection, secret and pin. |
| `POST`   | `/api/v1/network/integrations/proxmox/certificate` | Body `{"url"}`. Shows the certificate the server presents (fingerprint, subject, issuer, expiry). Only a handshake is made. |
| `POST`   | `/api/v1/network/integrations/proxmox/test`    | Reads the server once and reports how many hosts, machines and containers it found. |

`GET /api/v1/network/map` then carries `hypervisors` and a `proxmox` section
(`connected`, `error`, `partial`).
