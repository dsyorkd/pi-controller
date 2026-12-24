'use strict';
// Certificate handling for nodes. Nodes ship self-signed certificates, so a
// connection can pin one fingerprint (trust on first use, confirmed by the user).
const net = require('node:net');
const tls = require('node:tls');

/**
 * Connects to host:port and returns the server certificate's SHA-256
 * fingerprint and whether the system trust store accepts it.
 */
function probeCertificate(host, port, timeoutMs = 5000) {
  return new Promise((resolve, reject) => {
    const socket = tls.connect({ host, port, servername: net.isIP(host) ? undefined : host, rejectUnauthorized: false });
    const timer = setTimeout(() => {
      socket.destroy();
      reject(new Error('Timed out connecting to the node.'));
    }, timeoutMs);
    socket.once('secureConnect', () => {
      clearTimeout(timer);
      const cert = socket.getPeerCertificate();
      const result = { fingerprint256: cert.fingerprint256, trusted: socket.authorized };
      socket.end();
      resolve(result);
    });
    socket.once('error', (err) => {
      clearTimeout(timer);
      reject(err);
    });
  });
}

/**
 * Decides whether a certificate Chromium rejected may be accepted: only when
 * the connection for that hostname pins exactly this fingerprint.
 */
function pinnedDecision(connections, hostname, fingerprint256) {
  const seen = String(fingerprint256).toUpperCase();
  // Several saved connections can share a host on different ports, each with its
  // own certificate, so any entry for the host with this exact pin is enough.
  return connections.some((c) => {
    try {
      return new URL(c.url).hostname === hostname && Boolean(c.pinnedFingerprint) && c.pinnedFingerprint === seen;
    } catch {
      return false;
    }
  });
}

module.exports = { probeCertificate, pinnedDecision };
