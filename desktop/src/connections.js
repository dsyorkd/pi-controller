'use strict';
// Saved connections: a name and the address of a node that serves the UI/API.
// The desktop app holds no fleet state and no credentials; the web UI keeps its
// own session per origin. A connection may pin the SHA-256 fingerprint of a
// self-signed certificate that the user has accepted.
const fs = require('node:fs');
const path = require('node:path');
const crypto = require('node:crypto');

const FINGERPRINT_RE = /^[0-9A-F]{2}(:[0-9A-F]{2}){31}$/;

/** Turns what the user typed into an origin URL, or throws. */
function normalizeAddress(input) {
  let s = String(input ?? '').trim();
  if (!s) throw new Error('Enter the address of a node.');
  if (!/^[a-z][a-z0-9+.-]*:\/\//i.test(s)) s = `https://${s}`;
  let u;
  try {
    u = new URL(s);
  } catch {
    throw new Error('That does not look like an address.');
  }
  if (u.protocol !== 'https:' && u.protocol !== 'http:') {
    throw new Error('Use an http:// or https:// address.');
  }
  if (!u.hostname) throw new Error('That does not look like an address.');
  return u.origin;
}

/** Normalises a fingerprint to upper-case colon-separated hex, or throws. */
function normalizeFingerprint(fp) {
  const s = String(fp ?? '').replace(/[^0-9a-f]/gi, '').toUpperCase();
  const out = s.match(/.{2}/g)?.join(':') ?? '';
  if (!FINGERPRINT_RE.test(out)) throw new Error('Invalid certificate fingerprint.');
  return out;
}

/**
 * True for an http:// connection to anything but this computer that the user
 * has not yet accepted: the password would cross the network in clear text.
 */
function needsHttpWarning(conn) {
  let u;
  try {
    u = new URL(conn.url);
  } catch {
    return false;
  }
  if (u.protocol !== 'http:' || conn.httpAccepted === true) return false;
  const host = u.hostname.replace(/^\[|\]$/g, '');
  return !(host === 'localhost' || host === '::1' || /^127(\.\d{1,3}){3}$/.test(host));
}

class ConnectionStore {
  constructor(file) {
    this.file = file;
    /** Path the unreadable file was moved to, or null when it loaded fine. */
    this.recoveredTo = null;
    /** True when the unreadable file could not be kept, so saving is refused. */
    this.saveBlocked = false;
    this.items = this.#load();
  }

  #load() {
    let text;
    try {
      text = fs.readFileSync(this.file, 'utf8');
    } catch (err) {
      if (err.code === 'ENOENT') return [];
      return this.#setAside();
    }
    try {
      const data = JSON.parse(text);
      if (Array.isArray(data?.connections)) return data.connections;
    } catch {
      // fall through to set the file aside
    }
    return this.#setAside();
  }

  // Keeps an unreadable file under a name that is not taken yet, so saved pins
  // are not lost silently, and starts with an empty list. If the copy cannot be
  // made, saving is refused so the unreadable file is never overwritten.
  #setAside() {
    for (let n = 0; n < 100; n++) {
      const bad = `${this.file}.bad-${Date.now()}${n ? `-${n}` : ''}`;
      try {
        fs.copyFileSync(this.file, bad, fs.constants.COPYFILE_EXCL);
        fs.unlinkSync(this.file);
        this.recoveredTo = bad;
        return [];
      } catch (err) {
        if (err.code !== 'EEXIST') break;
      }
    }
    this.saveBlocked = true;
    return [];
  }

  #save() {
    if (this.saveBlocked) {
      throw new Error('The saved connections file could not be read or set aside, so nothing was saved. Fix or remove it and restart.');
    }
    fs.mkdirSync(path.dirname(this.file), { recursive: true });
    const tmp = `${this.file}.tmp`;
    fs.writeFileSync(tmp, JSON.stringify({ connections: this.items }, null, 2), { mode: 0o600 });
    fs.renameSync(tmp, this.file);
  }

  list() {
    return this.items.map((c) => ({ ...c }));
  }

  get(id) {
    const c = this.items.find((x) => x.id === id);
    return c ? { ...c } : null;
  }

  /** Adds a connection, or throws if the name or address is already saved. */
  add(name, address) {
    const url = normalizeAddress(address);
    const label = String(name ?? '').trim() || new URL(url).host;
    if (this.items.some((c) => c.url === url)) throw new Error('That address is already saved.');
    const conn = { id: crypto.randomUUID(), name: label, url, pinnedFingerprint: null };
    this.items.push(conn);
    this.#save();
    return { ...conn };
  }

  rename(id, name) {
    const c = this.#find(id);
    const label = String(name ?? '').trim();
    if (!label) throw new Error('Enter a name.');
    c.name = label;
    this.#save();
  }

  remove(id) {
    this.#find(id);
    this.items = this.items.filter((c) => c.id !== id);
    this.#save();
  }

  pin(id, fingerprint) {
    this.#find(id).pinnedFingerprint = normalizeFingerprint(fingerprint);
    this.#save();
  }

  acceptHttp(id) {
    this.#find(id).httpAccepted = true;
    this.#save();
  }

  unpin(id) {
    this.#find(id).pinnedFingerprint = null;
    this.#save();
  }

  touch(id) {
    this.#find(id).lastUsed = new Date().toISOString();
    this.#save();
  }

  #find(id) {
    const c = this.items.find((x) => x.id === id);
    if (!c) throw new Error('Unknown connection.');
    return c;
  }
}

module.exports = { ConnectionStore, needsHttpWarning, normalizeAddress, normalizeFingerprint };
