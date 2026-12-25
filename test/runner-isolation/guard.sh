#!/usr/bin/env bash
# Runs the node agent's own guard for build jobs for real, on a throwaway machine such as a CI runner: it makes the job
# user, loads the shared network rules, installs its units, and must stop a stand-in runner when the rules are changed
# or gone, and restore them exactly from its boot unit. Run from the repository root; it uses sudo for the root parts.
#
# Until the guard exists in the tree there is nothing to run, and it says so rather than passing silently.
set -eu

if ! grep -qs "func TestRealCIGuard" internal/agent/*_test.go; then
  echo "NOTICE: the agent's guard (TestRealCIGuard) is not in this tree yet, so this step checked nothing."
  echo "NOTICE: it starts running the guard for real as soon as that test exists."
  exit 0
fi

go build -o /tmp/pi-agent ./cmd/pi-agent
go test -c -o /tmp/agent.test ./internal/agent
cd internal/agent
sudo env PI_CI_REAL=1 PI_CI_EXE=/tmp/pi-agent /tmp/agent.test -test.run TestRealCIGuard -test.v
