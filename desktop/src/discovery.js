'use strict';
// Finds nodes that serve the UI by browsing mDNS for the service each node
// advertises (see pkg/discovery in the Go code). Results come from the network,
// so they are validated before anything is shown.
const net = require('node:net');
const os = require('node:os');

const SERVICE_TYPE = 'pi-controller';

/** IPv4 interfaces of this computer, for telling which advertised address it can reach directly. */
function localSubnets() {
  const out = [];
  for (const list of Object.values(os.networkInterfaces())) {
    for (const i of list ?? []) if (i.family === 'IPv4' && !i.internal && i.netmask) out.push({ address: i.address, netmask: i.netmask });
  }
  return out;
}

const toInt = (ip) => ip.split('.').reduce((n, o) => ((n << 8) | Number(o)) >>> 0, 0);
const sameSubnet = (ip, s) => ((toInt(ip) & toInt(s.netmask)) >>> 0) === ((toInt(s.address) & toInt(s.netmask)) >>> 0);

/**
 * A node advertises every address it has, including container and pod bridges (172.17.0.1, 10.42.x.x)
 * that mean nothing from here. Prefer an address on a network this computer is on; otherwise the first
 * one that is not link-local.
 */
function pickAddress(addresses, subnets = localSubnets()) {
  const usable = addresses.filter((a) => net.isIP(a) && !a.toLowerCase().startsWith('fe80'));
  const v4 = usable.filter((a) => net.isIPv4(a));
  return v4.find((a) => subnets.some((s) => sameSubnet(a, s))) ?? v4[0] ?? usable[0];
}

/** Nodes all advertise the same service name, so label a candidate by its host name when there is one. */
function labelFor(svc, ip) {
  const host = String(svc.host ?? '').replace(/\.local\.?$/i, '');
  const raw = host || String(svc.name ?? '');
  return raw.replace(/[\u0000-\u001f]/g, '').slice(0, 64) || ip;
}

/** Turns an mDNS service record into a connection candidate, or null if unusable. */
function toCandidate(svc, subnets) {
  const port = Number(svc?.port);
  if (!Number.isInteger(port) || port < 1 || port > 65535) return null;
  const scheme = svc.txt?.scheme === 'http' ? 'http' : 'https';
  const ip = pickAddress(svc.addresses ?? [], subnets);
  if (!ip) return null;
  const host = net.isIPv6(ip) ? `[${ip}]` : ip;
  const version = typeof svc.txt?.version === 'string' ? svc.txt.version.slice(0, 32) : '';
  return { name: labelFor(svc, ip), url: `${scheme}://${host}:${port}`, version };
}

/** Browses for `timeoutMs` and resolves with unique candidates. */
function discoverNodes(timeoutMs = 3000) {
  const { Bonjour } = require('bonjour-service');
  return new Promise((resolve) => {
    const found = new Map();
    let instance;
    try {
      instance = new Bonjour();
    } catch {
      resolve([]);
      return;
    }
    const browser = instance.find({ type: SERVICE_TYPE, protocol: 'tcp' }, (svc) => {
      const c = toCandidate(svc);
      if (c) found.set(c.url, c);
    });
    setTimeout(() => {
      browser.stop();
      instance.destroy();
      resolve([...found.values()]);
    }, timeoutMs);
  });
}

module.exports = { toCandidate, pickAddress, discoverNodes };
