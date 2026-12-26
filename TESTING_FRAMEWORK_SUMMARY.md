# Testing

How Pi Controller is tested, and where each kind of test lives.

## Locally

| Command | What it runs |
| --- | --- |
| `make test-unit` | The quick unit tests (services, GPIO, handlers). |
| `make test` | Every Go test with the race detector. Slow. |
| `make test-integration` | `test/integration/`: the API, auth, apps and cluster flows against a real database. |
| `make test-security` | `test/security/`: attacks on the API (bypass, injection, unsafe GPIO pins). |
| `make test-gpio`, `make test-api` | GPIO and handler tests by name. |
| `make test-benchmarks` | `test/benchmarks/`. |
| `make test-all` | Unit, integration, security, GPIO and API. |
| `make test-coverage` | Coverage report. |

Unit tests sit next to the code (`*_test.go`). Helpers for temporary databases and
test data are in `internal/testing/` and `test/fixtures/`.

## Gated tests

Tests that need a real tool (ufw, nftables, sshd, LVM, mdadm, systemd, K3s and
more) skip themselves unless an environment variable such as `PI_FW_REAL=1` or
`PI_K3S_REAL=1` is set. CI sets them inside throw-away containers; the scripts are
in `test/real/`. Do not run them on a machine you care about: they change the
system.

## In CI

The workflows in `.github/workflows/` build and test on every pull request, run a
real K3s, a real DNS server, a real browser on the node page, real Gitea build
jobs on x86 and Arm, security scans and the pull request gate. Each pull request
must pass them. See [pull request requirements](docs/PR_REQUIREMENTS.md).
