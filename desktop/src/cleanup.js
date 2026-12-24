'use strict';
// What to clear in the nodes' session when a saved connection goes away, so
// nothing a node stored (its sign-in token) or the app decided about its
// certificate survives the user's "Remove" or "Forget cert".

/** Removes everything the node's page stored for its origin, and open connections. */
async function forgetOrigin(ses, url) {
  const origin = new URL(url).origin;
  await ses.clearStorageData({ origin });
  await ses.clearAuthCache();
  await ses.closeAllConnections();
}

/**
 * Drops open connections to nodes. Chromium also keeps a verdict for a
 * certificate it has already accepted until the app restarts, and nothing in
 * Electron clears it (tested). That is safe here because every load of a node
 * starts with ensureTrusted, which probes the certificate itself and asks again
 * once the pin is gone.
 */
async function forgetCertificate(ses) {
  await ses.closeAllConnections();
}

module.exports = { forgetOrigin, forgetCertificate };
