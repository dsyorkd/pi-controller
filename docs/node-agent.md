# Node Agent Architecture

The node agent runs on every node. It is part of the `pi` binary and runs as a systemd service (`pi-client`, or inside `pi-controller` on a node that also serves the UI), so it works whether or not the node is in a Kubernetes cluster. The agent is the bridge between the control plane and the machine's hardware and system.

## Component Diagram

The agent is composed of several specialized controllers that communicate with the host system and expose functionality to the control plane via gRPC.

```mermaid
graph TD
    subgraph "Node agent"
        direction TB

        subgraph "Core Controllers"
            SysMon[System Monitor]
            GPIO[GPIO Controller]
            HwMon[Hardware Monitor]
            Health[Health Check Agent]
        end

        subgraph "Communication & Data"
            gRPC[gRPC Server]
            Metrics[Metrics Collector]
            Logs[Log Collector]
        end

        gRPC -- Exposes --> CoreControllers
        CoreControllers -- Generate Data --> Metrics
        CoreControllers -- Generate Data --> Logs
    end

    subgraph "Host System"
        Kernel[Linux Kernel]
        Hardware[Node hardware]
    end

    ControlPlane[Control Plane] -- gRPC Call --> gRPC

    SysMon -- Reads --> Kernel
    GPIO -- Accesses --> Hardware
    HwMon -- Reads --> Hardware
    Metrics -- Forwards to --> ControlPlane
    Logs -- Forwards to --> ControlPlane

    style gRPC fill:#dae8fc,stroke:#6c8ebf
    style ControlPlane fill:#cde4f7,stroke:#367d91
```

## Key Responsibilities

*   **System Monitoring**: Collects and streams real-time system metrics like CPU usage, memory, and disk space.
*   **Hardware Control**: Provides direct, secure access to GPIO pins and other hardware interfaces (I2C, SPI) as instructed by the control plane. This is the component that carries out GPIO reads and writes requested through the API.
*   **Hardware Monitoring**: Monitors hardware health, such as CPU temperature and voltage, to ensure the node is operating within safe limits.
*   **Health Checks**: Reports the health of the node and the agent itself back to the control plane.
*   **Secure Communication**: The agent serves gRPC over TLS with its own certificate, which the control plane pins when the node joins, plus a per-node bearer token. See [Controller-to-agent security](rest.md#controller-to-agent-security).
*   **Log & Metrics Collection**: Gathers logs and metrics from the node and forwards them to a central location as configured by the control plane.
## K3s lifecycle

The agent can install, remove and report on K3s on its node, so the control
plane can build and grow clusters. These calls need the node's agent token, like
every agent call, and the agent must run as root to install.

- `InstallK3s` (server or agent role) starts the official installer in the
  background and returns at once. Worker installs need `server_url` (https) and
  the server's node `token`; the token is passed in the environment, never on a
  command line. Versions must be K3s release tags such as `v1.31.4+k3s1`.
  For multi-server clusters, the first server sets `cluster_init` (embedded
  etcd), and further servers use the server role with `server_url` and `token`.
- `UninstallK3s` runs the matching uninstall script.
- Installers (K3s and Docker) run in a transient systemd unit of their own
  (`pi-install-k3s`, `pi-install-docker`) when the node has systemd, so an agent
  that crashes, is killed or is restarted mid-install does not stop the install.
  The installer's token goes to the unit through a root-only file that is removed
  when it ends, never on a command line. A restarted agent notices the running
  unit, reports `installing`, refuses a second install of the same thing and
  cleans up afterwards. Without systemd the installer runs as a plain child, as
  before. The real-systemd check is the gated test `PI_UNIT_REAL=1`.
- `GetK3sStatus` reports `not_installed`, `installing`, `installed`,
  `uninstalling` or `failed` with the last error. With `include_credentials`, an
  installed server also returns its node token and kubeconfig.

The installer is a copy of the K3s project's `install.sh`, pinned to a commit and built into the agent (`internal/agent/installscripts`). Its checksum is checked before it runs, so nothing is downloaded from a script host. `scripts/update-install-scripts.sh` refreshes it.

## Apps

`DeployApp`, `RemoveApp` and `GetAppStatus` run apps from a catalog compiled
into the agent (`pihole`, `mariadb`, `wordpress`, `loadbalancer`, `nodeexporter`, `prometheus`, `grafana`, `fileserver` and `gitea`) as Docker containers named after the app. The
catalog fixes the image, so a controller cannot ask for an arbitrary one. Deploy
and remove run in the background; `GetAppStatus` reports `not_deployed`,
`deploying`, `running`, `stopped`, `removing` or `failed` with the last error and
the ports. If Docker is missing, deploy installs it first with a pinned copy of Docker's
`install.sh`, built into the agent the same way. Secrets such as the Pi-hole password reach `docker run` through the
environment, never the command line. App data lives in
`/var/lib/pi-agent/apps/<app>`; `RemoveApp` keeps it unless `delete_data` is set.

## Build jobs

`GetCIRunner`, `EnableCIRunner` and `DisableCIRunner` turn the build runner on and off. It is act_runner 0.6.1, taken out of its image (pinned by digest) by the unprivileged job user `pi-ci` with rootless Podman and installed as a root-owned file only if its sha256 matches the build the agent knows (64-bit Intel/AMD and 64-bit ARM). The runner's settings are root-owned so jobs cannot loosen them, and jobs are not handed the Podman socket (`docker_host: "-"`; the runner process gets it through `DOCKER_HOST` in its unit). Root never writes through or reads from a path the job user could have turned into a link or a pipe. Its units (`pi-ci-podman.service`, `pi-ci-runner.service`) start after the network rules and run `pi-agent ci-check` first; the guard timer stops the runner when the check stops passing. See `internal/agent/ciguard.go` and `internal/agent/cirunner.go`. The registration token is read from a file only the job user can open, goes into the environment of the one `register` command and is never on a command line or in a status.

