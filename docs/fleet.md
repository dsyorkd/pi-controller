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
