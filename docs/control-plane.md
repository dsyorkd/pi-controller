# Control Plane

The control plane is the part of Pi Controller that serves the web UI and the
APIs and keeps the state. It is not a separate program: it is the `pi` binary
running with `--serve` (or `sudo pi install-server`, which sets it up as a
service). Any node can do it. The same machine also runs the agent, so it shows
up as a node like the rest.

## What it does

| Part | What it does |
| --- | --- |
| API server | REST (`/api/v1`), gRPC and a WebSocket for live updates, all behind the same sign-in. See [REST](rest.md), [gRPC](grpc.md) and [WebSocket](websocket.md). |
| Joining | Join tokens and approve-in-the-UI requests, and finding the control plane on the network. See [Adding nodes](adding-nodes.md). |
| Cluster manager | Builds K3s clusters out of nodes (including multi-server ones), keeps their status, and gives you the cluster explorer. See [Cluster explorer](cluster-explorer.md). |
| Agent watcher | Checks every agent every 30 seconds and handles upgrades and removals. See [Upgrading and removing nodes](agent-lifecycle.md). |
| Apps | Deploys catalog apps (Pi-hole, a database, Prometheus, Grafana, Gitea and more) onto nodes. |
| Certificate authority | An optional local CA for the fleet. See [Certificate authority](ca.md). |
| Node discovery | The control plane announces itself over mDNS, and nodes can also be found through DNS. See [DNS-SD](dns-sd.md). |
| Fleet replication | Lets several nodes share their state. Off by default. See [Fleet](fleet.md). |
| Database | One SQLite file. See [Database](database.md). |

## Web UI

The control plane serves the [kubes-aura](https://github.com/dsyorkd/kubes-aura) web UI from the same port as the API, so opening `http://<control-plane>:8080/` shows the sign-in page. The UI is compiled into the binary with `go:embed`; there is nothing extra to deploy.

A plain `go build` does not include the UI (only a placeholder is tracked in git), and the binary then answers `/` with a note saying so. To bundle it:

```bash
make ui                                   # builds the UI version named in UI_VERSION (Node >= 22.12) and stages it for embedding
make ui KUBES_AURA_REF=<branch|tag|sha>   # a specific version
make ui KUBES_AURA_DIR=~/Projects/kubes-aura   # a local checkout
make build-controller                     # or build-pi
```

The Docker image builds and embeds the UI automatically (`--build-arg KUBES_AURA_REF=...` to pin a version). API paths (`/api/*`, `/health`, `/ready`, `/install.sh`, `/download/*`) always take priority over the UI.
