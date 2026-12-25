#!/usr/bin/env bash
# Runs the node agent's own guard for build jobs for real, on a throwaway machine such as a CI runner: it makes the job
# user, loads the shared network rules, installs its units, and must stop a stand-in runner when the rules are changed
# or gone, and restore them exactly from its boot unit. Run from the repository root; it uses sudo for the root parts.
#
# Whether there is a guard to run is decided by its folder, internal/agent/cirules, which the guard's own change adds.
# Until that folder exists there is nothing to run, and the step says so. Once it exists the step must prove the test
# really ran: a missing, renamed, skipped or failed TestRealCIGuard fails the step, never passes it.
set -euo pipefail

GUARD_DIR=internal/agent/cirules
TEST=TestRealCIGuard
log=$(mktemp)

if [[ ! -d "${GUARD_DIR}" ]]; then
  echo "NOTICE: ${GUARD_DIR} is not in this tree yet, so there is no guard and this step checked nothing."
  echo "NOTICE: from the change that adds that folder on, this step must run ${TEST} and see it pass."
  exit 0
fi

if ! grep -qs "func ${TEST}(" internal/agent/*_test.go; then
  echo "FAIL: ${GUARD_DIR} exists but ${TEST} is not in internal/agent: the guard would go unchecked."
  exit 1
fi

go build -o /tmp/pi-agent ./cmd/pi-agent
go test -c -o /tmp/agent.test ./internal/agent
cd internal/agent
status=0
sudo env PI_CI_REAL=1 PI_CI_EXE=/tmp/pi-agent /tmp/agent.test -test.run "^${TEST}\$" -test.v 2>&1 | tee "${log}" || status=$?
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
