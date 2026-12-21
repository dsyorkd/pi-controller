'use strict';
// Finds nodes through unicast DNS-SD (RFC 6763): PTR, SRV, TXT and A/AAAA
// records in ordinary DNS. Unlike mDNS this works across routed networks with
// no reflector. See pkg/discovery/dnssd.go for how nodes publish the records.
// Answers come from the network, so they are validated before anything is shown.
const dns = require('node:dns');
const fs = require('node:fs');
const net = require('node:net');

const SERVICE = '_pi-controller._tcp';

/** The first DNS search domain in resolv.conf text, ignoring ".local" (that is mDNS). */
function searchDomainFrom(text) {
  let domain = '';
  for (const line of String(text).split('\n')) {
    const m = /^\s*(search|domain)\s+(.+?)\s*$/.exec(line);
    if (!m) continue;
    const first = m[2].split(/\s+/).map((d) => d.replace(/\.$/, '')).find((d) => d && d.toLowerCase() !== 'local');
    if (first) domain = first;
    if (domain && m[1] === 'search') break;
  }
  return domain;
}

/** The machine's DNS search domain (from DHCP), or '' when it has none. */
function systemSearchDomain() {
  try {
    return searchDomainFrom(fs.readFileSync('/etc/resolv.conf', 'utf8'));
  } catch {
    return '';
  }
}

/** True for a plausible DNS domain name; the setting is typed by a person. */
function validDomain(d) {
  return typeof d === 'string' && d.length <= 253 && /^([a-z0-9_]([a-z0-9_-]{0,61}[a-z0-9_])?\.)*[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.?$/i.test(d);
}

/** Turns SRV + TXT + address data into a connection candidate, or null if unusable. */
function toCandidate({ instance, domain, srv, txt, ip }) {
  const port = Number(srv?.port);
  if (!Number.isInteger(port) || port < 1 || port > 65535) return null;
  if (!ip || !net.isIP(ip) || ip.toLowerCase().startsWith('fe80')) return null;
  const fields = {};
  for (const chunk of txt ?? []) {
    for (const f of [].concat(chunk)) {
      const i = String(f).indexOf('=');
      if (i > 0) fields[f.slice(0, i)] = f.slice(i + 1);
    }
  }
  if (fields.scheme !== 'http' && fields.scheme !== 'https') return null;
  const suffix = `.${SERVICE}.${domain.replace(/\.$/, '')}`;
  const label = instance.replace(/\.$/, '');
  const name = (label.toLowerCase().endsWith(suffix.toLowerCase()) ? label.slice(0, -suffix.length) : label)
    .replace(/[^\x20-\x7e]/g, '').slice(0, 64) || ip;
  const host = net.isIPv6(ip) ? `[${ip}]` : ip;
  return { name, url: `${fields.scheme}://${host}:${port}`, version: (fields.version ?? '').slice(0, 32) };
}

/**
 * Browses `domain` with DNS-SD. `server` is an optional "host" or "host:port"
 * to ask instead of the system resolver. `resolver` is for tests.
 */
async function discoverViaDns(domain, { server, resolver, timeoutMs = 3000 } = {}) {
  if (!validDomain(domain)) return [];
  const r = resolver ?? new dns.promises.Resolver({ timeout: timeoutMs, tries: 1 });
  if (!resolver && server) r.setServers([server]);
  const base = domain.replace(/\.$/, '');
  let ptrs;
  try {
    ptrs = await r.resolvePtr(`${SERVICE}.${base}`);
  } catch {
    return [];
  }
  const found = new Map();
  await Promise.all(ptrs.slice(0, 64).map(async (instance) => {
    try {
      const [srvs, txt] = await Promise.all([r.resolveSrv(instance), r.resolveTxt(instance).catch(() => [])]);
      const srv = srvs[0];
      if (!srv) return;
      const addrs = await r.resolve4(srv.name).catch(() => r.resolve6(srv.name).catch(() => []));
      const c = toCandidate({ instance, domain: base, srv, txt, ip: addrs[0] });
      if (c) found.set(c.url, c);
    } catch {
      // one broken instance must not hide the others
    }
  }));
  return [...found.values()];
}

module.exports = { discoverViaDns, searchDomainFrom, systemSearchDomain, toCandidate, validDomain };
