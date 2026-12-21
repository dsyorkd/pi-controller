'use strict';
const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { ConnectionStore, normalizeAddress, normalizeFingerprint } = require('../src/connections');
const { pinnedDecision } = require('../src/tls');

const FP = 'AB:'.repeat(31) + 'AB';

function tmpStore() {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'pi-desktop-'));
  return { file: path.join(dir, 'c.json'), store: new ConnectionStore(path.join(dir, 'c.json')) };
}

test('normalizeAddress defaults to https and keeps the origin only', () => {
  assert.equal(normalizeAddress('pi-03.local:8080'), 'https://pi-03.local:8080');
  assert.equal(normalizeAddress(' http://192.168.4.12:8080/foo?x=1 '), 'http://192.168.4.12:8080');
  assert.equal(normalizeAddress('https://nodes.example.com'), 'https://nodes.example.com');
});

test('normalizeAddress rejects bad input', () => {
  for (const bad of ['', '   ', 'ftp://x', 'javascript:alert(1)', 'http://']) {
    assert.throws(() => normalizeAddress(bad), undefined, bad);
  }
});

test('normalizeFingerprint accepts hex in any form and rejects the rest', () => {
  assert.equal(normalizeFingerprint(FP.toLowerCase().replaceAll(':', '')), FP);
  assert.throws(() => normalizeFingerprint('abc'));
});

test('store persists connections and survives reload', () => {
  const { file, store } = tmpStore();
  const c = store.add('', 'pi-03.local:8080');
  assert.equal(c.name, 'pi-03.local:8080');
  store.rename(c.id, 'Lab');
  store.pin(c.id, FP);
  const again = new ConnectionStore(file);
  assert.deepEqual(again.list().map((x) => [x.name, x.pinnedFingerprint]), [['Lab', FP]]);
  again.unpin(c.id);
  assert.equal(again.get(c.id).pinnedFingerprint, null);
  again.remove(c.id);
  assert.equal(new ConnectionStore(file).list().length, 0);
});

test('store refuses duplicates and unknown ids, and holds no credentials', () => {
  const { file, store } = tmpStore();
  const c = store.add('A', 'https://a.local:8080');
  assert.throws(() => store.add('B', 'a.local:8080'));
  assert.throws(() => store.remove('nope'));
  assert.deepEqual(Object.keys(JSON.parse(fs.readFileSync(file, 'utf8')).connections[0]).sort(), ['id', 'name', 'pinnedFingerprint', 'url']);
  assert.ok(c.id);
});

test('a corrupt file starts empty', () => {
  const { file } = tmpStore();
  fs.writeFileSync(file, '{not json');
  assert.deepEqual(new ConnectionStore(file).list(), []);
});

test('pinnedDecision only accepts the exact pinned fingerprint for that host', () => {
  const conns = [{ url: 'https://pi-03.local:8080', pinnedFingerprint: FP }, { url: 'https://other:8080', pinnedFingerprint: null }];
  assert.equal(pinnedDecision(conns, 'pi-03.local', FP), true);
  assert.equal(pinnedDecision(conns, 'pi-03.local', 'CD:'.repeat(31) + 'CD'), false);
  assert.equal(pinnedDecision(conns, 'other', FP), false);
  assert.equal(pinnedDecision(conns, 'unknown', FP), false);
});

const { toCandidate, pickAddress } = require('../src/discovery');

test('toCandidate builds a URL from an mDNS record and rejects junk', () => {
  assert.deepEqual(
    toCandidate({ name: 'pi-03', port: 8080, addresses: ['fe80::1', '192.168.4.12'], txt: { scheme: 'https', version: '1.2.3' } }),
    { name: 'pi-03', url: 'https://192.168.4.12:8080', version: '1.2.3' },
  );
  assert.equal(toCandidate({ name: 'x', port: 8080, addresses: ['fe80::1'] }), null);
  assert.equal(toCandidate({ name: 'x', port: 99999, addresses: ['10.0.0.1'] }), null);
  assert.equal(toCandidate({ name: 'x', port: 80, addresses: ['not-an-ip'] }), null);
  assert.equal(toCandidate({ name: 'x', port: 80, addresses: ['10.0.0.1'], txt: { scheme: 'javascript' } }).url, 'http://10.0.0.1:80'.replace('http', 'https'));
});

test('discovery prefers an address on a network this computer is on, not container bridges', () => {
  const lan = [{ address: '192.168.4.50', netmask: '255.255.255.0' }];
  assert.equal(pickAddress(['172.17.0.1', '10.42.4.1', '192.168.4.12'], lan), '192.168.4.12');
  // nothing shared: fall back to the first usable address, never a link-local one
  assert.equal(pickAddress(['fe80::1', '10.42.4.1', '192.168.4.12'], [{ address: '10.100.2.74', netmask: '255.255.255.0' }]), '10.42.4.1');
  assert.equal(pickAddress(['fe80::1'], lan), undefined);
  const c = toCandidate({ name: 'pi-controller', host: 'pi-03.local', port: 8080, addresses: ['172.17.0.1', '192.168.4.12'], txt: { scheme: 'https' } }, lan);
  assert.deepEqual(c, { name: 'pi-03', url: 'https://192.168.4.12:8080', version: '' });
});
