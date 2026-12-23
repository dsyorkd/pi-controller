# Fleet membership

Nodes can find each other and show who is online using gossip
(hashicorp/memberlist). This is membership only: it tells a node which other
nodes exist, whether they serve the API and UI, and their version. Shared
records (join tokens, users, clusters) are a later step.

It is off by default. Turn it on in `/etc/pi/pi.yaml` on each node that serves
the UI:

    fleet:
      enabled: true
      port: 7946                 # TCP and UDP
      secret_file: /etc/pi/fleet.key
      seeds: ["pi-04.local"]     # optional; known nodes in the database are tried too

Put the same text in `secret_file` on every node: gossip is encrypted and
authenticated with a key derived from it, and a node with a different key is
refused. Without a `secret_file` anyone on the network can join the list, and
the server logs a warning.

`GET /api/v1/fleet/members` (viewer role) returns
`{"enabled": true, "members": [{"name", "address", "port", "online", "self", "serves", "api_port", "version"}]}`.

Only nodes that serve the UI gossip for now; agent-only nodes join in a later
step.

## Shared state (replication)

Gossip only tells nodes who is up. Replication is what makes every serving node
hold the same nodes, clusters, join tokens, logins, settings and network canvas.
It is **off by default**; a single node runs exactly as before.

> **Not ready to enable yet.** Leave replication off on real nodes until the
> follow-up change to node admission and enrolment has been merged.

Records are written through a Raft group: a change goes to the leader, is
applied in the same order on every node, and each node keeps its own SQLite
database. What only a machine can know (a node's status, last seen, maintenance
state) stays local.

```yaml
fleet:
  advertise_addr: 192.168.4.12   # how other nodes reach this one
  replication:
    enabled: true
    bootstrap: true              # only on the first node
    port: 7947                   # Raft traffic
  secret_file: /etc/pi/fleet.secret   # required: protects the secrets below
```

Every node uses the same `secret_file`. The first node shares its login signing
key and its stored-secrets key (used for saved router API keys) with the fleet,
sealed under a key derived from that file, and every other node adopts them. So a
login, or a saved UniFi key, works on any serving node. Sessions on a joining node
end once it adopts the fleet's key. (If `PI_CONTROLLER_JWT_SECRET` is set, the
signing key is yours to set the same on every node and is not shared.)

- **First node** (`bootstrap: true`): starts a new fleet and shares everything it
  already holds, so nothing is lost.
- **Other nodes**: set `enabled: true` and leave `bootstrap` off. They must start
  with an **empty database**; a node that already has nodes, clusters or users
  refuses to start rather than have them silently replaced. Move the old database
  aside first.
- **Enrol a node first.** Raft and forwarded writes run over mutual TLS, and a
  node is only accepted if its certificate was issued directly by the fleet's CA
  and carries a node identity. (A certificate from a cluster's own CA, or a
  service certificate you approved, does not count.) The first node makes the CA
  and its own certificate in `<data_dir>/raft-tls`. For any other node, an admin
  asks a serving node to sign one, and saves the answer on the new node before it
  starts:

  ```sh
  curl -k -X POST https://leader:8080/api/v1/fleet/invite \
    -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
    -d '{"id": "pi-04", "address": "192.168.4.13"}' > invite.json
  # on pi-04, in <data_dir>/raft-tls (node.pem holds the key: mode 0600):
  jq -r .ca invite.json > ca.pem; jq -r '.cert, .key' invite.json > node.pem   # one file: certificate, then key
  ```

  The answer holds the node's private key, so move it over a channel you trust and
  delete it afterwards. Check that the CA fingerprint in the answer matches the one
  on the Certificates page. Certificates last a year; enrol the node again before
  then.
- **Admit a node** from the leader (admin login). Add `"voter": false` for a small
  node that should follow without taking part in elections:

  ```sh
  curl -k -X POST https://leader:8080/api/v1/fleet/voters \
    -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
    -d '{"id": "pi-04", "addr": "192.168.4.13:7947"}'
  ```

### Known limits (this release)

- A node's certificate is not renewed automatically: enrol it again before the
  year is up.
- The Raft port and the port above it (forwarded writes) must both be open between nodes.
- Renaming a cluster is refused while state is shared.
