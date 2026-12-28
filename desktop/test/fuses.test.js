'use strict';
const test = require('node:test');
const assert = require('node:assert');
const pkg = require('../package.json');

// The packaged app must not be usable as a plain Node.js, must not take Node options from the environment and must
// not open a debugger port from the command line: a program that can start the app that way runs as the user with
// the app's saved connections. electron-builder flips these switches ("fuses") when it packages the app.
test('the packaged app turns off the fuses that let it run as plain Node.js', () => {
  const f = pkg.build.electronFuses;
  assert.ok(f, 'build.electronFuses is set');
  assert.strictEqual(f.runAsNode, false);
  assert.strictEqual(f.enableNodeOptionsEnvironmentVariable, false);
  assert.strictEqual(f.enableNodeCliInspectArguments, false);
  assert.strictEqual(f.onlyLoadAppFromAsar, true);
});

test('the app code is packed in an archive, which onlyLoadAppFromAsar needs', () => {
  assert.notStrictEqual(pkg.build.asar, false);
});
