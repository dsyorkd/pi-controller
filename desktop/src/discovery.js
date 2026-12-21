'use strict';
// Finds nodes that serve the UI by browsing mDNS for the service each node
// advertises (see pkg/discovery in the Go code). Results come from the network,
// so they are validated before anything is shown.
const net = require('node:net');

const SERVICE_TYPE = 'pi-controller';

/** Turns an mDNS service record into a connection candidate, or null if unusable. */
function toCandidate(svc) {
  const port = Number(svc?.port);
  if (!Number.isInteger(port) || port < 1 || port > 65535) return null;
  const scheme = svc.txt?.scheme === 'http' ? 'http' : 'https';
  const addrs = (svc.addresses ?? []).filter((a) => net.isIP(a) && !a.toLowerCase().startsWith('fe80'));
  const ip = addrs.find((a) => net.isIPv4(a)) ?? addrs[0];
  if (!ip) return null;
  const host = net.isIPv6(ip) ? `[${ip}]` : ip;
  const name = String(svc.name ?? '').replace(/[\u0000-\u001f]/g, '').slice(0, 64) || ip;
  const version = typeof svc.txt?.version === 'string' ? svc.txt.version.slice(0, 32) : '';
  return { name, url: `${scheme}://${host}:${port}`, version };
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

module.exports = { toCandidate, discoverNodes };
