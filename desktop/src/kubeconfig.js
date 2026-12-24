'use strict';
// Adds a cluster's kubeconfig to the user's ~/.kube/config so kubectl, k9s and
// Lens can use it. Entries are renamed after the cluster (K3s calls everything
// "default") and merged by name, so existing contexts are never overwritten
// unless they came from the same cluster. It never changes current-context.
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const YAML = require('yaml');

const MAX_BYTES = 1024 * 1024;

// A kubeconfig comes from a node, which may be compromised, and kubectl acts on
// it: an `exec` or `auth-provider` credential runs a local command, and file
// paths read local files. So only plain data fields are copied, and anything
// that could reach beyond data is refused.
const CLUSTER_FIELDS = ['server', 'certificate-authority-data', 'tls-server-name'];
const USER_FIELDS = ['token', 'client-certificate-data', 'client-key-data'];
const REFUSED_USER_FIELDS = ['exec', 'auth-provider', 'tokenFile', 'client-certificate', 'client-key', 'username', 'password', 'as', 'as-groups', 'as-user-extra', 'impersonate'];
const REFUSED_CLUSTER_FIELDS = ['certificate-authority', 'insecure-skip-tls-verify', 'proxy-url'];

function pick(obj, fields) {
  const out = {};
  for (const f of fields) if (obj[f] !== undefined) out[f] = obj[f];
  return out;
}

function cleanCluster(c) {
  if (!c || typeof c !== 'object') throw new Error('The kubeconfig has no cluster or user.');
  for (const f of REFUSED_CLUSTER_FIELDS) {
    if (c[f] !== undefined) throw new Error(`The kubeconfig uses "${f}", which is not added for safety.`);
  }
  let url;
  try {
    url = new URL(String(c.server));
  } catch {
    throw new Error('The kubeconfig has no valid server address.');
  }
  if (url.protocol !== 'https:') throw new Error('The cluster address must be https.');
  return pick(c, CLUSTER_FIELDS);
}

function cleanUser(u) {
  if (!u || typeof u !== 'object') throw new Error('The kubeconfig has no cluster or user.');
  for (const f of REFUSED_USER_FIELDS) {
    if (u[f] !== undefined) throw new Error(`The kubeconfig uses "${f}", which is not added for safety.`);
  }
  const out = pick(u, USER_FIELDS);
  if (!out.token && !(out['client-certificate-data'] && out['client-key-data'])) {
    throw new Error('The kubeconfig has no token or client certificate.');
  }
  return out;
}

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
  if (!cluster || !user) throw new Error('The kubeconfig has no cluster or user.');
  const cleanedCluster = cleanCluster(cluster.cluster);
  const cleanedUser = cleanUser(user.user);

  const id = `pi-${slug(clusterName)}`;
  const base = existingText?.trim() ? parse(existingText, 'existing ~/.kube/config') : {};
  const merged = {
    apiVersion: 'v1',
    kind: 'Config',
    ...base,
    clusters: upsert(base.clusters, { name: id, cluster: cleanedCluster }),
    users: upsert(base.users, { name: id, user: cleanedUser }),
    contexts: upsert(base.contexts, { name: id, context: { cluster: id, user: id } }),
  };
  return { text: YAML.stringify(merged), context: id };
}

/**
 * Describes what installing would do, for the confirmation dialog: the context
 * name, the server it would point at, and, when that context already exists,
 * the server it points at now (so a replacement is never silent).
 */
function describeInstall(incomingText, clusterName, file = defaultKubeconfigPath()) {
  file = resolveTarget(file);
  const merged = mergeKubeconfig('', incomingText, clusterName);
  const server = parse(merged.text, 'kubeconfig').clusters[0].cluster.server;
  let existing = '';
  try {
    existing = fs.readFileSync(file, 'utf8');
  } catch (err) {
    if (err.code !== 'ENOENT') throw err;
  }
  const base = existing.trim() ? parse(existing, 'existing ~/.kube/config') : {};
  const ctx = Array.isArray(base.contexts) ? base.contexts.find((c) => c?.name === merged.context) : null;
  let existingServer = null;
  if (ctx) {
    const cl = Array.isArray(base.clusters) ? base.clusters.find((c) => c?.name === ctx.context?.cluster) : null;
    existingServer = cl?.cluster?.server ?? 'an unknown address';
  }
  return { context: merged.context, server, existingServer, replaces: existingServer !== null && existingServer !== server };
}

function defaultKubeconfigPath() {
  return path.join(os.homedir(), '.kube', 'config');
}

/**
 * Resolves a symlinked kubeconfig so it is written through, not replaced, and
 * refuses targets that are not safe to overwrite: a dangling link, something
 * that is not a regular file, or a file owned by another user.
 */
function resolveTarget(file) {
  let link = null;
  try {
    link = fs.lstatSync(file);
  } catch (err) {
    if (err.code === 'ENOENT') return file;
    throw err;
  }
  let target = file;
  if (link.isSymbolicLink()) {
    try {
      target = fs.realpathSync(file);
    } catch {
      throw new Error(`${file} is a link to a file that does not exist, so it was not changed.`);
    }
  }
  const st = fs.statSync(target);
  if (!st.isFile()) throw new Error(`${target} is not a regular file, so it was not changed.`);
  if (typeof process.getuid === 'function' && st.uid !== process.getuid()) {
    throw new Error(`${target} belongs to another user, so it was not changed.`);
  }
  return target;
}

/** Merges into the file, keeping a one-time backup of the original. */
function installKubeconfig(incomingText, clusterName, file = defaultKubeconfigPath()) {
  file = resolveTarget(file);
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

module.exports = { describeInstall, mergeKubeconfig, installKubeconfig, defaultKubeconfigPath };
