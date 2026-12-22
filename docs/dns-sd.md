# Finding nodes across networks with DNS-SD

mDNS only reaches the network it is on. To find nodes on another network you
can either run an mDNS reflector (which can make Macs and iPhones rename
themselves when two reflectors echo each other) or publish the nodes in
ordinary DNS. This page covers the second way, unicast DNS-SD (RFC 6763).

A node is four kinds of record. The same layout mDNS uses, kept in DNS:

```
_pi-controller._tcp.fleet.home.arpa.        PTR  pi-03._pi-controller._tcp.fleet.home.arpa.
pi-03._pi-controller._tcp.fleet.home.arpa.  SRV  0 0 8080 pi-03.fleet.home.arpa.
pi-03._pi-controller._tcp.fleet.home.arpa.  TXT  "scheme=https" "version=1.2.3"
pi-03.fleet.home.arpa.                      A    192.168.4.12
```

Pick a domain that is only for this: a subdomain of `home.arpa` (RFC 8375) is
the safe choice. Do not use `.local`, which belongs to mDNS.

## Option 1: nodes answer for the domain themselves (no DNS server needed)

Add this to the node's config (`pi install-server` runs as root, so port 53 is
fine):

```yaml
discovery:
  dns_sd:
    domain: fleet.home.arpa
    serve:
      enabled: true
      listen: ":53"
```

Every serving node then answers DNS-SD queries for that domain from fleet
state: itself plus every serving node it sees through gossip (turn on
`fleet.enabled` so they learn about each other). When a node joins or leaves,
the next query reflects it. There is nothing to publish and nothing to clean up.

The node **only answers for its own domain** and refuses everything else, so it
can never act as your resolver by accident.

### Set it up from the UI (no config file)

The fleet domain and "serve" switch are shared settings, so you can set them
once and every serving node follows within about ten seconds, no restart:

```
PUT  /api/v1/discovery/dns-sd     {"domain": "fleet.home.arpa", "serve": true}   (admin)
GET  /api/v1/discovery/dns-sd     settings, what this node is serving, the forwarders to give a router, UniFi state
```

Nodes listen on their own LAN addresses (port 53), not the wildcard, so a local
resolver on 127.0.0.53 does not get in the way. The config file keys above still
work and are combined with these settings.

### Router setup: conditional forwarding only

Tell each network's DNS to forward **just that domain** to two or more serving
nodes. Do not make a node the primary or only resolver, and do not change the
DHCP-handed-out DNS servers.

- **UniFi, automatic**: connect UniFi in Pi Controller, turn on "Allow Pi
  Controller to change UniFi", then `POST /api/v1/discovery/dns-sd/router/unifi`
  (the setup wizard does this for you). It adds one "forward domain" DNS policy
  per forwarder node (at most three) through UniFi's official Network API, adds
  only what is missing, and `DELETE` on the same path removes them. The API key
  must be allowed to make changes. Not yet tried on a real console.
- **UniFi, by hand**: add a forward/conditional-forwarding rule for `fleet.home.arpa`
  pointing at your serving nodes (the setting is under the network's DNS
  options; its name varies between UniFi versions).
- **dnsmasq (GL.iNet, OpenWrt, Pi-hole)**: one line per node:
  `server=/fleet.home.arpa/192.168.4.12` and `server=/fleet.home.arpa/192.168.4.13`
  (Pi-hole: put them in a file under `/etc/dnsmasq.d/`).
- **Unbound**: a `forward-zone` with `name: "fleet.home.arpa."` and a
  `forward-addr` per node.

### If the lab goes down

Nothing else on the network depends on it. Normal lookups never go through a
node, and only `fleet.home.arpa` lookups fail while no serving node answers.
List more than one node as a forwarder so one node being off changes nothing.
The desktop app also keeps working: saved connections need no DNS-SD, and it
still finds nodes with mDNS.

## Option 2: write into a DNS server you already run

If you have BIND, Knot, PowerDNS or similar that accepts RFC 2136 dynamic
updates, each node can register itself and remove itself on shutdown:

```yaml
discovery:
  dns_sd:
    domain: lab.home
    publish:
      server: 192.168.4.2        # primary for the lab.home zone
      tsig_key: pi-key
      tsig_secret_file: /etc/pi-controller/tsig.secret   # base64 secret
      interval: 5m
```

The zone must allow updates signed with that key (BIND: `allow-update { key "pi-key"; };`).
Without a TSIG key the node sends unsigned updates, which most servers refuse.

## Finding nodes

- `pi discover` browses mDNS and, with `--domain fleet.home.arpa`, DNS-SD. With no
  `--domain` it uses the DNS search domain the machine got from DHCP.
  `--dns-server host[:port]` asks a specific server.
- `pi join` tries the same, using the search domain.
- The desktop app's **Find nodes** browses mDNS and DNS-SD. Type your domain in
  the box under the button, or leave it empty to use the network's search domain.

Discovery only says where a node might be. Verify it with `--pin` or `--ca-file`
when you join, as with mDNS.

## Zone snippet

`discovery.Zone` (pkg/discovery) renders the records as zone-file text for
servers that cannot take dynamic updates. There is no command for it yet.
