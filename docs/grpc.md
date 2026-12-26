# gRPC API Reference

Pi Controller uses gRPC in two places. The `.proto` files in `proto/` are the
source of truth for every call and field; this page says what each service is for
and how callers prove who they are.

| Service | File | Port | Who calls it |
| --- | --- | --- | --- |
| `PiAgentService` | `proto/pi_agent.proto` | 9091 | The control plane, to ask a node's agent to do something. |
| `PiControllerService` | `proto/pi_controller.proto` | 9090 | Tools and the desktop app that prefer gRPC to REST. |

## Node agent (`PiAgentService`)

Every node runs the agent. The control plane calls it to read and change that one
machine. The calls fall into groups:

- **GPIO**: configure, read, write and PWM a pin, and list the configured pins.
- **Health and inventory**: agent health, system information, network, disks,
  sensors, and a full system inventory.
- **System management** (the node page): services and their logs, packages,
  firewall, SSH, accounts, jobs, logs, time and DNS, network, partitions, LVM,
  RAID, formatting, power, boot line and more. Changes go through a plan, apply
  and confirm cycle (`PlanSystemChange`, `ApplySystemChange`,
  `ConfirmSystemChange`) so a change that locks you out rolls itself back.
- **Metrics**: `GetSystemMetrics` and the stream `StreamSystemMetrics`.
- **K3s and apps**: install, uninstall and report on K3s; deploy, remove and
  report on catalog apps. See [Node agent](node-agent.md).
- **Build jobs**: turn the build runner on and off.

**Security.** The agent refuses to start without a bearer token and always serves
TLS. The control plane pins each node's certificate when the node joins. See
[Controller-to-agent security](rest.md#controller-to-agent-security).

## Control plane (`PiControllerService`)

Create, read, update and delete clusters, nodes and GPIO devices; provision and
deprovision a node; stream GPIO readings; and ask for health and system
information. It mirrors parts of the [REST API](rest.md).

**Security.** Send the same access token you get from `POST /api/v1/auth/login`
as `authorization: Bearer <token>` metadata. Refresh tokens are refused, and a
token whose session has ended is refused too. Use TLS (`grpc.tls_cert_file` and
`grpc.tls_key_file`) on any network you do not fully trust.

## Regenerating the Go code

After you change a `.proto` file, run `make proto` (needs `protoc` and the Go
plugins).
