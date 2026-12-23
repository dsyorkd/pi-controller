# Pull request requirements

A pull request is approved only when every requirement below is met. The
**PR gate** workflow (`.github/workflows/pr-gate.yml`) checks R1-R8 and
approves or requests changes on its own. Section B is judgment work that a
program cannot do; GitHub Copilot code review applies it through
`.github/copilot-instructions.md`, and a person decides the rest.

The gate never merges. Merging stays with the owner.

## A. Checked by the gate

| # | Requirement |
|---|---|
| R1 | Targets `main` and is not a draft. |
| R2 | Title is `[ID] type(scope): description`. The `[ID]` tag is optional; type is one of `feat`, `fix`, `docs`, `style`, `refactor`, `test`, `chore`, `build`, `ci`, `perf`, `revert`. |
| R3 | Description has non-trivial **What**, **Why** and **How** sections. |
| R4 | A change to Go source also changes a `_test.go` file. `docs`, `chore`, `ci`, `build` and `style` pull requests are exempt. |
| R5 | Every GitHub Action added to a workflow is pinned to a full 40-character commit SHA (SonarCloud fails tags). |
| R6 | No private key or access token appears in added lines. |
| R7 | Every check on the head commit is green, and `Build, vet and test` and `SonarCloud Code Analysis` have succeeded (skipped is not enough for these two). |
| R8 | Every review thread is resolved. |

The gate holds back approval (it comments instead) when a pull request
changes `.github/workflows/`, `.github/CODEOWNERS`, `.github/instructions/` or
this file, because a pull request must not loosen the rules that judge it.
It also ignores pull requests from forks.

## B. Judged by review (Copilot and people)

1. **Security.** New input is validated at the boundary; no request path is used to open files; authentication and authorization are enforced on every new endpoint; secrets and keys are never logged; TLS is not weakened; new crypto uses the standard library. Every security fix has a test that fails without it.
2. **Errors.** Errors are handled and wrapped with context, never discarded with `_`.
3. **Tests.** New behavior and every bug fix has a test. Hardware-only behavior is marked as such in the description.
4. **Scope.** One concern per pull request; no unrelated refactors or dead code added. Pull requests that belong to a shared plan (for example the security overhaul) say which plan item they implement and do not duplicate or contradict another open one.
5. **Style.** `gofmt`, `golangci-lint` clean, public functions and types commented.
6. **Docs.** User-visible behavior changes update `docs/`.
7. **UI copy.** Compute objects are called "nodes", never "Pis".
8. **Honesty.** The description says what was and was not tested (for example "not tested on real hardware").

## C. Setup the gate needs

- Repository Settings > Actions > General > Workflow permissions: turn on **Allow GitHub Actions to create and approve pull requests**. Without it the gate can still comment, but its approval is refused.
- The branch ruleset must accept the approval from `github-actions[bot]` (one approving review from someone other than the author).
- Copilot code review (ruleset rule `copilot_code_review`) reads `.github/copilot-instructions.md`.
