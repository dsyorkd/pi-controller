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
 * Drops open connections and Chromium's cached certificate verdicts by
 * installing a fresh verify procedure, so a forgotten pin is not still honoured.
 */
async function forgetCertificate(ses, makeVerifyProc) {
  await ses.closeAllConnections();
  await ses.clearHostResolverCache();
  ses.setCertificateVerifyProc(makeVerifyProc());
}

module.exports = { forgetOrigin, forgetCertificate };
