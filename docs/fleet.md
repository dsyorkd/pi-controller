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
- **Admit a node** from the leader (admin login). Add `"voter": false` for a small
  node that should follow without taking part in elections:

  ```sh
  curl -k -X POST https://leader:8080/api/v1/fleet/voters \
    -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
    -d '{"id": "pi-04", "addr": "192.168.4.13:7947"}'
  ```

### Known limits (this release)

- Writes must go to the leader. Another node answers 503 and names the leader.
  Forwarding follower writes needs the fleet's certificate authority and comes with it.
- Raft traffic is not yet encrypted or authenticated. Only enable replication on a
  network you trust until the fleet CA lands.
- Renaming a cluster is refused while state is shared.
