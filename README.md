# Pi Controller

Turn a handful of Linux machines, Raspberry Pi boards included, into a fleet you
run from one web page.

- **One binary.** `pi` is the node agent, the API, and the web UI. No Ansible, no
  database server.
- **Approve nodes, then run them.** Add a machine with one command (or an SD
  card), then manage its disks, services, packages, network, firewall, SSH and
  more from its page.
- **Kubernetes when you want it.** Build a K3s cluster out of your nodes, browse
  its pods and logs, apply YAML and Helm charts.
- **Projects to learn from.** Pick a project (a Kubernetes cluster, an ad blocker,
  a file server, a blinking LED, systems labs) and watch it get built on your
  nodes.
- **Safe by default.** Sign-in is required, nodes are reached over TLS with pinned
  certificates, and risky system changes roll themselves back unless you confirm
  them.

## Try it

```sh
git clone https://github.com/dsyorkd/pi-controller.git
cd pi-controller
make ui build-pi
sudo build/pi-linux-amd64 install-server   # use the file you built
```

Then open `https://<this machine>:8080` and follow
[Getting started](docs/getting-started.md).

## Status

Pi Controller is young. Much of it is proven only in CI so far: see
[what is tested where](docs/tested-where.md) before you trust it with a machine you
care about.

## Documentation

Everything is in [docs/](docs/index.md): [getting started](docs/getting-started.md),
[upgrading](docs/upgrading.md), how it works, and the API reference. To work on
Pi Controller itself, read [Developing](docs/development.md) and
[the pull request requirements](docs/PR_REQUIREMENTS.md).

Security problems: see [SECURITY.md](SECURITY.md).
