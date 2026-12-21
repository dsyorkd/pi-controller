'use strict';
const test = require('node:test');
const assert = require('node:assert');
const { discoverViaDns, searchDomainFrom, toCandidate, validDomain } = require('../src/dnssd');

const fake = (records) => ({
  resolvePtr: async (n) => records.ptr[n] ?? Promise.reject(new Error('NXDOMAIN')),
  resolveSrv: async (n) => records.srv[n] ?? Promise.reject(new Error('NXDOMAIN')),
  resolveTxt: async (n) => records.txt[n] ?? [],
  resolve4: async (n) => records.a[n] ?? Promise.reject(new Error('NODATA')),
  resolve6: async () => [],
});

test('reads the search domain, skipping .local', () => {
  assert.strictEqual(searchDomainFrom('nameserver 1.1.1.1\nsearch local lab.home home\n'), 'lab.home');
  assert.strictEqual(searchDomainFrom('domain pi.lab.\n'), 'pi.lab');
  assert.strictEqual(searchDomainFrom('nameserver 1.1.1.1\n'), '');
  assert.strictEqual(searchDomainFrom('search local\n'), '');
});

test('validates typed domains', () => {
  assert.ok(validDomain('lab.home'));
  assert.ok(validDomain('pi.lab.'));
  assert.ok(!validDomain('lab home'));
  assert.ok(!validDomain('a..b'));
  assert.ok(!validDomain('x;rm -rf'));
});

test('browses PTR to SRV, TXT and A', async () => {
  const inst = 'pi-03._pi-controller._tcp.lab.home';
  const r = fake({
    ptr: { '_pi-controller._tcp.lab.home': [inst] },
    srv: { [inst]: [{ name: 'pi-03.lab.home', port: 8080, priority: 0, weight: 0 }] },
    txt: { [inst]: [['scheme=https'], ['version=1.2.3']] },
    a: { 'pi-03.lab.home': ['192.168.4.12'] },
  });
  const nodes = await discoverViaDns('lab.home', { resolver: r });
  assert.deepStrictEqual(nodes, [{ name: 'pi-03', url: 'https://192.168.4.12:8080', version: '1.2.3' }]);
});

test('an empty or failing domain finds nothing, without throwing', async () => {
  assert.deepStrictEqual(await discoverViaDns('lab.home', { resolver: fake({ ptr: {}, srv: {}, txt: {}, a: {} }) }), []);
  assert.deepStrictEqual(await discoverViaDns('not a domain'), []);
});

test('rejects bad records', () => {
  const base = { instance: 'x._pi-controller._tcp.d', domain: 'd', srv: { port: 8080 }, txt: [['scheme=https']], ip: '10.0.0.5' };
  assert.ok(toCandidate(base));
  assert.strictEqual(toCandidate({ ...base, srv: { port: 0 } }), null);
  assert.strictEqual(toCandidate({ ...base, txt: [['scheme=gopher']] }), null);
  assert.strictEqual(toCandidate({ ...base, ip: 'fe80::1' }), null);
  assert.strictEqual(toCandidate({ ...base, ip: undefined }), null);
});

// Against a real DNS server (CI sets these; see .github/workflows/ci.yml).
test('finds nodes in a real DNS server', { skip: !process.env.PI_TEST_DNS_SERVER }, async () => {
  const nodes = await discoverViaDns(process.env.PI_TEST_DNS_DOMAIN, { server: process.env.PI_TEST_DNS_SERVER });
  assert.ok(nodes.some((n) => n.name === 'pi-ci' && n.url === 'https://192.168.4.12:8080'), JSON.stringify(nodes));
});

test('settings keep a valid domain and reject junk', () => {
  const os = require('node:os');
  const fs = require('node:fs');
  const path = require('node:path');
  const { Settings } = require('../src/settings');
  const file = path.join(fs.mkdtempSync(path.join(os.tmpdir(), 'pi-settings-')), 's.json');
  const s = new Settings(file);
  assert.strictEqual(s.setDnsDomain(' lab.home ').dnsDomain, 'lab.home');
  assert.strictEqual(new Settings(file).get().dnsDomain, 'lab.home');
  assert.throws(() => s.setDnsDomain('not a domain'));
  assert.strictEqual(s.setDnsDomain('').dnsDomain, '');
});
