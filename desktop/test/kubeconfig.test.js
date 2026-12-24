'use strict';
const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { describeInstall, installKubeconfig } = require('../src/kubeconfig');

function kc(server) {
  return `apiVersion: v1
kind: Config
clusters:
- name: default
  cluster:
    server: ${server}
users:
- name: default
  user:
    token: abc
contexts:
- name: default
  context: {cluster: default, user: default}
`;
}

function tmp() {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'pi-kube-'));
  return { dir, file: path.join(dir, 'config') };
}

test('a new cluster is described with its server and no replacement', () => {
  const { file } = tmp();
  const d = describeInstall(kc('https://good:6443'), 'prod east', file);
  assert.deepEqual(d, { context: 'pi-prod-east', server: 'https://good:6443', existingServer: null, replaces: false });
});

test('a context that would point somewhere else is flagged as a replacement', () => {
  const { file } = tmp();
  installKubeconfig(kc('https://good:6443'), 'prod east', file);
  const d = describeInstall(kc('https://attacker:6443'), 'Prod.East', file);
  assert.equal(d.replaces, true);
  assert.equal(d.existingServer, 'https://good:6443');
  assert.equal(d.server, 'https://attacker:6443');
});

test('the same cluster again is not a replacement', () => {
  const { file } = tmp();
  installKubeconfig(kc('https://good:6443'), 'prod east', file);
  assert.equal(describeInstall(kc('https://good:6443'), 'prod east', file).replaces, false);
});

test('installing through a symlinked kubeconfig keeps the symlink', () => {
  const { dir, file } = tmp();
  const real = path.join(dir, 'real-config');
  fs.writeFileSync(real, '');
  fs.symlinkSync(real, file);
  installKubeconfig(kc('https://good:6443'), 'lab', file);
  assert.ok(fs.lstatSync(file).isSymbolicLink());
  assert.match(fs.readFileSync(real, 'utf8'), /pi-lab/);
});
