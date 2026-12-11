# Plan: make the blocking contrib govulncheck script fail when any contrib module fails

## Execution brief

- **Outcome:** `.github/workflows/apps/govulncheck-contribs-v2.sh` scans all packages of the 122 contrib modules in `go.work`. It exits `1` when a module has a scan error or a called vulnerability that the accepted list does not cover for that module. Deterministic tests in `scripts/actiontest/` prove this in CI.
- **Base:** the work goes on top of [DataDog/dd-trace-go#6134](https://github.com/DataDog/dd-trace-go/pull/6134), the `golang.org/x/net` bump. [DataDog/dd-trace-go#6133](https://github.com/DataDog/dd-trace-go/pull/6133) gets the head branch of #6134 as its base. When #6134 is on `main`, #6133 goes back to base `main`. This follows the approved design rollout: merge only after the bump is on `main`.
- **First action:** step 1, read the current head of #6134 (2 minutes).
- **Riskiest step:** step 12, the local run on the pre-bump tree. It is the only step that proves the new script fails on real findings, because CI on the #6134 base passes.
- **Effort:** about 4 hours of active work: steps 1 to 4 take 15 minutes, steps 5 to 7 take 1 hour, steps 8 to 11 take 1.5 hours, and steps 12 and 13 take 40 minutes (mostly scan time). Each CI wait in steps 15 and 19 takes 15 to 30 minutes.
- **Design success criteria and their checks:**
  - Deterministic script tests pass in CI: steps 8 and 15.
  - Shell lint: step 5.
  - Real findings on the pre-bump tree: step 12.
  - Expected state after the bump: step 13.
  - Gate after the bump: steps 15 and 19.
  - Exception approval: Romain approved the exception with the design on 2026-12-11. The `@DataDog/apm-go` review is in step 17, and the merge in step 19 waits for it.

## Starting conditions

- Verified: the approved design is `_docs/design.md` on the head of DataDog/dd-trace-go#6133, sha256 `d52ebc6b46ca8d837dea1c59359b4d6b3019406cc72d8d313492a489a5658d7d`. Source: `gh pr view 6133` on 2026-12-11.
- Verified: DataDog/dd-trace-go#6133 is a draft with base `main` and head `romain.marcadier/fix-contrib-vuln-scan` at `f99b51e`. Its parent is `main` at `977f164`, and it changes only `_docs/design.md`. Source: `gh pr view 6133` and `gh api .../commits/f99b51e` on 2026-12-11.
- Verified: DataDog/dd-trace-go#6134 is open in the same repository (not a fork). Its head is `eliottness/bump-x-net-v0.64.0` at `710314f`, 1 commit ahead of `main` `977f164`. Its root `go.mod` has `golang.org/x/net v0.64.0`, and its `govulncheck-tests` check passed. Source: `gh pr view 6134` and `gh api .../compare` on 2026-12-11.
- Verified: a local `govulncheck -C <dir> ./...` scan of the #6134 tree at `710314f` gives 120 exit `0` and 2 exit `3`: `./contrib/go-chi/chi` and `./contrib/go-chi/chi/otelc`, both `GO-2026-4316`. Tools: govulncheck v1.11.0, go1.27.5, darwin/arm64, on 2026-12-11.
- Verified: the same scan of `main` at `977f164` gives 104 exit `0` and 18 exit `3`: 16 modules with `GO-2026-7051` and the 2 chi v1 modules. There are 0 scan errors.
- Verified: in the JSON output of `./contrib/go-chi/chi`, the one called ID `GO-2026-4316` comes in many `finding` messages, one for each call path, and has no `fixed_version`. In `./contrib/gin-gonic/gin` on `977f164`, the called `GO-2026-7051` has `fixed_version` `v0.64.0`. Source: local `govulncheck -format json` and `jq` on 2026-12-11.
- Verified: the `check-github-actions` job runs `go test ./scripts/citiming/ ./scripts/actiontest/` (`.github/workflows/static-checks.yml:188-189`). The `pull_request` triggers of `static-checks.yml` (line 4) and `govulncheck.yml` (lines 3-18) have no branch filter, so they also run on a PR whose base is the #6134 branch.
- Verified: `TestNativePathFilterGlobsAreLive` (`scripts/ciselect/workflows_test.go:681-706`) fails when a `paths` entry of `govulncheck.yml` matches no file in `git ls-files`. The accepted-list file must therefore be committed together with the workflow edit.
- Verified: on this macOS machine, `/bin/bash` is 3.2.57, `/usr/bin/jq` exists, `shellcheck` is 0.12.0, BSD `grep -E '^\s+'` matches the `go.work` lines (122 matches), and `jj` is 0.48.0.
- Assumed: the Implementer works on macOS with `/bin/bash` 3.2. If this is false, step 9 uses the grep check only and the PR records that bash 3.2 was not run.
- Unknown: whether the #6134 head changes before it merges. Read-only check: `gh pr view 6134 --json headRefOid,state` before steps 2 and 18.
- Unknown: whether the vulnerability database gets new entries before steps 12, 13 and 15. Read-only check: the outputs of those steps. Step-specific actions are in "Safe stop and recovery".

## Steps

### Put the branch on top of DataDog/dd-trace-go#6134

1. **Read the base** → `jj git fetch` and `gh pr view 6134 --json state,headRefOid,headRefName` → expect `OPEN`, head branch `eliottness/bump-x-net-v0.64.0`, and a head SHA. Record the SHA in the work log. If the SHA is not `710314f`, steps 12 and 13 use the new SHA.
   Proves: the base of the work is known.
2. **Merge the #6134 head into the PR branch, with a merge commit (no rebase)** → `jj new romain.marcadier/fix-contrib-vuln-scan@origin eliottness/bump-x-net-v0.64.0@origin -m "chore: merge the golang.org/x/net bump branch"`, then `jj diff --from eliottness/bump-x-net-v0.64.0@origin --to @ --summary` → expect exactly 1 path: `_docs/design.md`.
   Proves: the branch is #6134 plus this work, and nothing else.
3. **Add the approved plan in a new change on top of the merge** → `jj new`, put this file at `_docs/plan.md`, run `shasum -a 256 _docs/plan.md`, then `jj commit -m "docs: add the implementation plan"` → expect the sha256 that the plan approval names.
   Proves: the committed plan is the approved plan.
4. **Push and change the PR base** → `jj bookmark set romain.marcadier/fix-contrib-vuln-scan -r @-` and `jj git push --bookmark romain.marcadier/fix-contrib-vuln-scan`, then `gh pr edit 6133 --base eliottness/bump-x-net-v0.64.0`, then `gh pr view 6133 --json baseRefName,files` → expect base `eliottness/bump-x-net-v0.64.0`, and files `_docs/design.md` and `_docs/plan.md` only.
   Proves: the PR diff holds only this work while #6134 is open.

### Change the script

5. **Rewrite `.github/workflows/apps/govulncheck-contribs-v2.sh` to this contract** → `shellcheck -x --severity=info .github/workflows/apps/govulncheck-contribs-v2.sh` from the repository root → expect no output and exit `0`. Then run `grep -nE 'mapfile|readarray|declare -A|local -A|realpath|(^|[^a-z])ls |[|] *while ' .github/workflows/apps/govulncheck-contribs-v2.sh` → expect no output.
   Proves: quoting and shellcheck compliance at `info` level, no pipeline loop, no `ls` or `realpath`, and no bash 4 feature.
   Contract:
   - **Shell options.** `set -euo pipefail` at the top. `source "${SCRIPT_DIR}/go-retry.sh"` stays as it is. Create one `mktemp -d` directory, and remove it with `trap ... EXIT`.
   - **Module list.** `while IFS= read -r dir; do modules+=("$dir"); done < <(grep -E '^\s+\./contrib/' go.work | awk '{print $1}')`, read in the main shell. If the array is empty: print `::error::no ./contrib/ modules found in go.work` and `exit 1`. Then no `govulncheck` call occurs.
   - **Accepted list.** The file is `.github/workflows/apps/govulncheck-contribs-accepted.txt`, relative to the current directory (the repository root). A missing file is an empty list. Read each line with `read -r mod id reason`. Skip empty lines and lines whose first non-space character is `#`. Store the entries in 4 indexed arrays: module, ID, reason and line number. Do not use associative arrays.
   - **List errors.** For a line with an empty `reason` (fewer than 3 fields), or an `id` that does not match `[[ $id =~ ^GO-[0-9]{4}-[0-9]+$ ]]`: print `::error::<file>:<line>: <problem>` and `exit 1`, before the first scan.
   - **Exact match.** An entry matches only when `[ "$entry_mod" = "$dir" ]` and `[ "$entry_id" = "$id" ]` are both true. Use plain string equality, with no glob, no regex and no substring test. So `./contrib/a` does not match `./contrib/ab` or `./contrib/a/otelc`, and `GO-2026-431` does not match `GO-2026-4316`.
   - **Per module.** Print `Checking <dir>`, exactly once for each module. If `retry_on_corruption govulncheck -C "$dir" ./...` passes in an `if` condition, the module passes.
   - **JSON pass.** If the text scan did not pass, run `retry_on_corruption_to_file "$tmp/scan.json" govulncheck -C "$dir" -format json ./...`. A non-zero result is a failure with the reason `scan error`.
   - **Called IDs, without duplicates.** Get them with `jq -r 'select(.finding != null and (.finding.trace[0].function // "") != "") | .finding.osv' "$tmp/scan.json" | sort -u`, in an `if` condition. A non-zero result from `jq` (with `pipefail`) is a failure with the reason `scan error`. No ID is a failure with the reason `text scan failed, but the JSON scan has no called vulnerability`.
   - **Accepted ID.** For each unique called ID with a matching entry: print `::warning::accepted finding <id> in <dir>: <reason>`, mark the entry as used, and add 1 to the accepted count.
   - **Accepted ID with a fix.** Get the versions with `jq -r --arg id "$id" 'select(.finding != null and .finding.osv == $id and (.finding.trace[0].function // "") != "") | .finding.fixed_version // empty' "$tmp/scan.json" | sort -u`. If this gives a non-empty value, also print `::warning::accepted finding <id> in <dir> now has a fixed version (<versions>); upgrade the dependency and remove the accepted entry`. This is not a failure.
   - **Other IDs.** Collect each other unique called ID. If there is one or more, the module fails with the reason `not accepted: <id> <id>...`, in `sort -u` order.
   - **Stale entries.** After the loop, print `::warning::stale accepted entry at <file>:<line>: <id> was not found in <dir> in this run` for each entry that was not used.
   - **Summary.** For each failed module, in scan order: `::error::<dir>: <reason>`. Then `<failed> of <total> contrib modules failed` and `exit 1`. With no failure: `Scanned <total> contrib modules, <accepted> accepted findings` and exit `0`.
   - **Bash 3.2.** Guard each array expansion that can be empty, with a length check or `${arr[@]+"${arr[@]}"}`. Reason: `set -u` in bash 3.2 rejects `"${arr[@]}"` on an empty array.
6. **Add `.github/workflows/apps/govulncheck-contribs-accepted.txt`** → write a `#` header that gives the format and the rule "add an entry only when no fixed version exists, with review by the code owners". Then write 2 entries: `./contrib/go-chi/chi GO-2026-4316 <reason>` and `./contrib/go-chi/chi/otelc GO-2026-4316 <reason>`. The reason is: no fixed version for `github.com/go-chi/chi` v1, the contrib does not call `RedirectSlashes`, `https://pkg.go.dev/vuln/GO-2026-4316`, `https://github.com/DataDog/dd-trace-go/security/code-scanning/2432`. Run `grep -vE '^\s*(#|$)' .github/workflows/apps/govulncheck-contribs-accepted.txt` → expect exactly those 2 lines.
   Proves: the initial accepted list is the approved exception and nothing more.
7. **Add the list to the PR trigger** → add `".github/workflows/apps/govulncheck-contribs-accepted.txt"` to `on.pull_request.paths` in `.github/workflows/govulncheck.yml`, after the script line. Commit steps 5 to 7 first (`jj commit -m "ci(govulncheck): fail contrib scan on any module failure"`), because the test reads `git ls-files`. Then run `make lint/action` and `go test -count=1 ./scripts/ciselect/` → expect both to pass. If `TestNativePathFilterGlobsAreLive` reports that the new path matches no tracked file, run `git ls-files .github/workflows/apps/govulncheck-contribs-accepted.txt`. If it prints nothing, the local Git index does not have the commit: record the output, continue, and use the `check-github-actions` result of step 15 as the check.
   Proves: the workflow stays valid, and an edit to the list runs the gate on the PR.

### Add the deterministic tests

8. **Add `scripts/actiontest/govulncheck_contribs_test.go`** (copyright header as in `select_orchestrion_suites_test.go`) → `go test -count=1 -v -run TestGovulncheckContribs ./scripts/actiontest/` → expect each subtest below to show `--- PASS`, with no `--- SKIP`.
   Proves: each behavior of the contract, with no network and no real `go` or `govulncheck`.
   Harness:
   - **Fixture repository.** Each subtest makes a `t.TempDir()` repository with a `go.work` that lists its `./contrib/...` modules, the module directories, and, when the subtest needs one, an accepted list at `.github/workflows/apps/govulncheck-contribs-accepted.txt`.
   - **How the script runs.** `bash <absolute path of the real script>`, with `cmd.Dir` set to the fixture root. The script therefore sources the real `go-retry.sh`.
   - **Stub programs.** A stub directory comes first on `PATH`, with 2 executable stubs. The stub `govulncheck` appends `<text|json> <dir> <pattern>` to a call log. It reads the answer for the module, the mode and the call number (1, 2, 3...) from a table that the subtest writes: exit code, stdout content and stderr content. The stub `go` appends its arguments to the same log and exits `0`. So `go clean -modcache` never touches the real cache.
   - **Environment.** `PATH=<stub dir>:<test PATH>`, `RETRY_MAX_ATTEMPTS=3`, `GO_RETRY_NETWORK_BACKOFF_BASE=0`.
   - **Missing tools.** If `bash` or `jq` is missing: `t.Fatalf` when `GITHUB_ACTIONS=true`, else `t.Skipf`. Reason: a green CI run must prove that the tests ran.
   - **JSON fixtures.** Streams of `{"finding":{"osv":...,"fixed_version":...,"trace":[{...}]}}` objects. A called finding has `trace[0].function`. A module-level finding has none.
   Subtests and exact assertions:
   - `all_pass`: 3 modules pass the text scan. Exit `0`. The log has exactly 3 text calls, `-C ./contrib/<name> ./...` once for each, and 0 JSON calls. Stdout has `Scanned 3 contrib modules, 0 accepted findings`.
   - `early_failure`: module 1 exits `3` and its JSON has called `GO-2026-0001` (not accepted), modules 2 and 3 pass. Exit `1`. The 3 modules each get 1 text call. Output has `::error::./contrib/a: not accepted: GO-2026-0001` and `1 of 3 contrib modules failed`.
   - `last_passes_after_scan_error`: module 2 text exits `1` and JSON exits `1`, module 3 passes. Exit `1`, with `::error::./contrib/b: scan error`.
   - `no_root_go_two_subdirs`: the module has `go.mod`, 2 sub-directories with `.go` files, and no root `.go` file. The text call is exactly `text ./contrib/multi ./...`, and stderr does not contain `realpath`.
   - `retry_once`: text call 1 prints `signal SIGSEGV` on stderr and exits `2`, text call 2 exits `0`. Exit `0`. The module has exactly 2 text calls and 0 JSON calls, and the stub `go` log has `clean -cache`.
   - `retry_limit`: each text and JSON call of module 1 prints `signal SIGSEGV` and exits `2`, and module 2 passes. Exactly 3 text calls and exactly 3 JSON calls for module 1, then 1 text call for module 2. Exit `1`, with `::error::./contrib/a: scan error`.
   - `accepted`: text exits `3`, JSON has called `GO-2026-0002` in 3 `finding` messages (3 call paths), and the list accepts `./contrib/a GO-2026-0002 reason-a`. Exit `0`. Exactly 1 line `::warning::accepted finding GO-2026-0002 in ./contrib/a: reason-a`. Stdout has `1 accepted findings`. No fixed-version warning.
   - `accepted_with_fix`: same as `accepted`, but the findings have `fixed_version` `v1.2.3`. Exit `0`. The accepted warning, plus exactly 1 line that contains `now has a fixed version (v1.2.3)`.
   - `accepted_other_module_only`: the list has `./contrib/a GO-2026-0002 r`, and the finding is in `./contrib/ab`. Exit `1`, with `not accepted: GO-2026-0002` for `./contrib/ab`, and a stale warning for the entry.
   - `accepted_prefix_id`: the list has `./contrib/a GO-2026-431 r`, and the finding is `GO-2026-4316`. Exit `1`.
   - `accepted_parent_module_only`: the list has `./contrib/a GO-2026-0002 r`, and the finding is in `./contrib/a/otelc`. Exit `1`.
   - `accepted_and_unaccepted`: called `GO-2026-0002` (accepted) and `GO-2026-0003` (not accepted). Exit `1`. The error line names `GO-2026-0003` and does not name `GO-2026-0002`.
   - `module_level_only`: text exits `3`, and JSON has only a finding without `trace[0].function`. Exit `1`, with `text scan failed, but the JSON scan has no called vulnerability`.
   - `no_contrib_modules`: `go.work` has only `.`. Exit `1`, with `no ./contrib/ modules found in go.work`, and an empty call log.
   - `malformed_list_two_fields` and `malformed_list_bad_id`: a line `./contrib/a GO-2026-0002`, and a line `./contrib/a GO-26-1 r`. Exit `1`, an `::error::` line with the line number, and an empty call log.
   - `stale_entry`: the list accepts an ID that does not occur, and all modules pass. Exit `0`, with exactly 1 `::warning::stale accepted entry` line.
   - `missing_list`: no list file, and module 1 has a called ID. Exit `1`.
9. **Run the tests with bash 3.2** → `/bin/bash --version`, then `PATH="/bin:$PATH" go test -count=1 -run TestGovulncheckContribs ./scripts/actiontest/` → expect `3.2.57` and `ok`. If `/bin/bash` is not 3.2, the grep check of step 5 is the only check, and the PR description says so.
   Proves: the script works with the default macOS bash.
10. **Prove that the tests catch the original defect** → `jj new`, replace the script with the `main` version (`jj restore --from 977f164 .github/workflows/apps/govulncheck-contribs-v2.sh`), and run `go test -count=1 -run TestGovulncheckContribs ./scripts/actiontest/` → expect `FAIL` in at least `early_failure`, `no_root_go_two_subdirs` and `accepted`. Then `jj abandon @` and `jj diff --from @- --summary` → expect no change to the script.
    Proves: the tests fail on the masking defect and on the path defect, and the check leaves no trace.
11. **Format and vet the test** → `gofmt -l scripts/actiontest/` and `go vet ./scripts/actiontest/` → expect no output from both. Commit the tests in their own commit.
    Proves: the test file compiles and has the repository format.

### Prove the behavior on real trees

12. **Run the new script on the pre-bump tree `977f164`** → `go install golang.org/x/vuln/cmd/govulncheck@latest`. Extract `git archive 977f164` into a temporary directory, and copy the new accepted list into it. In that directory, run `bash <branch>/.github/workflows/apps/govulncheck-contribs-v2.sh > run-977f164.log 2>&1; echo $?` (10 to 20 minutes) → expect exit `1`, `grep -c '^Checking ' run-977f164.log` = `122`, `16 of 122 contrib modules failed`, 16 `::error::` lines with `not accepted: GO-2026-7051`, 0 `scan error`, 0 `no package patterns provided`, 2 accepted warnings for the chi v1 modules, and 0 fixed-version warnings.
    Proves: real findings now fail the script, and the 5 modules that were skipped are now scanned.
13. **Run the new script on the branch tree (#6134 plus this work)** → from the repository root, `bash .github/workflows/apps/govulncheck-contribs-v2.sh > run-branch.log 2>&1; echo $?` → expect exit `0`, 122 `Checking` lines, `Scanned 122 contrib modules, 2 accepted findings`, 2 accepted warnings, 0 stale warnings, and 0 fixed-version warnings.
    Proves: the gate passes on the bumped tree with only the approved exception.

### Push and check CI on the #6134 base

14. **Push the commits** → `jj bookmark set romain.marcadier/fix-contrib-vuln-scan -r @-` and `jj git push --bookmark romain.marcadier/fix-contrib-vuln-scan`, then `gh pr view 6133 --json files --jq '.files[].path'` → expect exactly `_docs/design.md`, `_docs/plan.md`, `.github/workflows/apps/govulncheck-contribs-v2.sh`, `.github/workflows/apps/govulncheck-contribs-accepted.txt`, `.github/workflows/govulncheck.yml` and `scripts/actiontest/govulncheck_contribs_test.go`.
    Proves: the PR scope matches the design.
15. **Collect the CI result in one blocking call** → find the run IDs with `gh run list --branch romain.marcadier/fix-contrib-vuln-scan --workflow govulncheck.yml -L 1 --json databaseId` and the same command with `--workflow static-checks.yml`. Wait in one foreground call: `gh run watch <govulncheck run id> --exit-status && gh run watch <static checks run id> --exit-status`. Reason: the change is under `.github/workflows/apps/**`, which starts the full CI, and `gh pr checks --watch` would also wait for the integration matrix (about 3 hours, `.github/workflows/all-green.yml:23-24`). Then read the `govulncheck-tests` job log with `gh run view <run-id> --job <job-id> --log` → expect `govulncheck-tests` and `check-github-actions` to pass. In the log, expect 122 `Checking ./contrib/` lines, 2 lines with `accepted finding GO-2026-4316`, and no `no package patterns provided`. Record the duration of the sandboxed step from `gh run view <run-id> --json jobs` next to the 11.6-minute baseline. A failed check that comes from a #6134 commit is not fixed here: report it to the Delivery Lead as follow-up work.
    Proves: the tests ran in CI (they fail when tools are missing under `GITHUB_ACTIONS`), and the gate passes in CI on the bumped base.

### Remove the design and plan files

16. **Remove `_docs/design.md` and `_docs/plan.md`** → make 1 commit that deletes both, push it, then `gh pr view 6133 --json files --jq '.files[].path'` → expect the 4 change files of step 14 and no `_docs/` path.
    Proves: the final PR has only the change.

### Ask for review and land after DataDog/dd-trace-go#6134

17. **Prepare the PR for code owners after the squad Reviewer reports READY for the current head** → update the PR description with `gh pr edit 6133 --body-file <file>`: why before what, the merge precondition, and the accepted chi v1 exception with its reason. Then `gh pr ready 6133` and `gh pr edit 6133 --add-reviewer DataDog/apm-go` → expect `gh pr view 6133 --json isDraft,reviewRequests` to show `false` and a request for `apm-go`, plus the automatic `dd-trace-go-guild` request from `CODEOWNERS`. Reason for this point in time: code owners get a request only when the PR is not a draft, and they review a head that the squad already reviewed.
    Proves: the exception gets the reviewers that the design approval condition names.
18. **When #6134 is merged, move the PR back to `main`. This step can come before step 17** → `gh pr view 6134 --json state,mergedAt` gives `MERGED`. Then merge `origin/main` into the branch with a merge commit (the `jj-pr-update` flow), push, and run `gh pr edit 6133 --base main` if GitHub did not already change the base → expect `gh pr view 6133 --json baseRefName,files` to show base `main` and no `go.mod`, `go.sum` or `go.work.sum` path, and `git show origin/main:go.mod | grep 'golang.org/x/net '` to show `v0.64.0` or later.
    Proves: the design merge precondition (the bump is on `main`) holds.
19. **Collect CI on base `main` and hand off the merge** → the same single foreground wait and log checks as step 15, for the new head → expect `govulncheck-tests` to pass, with 122 `Checking ./contrib/` lines and 2 accepted warnings. Then report to the Delivery Lead: the head changed, so the Reviewer readiness report must name the new head, and Romain merges after the `apm-go` and `dd-trace-go-guild` approvals.
    Proves: the gate passes on `main` plus this change, which is what the merge queue runs.

## Safe stop and recovery

- **A step fails before a push.** Stop. Local `jj` changes stay unpushed, and the PR stays as it was. `jj abandon` removes a broken change. Nothing on GitHub changes.
- **Step 2 shows more paths than `_docs/design.md`.** The merge took the wrong revisions. Run `jj abandon @` and do step 2 again with the bookmarks from `jj bookmark list --all`.
- **The #6134 head changes before it merges.** Do step 2 again with the new head, push, and do steps 13 and 15 again.
- **#6134 closes without a merge.** Wait until a root `golang.org/x/net` v0.64.0 or later is on `main`, from another PR. Then merge `origin/main`. Run `jj restore --from main@origin` on each `go.mod`, `go.sum` and `go.work.sum` path that `jj diff --from main@origin --summary` still shows. Change the base to `main`, and do steps 13 and 19. Until then, the PR stays open and the base stays as it is.
- **Step 12, 13, 15 or 19 shows a finding that is not in the data above** (a new database entry, or a Linux build difference). Do not add an accepted entry. If a fixed version exists, report the module and the ID to the Delivery Lead as a dependency fix for a separate PR, and this PR waits. If no fixed version exists, an accepted entry needs Romain's approval first.
- **Step 12 does not give 16 failures, but each extra or missing failure has a called ID in its text output.** The database changed, not the script. Record the IDs in the work log and continue. If a failure has no called ID, stop: the script contract is broken. Go back to step 5.
- **Step 10 leaves the old script in the working copy.** Run `jj abandon @` again, and check that `jj diff --from @- --summary` is empty.
- **The base change in step 4 or 18 names a wrong branch.** Run `gh pr edit 6133 --base <correct branch>`. This changes no commits.
- **After the merge, the merge queue stops on a new contrib finding.** First action: a dependency-bump PR for the module. The queue option `allow_skip_checks` with a reason (`repository.datadog.yml:8-9`) is for that bump PR only, and it needs Romain's approval.
