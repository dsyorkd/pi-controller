# WebSocket API Reference

The control plane pushes live change events (nodes, clusters, GPIO) over a WebSocket on the **main API port**. There is no separate WebSocket port or config section.

```
GET /api/v1/ws        (ws:// or wss://, same host and port as the REST API)
```

## Authentication

The endpoint uses the same JWT access tokens as the REST API and requires the `viewer` role or higher. Get a token from `POST /api/v1/auth/login`. Refresh tokens are rejected.

Browsers cannot set an `Authorization` header on a WebSocket, and a token in the URL would end up in access logs, so offer the token as a subprotocol:

```js
const ws = new WebSocket(`wss://${host}/api/v1/ws`, ["bearer", accessToken]);
// ws.protocol === "bearer" once connected
```

Non-browser clients can send `Authorization: Bearer <token>` instead. A missing or invalid token fails the handshake with HTTP `401`.

Access tokens expire (15 minutes by default) and the server does not close an open socket when its token expires. To reconnect after a drop, refresh the token first, then connect again.

## Messages

Every message, in both directions, is a JSON object:

| Field | Type | Notes |
|---|---|---|
| `type` | string | `event`, `subscribed`, `error`, `pong` (server); `subscribe`, `unsubscribe`, `ping` (client) |
| `topic` | string | events only: `nodes`, `clusters`, `gpio` or `network` |
| `event` | string | events only, e.g. `node.updated` |
| `payload` | object | event data, or the request or response body |
| `timestamp` | string | RFC 3339, set by the server |
| `request_id` | string | optional; echoed on the reply to your message |

## Subscribing

A new connection receives **no events** until it subscribes.

```json
{"type": "subscribe", "request_id": "1", "payload": {"topics": ["nodes", "clusters", "gpio"]}}
```

Use `"*"` for every topic. The reply lists all active topics:

```json
{"type": "subscribed", "request_id": "1", "payload": {"topics": ["nodes", "clusters", "gpio"]}, "timestamp": "..."}
```

`unsubscribe` takes the same payload. An unknown topic returns an `error` and changes nothing.

## Events

Payloads for `*.created` and `*.updated` are the same JSON the REST API returns for that resource (see the API reference), so a client can replace its cached copy directly. `*.deleted` carries only `{"id": N}`. Events are sent after the change is stored.

| Topic | Event | Payload | Sent when |
|---|---|---|---|
| `nodes` | `node.created` | node | a node is created, or a new node joins with a join token |
| `nodes` | `node.updated` | node | a node is edited, provisioned, deprovisioned, or a known node re-joins |
| `nodes` | `node.deleted` | `{id}` | a node is deleted |
| `clusters` | `cluster.created` / `cluster.updated` | cluster | a cluster is created or edited |
| `clusters` | `cluster.deleted` | `{id}` | a cluster is deleted |
| `gpio` | `gpio.created` / `gpio.updated` | GPIO device | a device is created or edited |
| `gpio` | `gpio.deleted` | `{id}` | a device is deleted |
| `network` | `network.changed` | `{revision}` | the network map changed (a link, address, tunnel, cluster range or service). Carries no map data: read `GET /api/v1/network/map` again. The controller only looks for changes, every 20 s, while at least one client is subscribed to `network`, so subscribe only on the page that shows the map. |
| `gpio` | `gpio.value` | `{device_id, node_id, pin_number, value}` | a pin is read or written through the API |

A node's cluster membership changing also fires `node.updated`; clients that show cluster node counts should refetch the cluster on `node.*` events.

```json
{
  "type": "event",
  "topic": "nodes",
  "event": "node.updated",
  "payload": {"id": 3, "name": "pi-3", "status": "discovered", "...": "..."},
  "timestamp": "2026-12-13T21:30:00Z"
}
```

Events describe changes made through this control plane. Changes made directly on a node or in K3s are not reported yet.

## Keepalive and errors

- Send `{"type": "ping", "request_id": "x"}` any time; the server replies `{"type": "pong", "request_id": "x"}`.
- The server also sends WebSocket ping frames every 30 seconds and closes a connection that is silent for 60 seconds. Browsers answer ping frames automatically.
- Errors look like `{"type": "error", "payload": {"code": 400, "message": "..."}}`. The connection stays open.
- Messages are limited to 4 KiB. A client that cannot keep up with events is disconnected; reconnect and refetch.
- At most 256 clients can be connected at once; extra handshakes get HTTP `503`.

## Recommended client flow

1. Fetch the lists over REST.
2. Connect and subscribe.
3. Apply events to the cached lists.
4. On disconnect, back off, refresh the token if needed, reconnect, subscribe, then refetch the lists (events are not replayed).
