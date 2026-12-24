'use strict';

// Whether `candidate` is at exactly the same origin (scheme, host and port) as
// `base`. A string prefix test is not enough: "https://pi.lab.evil.example/"
// starts with "https://pi.lab", and "https://pi.lab@evil.example/" has
// credentials and a different host.
function sameOrigin(candidate, base) {
  try {
    const a = new URL(candidate);
    const b = new URL(base);
    if (a.username || a.password) return false;
    return a.origin !== 'null' && a.origin === b.origin;
  } catch {
    return false;
  }
}

// The only permission a node's page may use: copying text to the clipboard.
function permissionAllowed(permission) {
  return permission === 'clipboard-sanitized-write';
}

module.exports = { sameOrigin, permissionAllowed };
