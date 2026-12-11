# Design: make the blocking contrib govulncheck script fail when any contrib module fails

## Problem statement

All facts are for `origin/main` at `977f164`, read on 2026-12-11, unless a line says otherwise.

- **The exit status is lost (observed).** `.github/workflows/apps/govulncheck-contribs-v2.sh:8-15` reads `go.work` through a `|` pipeline into `while read -r dir`. It has no `set -e`, no failure record and no `exit`. Its exit status is the status of the last module. `retry_on_corruption` (`.github/workflows/apps/go-retry.sh:121-124`) returns `1` for a finding and for a scan error.
- **5 modules are never scanned (observed).** Line 12 runs `ls -d $dir/*/ | head` without `-1`. For a module with more than one sub-directory, `realpath` fails, `dir` becomes empty, and govulncheck prints `no package patterns provided` (job 150010285143 of run 48792880683). This occurs for `contrib/aws/aws-sdk-go`, `contrib/aws/aws-sdk-go-v2`, `contrib/go.mongodb.org/mongo-driver`, `contrib/go.mongodb.org/mongo-driver.v2` and `contrib/k8s.io/client-go`.
- **Only the root package is scanned (observed).** Line 14 passes `.`, so packages that the root package does not import are not scanned.

Evidence (my local scans with govulncheck v1.11.0, go1.27.5, darwin/arm64, `govulncheck -C <dir> ./...` for each `./contrib/` module in `go.work`):

- `main` at `977f164`: 122 modules. 104 pass. 18 fail: 16 with `GO-2026-7051` (`golang.org/x/net` v0.62.0) and the 2 chi v1 modules with `GO-2026-4316`. 0 scan errors. Today, the script does not fail on any of these 18 modules.
- [DataDog/dd-trace-go#6134](https://github.com/DataDog/dd-trace-go/pull/6134) at `710314f` (bumps `golang.org/x/net` to v0.64.0 in all modules): 120 pass. 2 fail: `./contrib/go-chi/chi` and `./contrib/go-chi/chi/otelc`, both `GO-2026-4316` in `github.com/go-chi/chi@v1.5.5`, with `Fixed in: N/A`.
- The DevFlow merge queue rejects an entry when `govulncheck-tests` fails (DataDog/dd-trace-go#5863, 2026-12-11 13:22 UTC). Every queue branch runs the job, because its `push` trigger has no paths filter (`.github/workflows/govulncheck.yml:25-28`).

Goals:

- The script exits `1` when any scanned contrib module fails.
- It scans all packages of each scanned module.
- The merge queue does not stay blocked by the chi v1 finding that has no fix.

Exclusions:

- No change to `govulncheck.yml`, `go-retry.sh`, `govulncheck-contribs-sarif.sh` or `govulncheck-fix.sh`.
- No dependency bump. DataDog/dd-trace-go#6134 does the bump.

## Proposed solution

1 file changes:

- **Change:** `.github/workflows/apps/govulncheck-contribs-v2.sh`, about 30 lines with comments (a prototype passes `shellcheck -x --severity=info` and runs with `/bin/bash` 3.2).
- **Reuse, no change:** `retry_on_corruption` from `go-retry.sh`, and the `govulncheck-tests` job that runs the script (`.github/workflows/govulncheck.yml:166-189`). A PR that edits the script runs that job (`.github/workflows/govulncheck.yml:17`).

```mermaid
flowchart TD
  A["go.work: ./contrib/ entries"] --> B{"list empty?"}
  B -- yes --> X["error, exit 1"]
  B -- no --> C["next module"]
  C --> D{"chi v1 module?"}
  D -- yes --> W["warning: skipped"]
  D -- no --> E["govulncheck -C dir ./... with retry"]
  E -- pass --> C
  E -- fail --> F["record the module"]
  F --> C
  W --> C
  C -- "no more modules" --> G{"any module recorded?"}
  G -- yes --> Y["print failed modules, exit 1"]
  G -- no --> Z["print summary, exit 0"]
```

Script behavior, with the reason for each choice:

- **`set -euo pipefail`**, like `govulncheck-contribs-sarif.sh:2`. Reason: an unexpected error in the script itself stops the script with a non-zero status. The scan call is the condition of an `if`, so a failed module does not stop the loop. `go-retry.sh` already works with these options in the SARIF job.
- **Read the module list into an array in the main shell**, with `while IFS= read -r dir; do ...; done < <(grep ... go.work | awk ...)`. Reason: a `|` pipeline runs the loop in a subshell, and a failure record made there is lost after the loop. An empty list prints `::error::` and exits `1`, because a gate that scans nothing must not pass.
- **Scan all modules, then fail once.** Each failed module goes into an array. At the end, the script prints the failed modules and exits `1`, or prints the count of scanned and skipped modules and exits `0`. Reason: one CI run shows all failures, not only the first.
- **Scan with `retry_on_corruption govulncheck -C "$dir" ./...`**, and remove the root `.go` check and the `ls`/`realpath` fallback. Reasons: govulncheck itself recommends `./...` in its error message, and the pattern scans all packages of the module. With `go.work` active, `./...` stops at a nested module (observed: in `contrib/aws/aws-sdk-go`, `go list ./...` does not include `otelc`), so no module is scanned twice.
- **Skip `./contrib/go-chi/chi` and `./contrib/go-chi/chi/otelc`** with a `case` on the exact paths, an inline comment, and one `::warning::` line for each module. The comment says that `GO-2026-4316` has no fixed version for `github.com/go-chi/chi` v1 and that the non-blocking Code Scanning SARIF job still reports it (open alert 2432). Reason: no dependency bump can fix this finding, and without the skip the merge queue stays blocked. Romain chose this trade-off on 2026-12-11.
- **Quote every expansion, and use only bash 3.2 features.** There is no `mapfile`, no associative array, and no expansion of an empty array under `set -u`. Reason: the local checks below, and a developer who runs the gate again on a Mac, use `/bin/bash`, which is bash 3.2 on a default macOS. The script must pass `shellcheck -x --severity=info` with no finding.

Verification uses the real modules, with no new test code. Reason: the real tree already holds each case. On `977f164`, the first failing module in `go.work` order is the 3rd one (`./contrib/aerospike/aerospike-client-go.v7`), and the last module (`./contrib/valyala/fasthttp/otelc`) passes. The 5 modules that the old fallback broke are in the list, and so is `./contrib/go-chi/chi.v5`, which the skip must not match.

### Rollout

The work goes on top of DataDog/dd-trace-go#6134. Until #6134 is on `main`, the base of [DataDog/dd-trace-go#6133](https://github.com/DataDog/dd-trace-go/pull/6133) is the #6134 head branch, so CI runs on the bumped tree. When #6134 merges, #6133 gets `main` as its base and is merged after that. Reason: on `main` today, the root scan step fails on `GO-2026-7051` before the contrib script starts (run 48680411109), and the merge queue rejects that failure. Also, the 16 contrib `GO-2026-7051` findings are only removed by the bump.

## Edge cases and invariants

- Each module in `go.work` that is not skipped gets exactly 1 `Checking <dir>` line and 1 scan, plus retries.
- The script exits `0` only when no scanned module failed.
- The skip matches only the 2 exact paths. `./contrib/go-chi/chi.v5` and its `otelc` module are still scanned.
- A retry that runs out (`RETRY_MAX_ATTEMPTS`, default 3) counts as a failure, and the loop continues with the next module.
- A module with no package makes `./...` match nothing. govulncheck then returns an error, and the module fails. Today all 122 modules have packages.

## Alternatives considered

- **Second `-format json` pass with a per-ID accepted list.** Rejected: it adds more than 100 lines of bash, a `jq` dependency, a new list file, a workflow edit and 17 tests, only to handle one unmaintained v1 contrib.
- **No skip.** Rejected: `GO-2026-4316` has no fixed version, so the merge queue would stay blocked.
- **Stop at the first failure.** Rejected: it hides the next failures, and each fix then needs one more CI run of about 12 minutes.
- **Use `head -1` in the fallback, or scan each sub-directory.** Rejected: both miss packages, for example `contrib/aws/aws-sdk-go-v2/internal`.
- **Use `./...` only for modules without a root `.go` file.** Rejected: it misses `GO-2026-7051` in `contrib/k8s.io/gateway-api`, which only `./...` finds.
- **Change `go-retry.sh` to return the real exit code.** Rejected: 20 files use the helper, and the script needs only pass or fail.
- **A Go test suite with a stub `govulncheck`.** Rejected: it needs about 150 lines of fixture and stub code for a 30-line script. The checks on the real tree prove the same cases, and the other `govulncheck` scripts in `.github/workflows/apps/` have no tests either. Romain chose this on 2026-12-11.

## Assumptions and risks

- **Risk: the skip hides new findings in the 2 chi v1 modules from the blocking gate.** Mitigation: the Code Scanning SARIF job still scans them. The PR asks `@DataDog/apm-go` (owner of `/contrib/`, `CODEOWNERS:64`) for review, because the skip removes 2 of their modules from the gate.
- **Risk: more merge-queue blocks.** After this change, a new called vulnerability in any of the 120 scanned modules blocks each merge until it is fixed. This is the documented intent of the job (`govulncheck.yml:163-164`).
- **Risk: no regression test.** A later edit can break the script, and no test fails. Mitigation: the nightly run and each merge-queue run execute the script, so an edit that makes it fail is seen at once. An edit that makes it always pass is the remaining risk. Code-owner review of `/.github/` (`@DataDog/dd-trace-go-guild`, `CODEOWNERS:43`) covers it.
- **Assumption: CI gives the same results as my local scans.** Check: the `govulncheck-tests` run on the PR. If CI shows another finding, fix the dependency in a separate PR. Do not add a skip.

## Success criteria

- **[lint]** `shellcheck -x --severity=info .github/workflows/apps/govulncheck-contribs-v2.sh` prints nothing.
- **[local run] Early failure with a passing last module.** On the tree at `977f164`, with `/bin/bash`, the script exits `1`. It prints 120 `Checking` lines, 2 skip warnings, and a summary of 16 failed modules, all with `GO-2026-7051`. The old script on the same tree exits `0`.
- **[local run] All packages, and the 5 broken modules.** In the same run, the 5 modules without a root `.go` file each have a `Checking` line and pass. The log has no `no package patterns provided` and no `realpath`.
- **[local run] Exact skip.** In the same run, `./contrib/go-chi/chi.v5` and `./contrib/go-chi/chi.v5/otelc` have `Checking` lines. Only the 2 chi v1 modules have skip warnings.
- **[local run] Empty list.** In a temporary directory with a `go.work` that has no `./contrib/` entry, the script exits `1` with the `::error::` line.
- **[local run]** On the tree of DataDog/dd-trace-go#6134, the script exits `0`, with 120 `Checking` lines and 2 skip warnings.
- **[CI run]** On the PR, with base #6134 and later with base `main`, `govulncheck-tests` passes. Its log has 120 `Checking ./contrib/` lines and 2 skip warnings.
