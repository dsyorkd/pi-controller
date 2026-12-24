'use strict';
const test = require('node:test');
const assert = require('node:assert/strict');
const { forgetCertificate, forgetOrigin } = require('../src/cleanup');

function fakeSession() {
  const calls = [];
  const rec = (name) => async (...a) => { calls.push([name, ...a]); };
  return {
    calls,
    clearStorageData: rec('clearStorageData'),
    clearAuthCache: rec('clearAuthCache'),
    closeAllConnections: rec('closeAllConnections'),
    clearHostResolverCache: rec('clearHostResolverCache'),
    setCertificateVerifyProc: (p) => calls.push(['setCertificateVerifyProc', p]),
  };
}

test('removing a connection clears that origin only, then drops open connections', async () => {
  const ses = fakeSession();
  await forgetOrigin(ses, 'https://pi-03.local:8080/some/path');
  assert.deepEqual(ses.calls, [
    ['clearStorageData', { origin: 'https://pi-03.local:8080' }],
    ['clearAuthCache'],
    ['closeAllConnections'],
  ]);
});

test('forgetting a certificate drops open connections', async () => {
  const ses = fakeSession();
  await forgetCertificate(ses);
  assert.deepEqual(ses.calls, [['closeAllConnections']]);
});
