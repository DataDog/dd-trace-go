# Design: make the blocking contrib govulncheck script fail when any contrib module fails

## 1. Problem statement

### Current behavior

All facts are for `origin/main` at `977f164`, read on 2026-12-11, unless a line says otherwise.

- **The exit status is lost (observed).** `.github/workflows/apps/govulncheck-contribs-v2.sh:8-15` reads `go.work` through a `|` pipeline into `while read -r dir`. The script has no `set -e`, no failure flag and no `exit`. The script exit status is the status of the last loop iteration.
- **The helper hides the real code (observed).** `retry_on_corruption` (`.github/workflows/apps/go-retry.sh:121-124`) returns `1` for each failure that has no retry signature. A finding (govulncheck exit `3`) and a scan error (exit `1` or `2`) both become `1`.
- **5 modules are never scanned (observed).** Line 12 runs `ls -d $dir/*/ | head` without `-1`. For a module with more than one sub-directory, `realpath` gets a multi-line argument and fails. `dir` becomes empty, and `govulncheck -C  .` prints `no package patterns provided`. The CI log shows this for `contrib/aws/aws-sdk-go` and `contrib/aws/aws-sdk-go-v2` (job 150010285143 of run 48792880683). The Explorer scan shows the same exit `1` for `contrib/go.mongodb.org/mongo-driver`, `contrib/go.mongodb.org/mongo-driver.v2` and `contrib/k8s.io/client-go`.
- **Only the root package is scanned (observed).** Line 14 passes `.`. Packages that the root package does not import are not scanned. A local `./...` scan finds `GO-2026-7051` in `contrib/k8s.io/gateway-api`. The `.` scan does not report this module.

### Evidence and impact

- **Main today, `.` pattern (Explorer scan, govulncheck v1.11.0):** 122 modules. 100 exit `0`, 17 exit `3`, 5 exit `1`. The script still exits `0` when the last module passes.
- **Main today, `./...` pattern (my local scan, govulncheck v1.11.0, go1.27.5, darwin/arm64):** 122 modules. 104 exit `0`. 18 exit `3`: 16 with `GO-2026-7051` (`golang.org/x/net` v0.62.0) and 2 with `GO-2026-4316`. 0 scan errors.
- **After the `golang.org/x/net` bump, `./...` pattern (my local scan of the tree of [DataDog/dd-trace-go#5961](https://github.com/DataDog/dd-trace-go/pull/5961) at `bfb549e`):** that PR sets `golang.org/x/net v0.64.0` in the root `go.mod` and in the contrib modules. 120 exit `0`. 2 exit `3`: `contrib/go-chi/chi` and `contrib/go-chi/chi/otelc`, both `GO-2026-4316` in `github.com/go-chi/chi@v1.5.5`, with `Fixed in: N/A`.
- **The merge queue enforces this job (observed).** The `push` trigger for `mq-working-branch-**` has no paths filter (`.github/workflows/govulncheck.yml:25-28`). The DevFlow merge queue rejected [DataDog/dd-trace-go#5863](https://github.com/DataDog/dd-trace-go/pull/5863) on 2026-12-11 13:22 UTC and named `govulncheck-tests` as a failed check.
- **The job already fails before the contrib scan (observed).** The root scan step (`govulncheck.yml:188`) fails on `GO-2026-7051` (run 48680411109). The sandbox entrypoint runs with `set -euo pipefail` (job log of run 48792880683), so the contrib script does not start in that case.

Impact: the blocking job says that it fails on any reachable contrib vulnerability (`govulncheck.yml:163-164`). It does not. 18 contrib modules with called vulnerabilities do not make the script fail, and 5 modules are not scanned.

### Goals

- The script exits non-zero when any contrib module has a scan error, or has a called vulnerability that is not in a reviewed accepted list for that module.
- The script scans all packages of each of the 122 contrib modules in `go.work`.
- The fix can merge without a permanent merge-queue block from a finding that has no fixed version.
- Deterministic tests run in CI.

### Exclusions

- No change to `govulncheck-contribs-sarif.sh`, `govulncheck-fix.sh` or `go-retry.sh`.
- No dependency bump in this change. The root `golang.org/x/net` bump is tracked separately and is part of DataDog/dd-trace-go#5961.
- No change to the step order of the `govulncheck-tests` job.
- No change to the scan mode: contrib modules stay scanned with `go.work` active, as today.

## 2. Proposed solution

### Components

- **Change:** `.github/workflows/apps/govulncheck-contribs-v2.sh`.
- **Add:** `.github/workflows/apps/govulncheck-contribs-accepted.txt`, the list of accepted findings.
- **Add:** `scripts/actiontest/govulncheck_contribs_test.go`. It uses the same pattern as `scripts/actiontest/select_orchestrion_suites_test.go`, which runs a script from `.github/workflows/apps/` with `bash`.
- **Change:** `.github/workflows/govulncheck.yml` `pull_request.paths` gets the accepted-list path. Reason: an edit to the list changes the gate result, so the PR must run the gate before the merge queue does.
- **Reuse, no change:** `retry_on_corruption` and `retry_on_corruption_to_file` in `go-retry.sh`.
- **Reuse, no change:** the step `go test ./scripts/citiming/ ./scripts/actiontest/` in the `check-github-actions` job (`.github/workflows/static-checks.yml:188-189`). That job runs for each change under `.github/workflows/apps/**`, because that path is in the `universal` component (`.github/ci-components.yml:323`) and `@everything` includes `static-actions` (`.github/ci-components.yml:55-64`).

### Flow for one run

```mermaid
flowchart TD
  A["go.work: ./contrib/ entries"] --> B{"list empty?"}
  B -- yes --> X["exit 1"]
  B -- no --> C["read accepted list; bad line: exit 1"]
  C --> D["next module"]
  D --> E["text scan: govulncheck -C dir ./... with retry"]
  E -- "exit 0" --> P["pass"]
  E -- "non-zero" --> F["JSON scan with retry"]
  F -- "non-zero" --> S["failure: scan error"]
  F -- "exit 0" --> G["called IDs: finding with trace[0].function"]
  G -- "none" --> U["failure: no called ID found"]
  G -- "all accepted for this module" --> W["pass and warning"]
  G -- "one or more not accepted" --> V["failure: list the IDs"]
  P --> D
  W --> D
  S --> D
  U --> D
  V --> D
  D -- "no more modules" --> H{"any failure?"}
  H -- yes --> Y["print summary, exit 1"]
  H -- no --> Z["print summary, exit 0"]
```

### Exit status: scan all modules, then fail with one summary

Decision: the script scans every module, records each failure, prints a summary, and exits `1` at the end if there is a failure. Reason: one CI run then shows all failing modules. With a stop at the first failure, the 18 findings on `main` would need up to 18 runs of about 12 minutes to find. The nightly and merge-queue runs also need the full list for triage.

- **No pipeline subshell.** The script reads the module list into a bash array with `while IFS= read -r dir; do ...; done < <(grep ... go.work | awk ...)`, then loops over the array with `for`. Reason: the loop body of a `|` pipeline runs in a subshell, so a failure list filled in the loop is empty after the loop.
- **Empty list fails.** If the array is empty, the script prints an error and exits `1`. Reason: a gate that scans nothing must not pass, for example after a `go.work` format change.
- **Shell options.** The script starts with `set -euo pipefail`, like `govulncheck-contribs-sarif.sh:2`. Each expected failure is the condition of an `if`, so `-e` does not stop the loop. Reason: an unexpected error in the script itself (`mktemp`, `jq`) then stops with non-zero and is not ignored. `go-retry.sh` already works with these options: the SARIF job sources it with them and passes (run 48792880683).
- **Return code of the helper.** The script treats each non-zero return of `retry_on_corruption` as "the text scan did not pass". The JSON scan then decides what happened. Reason: the helper returns `1` for findings and for errors, and the script does not need the real code. A change to the shared helper is not necessary; 20 files use it (`grep -rl retry_on_corruption`).

### Packages: scan with `./...`

Decision: the script runs `govulncheck -C "$dir" ./...` for each module, and removes the root `.go` check and the sub-directory fallback. Reasons:

- govulncheck itself asks for this form: `To scan the current module, run: govulncheck ./...` (CI log, job 150010285143).
- With `go.work` active, `./...` stays inside the module. It does not include a nested module (observed: `go list ./...` in `contrib/aws/aws-sdk-go` gives only `.../aws-sdk-go/v2/aws`, not the `otelc` module). So no module is scanned twice.
- It also scans packages that the root package does not import, such as `contrib/aws/aws-sdk-go-v2/internal/...` and the finding in `contrib/k8s.io/gateway-api`.
- The root scan step already uses `./...` patterns (`govulncheck.yml:188`).

Each variable expansion is quoted, and the script uses no `ls` and no `realpath`. The script must pass `shellcheck -x --severity=info` with no finding. Today it has 3 `SC2086` findings and 1 `SC2012` finding at `info` level (local shellcheck 0.12.0).

### Classify a failed module, and accept only listed findings

For each module whose text scan did not pass:

1. The script runs `govulncheck -C "$dir" -format json ./...` through `retry_on_corruption_to_file` into a temporary file. JSON mode exits `0` with findings and `1` on a scan error (observed locally). A non-zero exit gives the failure "scan error".
2. The called IDs are the `osv` values of the `finding` messages whose `trace[0].function` is set. Observed: in the `contrib/go-chi/chi` JSON output, the symbol-level findings have `function`. In the `contrib/aws/aws-sdk-go` output, the 2 module-level findings have no `function`, and the text scan exits `0`. `jq` is available in the sandbox (observed): the SARIF job runs `jq` inside `geomys/sandboxed-step` with the same action pin and passes. The `govulncheck-tests` log shows the default image `ghcr.io/catthehacker/ubuntu:runner-24.04`.
3. No called ID gives the failure "text scan failed, but the JSON scan has no called vulnerability". Reason: the script must fail closed when the two scans do not agree.
4. Each called ID that the accepted list has for this module prints a `::warning::` annotation with the reason from the list. Each other called ID gives a failure that names the ID.

Reason for text first: for the 120 modules that pass, the log and the exit behavior stay as today. The JSON scan runs only for a failed module, about 10 seconds per module locally.

**Accepted list format.** One entry on each line: `<module dir as in go.work> <GO id> <reason>`. Lines that start with `#` and empty lines are ignored. The path is relative to the repository root, the same as `go.work`. Reason: the test can give its own list in its fixture directory, and the security gate needs no environment override.

- A line with fewer than 3 fields, or with an ID that does not match `^GO-[0-9]{4}-[0-9]+$`, makes the script exit `1` before the first scan. Reason: a broken list must fail loudly and early.
- An entry whose module is not in `go.work`, or whose ID did not occur in that module during the run, prints a `::warning::` that the entry is stale. It is not a failure. Reason: a vulnerability-database change can remove a finding, and a failure would then block the merge queue for an entry that accepts nothing.
- A missing file means an empty list. Reason: with no list, each finding fails, which is the safe result.

**Initial entries.** Two lines for `GO-2026-4316`: `./contrib/go-chi/chi` and `./contrib/go-chi/chi/otelc`. Reason text: no fixed version exists for `github.com/go-chi/chi` v1; the contrib does not call `RedirectSlashes`; links to `https://pkg.go.dev/vuln/GO-2026-4316` and `https://github.com/DataDog/dd-trace-go/security/code-scanning/2432`. The file is under `/.github/`, so `@DataDog/dd-trace-go-guild` must review each change to it (`CODEOWNERS:43`).

**Summary.** At the end, the script prints one `::error::` line for each failed module with its reason, and then `N of M contrib modules failed`, and exits `1`. With no failure, it prints `Scanned M contrib modules, K accepted findings` and exits `0`.

### Rollout

Decision: open the PR when it is ready, and merge it only after the root `golang.org/x/net` v0.64.0 or later is on `main`, from DataDog/dd-trace-go#5961 or from the separate bump. Reasons:

- The merge queue runs `govulncheck-tests` on each entry and rejects a failure (DataDog/dd-trace-go#5863). Before the bump, the root step fails, so this PR cannot pass the queue unless the queue skips checks. A skip would merge a change to a gate that CI did not run.
- After the bump, CI can prove the change. My local scan of the PR #5961 tree shows only the 2 chi v1 findings, which the accepted list covers.
- A bump in this PR would copy work that DataDog/dd-trace-go#5961 already does.

Until the bump is on `main`, the `govulncheck-tests` job on this PR fails at the root step, and the contrib script does not run in CI. This failure is expected and is not caused by this PR. The local runs in the success criteria prove the contrib behavior in this period.

After the bump is on `main`, merge `main` into the PR branch. The expected `govulncheck-tests` result is: pass, 122 `Checking` lines, 2 accepted-finding warnings for `GO-2026-4316`. If CI shows other findings (a new database entry, or a Linux build difference), fix the dependency in a separate PR. Add an accepted entry only when no fixed version exists, with the same review.

## 3. Edge cases and invariants

- Each `go.work` contrib module gets exactly one text scan in a run, plus retries.
- The script exits `0` only when no module failed.
- An accepted entry applies only to the same module and the same ID.
- A JSON scan error never counts as a pass.
- **Retry.** A corruption or network signature retries up to `RETRY_MAX_ATTEMPTS` (default 3), then counts as a failure, and the scan goes on with the next module. The module-cache wipe budget stays shared by all modules, because all iterations still run in one shell process, as with today's single pipeline subshell.
- **Module with no package.** `./...` then matches nothing, govulncheck returns an error, and the module fails. Today, all 122 modules have packages (local `./...` scan: no scan error).
- **Platform.** My local data is from darwin/arm64. CI runs linux/amd64, and build constraints can select other files. The CI run after the bump is the reference.
- **Duration.** `./...` scans more packages. Baseline: the sandboxed step of run 48792880683 took about 11.6 minutes (13:31:59 to 13:43:37 UTC). The PR records the new duration.
- **Bash version.** The script does not use `mapfile`, associative arrays, or expansion of an empty array under `set -u`. Reason: the test runs the `bash` found on `PATH`, which is bash 3.2 on a default macOS.

## 4. Alternatives considered

- **Stop at the first failure.** Rejected: it hides the other failing modules, and each fix then needs one more run of about 12 minutes.
- **Keep the `|` pipeline and write the failure flag to a temporary file.** Rejected: it works, but it adds a file for state that an array in the main shell holds directly.
- **Use `head -1` in the fallback, as `govulncheck-contribs-sarif.sh:33` does.** Rejected: it scans only the first sub-directory, for example `aws` in `contrib/aws/aws-sdk-go-v2` but not `internal`.
- **Scan each sub-directory in a loop.** Rejected: it misses deeper packages, and it copies the package walk that `./...` already does.
- **Use `./...` only for modules without a root `.go` file.** Rejected: the other modules then keep the gap of the root package only, which misses the finding in `contrib/k8s.io/gateway-api`.
- **JSON scan only.** Rejected: the log of each passing module would change, and readable traces would need a second text run.
- **Read the IDs from the text output.** Rejected: the text output is not a machine format. A missed ID next to an accepted ID would let an unaccepted finding pass.
- **Skip whole modules from a list.** Rejected: it would also hide new findings in the skipped modules, which is the defect that this change removes.
- **No accepted list; wait for a chi v1 fix.** Rejected: the database has no fixed version for chi v1, so the merge queue would stay blocked.
- **Change `go-retry.sh` to return the real exit code.** Rejected: 20 files use the helper, and this design does not need the code.
- **Merge before the root bump.** Rejected: the 16 `GO-2026-7051` contrib findings would add to the queue block until the bump lands.

## 5. Assumptions and risks

- **Escalation: security exception for chi v1.** The accepted list keeps a known vulnerable dependency in a shipped contrib, so the 2 `GO-2026-4316` entries are a security exception. The agents do not have the authority for it. Recommendation: accept them. Reasons: no fixed version exists (`Fixed in: N/A`); a search in `contrib/go-chi/chi` finds no use of `RedirectSlashes`, and govulncheck reports all chi v1 symbols; the finding is already public as open code-scanning alert 2432; today the gate ignores it with no record. Approval condition: Romain approves the exception with this design, and the PR asks `@DataDog/apm-go` (owner of `/contrib/`, `CODEOWNERS:64`) for review next to the automatic `@DataDog/dd-trace-go-guild` review.
- **Risk: more merge-queue blocks.** After this change, a new called vulnerability in the dependencies of any of the 122 modules blocks each merge until it is fixed. This is the documented intent of the job (`govulncheck.yml:163-164`). Mitigations: the accepted list for findings with no fix, and the queue option `allow_skip_checks` with a reason (`repository.datadog.yml:8-9`).
- **Risk: the JSON format changes.** If `trace[0].function` moves, the script finds no called ID and fails closed. The test with recorded JSON shows the break.
- **Assumption: the root bump lands.** Check: `grep 'golang.org/x/net ' go.mod` on `main`. If DataDog/dd-trace-go#5961 does not merge, the separate bump must land first. This PR stays open until then.
- **Inferred: a root-only bump also removes the 16 contrib `GO-2026-7051` findings.** With `go.work` active, Go selects the highest required version of `golang.org/x/net` for all workspace modules, so the root requirement applies to each contrib scan. Check: the local run after the bump in the success criteria. If this is false, the contrib `go.mod` files also need the bump before this PR merges, as DataDog/dd-trace-go#5961 does.
- **Assumption: CI gives the same results as my local scans.** Check: the PR run after the bump. If CI shows other findings, follow the rollout rule above.

## 6. Success criteria

Each item has its check type in brackets.

- **[test] Deterministic script tests pass in CI.** `scripts/actiontest/govulncheck_contribs_test.go` runs the real script with `bash` in a temporary repository: a `go.work`, module directories, an accepted list, and stub `govulncheck` and `go` programs first on `PATH`. The stub `govulncheck` records each call and answers from a per-module table. The stub `go` records calls, so `go clean -modcache` never runs on the real cache. `go test -v ./scripts/actiontest/` in the `check-github-actions` job shows each scenario as passed, not skipped:
  - All modules pass: exit `0`, and each module gets one call with `-C <dir> ./...`.
  - Early failure: the first module has an unaccepted called ID and the next modules pass: exit `1`, all modules get a call, and the summary names the first module and the ID.
  - Success in the last iteration after a scan error in a middle module: exit `1`, with the reason `scan error`.
  - A module with no root `.go` file and 2 sub-directories: the stub gets exactly `-C ./contrib/<name> ./...`, and stderr has no `realpath` error.
  - Retry: the first call prints `signal SIGSEGV` and fails, the second call passes: exit `0`, 2 calls for that module, and the stub `go` got the clean calls.
  - Retry limit: the signature occurs on each attempt: 3 text-scan calls for that module, a failure for that module, the next modules still get a call, exit `1`.
  - Accepted: only an accepted ID for that module: exit `0`, and stdout has a `::warning::` line with the reason.
  - Accepted for another module only: exit `1`.
  - One accepted ID and one other ID: exit `1`, and the summary names only the other ID.
  - The text scan fails and the JSON output has only a module-level finding: exit `1`.
  - `go.work` with no contrib entry: exit `1`, and no stub call.
  - A malformed accepted line: exit `1`, and no stub call.
  - A stale accepted entry: exit `0`, and a stale warning.
- **[lint] Shell lint.** `shellcheck -x --severity=info .github/workflows/apps/govulncheck-contribs-v2.sh` prints nothing and exits `0`.
- **[local run] Real findings on `main`.** From the repository root of `main` with this change, the script exits `1`, has 122 `Checking` lines, lists the 16 `GO-2026-7051` modules as failures, has 0 scan errors, and prints 2 accepted warnings for chi v1.
- **[local run] Expected state after the bump.** On `main` merged with DataDog/dd-trace-go#5961, or after the bump is on `main`, the script exits `0`, has 122 `Checking` lines, and prints 2 accepted warnings.
- **[CI run] Gate after the bump.** On the PR, after `main` has the bump, `govulncheck-tests` passes. Its log has 122 `Checking` lines, 2 accepted warnings, and no `no package patterns provided`. The PR description records the step duration next to the 11.6-minute baseline.
- **[review] Exception approval.** The PR has the approval that the escalation above names, before merge.
