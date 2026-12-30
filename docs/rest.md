# REST API Reference

Pi Controller has a REST API for managing clusters, nodes, apps and GPIO devices. Everything the web UI does goes through it. The API is served by the main `pi-controller` control plane binary.

## Authentication

API endpoints are secured and require proper authentication. Depending on the configuration, this can be certificate-based (mTLS) or token-based (JWT/OIDC). Refer to the Security Documentation for more details.

### Logging in

On first start the control plane creates an `admin` account. Set `PI_CONTROLLER_ADMIN_PASSWORD` to choose its password; otherwise a random one is written to `<data_dir>/initial-admin-password` (mode 0600). Change it and delete the file.

```
POST /api/v1/auth/login    {"username": "admin", "password": "..."}
POST /api/v1/auth/refresh  {"refresh_token": "..."}
```

Both return `access_token`, `refresh_token`, `token_type`, `expires_in` and `user`. Send the access token as `Authorization: Bearer <token>`. Refresh tokens are only accepted by the refresh endpoint. The JWT signing key is stored in `<data_dir>/jwt.secret` (or taken from `PI_CONTROLLER_JWT_SECRET`) so tokens survive restarts and are shared with the gRPC server.

### Sessions, passwords and users

Every sign-in is a session. A refresh token works once: each refresh returns a new one, and the one before it is still accepted for 30 seconds (so two browser tabs refreshing together both keep working). Using an older token after that means it was copied, and ends the whole session. A session ends seven days after the sign-in whatever happens in between, so refreshing no longer renews it for another seven days: sign in again after that. On a fleet with replication on, sessions are not kept and tokens behave as before (see the fleet notes). `POST /api/v1/auth/logout` ends only the session it is called from (a token from before sessions existed still ends every session); `POST /api/v1/auth/logout-all` ends every session of the signed-in user, on every device. `POST /api/v1/auth/password` with `{"current_password", "new_password"}` (10 to 72 characters) sets a new password, ends every other session and returns a fresh token pair. **The web page and the refresh token.** A client that sends `X-Client-Type: web` (the controller's own page) is never given the refresh token in the response body. It is set as a cookie named `pi_refresh_<port>` (the port of the address the page was loaded from, so two controllers on one host do not share one) that is `HttpOnly`, `SameSite=Strict`, limited to `/api/v1/auth`, and `Secure`, so a script on the page cannot read it. `POST /api/v1/auth/refresh` with an empty body uses that cookie, and only when the request also has `X-Client-Type: web` and comes from the controller's own origin (a request from another site is refused with 403). Over plain http to an address other than this machine (a forwarding header such as `X-Forwarded-Proto` counts only from `api.trusted_proxies`), a Secure cookie would be dropped by the browser, so the page then gets the token in the body as before. `POST /api/v1/auth/signout` ends the session that the cookie belongs to and clears it with no access token, so a page left idle past its 15 minutes can still sign out; it has the same header and origin rules as a refresh with the cookie. Sign-out and sign-out-everywhere clear the cookie too. Other clients (the CLI, the desktop app) leave the header out and keep sending `{"refresh_token"}` in the body, as before. Admins manage accounts with `GET/POST /api/v1/users` and `PUT/DELETE /api/v1/users/:id`; the last enabled admin cannot be demoted, disabled or deleted. Logout, password changes, disabling, role changes and admin password resets end all of that user's access and refresh tokens at once and close their open WebSockets on the node that handled the change; on other fleet nodes an open WebSocket closes when its access token expires (15 minutes at most).

Login and refresh are refused over plain HTTP when HTTPS is required. Behind a TLS-terminating proxy, list the proxy under `api.trusted_proxies`; `X-Forwarded-Proto` is ignored from anyone else.

The signing secret must be at least 32 bytes (`openssl rand -hex 32`). Changing it logs everyone out.

> **Rolling upgrades:** a node that has not been upgraded does not know about session revocation. While older and newer nodes run together, a session ended on a new node can still be accepted by an old one until its token expires, and an old node's account writes can drop the revocation. Finish the upgrade before relying on logout.

> **Catching up:** with replication on, a node that has just restarted or installed a snapshot has not yet replayed everything the fleet has committed, so it could accept a session that was ended elsewhere. Until it has caught up, sign-in, token refresh and every authenticated request answer `503` with `Retry-After: 5` (gRPC: `UNAVAILABLE`). A node that cannot see a leader waits 30 seconds after it starts and then answers anyway, so a lone node is never locked out; the cost is that a node cut off from the fleet can miss a session that was ended elsewhere. Without replication this never applies.

## API Versioning

The current stable API version is `v1`, prefixed under `/api/v1/`.

---

## Cluster Management

Endpoints for creating, managing, and monitoring K3s clusters.

| Method | Endpoint                               | Description                  |
|--------|----------------------------------------|------------------------------|
| `GET`  | `/api/v1/clusters`                     | List all managed clusters.   |
| `POST` | `/api/v1/clusters`                     | Create a new cluster.        |
| `GET`  | `/api/v1/clusters/{id}`                | Get details for a specific cluster. |
| `PUT`  | `/api/v1/clusters/{id}`                | Update a cluster's configuration. |
| `DELETE`| `/api/v1/clusters/{id}`                | Delete a cluster. Its nodes are freed to join another cluster and K3s is stopped on all of them, servers included. |
| `POST` | `/api/v1/clusters/{id}/bootstrap`      | Install a K3s server on a node (operator). |
| `GET`  | `/api/v1/clusters/{id}/kubernetes`     | Live nodes, pods and version read from the cluster's own Kubernetes API. |

### Running Kubernetes

A new cluster starts `pending`. Bootstrapping it installs K3s on one joined node
through that node's agent:

```
POST /api/v1/clusters/{id}/bootstrap
{"node_id": 3, "version": "v1.34.13+k3s1"}    # version is optional
```

**Which K3s a cluster runs.** With no `version` (and none set when the cluster was defined) a new cluster gets the release this controller was tested with (`v1.34.13+k3s1` at the time of writing), not whatever K3s's stable channel is that day; give `version` to choose another. The cluster then records the version its first server reports. A node that joins later, a worker or another server, is installed at the version the cluster's servers run now (the lowest, if they differ, so a node is never newer than its servers), even if someone upgraded K3s by hand since. A cluster from before versions were recorded gets its version the first time a node joins. The saved version follows the servers, so it is lowered if a server runs less than the record says. A version a server reports that is not a K3s release is ignored. A server that is installed but does not answer is bounded by the saved version, so a node can still be added to replace a dead server; with no saved version to bound it, or no server answering at all, the join stops with a message naming the server instead of guessing.

The call answers `202` with the cluster in `provisioning`. The controller then
watches the agent; when K3s is up the cluster turns `active` (and its node
`ready`), with `master_endpoint` set to `https://<node ip>:6443`. If the install
fails or takes longer than 20 minutes the cluster turns `failed` and
`status_message` says why. A failed cluster can be bootstrapped again.

### Defining a cluster with nodes and networking

Everything beyond `name` is optional when creating a cluster, so the same call
works for a bare placeholder or for a fully planned cluster:

```json
POST /api/v1/clusters
{
  "name": "lab",
  "nodes": [
    {"node_id": 1, "role": "master"},
    {"node_id": 2, "role": "master"},
    {"node_id": 3}
  ],
  "network": {
    "pod_cidr": "10.50.0.0/16",
    "service_cidr": "10.51.0.0/16",
    "cluster_dns": "10.51.0.10",
    "cni": "flannel",
    "flannel_backend": "vxlan",
    "tls_sans": ["k8s.home.lan"]
  },
  "start": true
}
```

- `nodes` assigns nodes with a role (`worker`, the default, or `master`). Nothing
  is installed until the cluster starts; more than one `master` makes it a
  multi-server cluster. Nodes must have joined and not belong to another cluster.
- `network` fields left empty use the K3s defaults (`10.42.0.0/16` pods,
  `10.43.0.0/16` services). `cni: "none"` skips Flannel so you can install your
  own CNI. The pod and service networks must not overlap, `cluster_dns` must lie
  inside the service network, and no node address may sit inside either network.
  Every server of the cluster is installed with the same values.
- `start: true` installs K3s on the first `master` immediately and joins the
  other assigned nodes once it is running. Without it the cluster stays
  `pending`; `POST /clusters/{id}/bootstrap` with an empty body starts it later.
  If starting fails, the call still answers `201` with the cluster and
  `status_message` saying why.
- Also accepted: `version` (a K3s release) and `ha`.

### Multi-server (HA) clusters

Bootstrap with `"ha": true` to start the control plane with embedded etcd
(`k3s server --cluster-init`). The cluster is then marked `ha`, and more nodes can
join its control plane:

```
POST /api/v1/nodes/{id}/provision
{"cluster_id": 1, "role": "master"}           # role defaults to "worker"
```

Run an odd number of servers (3 or 5) so etcd keeps a quorum when one fails.
A cluster is either single-server or multi-server for good, because K3s cannot
convert one in place; asking a single-server cluster for another server returns
`409`. A control plane server is removed with
`POST /api/v1/nodes/{id}/deprovision?server=remove` (see below); without
`server=remove` deprovisioning a server returns `409` and names the option. The cluster's `master_endpoint`
is the first server; clients of a multi-server cluster should point at all
servers or a load balancer in front of them.

**Removing a dead server.** `POST /api/v1/nodes/{id}/deprovision?server=remove&confirm=<node name>`
takes a server out of a multi-server cluster, which is the way out when a server
is lost for good (before this, deleting the whole cluster was the only way). It is
an admin action, the name must be confirmed, and each attempt is recorded (who,
which server, forced or not, the result) with the node's other changes. K3s drops
the etcd member when the server's Node is deleted, so the controller deletes the
Node and its PiNode through a different, live server, waits until they are gone,
and only then unlinks the node, so any failure leaves the node linked and the call
safe to repeat (a marker, written before the delete, is what lets a retry accept
that the Node is already gone).

It returns `409`, changing nothing, when the cluster has a single server, would be
left with fewer than two, has lost quorum without that server (K3s's cluster-reset
procedure is needed instead), is already having a server removed, Kubernetes does
not list that server at the node's name and address, Kubernetes lists a different
number of control plane servers than pi has, or the server still looks alive. A
server counts as dead only when its agent does not answer and Kubernetes has seen
it not ready for at least 10 minutes; the refusal says how long is left. `&force=true`
removes one anyway and also uninstalls K3s from it; a server that was still
running can re-create its Node before K3s is gone, so check that it is.

The reply carries `warnings`. With two servers left the cluster cannot lose
another, so add a third. The removed machine must be wiped or reinstalled before
it is used again: K3s and its data stay on it until its agent is reached (the node
is flagged so K3s is removed as soon as the agent comes back, and etcd refuses a
removed member in any case). **Removing an etcd member this way has not yet been
run against a real cluster** unless a note in the pull request says so.

Once a cluster is `active`, `POST /api/v1/nodes/{id}/provision` with
`{"cluster_id": ...}` installs the K3s agent on that node and joins it as a
worker, and `deprovision` uninstalls it again. Provisioning into a cluster that
is not `active` returns `409`, and so does deprovisioning the server of an
active cluster. If the node's agent cannot be reached the call returns `502`
and the node is left as it was.

The cluster's join token and kubeconfig are stored in the controller database
(in plaintext, like the agent tokens) and are never returned by the API.
Controller restarts resume any install that was in flight.

### Live status

Every 30 seconds the controller asks each `active` or `degraded` cluster's
Kubernetes API how it is doing. If the API cannot be reached, or some nodes are
not `Ready`, the cluster becomes `degraded` and `status_message` says why; it
returns to `active` by itself when things recover. Node rows follow the
Kubernetes node they match (by recorded Kubernetes name, then by node name):
`ready` or `not_ready`, plus `kube_version`. Nodes being provisioned, in
maintenance or failed keep the status the controller set. Changes are pushed
over the WebSocket like any other update.

### Cluster Nodes

| Method | Endpoint                               | Description                  |
|--------|----------------------------------------|------------------------------|
| `GET`  | `/api/v1/clusters/{id}/nodes`          | List all nodes in a cluster. |
| `POST` | `/api/v1/clusters/{id}/nodes`          | Add a node to a cluster.     |
| `DELETE`| `/api/v1/clusters/{id}/nodes/{node}`   | Remove a node from a cluster.|

---

## Node Management

Endpoints for managing individual nodes.

| Method | Endpoint                         | Description                  |
|--------|----------------------------------|------------------------------|
| `GET`  | `/api/v1/nodes`                  | List all discovered nodes.   |
| `GET`  | `/api/v1/nodes/{id}`             | Get details for a specific node. |
| `PUT`  | `/api/v1/nodes/{id}`             | Update a node's configuration. |
| `POST` | `/api/v1/nodes/{id}/provision`   | Provision K3s on a node.     |
| `POST` | `/api/v1/nodes/{id}/deprovision` | Deprovision a node: drain it, delete it from Kubernetes and uninstall K3s. `?server=remove` (and `&force=true`) removes a control plane server of a multi-server cluster. |
| `POST` | `/api/v1/nodes/{id}/maintenance` | Put a node in upgrade mode (`{"duration": "30m"}`, operator). |
| `DELETE` | `/api/v1/nodes/{id}/maintenance` | Leave upgrade mode (operator). |

A node's own agent can also call `POST` / `DELETE /api/v1/agent/maintenance` and
`POST /api/v1/agent/uninstall` with its agent token (`Authorization: Bearer ...`
and `X-Pi-Node: <node name>`). See [Upgrading and removing nodes](agent-lifecycle.md).

---

## Apps on nodes

The controller can deploy apps from a built-in catalog onto a node. The agent
runs them as Docker containers, installing Docker first if the node has none.
The catalog has `pihole` (Pi-hole DNS ad blocker), `mariadb` (a database) and
`wordpress` (a web app that needs a database) `loadbalancer` (nginx that spreads requests over web servers), and `nodeexporter`, `prometheus` and `grafana` (node metrics, collected and drawn), `fileserver` (one folder shared over SMB) and `gitea` (a Git server with a web page).

| Method and path | Role | What it does |
|---|---|---|
| `GET /nodes/{id}/apps/{app}` | viewer | Phase (`not_deployed`, `deploying`, `running`, `stopped`, `removing`, `failed`), last error, image and ports |
| `POST /nodes/{id}/apps/{app}` | operator | Starts a deploy and answers 202 |
| `DELETE /nodes/{id}/apps/{app}` | operator | Starts a removal and answers 202; `?purge=true` also deletes the app's data |

Deploy takes an optional body `{"settings": {...}}`. For `mariadb`: `password`
(for the app user; generated when left out), `database` and `user` (both default
`app`) and `db_port` (default 3306). Root gets a random password nobody needs. To copy a database to a second node, deploy one with `replication` `primary` and another with `replication` `replica`, `primary_host` (and `primary_port`, default 3306); both need the same `repl_password`. The replica replays the primary's log from its first entry, so it ends up with the same database and users, and refuses writes (`--read-only`). Deploy the primary first. Switching to the replica after a failure is manual.
For `wordpress`: `db_host` and `db_password` (required), `db_port`, `db_name`,
`db_user` (defaults 3306, `app`, `app`) and `web_port` (default `8082`). For `loadbalancer`: `backends` (required, up to 8 `host:port` servers separated by commas, such as `192.168.4.20:8082,192.168.4.21:8082`) and `web_port` (default `8085`); requests go round-robin and a server that stops answering is skipped. For `nodeexporter`: `web_port` (default `19100`; it runs on the host network and reports the node itself). For `prometheus`: `targets` (required, up to 64 `host:port` metric sources separated by commas) and `web_port` (default `9090`); it keeps 7 days of history. For `grafana`: `prometheus_url` and `password` (both required; the password is the `admin` login), `dashboard` (optional JSON loaded as a ready-made dashboard) and `web_port` (default `3000`). For `pihole`: `password`
(8 to 128 printable characters; generated when left out), `timezone` (default
`UTC`) and `web_port` (default `8081`, so port 80 stays free). DNS listens on
port 53, so another DNS server on the node (such as `systemd-resolved`'s stub
listener) must be off. The response lists the settings used. A generated
password appears there once and is not stored by the controller; reset it on
the node with `docker exec pihole pihole setpassword`. A port the node already uses is refused with 400 and a free one is
suggested in the message ("web_port 80 is already used by the K3s ingress
(Traefik) on this node; try 8080"). On a node with K3s, ports 80, 443, 2379,
2380, 6443 and 10250 are taken. A second deploy while
the app exists answers 409. Without an app agent the endpoints answer 501.

For `fileserver`: `password` (required for sign-in; the controller makes one when left out and returns it once), `user` (default `share`), `share` (the share's name, default `files`), `folder` (optional; a plain path under `/srv`, `/mnt` or `/media` that already exists; left out, the app shares `/var/lib/pi-agent/apps/fileserver-files`), `read_only` (`yes` or `no`, default `no`), `owner_uid` (default 1000) and `smb_port` (default 445). There is no guest access, only the one folder is visible, and the container runs with a minimal set of capabilities. Removing the app never deletes the shared files, even with `?purge=true`; that only clears the app's own settings.

For `gitea`: `admin_password` (the first administrator's password; the controller makes one when left out and returns it once), `admin_user` (default `owner`; Gitea keeps names such as `admin` for itself), `admin_email` (default `owner@example.com`), `web_port` (default `3030`), `ssh_port` (default `2222`; port 22 is refused because the node's own SSH lives there) and `actions` (`true` or `false`, default `false`) and `site_url` (the address people use, such as `http://git.lan:3030/`; left out, it is the node's own address and the web port, and it is set from the start so clone links are right). Gitea's install page is locked, open registration is off, nothing can be seen without signing in, and Gitea Actions (its CI) is off unless `actions` is `true`. A build runner can only sign in to a Git server started with it on; it is read when the container starts, so turning it on later means removing the Git server keeping its repositories and starting it again (that sets a new administrator password). Repositories made while it was off do not have CI among their units: it is turned on for each in the repository's own settings. Removing the app keeps its repositories; `?purge=true` deletes them. Deploying again over kept repositories needs `existing_data` `reuse`, and sets a new password for the administrator.

**Who can reach the monitoring apps.** `nodeexporter`, `prometheus` and `grafana` take a `bind_address` setting: `auto` (the default) listens on the node's own address only, not on every interface such as a VPN or a second network card; `all` listens everywhere, as these apps did before; or give an IP address, such as `127.0.0.1` to keep an app on the node. Node-exporter and Prometheus have no login, so anyone on a network the chosen address reaches can read their metrics; Grafana asks for its `admin` password. Prometheus and Grafana now run as ordinary users (`nobody` and `grafana`) and the agent hands them their data directory. Apps deployed by an earlier build keep running as they were, listening on every interface: to narrow one, remove it (keeping its data is fine) and deploy it again. The app's status says which address it listens on. An app published on one address does not start after a reboot if that address is not up yet or has changed (a lease that moved): start it again once the node has its address, or deploy it with `bind_address` `all`. With no route to any network at deploy time, `auto` falls back to `127.0.0.1`, which is safe but leaves the app unreachable from the network until it is deployed again.

## Build jobs on a node

A node can run build jobs for the Git server (Gitea Actions). Build jobs are code somebody pushed, so they are **off until an admin turns them on**, and every call below needs the admin role. Turning them on has not been tried on real nodes, on Raspberry Pi OS or on a 64-bit ARM node yet; it runs in CI on a GitHub runner only.

- `GET /api/v1/nodes/{id}/ci-runner` says whether they are on, whether the runner is running, why the safety check fails now (`guard_error`), and, while they are off, what stops them from being turned on (`problems`).
- `POST /api/v1/nodes/{id}/ci-runner` turns them on. Body: `git_url` (for example `http://192.168.1.20:3030`; a name must have exactly one IPv4 address), `token` (the registration token from the Git server's runner page), `name` and `labels` (optional, `name:docker://image`). The token goes to the node, which uses it once; no answer, record or log holds it. The answer has `warnings`, for example when the Git server is reached over plain http, which sends the token and the runner's later traffic unencrypted.
- `DELETE /api/v1/nodes/{id}/ci-runner` turns them off, removes the runner, its registration and the network rules, and keeps the job user's home. The runner stays listed on the Git server until someone removes it there.

Jobs run as an unprivileged user in rootless containers, one at a time, with no capabilities, a read-only root and fixed limits. That user is kept off everything private on the node by network rules, and the runner starts only if a check of those rules and of cgroups v2 passes, before every start and every few seconds while it runs. The one exception to the rules is that jobs can look up names on the home network: port 53 of the node's own name servers (at most three), fixed when jobs are turned on; if the node's name servers change later, the check refuses until jobs are turned off and on again. There is no build runner for 32-bit nodes.

## GPIO Resources

GPIO devices are records the control plane keeps for a pin on a node, and it
asks that node's agent to read or write the pin. They are not Kubernetes
resources.

| Method | Endpoint                         | Role | Description                  |
|--------|----------------------------------|------|------------------------------|
| `GET`  | `/api/v1/gpio`                   | viewer | List GPIO devices.         |
| `GET`  | `/api/v1/gpio/{id}`              | viewer | Get one device.            |
| `GET`  | `/api/v1/gpio/{id}/readings`     | viewer | Stored readings (changes only; see [Database](database.md#gpio-readings)). |
| `POST` | `/api/v1/gpio/{id}/read`         | viewer | Read the pin now.          |
| `POST` | `/api/v1/gpio`                   | operator | Create a device.         |
| `PUT`  | `/api/v1/gpio/{id}`              | operator | Update a device.         |
| `POST` | `/api/v1/gpio/{id}/write`        | operator | Set the pin's value.     |
| `DELETE`| `/api/v1/gpio/{id}`             | admin | Delete a device.            |

## Controller-to-agent security

The node agent controls hardware, so its gRPC port requires a bearer token and
refuses to start without one. It also always serves TLS.

- Agent: set `PI_AGENT_TOKEN` or `agent_server.auth_token_file`. The agent makes
  its own certificate the first time it runs (`agent-tls.crt` and `agent-tls.key`
  beside the token file). To use your own, set `agent_server.tls_cert_file` and
  `agent_server.tls_key_file`.
- Control plane: set the same token with `PI_AGENT_TOKEN` or
  `agent_client.token_file`. Each node's certificate fingerprint is **pinned**:
  `pi join` reports it, so the control plane knows it before it ever connects.
  A pinned node is reached only over TLS and only with that certificate. If you
  reinstall a node or replace its certificate, join it again to pin the new one.
  To verify agents against a CA instead, set `agent_client.ca_file`.
- Upgrading: agents installed before this change served plaintext. Upgrade the
  control plane first. The nodes it already had are remembered, and it keeps
  reaching those agents in plaintext, with a warning in its log, until they are
  upgraded. A node registered after the upgrade is never reached in plaintext. The first connection to an
  upgraded agent pins its certificate, and from then on that node can never be
  reached in plaintext again. Until a node is upgraded, its token and any K3s
  credentials cross the network unencrypted.

## Joining nodes

An admin creates a single-use join token, and a node enrolls with it. The
control plane then issues that node its own agent token.

```
POST /api/v1/join-tokens   (admin)   {"description": "rack 1", "ttl": "1h"}  -> {"token": "pij_..."}
POST /api/v1/join          (public)  {"join_token": "pij_...", "name": "pi-1", "mac_address": "..."}
                                      -> {"node": {...}, "agent_token": "..."}
```

On the node: `pi-agent join --controller https://host:8080 --token pij_...` (plain `http://` is refused unless you pass `--insecure`)
writes the agent token to `agent_server.auth_token_file` (mode 0600). Tokens
last 1 hour by default (at most 24 hours) and work once. Joining again with the
same MAC address keeps the node and rotates its agent token. The control plane
stores agent tokens in its database, so protect the data directory.

### Joining without a token (approve in the UI)

A node can ask to join and wait for an admin to say yes: `pi join --request`
(add `--controller` or let mDNS find it, and `--pin`/`--ca-file` as usual). The
node prints a six-digit code. In the web UI an admin sees the request with the
same code and approves or denies it; the node then receives its own agent token
and writes it to disk.

```
POST /api/v1/join-requests               (public)  {"name": "pi-1", "mac_address": "...", ...}
                                                    -> {"id": 3, "poll_token": "pirp_...", "code": "123 456", "expires_at": "..."}
POST /api/v1/join-requests/poll          (public)  {"poll_token": "pirp_..."}
                                                    -> {"status": "pending|approved|denied|expired"}
GET  /api/v1/join-requests               (admin)   requests waiting for a decision
POST /api/v1/join-requests/{id}/approve  (admin)   -> {"node": {...}}
POST /api/v1/join-requests/{id}/deny     (admin)
```

The poll token travels in the body, never the URL (URLs are logged), and only
its hash is stored. The first poll after approval returns the agent token once;
the control plane keeps no copy afterwards, and the admin never sees it. Because
the two public endpoints take no credential, a request lasts 10 minutes, at most
20 can wait at once and 3 per source address, and a retry from the same machine
replaces its earlier request. The admin should compare the code with the one on
the node's own screen, and look at the source address, before approving: a
request is only as trustworthy as the person who matches it.

### Finding the control plane (mDNS)

A control plane announces itself on the local network as
`_pi-controller._tcp` (port = the API port, TXT `scheme=http|https` and
`version`). It is on by default (`discovery.enabled`, `discovery.method: mdns`,
`discovery.service_name` for the instance name) and logs a warning, without
failing, where multicast is unavailable.

On a node, `pi discover` lists the control planes that answer, and
`pi join --token pij_...` with no `--controller` uses the only one found (with
several, it lists them and asks for `--controller`). Discovery only says where
a control plane might be; anyone on the network can claim to be one. So the join
token still goes only to a host you verify with `--pin` or `--ca-file` over
https, or over plain http when you pass `--insecure`. Addresses, names and
versions from the network are checked and stripped of control characters before
they are shown or used.

The controller's gRPC API (`:9090`) requires the same JWT access tokens as REST,
except `Health`, which stays public for heartbeats. Viewers can read clusters
and nodes, and only admins can create nodes. The agent no longer registers itself
over gRPC; enroll it with `pi-agent join`.

### Who may change a node

Registering a node by hand (`POST /nodes`, gRPC `CreateNode`) is an admin action, and so is changing a node's
`ip_address`, `mac_address`, `status`, `role`, `cluster_id` or `node_name` (`PUT /nodes/{id}`), or renaming a node that is in a cluster,: those decide where the controller
sends the node's credentials and cluster commands. A request that sends those fields back unchanged is fine, so a client may send the whole node record with a new name. Operators can still rename nodes and edit their descriptive fields, and provisioning and deprovisioning a node (`POST /nodes/{id}/provision` and `/deprovision`) stay operator actions even though they set the node's cluster and role.

## One binary, every node

Every machine runs the same `pi` binary and is a node. Whether a node also
serves the API and UI is a setting, so a small node can run only the agent:

```
pi --serve                         # run the node agent and serve the API and UI
pi --serve=false                   # run only the node agent on this machine
pi join --controller https://...   # enroll this machine (see "Joining nodes")
pi migrate up                      # database migrations (nodes that serve)
```

The setting comes from `--serve`, then `PI_SERVE`, then `serve:` in the config
file. There is no default, so a machine never starts serving by accident.

The older spelling still works and prints a note: `--role control-plane` means
`--serve`, and `--role client` means `--serve=false`. The same goes for `PI_ROLE`
and `role:` in the config file. `serve:` wins over `role:` when both are set.
`pi-controller` and `pi-agent` still exist and run the same code. New installs
(`pi install-server` and the node installer) write `serve:`; existing ones keep
working as they are.

## DNS-SD (finding nodes through DNS)

| Method   | Path                                  | Role   | Description |
|----------|---------------------------------------|--------|-------------|
| `GET`    | `/api/v1/discovery/dns-sd`            | viewer | Fleet domain, whether serving is on, what this node is serving, the forwarders to give a router, and the UniFi forwarding state. |
| `PUT`    | `/api/v1/discovery/dns-sd`            | admin  | Set `{"domain": "fleet.home.arpa", "serve": true}`. `.local` is refused. |
| `POST`   | `/api/v1/discovery/dns-sd/router/unifi` | admin | Make UniFi forward the domain to the serving nodes. 409 while UniFi changes are off. |
| `DELETE` | `/api/v1/discovery/dns-sd/router/unifi` | admin | Remove those forwarding policies. |

`PUT /api/v1/network/integrations/unifi` also accepts `"allow_changes": true`, the switch that lets Pi Controller write to UniFi (off by default).

The read-only Proxmox integration (`/api/v1/network/integrations/proxmox`, admin) is described in [proxmox.md](proxmox.md).

For a console with a self-signed certificate (`"insecure_tls": true`) the chain is not checked, but the certificate is pinned: the first one seen at a connection is remembered (`pinned` and its `fingerprint` in the status; this is trust on first use, so compare the fingerprint with the one on the console's own certificate page) and any later connection must present the same one, so the API key is not sent to anything else. If the pin cannot be stored (a follower in a replicated fleet cannot write), the connection fails instead of trusting an unremembered certificate. If the certificate was replaced on purpose, save the connection again with `"forget_pin": true`. Saving a different console address needs the API key again (the saved key is never sent to a new host), and the status carries a `warning` for a plain `http://` address, where the key travels unencrypted.
See [dns-sd.md](dns-sd.md).
