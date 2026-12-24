'use strict';
const test = require('node:test');
const assert = require('node:assert/strict');
const { pinnedDecision } = require('../src/tls');

const conns = [
  { url: 'https://node.lab:8080', pinnedFingerprint: 'AA:11' },
  { url: 'https://node.lab:9090', pinnedFingerprint: 'BB:22' },
  { url: 'https://other.lab:8080' },
  { url: 'not a url', pinnedFingerprint: 'CC:33' },
];

test('accepts the pin of either connection on the same host', () => {
  assert.equal(pinnedDecision(conns, 'node.lab', 'AA:11'), true);
  assert.equal(pinnedDecision(conns, 'node.lab', 'bb:22'), true);
});

test('refuses an unknown fingerprint, an unpinned host and a bad entry', () => {
  assert.equal(pinnedDecision(conns, 'node.lab', 'DD:44'), false);
  assert.equal(pinnedDecision(conns, 'other.lab', 'AA:11'), false);
  assert.equal(pinnedDecision(conns, 'node.lab', 'CC:33'), false);
  assert.equal(pinnedDecision([], 'node.lab', 'AA:11'), false);
});
