'use strict';
const test = require('node:test');
const assert = require('node:assert/strict');
const { sameOrigin, permissionAllowed } = require('../src/origin');

test('sameOrigin accepts only the same scheme, host and port', () => {
  const base = 'https://pi.lab:8080';
  assert.equal(sameOrigin('https://pi.lab:8080/', base), true);
  assert.equal(sameOrigin('https://pi.lab:8080/nodes?x=1#y', base), true);
  assert.equal(sameOrigin('https://pi.lab.evil.example:8080/', base), false);
  assert.equal(sameOrigin('https://pi.lab:80801/', base), false);
  assert.equal(sameOrigin('https://pi.lab:8080@evil.example/', base), false);
  assert.equal(sameOrigin('https://user@pi.lab:8080/', base), false);
  assert.equal(sameOrigin('http://pi.lab:8080/', base), false);
  assert.equal(sameOrigin('https://pi.lab:9090/', base), false);
  assert.equal(sameOrigin('javascript:alert(1)', base), false);
  assert.equal(sameOrigin('not a url', base), false);
  assert.equal(sameOrigin('https://pi.lab:8080/', 'also not a url'), false);
});

test('only the sanitised clipboard write permission is allowed', () => {
  assert.equal(permissionAllowed('clipboard-sanitized-write'), true);
  for (const p of ['media', 'geolocation', 'notifications', 'clipboard-read', 'hid', 'usb', 'openExternal']) {
    assert.equal(permissionAllowed(p), false, p);
  }
});
