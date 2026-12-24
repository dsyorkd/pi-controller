# Upgrading and removing nodes

A node's place in its cluster depends on its pi agent. The control plane checks
every agent every 30 seconds. If a node's agent stays silent for longer than the
**grace period** (10 minutes), the control plane takes the node out of its
cluster, because a node whose agent has been uninstalled has nothing left that
could do it itself.

That makes the way you stop the agent matter. There are three cases.

## Upgrading pi on a node

Use `pi upgrade`. Run it on the node, as root:

```sh
sudo pi upgrade
```

It puts the node in **upgrade mode**, downloads the new binary from the control
plane (or takes `--binary FILE`), checks that it runs, swaps it in, restarts
`pi-client.service` and leaves upgrade mode. While upgrade mode is on, a quiet
agent is not a reason to remove the node.

If you would rather do the steps yourself:

```sh
sudo pi maintenance start --for 30m     # up to 24h; the default is 15m
sudo systemctl stop pi-client
# replace /usr/local/bin/pi
sudo systemctl start pi-client
sudo pi maintenance end
```

Upgrade mode ends by itself after the time you gave. If the agent is not back by
then, the usual grace period starts from that moment, so a slow upgrade has
`--for` plus 10 minutes. Admins can also set it from the API
(`POST /api/v1/nodes/{id}/maintenance`).

Re-running the install command also replaces the binary, but the agent is down
for a few seconds with no upgrade mode. That is well inside the grace period.

**Do not** stop the service and delete the binary without upgrade mode. After 10
minutes the control plane takes the node out of its cluster.

## Removing a node on purpose

```sh
sudo pi uninstall
```

The control plane drains the node, deletes it from Kubernetes (and K3s's node
password record, so the name can join again), removes K3s through the agent and
deletes the node from the fleet. Then `pi uninstall` removes the service, the
binary, the config and the agent's own files in its data directory (the token,
the control plane link and the agent's certificates); the directory itself goes
only if nothing else is in it. `--keep-data` keeps them, and `--yes` skips the
question.

On a machine that also runs the pi-controller server, `pi uninstall` refuses,
because the server shares `/var/lib/pi` and uninstalling would remove its
database, CA and keys. `--remove-server` removes the server and its data too.
If `/var/lib/pi-controller` is a link to another disk, or the config points the
database, data or Raft folder into that disk, nothing inside the target is deleted
(it may be shared): only the link is removed, and the command prints the target and
every such path so you can delete pi's database, keys and Raft log by hand.

A server of an active cluster is refused (`409`), as with deprovisioning: removing
a control plane server needs more care than this does.

If the control plane cannot be reached, `pi uninstall --offline` removes K3s and pi
from the machine without it. The control plane then removes the node from the
cluster once the agent has been silent past the grace period.

## When an agent just goes quiet

A worker node whose agent is silent past the grace period, and that is not in
upgrade mode, is drained, deleted from Kubernetes and unlinked from its cluster so
it can join a new one. A node that is only rebooting or briefly offline comes back
inside the grace period and nothing happens.

- If the agent answers again later, the control plane removes the K3s that is still
  installed on the node.
- If K3s keeps running on a machine whose agent is gone, it can register itself
  with the cluster again; remove it with the K3s uninstall script on the machine.
- Servers are never removed automatically. They show as unreachable.
- If no agent at all answers in a check, nobody is removed: that points at the
  control plane's own network, not at every node at once.

## Seeing it: the PiNode resource

Each node in a cluster has a `PiNode` custom resource in the cluster, written by
the control plane:

```console
$ kubectl get pinodes
NAME    PHASE      AGENT   LAST HEARTBEAT         UPGRADE UNTIL
pi-04   Healthy    true    2026-12-20T02:41:03Z
pi-05   Upgrading  false   2026-12-20T02:30:11Z   2026-12-20T02:50:00Z
pi-06   Unreachable false  2026-12-20T02:29:50Z
```

`kubectl get pinodes -o wide` adds the message. A node in the `Unreachable` phase
shows `status.removeAfter`, when the node is removed if it is still silent. The
resource is deleted when the node leaves the cluster. It is read-only: the
control plane owns it, and the node's record in the fleet is the source of truth.

## Deleting a cluster

Deleting a cluster uses the same cleanup: K3s is stopped on every node of the
cluster, servers included, and the nodes are unlinked so they can join a new
cluster straight away.

## Settings

The grace period is 10 minutes. In Go it is the `WithAgentGrace` server option;
there is no config file setting yet.
