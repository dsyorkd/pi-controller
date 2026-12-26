#!/usr/bin/env bash
# Runs a real build job on a real Git server, on a throwaway machine such as a CI runner: starts Gitea with CI on, turns
# build jobs on through the node agent (the real guard, the real runner), pushes a workflow, and waits for its two jobs to
# pass. One reaches the Git server; the other must be refused a private address on the node. Run from the repository
# root; it uses sudo for the root parts. A missing, skipped or failed TestRealCIJob fails the step, never passes it.
set -euo pipefail

TEST=TestRealCIJob
log=$(mktemp)

if ! grep -qs "func ${TEST}(" internal/agent/*_test.go; then
  echo "FAIL: ${TEST} is not in internal/agent: the real job would go unchecked."
  exit 1
fi

go build -o /tmp/pi-agent ./cmd/pi-agent
go test -c -o /tmp/agent.test ./internal/agent
cd internal/agent
status=0
sudo env PI_CI_REAL_JOB=1 PI_CI_EXE=/tmp/pi-agent /tmp/agent.test -test.run "^${TEST}\$" -test.v -test.timeout 25m 2>&1 | tee "${log}" || status=$?
if [[ "${status}" -ne 0 ]]; then
  echo "FAIL: ${TEST} exited with status ${status}."
  exit 1
fi
if ! grep -q -- "^--- PASS: ${TEST} " "${log}"; then
  echo "FAIL: ${TEST} did not report a pass (it may have been skipped or renamed)."
  exit 1
fi
if grep -q -- "^--- SKIP: ${TEST}" "${log}"; then
  echo "FAIL: ${TEST} was skipped."
  exit 1
fi
echo "OK: ${TEST} ran and passed."
