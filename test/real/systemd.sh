#!/bin/sh
# Runs the gated real-systemd test (PI_UNIT_REAL) on a machine where systemd is running and sudo works, such as a
# hosted CI runner (a throw-away VM). Do not run it on a machine you care about: it starts a transient unit.
set -eu
cd "$(dirname "$0")/../.."
out=$(mktemp -d)
CGO_ENABLED=0 go test -c -o "$out/agent.test" ./internal/agent
status=0
sudo env PI_UNIT_REAL=1 "$out/agent.test" -test.run '^(TestRealAnInstallerSurvivesTheAgentBeingKilled|TestRealAnInstallerCanReadItsScriptFromAnAgentWithAPrivateTmp)$' -test.v >"$out/unit.log" 2>&1 || status=1
cat "$out/unit.log"
# A test that skipped, or a name that matches nothing, did not test systemd: that is a failure
if grep -E -- '^\s*--- SKIP|no tests to run' "$out/unit.log"; then
  echo "FAIL: the test skipped or ran none" >&2
  status=1
fi
rm -rf "$out"
exit $status
