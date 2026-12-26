# System Overview

Pi Controller is one program that turns a pile of Linux machines into a fleet you
can look after from a web page. Raspberry Pi boards get first-class support (GPIO,
SD-card joins, `config.txt`), but a node can be any Linux machine, x86 or Arm.

You install the same `pi` binary on every machine. Each machine is a **node**. A
node can also serve the web UI and API; that is a setting, not a different
product. From the UI you can approve new nodes, manage each node's system (disks,
services, updates, network, firewall and more), build a K3s Kubernetes cluster
out of nodes, and deploy apps.

## How the pieces fit

```mermaid
graph TD
    You[You: web UI, desktop app or API] --> S

    subgraph Fleet["Your fleet of nodes"]
        S["Node that serves the UI and API<br/>(SQLite database)"]
        N1[Node]
        N2[Node]
        N3[Node]
    end

    S -- "gRPC over TLS, port 9091" --> N1
    S -- "gRPC over TLS, port 9091" --> N2
    S -- "gRPC over TLS, port 9091" --> N3

    S -. "installs and manages" .-> K3s[K3s cluster built from nodes]
    N1 & N2 & N3 -. "run K3s" .-> K3s
```

- Every node runs the **agent**, which does the work on its machine: GPIO,
  system management, installing K3s, running apps.
- A node that serves the UI is the **control plane**. It keeps its state in an
  embedded SQLite database and talks to every agent over gRPC with TLS.
- A **K3s cluster** is something you build from nodes. A node can be in a cluster
  or not; the fleet exists either way.
- You can also let several nodes share their state (replication). It is off by
  default. See [Fleet](fleet.md).

## Principles

- **One binary.** The control plane, the agent and the web UI are all in `pi`.
  There is nothing else to install on the node.
- **No other tools.** No Ansible, Terraform or database server.
- **Kubernetes when you want it.** K3s is installed and removed for you, and the
  cluster explorer lets you look inside it. Hardware such as GPIO is reached
  through the API and the UI, not through Kubernetes resources.
- **Made for a home lab, safe enough for more.** Sign-in is required, agents are
  reached over TLS with pinned certificates, and risky system changes roll
  themselves back unless you confirm them.
