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
