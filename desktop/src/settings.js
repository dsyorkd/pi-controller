'use strict';
const fs = require('node:fs');
const { validDomain } = require('./dnssd');

/** Discovery settings kept next to the saved connections: the DNS-SD domain to browse. */
class Settings {
  constructor(file) {
    this.file = file;
    this.data = { dnsDomain: '' };
    try {
      const raw = JSON.parse(fs.readFileSync(file, 'utf8'));
      if (validDomain(raw?.dnsDomain)) this.data.dnsDomain = raw.dnsDomain;
    } catch {
      // first run, or unreadable: start with defaults
    }
  }

  get() {
    return { ...this.data };
  }

  /** Saves the domain. An empty value means "use this network's search domain". */
  setDnsDomain(domain) {
    const d = String(domain ?? '').trim();
    if (d && !validDomain(d)) throw new Error('That is not a valid DNS domain, for example lab.home');
    this.data.dnsDomain = d;
    const tmp = `${this.file}.tmp`;
    fs.writeFileSync(tmp, JSON.stringify(this.data, null, 2), { mode: 0o600 });
    fs.renameSync(tmp, this.file);
    return this.get();
  }
}

module.exports = { Settings };
