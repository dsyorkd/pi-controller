'use strict';
const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { ConnectionStore, needsHttpWarning, normalizeAddress, normalizeFingerprint } = require('../src/connections');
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

const { mergeKubeconfig, installKubeconfig } = require('../src/kubeconfig');
const YAML = require('yaml');

const K3S = `apiVersion: v1
kind: Config
clusters:
- name: default
  cluster: {server: "https://10.0.0.5:6443", certificate-authority-data: AAAA}
users:
- name: default
  user: {client-certificate-data: BBBB, client-key-data: CCCC}
contexts:
- name: default
  context: {cluster: default, user: default}
current-context: default
`;

test('mergeKubeconfig adds a renamed context and keeps existing ones', () => {
  const existing = YAML.stringify({
    apiVersion: 'v1', kind: 'Config', 'current-context': 'mine',
    clusters: [{ name: 'mine', cluster: { server: 'https://x' } }],
    users: [{ name: 'mine', user: {} }],
    contexts: [{ name: 'mine', context: { cluster: 'mine', user: 'mine' } }],
  });
  const { text, context } = mergeKubeconfig(existing, K3S, 'Lab HA');
  const doc = YAML.parse(text);
  assert.equal(context, 'pi-lab-ha');
  assert.deepEqual(doc.contexts.map((c) => c.name).sort(), ['mine', 'pi-lab-ha']);
  assert.equal(doc['current-context'], 'mine');
  assert.equal(doc.clusters.find((c) => c.name === 'pi-lab-ha').cluster.server, 'https://10.0.0.5:6443');
});

test('mergeKubeconfig replaces the same cluster and never sets current-context', () => {
  const first = mergeKubeconfig('', K3S, 'lab');
  assert.equal(YAML.parse(first.text)['current-context'], undefined);
  const again = mergeKubeconfig(first.text, K3S.replace('10.0.0.5', '10.0.0.9'), 'lab');
  const doc = YAML.parse(again.text);
  assert.equal(doc.clusters.length, 1);
  assert.match(doc.clusters[0].cluster.server, /10\.0\.0\.9/);
});

test('mergeKubeconfig rejects junk', () => {
  assert.throws(() => mergeKubeconfig('', 'not: [valid', 'x'));
  assert.throws(() => mergeKubeconfig('', 'apiVersion: v1', 'x'));
  assert.throws(() => mergeKubeconfig('- a', K3S, 'x'));
});

test('installKubeconfig writes 0600, backs up the original once', () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'pi-kube-'));
  const file = path.join(dir, '.kube', 'config');
  installKubeconfig(K3S, 'one', file);
  assert.equal(fs.statSync(file).mode & 0o777, 0o600);
  const original = fs.readFileSync(file, 'utf8');
  installKubeconfig(K3S, 'two', file);
  installKubeconfig(K3S, 'three', file);
  assert.equal(fs.readFileSync(`${file}.pi-controller-backup`, 'utf8'), original);
  assert.equal(YAML.parse(fs.readFileSync(file, 'utf8')).contexts.length, 3);
});

const withUser = (userYaml) => K3S.replace('user: {client-certificate-data: BBBB, client-key-data: CCCC}', `user: ${userYaml}`);

test('mergeKubeconfig refuses credentials that run commands or read files', () => {
  const bad = [
    '{exec: {command: sh, args: [-c, "touch /tmp/pwned"], apiVersion: client.authentication.k8s.io/v1}}',
    '{auth-provider: {name: gcp}}',
    '{tokenFile: /etc/passwd}',
    '{client-certificate: /a, client-key: /b}',
    '{token: t, exec: {command: x}}',
    '{username: a, password: b}',
  ];
  for (const u of bad) assert.throws(() => mergeKubeconfig('', withUser(u), 'x'), /not added for safety|no token/, u);
});

test('mergeKubeconfig refuses risky cluster settings and non-https servers', () => {
  assert.throws(() => mergeKubeconfig('', K3S.replace('certificate-authority-data: AAAA', 'insecure-skip-tls-verify: true'), 'x'), /not added for safety/);
  assert.throws(() => mergeKubeconfig('', K3S.replace('certificate-authority-data: AAAA', 'certificate-authority: /etc/ca'), 'x'), /not added for safety/);
  assert.throws(() => mergeKubeconfig('', K3S.replace('certificate-authority-data: AAAA', 'proxy-url: "http://evil"'), 'x'), /not added for safety/);
  assert.throws(() => mergeKubeconfig('', K3S.replace('https://10.0.0.5:6443', 'http://10.0.0.5:6443'), 'x'), /must be https/);
});

test('mergeKubeconfig copies only known data fields', () => {
  const extra = K3S.replace('certificate-authority-data: AAAA}', 'certificate-authority-data: AAAA, extensions: [{name: x}]}')
    .replace('client-key-data: CCCC}', 'client-key-data: CCCC, something: else}');
  const doc = YAML.parse(mergeKubeconfig('', extra, 'x').text);
  assert.deepEqual(Object.keys(doc.clusters[0].cluster).sort(), ['certificate-authority-data', 'server']);
  assert.deepEqual(Object.keys(doc.users[0].user).sort(), ['client-certificate-data', 'client-key-data']);
});

test('a missing file is an empty list and an unreadable one is set aside, not overwritten', () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'pi-desktop-'));
  const file = path.join(dir, 'c.json');
  const fresh = new ConnectionStore(file);
  assert.equal(fresh.recoveredTo, null);
  assert.deepEqual(fresh.list(), []);

  fs.writeFileSync(file, '{ not json');
  const broken = new ConnectionStore(file);
  assert.deepEqual(broken.list(), []);
  assert.ok(broken.recoveredTo && broken.recoveredTo !== file);
  assert.equal(fs.readFileSync(broken.recoveredTo, 'utf8'), '{ not json');
  broken.add('a', 'https://a.lab:8080');
  assert.equal(fs.readFileSync(broken.recoveredTo, 'utf8'), '{ not json');
});

test('an earlier set-aside copy is never overwritten', () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'pi-desktop-'));
  const file = path.join(dir, 'c.json');
  const realNow = Date.now;
  Date.now = () => 1000;
  try {
    fs.writeFileSync(file, 'first bad');
    const one = new ConnectionStore(file);
    fs.writeFileSync(file, 'second bad');
    const two = new ConnectionStore(file);
    assert.notEqual(one.recoveredTo, two.recoveredTo);
    assert.equal(fs.readFileSync(one.recoveredTo, 'utf8'), 'first bad');
    assert.equal(fs.readFileSync(two.recoveredTo, 'utf8'), 'second bad');
  } finally {
    Date.now = realNow;
  }
});

test('saving is refused when the unreadable file cannot be set aside', () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'pi-desktop-'));
  const file = path.join(dir, 'c.json');
  fs.writeFileSync(file, '{ not json');
  const realCopy = fs.copyFileSync;
  fs.copyFileSync = () => { throw Object.assign(new Error('denied'), { code: 'EACCES' }); };
  let store;
  try {
    store = new ConnectionStore(file);
  } finally {
    fs.copyFileSync = realCopy;
  }
  assert.equal(store.saveBlocked, true);
  assert.throws(() => store.add('a', 'https://a.lab:8080'), /nothing was saved/);
  assert.equal(fs.readFileSync(file, 'utf8'), '{ not json');
});

test('plain http to another machine needs a warning until it is accepted', () => {
  assert.equal(needsHttpWarning({ url: 'http://pi-03.local:8080' }), true);
  assert.equal(needsHttpWarning({ url: 'http://192.168.4.12:8080' }), true);
  assert.equal(needsHttpWarning({ url: 'http://pi-03.local:8080', httpAccepted: true }), false);
  assert.equal(needsHttpWarning({ url: 'https://pi-03.local:8080' }), false);
});

test('loopback http needs no warning, and accepting is remembered', () => {
  for (const u of ['http://127.0.0.1:8080', 'http://localhost:8080', 'http://[::1]:8080']) {
    assert.equal(needsHttpWarning({ url: u }), false, u);
  }
  const { file, store } = tmpStore();
  const c = store.add('lab', 'http://pi-03.local:8080');
  store.acceptHttp(c.id);
  assert.equal(new ConnectionStore(file).get(c.id).httpAccepted, true);
});
