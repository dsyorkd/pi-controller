# Pi Controller documentation

Pi Controller turns a handful of Linux machines, Raspberry Pi boards included,
into a fleet you manage from one web page: approve new nodes, look after each
node's disks, services and network, build a K3s cluster, and deploy apps.

## Start here

*   [Getting started](getting-started.md): from a blank machine to your first node and first project.
*   [Upgrading](upgrading.md): what changes people notice from one version to the next.
*   [What is tested where](tested-where.md): what runs in CI only and has not been tried on real hardware.

## How it works

*   [System overview](overview.md)
*   [Control plane](control-plane.md)
*   [Node agent](node-agent.md)
*   [Adding nodes](adding-nodes.md)
*   [Upgrading and removing nodes](agent-lifecycle.md)
*   [Cluster explorer](cluster-explorer.md)
*   [Database](database.md)
*   [Certificate authority](ca.md)
*   [Finding nodes through DNS](dns-sd.md)
*   [Fleet: sharing state between nodes](fleet.md)

## API reference

*   [REST API](rest.md)
*   [gRPC API](grpc.md)
*   [WebSocket events](websocket.md)

## Contributing

*   [Developing Pi Controller](development.md)
*   [Pull request requirements](PR_REQUIREMENTS.md)
