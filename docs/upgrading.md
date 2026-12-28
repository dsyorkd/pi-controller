# Upgrading

How to move a node to a new version, and the changes you are most likely to
notice when you do. This list is short on purpose: it holds changes that make
something stop, ask for something new or behave differently. Everything else is in
the pull request history.

## How to upgrade

On each node, as root:

```sh
sudo pi upgrade
```

It fetches the new binary from the control plane, swaps it in and restarts the
node's service without the control plane taking the node out of its cluster. Details and the manual steps
are in [Upgrading and removing nodes](agent-lifecycle.md).

Before you start, copy the data directory of the node that serves the UI
(`/var/lib/pi` on a node set up with `pi install-server`) while the controller is stopped. The
database file is the whole state, and a newer version may change it in a way an
older one cannot read.

## Changes you will notice

### The controller refuses to start with sign-in off on an open address

Setting `api.auth_enabled: false` is only accepted when `api.host` is a loopback
address (`127.0.0.1`, `::1` or `localhost`). Anything else, including an empty
host or `0.0.0.0`, stops the controller at start-up with a message that names both
settings, because anyone on the network could then approve nodes and change them.

To fix it, remove `auth_enabled: false` (sign-in is on by default), or set
`api.host: 127.0.0.1`.

### Sign-in needs HTTPS

Login and refresh are refused over plain HTTP when HTTPS is required, and plain
HTTP on the HTTPS port answers `400`. A fresh install makes its own self-signed
certificate, so your browser warns until you trust it. Behind a proxy that ends
TLS, list it under `api.trusted_proxies`. See [REST](rest.md#sessions-passwords-and-users)
and [Adding nodes](adding-nodes.md#the-certificate-on-a-fresh-install).

### Agents need a token and are reached over TLS

The agent on each node refuses to start without a token and always serves TLS.
The control plane pins each node's certificate when the node joins. If you
reinstall a node or replace its certificate, join it again so the new one is
pinned. See [Controller-to-agent security](rest.md#controller-to-agent-security).

### Passwords and sessions

Passwords are 10 to 72 characters. A refresh token works once, and every session
ends seven days after sign-in, so people sign in again about once a week.

### Stored tokens and kubeconfigs are sealed

The first start takes a checked copy of the database, then seals agent tokens, K3s join tokens and kubeconfigs with `secrets.key`. Back that file up, and read [Sealed secrets](database.md#sealed-secrets) before going back to an older build.

### The database changes mode on first start

The first start on a database from an older version switches it to WAL mode and
first saves a copy as `pi-controller.db.before-wal`. Delete the copy when you are
happy. Copy the `-wal` and `-shm` files too if you copy the database by hand. See
[Database](database.md).

### Old GPIO readings are deleted

Readings older than `gpio.retention_period` (24 hours by default) are removed when
the controller starts and every hour after. Each device keeps its newest reading.
Set `gpio.retention_period: "0"` to keep everything. See [Database](database.md#gpio-readings).

### K3s and Docker installers are built in

The agent no longer downloads install scripts. It carries pinned, checksummed
copies of the K3s and Docker installers, so installing works without reaching a
script host. New clusters use a K3s version that was tested with this release;
nodes that join an existing cluster install the version its servers run.

### Apps will not deploy over old data

Deploying an app onto data that an earlier deploy left behind is refused unless
you set the app setting `existing_data` to `reuse` or `move_aside`, so a new password or setup never
silently overwrites it. See [REST](rest.md#apps-on-nodes).

### Joining an existing machine needs a confirmation

A join with a MAC address that is already registered is refused unless the token
was made with `"allow_replace": true`, or an admin approves the request with
`{"replace": true}`. See [Adding nodes](adding-nodes.md#re-flashing-a-node-that-is-already-registered).

### Sharing state between nodes (replication) is stricter

Replication is off by default. If you turn it on, nodes refuse to run without TLS,
and making a new fleet refuses a weak fleet secret. See [Fleet](fleet.md).

### One binary, `--serve`

Every machine runs `pi`. Whether it serves the UI is `--serve` (or `serve:` in the
config file). The older `--role control-plane` and `--role client` still work and
print a note. `sudo pi install-server` stops and removes a separate `pi-client`
service on the same machine because the agent now runs inside `pi-controller`; the
node keeps its identity.
