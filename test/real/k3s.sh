#!/bin/sh
# Runs the gated real-K3s test (PI_K3S_REAL): the agent installs K3s with its vendored install script, the node must
# become Ready at the version asked for, and the uninstall must remove it. It starts a real cluster, so run it only on
# a throw-away machine with systemd and sudo, such as a hosted CI runner.
set -eu
cd "$(dirname "$0")/../.."
out=$(mktemp -d)
CGO_ENABLED=0 go test -c -o "$out/agent.test" ./internal/agent
status=0
sudo env PI_K3S_REAL=1 "$out/agent.test" -test.run '^(TestRealK3sInstallAndUninstall)$' -test.v -test.timeout 12m >"$out/k3s.log" 2>&1 || status=1
cat "$out/k3s.log"
# A test that skipped, or a name that matches nothing, did not install anything: that is a failure
if grep -E -- '^\s*--- SKIP|no tests to run' "$out/k3s.log"; then
  echo "FAIL: the test skipped or ran none" >&2
  status=1
fi
rm -rf "$out"
exit $status
