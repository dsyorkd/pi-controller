'use strict';
// Adds a cluster's kubeconfig to the user's ~/.kube/config so kubectl, k9s and
// Lens can use it. Entries are renamed after the cluster (K3s calls everything
// "default") and merged by name, so existing contexts are never overwritten
// unless they came from the same cluster.
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const YAML = require('yaml');

const MAX_BYTES = 1024 * 1024;

function slug(name) {
  return String(name ?? '').toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-|-$/g, '') || 'cluster';
}

function parse(text, what) {
  let doc;
  try {
    doc = YAML.parse(text);
  } catch {
    throw new Error(`The ${what} is not valid YAML.`);
  }
  if (doc === null || doc === undefined) return {};
  if (typeof doc !== 'object' || Array.isArray(doc)) throw new Error(`The ${what} is not a kubeconfig.`);
  return doc;
}

function upsert(list, entry) {
  const out = Array.isArray(list) ? list.filter((x) => x?.name !== entry.name) : [];
  out.push(entry);
  return out;
}

/**
 * Merges `incomingText` (a single-cluster kubeconfig) into `existingText`
 * (may be empty) under names derived from `clusterName`.
 * Returns { text, context }.
 */
function mergeKubeconfig(existingText, incomingText, clusterName) {
  if (Buffer.byteLength(incomingText ?? '') > MAX_BYTES) throw new Error('The kubeconfig is too large.');
  const incoming = parse(incomingText, 'kubeconfig');
  const cluster = incoming.clusters?.[0];
  const user = incoming.users?.[0];
  if (!cluster?.cluster?.server || !user) throw new Error('The kubeconfig has no cluster or user.');

  const id = `pi-${slug(clusterName)}`;
  const base = existingText?.trim() ? parse(existingText, 'existing ~/.kube/config') : {};
  const merged = {
    apiVersion: 'v1',
    kind: 'Config',
    ...base,
    clusters: upsert(base.clusters, { name: id, cluster: cluster.cluster }),
    users: upsert(base.users, { name: id, user: user.user }),
    contexts: upsert(base.contexts, { name: id, context: { cluster: id, user: id } }),
  };
  if (!merged['current-context']) merged['current-context'] = id;
  return { text: YAML.stringify(merged), context: id };
}

function defaultKubeconfigPath() {
  return path.join(os.homedir(), '.kube', 'config');
}

/** Merges into the file, keeping a one-time backup of the original. */
function installKubeconfig(incomingText, clusterName, file = defaultKubeconfigPath()) {
  let existing = '';
  try {
    existing = fs.readFileSync(file, 'utf8');
  } catch (err) {
    if (err.code !== 'ENOENT') throw err;
  }
  const result = mergeKubeconfig(existing, incomingText, clusterName);
  fs.mkdirSync(path.dirname(file), { recursive: true, mode: 0o700 });
  const backup = `${file}.pi-controller-backup`;
  if (existing && !fs.existsSync(backup)) fs.writeFileSync(backup, existing, { mode: 0o600 });
  const tmp = `${file}.pi-controller-tmp`;
  fs.writeFileSync(tmp, result.text, { mode: 0o600 });
  fs.renameSync(tmp, file);
  return { file, context: result.context };
}

module.exports = { mergeKubeconfig, installKubeconfig, defaultKubeconfigPath };
