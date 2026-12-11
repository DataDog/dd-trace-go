# Plan: make the blocking contrib govulncheck script fail when any contrib module fails

## Execution brief

- **Outcome:** DataDog/dd-trace-go#6133 changes only `.github/workflows/apps/govulncheck-contribs-v2.sh`, as the approved design describes (sha256 `b672a8c549cef9a5f33a20b8c716251e46aa63a1f9200920a3c82cbca9cddb44`). The PR stays on base `main`.
- **First action:** step 1, update the PR branch with a merge of `origin/main` (5 minutes).
- **Riskiest step:** step 6, the local run on the tree before the bump (`977f164`). It is the only check that proves that real failures now exit `1`, because `main` has no failing scanned module.
- **Effort:** about 1.5 hours for the Implementer. Steps 1 and 2 take 10 minutes, steps 3 and 4 take 30 minutes, steps 5 to 8 take 45 minutes (mostly scan time), and steps 9 to 11 take 10 minutes. Steps 12 and 13 run later, in separate dispatches from the Delivery Lead.
- **Who runs which steps:** the Implementer runs steps 1 to 11 in one run. The Implementer does not wait for CI and does not leave draft. The Delivery Lead dispatches step 12 (the CI check in the `### PR readiness` audit) and step 13 (`### Leave draft`).
- **Design success criteria and their checks:**
  - Shell lint: step 3.
  - Early failure with a passing last module, the 5 previously broken modules, and the exact skip: step 6.
  - Empty list: step 8.
  - The bumped tree passes: step 7.
  - CI run: step 12.

## Starting conditions

- Verified: the managed checkout is a plain Git repository (`jj workspace root` fails), so all version-control commands in this plan are Git commands. Source: Implementer feasibility check on 2026-12-11.
- Verified: in this checkout, `git config --get commit.gpgsign` gives `true`, and the commits on the PR head are signed (`gh api .../commits/bbebd18`: `verified=true`). The merge gate requires signed commits (`repository.datadog.yml:13-14`).
- Verified: the merged `main` commit `92e42c0` shows `%G?` = `E` locally, because its signer's public key is not in the local keyring. GitHub verifies it as signed. Source: Implementer feasibility check on 2026-12-11.
- Verified: `git log --first-parent <pushed head>..HEAD` lists only the commits made on the branch after the pushed head, including the merge commit, and leaves out the commits that the merge brings in from `main`. Source: a probe in a scratch repository on 2026-12-11 (a plain range listed the `main` commit, and the `--first-parent` range did not).
- Verified: DataDog/dd-trace-go#6133 is a draft with base `main` and head `romain.marcadier/fix-contrib-vuln-scan` at `bbebd18`. It changes `_docs/design.md` and `_docs/plan.md`. Its merge base is `977f164`, and it is 1 commit behind `main`. Source: `gh pr view 6133` and `gh api .../compare` on 2026-12-11.
- Verified: [DataDog/dd-trace-go#6134](https://github.com/DataDog/dd-trace-go/pull/6134) merged on 2026-12-11 16:05 UTC as `main` commit `92e42c0`. The root `go.mod` on `main` has `golang.org/x/net v0.64.0`.
- Verified: the tree of `92e42c0` is the same as the tree of the #6134 head `710314f` (both `b241fd3`). My local scan of that tree with `govulncheck -C <dir> ./...` gives 120 passing modules and 2 failing modules, both chi v1 with `GO-2026-4316`. Tool: govulncheck v1.11.0, go1.27.5, darwin/arm64.
- Verified: the same scan of `977f164` gives 18 failures: 16 with `GO-2026-7051` and the 2 chi v1 modules. The first failing module in `go.work` order is the 3rd one (`./contrib/aerospike/aerospike-client-go.v7`). The last module (`./contrib/valyala/fasthttp/otelc`) passes, also with the old `.` pattern. With `./...`, these 7 modules pass: `./contrib/aws/aws-sdk-go`, `./contrib/aws/aws-sdk-go-v2`, `./contrib/go.mongodb.org/mongo-driver`, `./contrib/go.mongodb.org/mongo-driver.v2`, `./contrib/k8s.io/client-go`, `./contrib/go-chi/chi.v5` and `./contrib/go-chi/chi.v5/otelc`.
- Verified: a process substitution `< <(...)` hides a failure of the list producer. Under `/bin/bash` 3.2 with `set -euo pipefail`, a producer that exits `7` after 1 line still gives a 1-module list and exit `0` (Implementer probe). Step 3 therefore uses a command substitution in an `if` condition.
- Verified: a prototype of the step 3 content (40 lines, outside the repository) passes `shellcheck -x --severity=info` and runs with `/bin/bash` 3.2.57. With a stub `govulncheck`, these results occur. An early failure exits `1` with `1 of 3 contrib modules failed`. Only the 2 exact chi v1 paths are skipped (`chi.v5` is scanned). An empty `go.work`, a missing `go.work`, and an `awk` that prints a line and then exits `7` each exit `1` with the `::error::` line, before any scan. A passing run prints `govulncheck passed for 1 contrib modules (0 skipped)`.
- Verified: on this machine, `~/go/bin/govulncheck` is v1.1.3. That version fails on `contrib/go-chi/chi` with an internal error, so step 5 installs the latest version in its own directory.
- Verified: the CI log of the `govulncheck-tests` job shows the installed scanner as `go: downloading golang.org/x/vuln v1.11.0` (job 150010285143).
- Verified: Code Scanning alert 2432 for `contrib/go-chi/chi` is open, and alert 2600 for `contrib/go-chi/chi/otelc` is dismissed. So the script comment says that the SARIF job still scans these modules. It does not say that both have open alerts.
- Assumed: the Implementer works on this macOS machine, with `/bin/bash` 3.2 and `shellcheck` 0.12.0. If not, record the `bash --version` and `shellcheck --version` that were used.
- Unknown: whether the vulnerability database gets new entries before steps 6, 7 and 12. Read-only check: the outputs of those steps. See "Safe stop and recovery".

## Steps

### Update the branch

1. **Start from the pushed PR head and merge `origin/main` with a merge commit** → `git status --porcelain` (expect no output), `git fetch origin`, `git switch -c <new local branch> origin/romain.marcadier/fix-contrib-vuln-scan`, then `git merge --no-ff origin/main -m "Merge branch 'main' into romain.marcadier/fix-contrib-vuln-scan"`. If Git prints `Already up to date.`, `main` is already in the branch, and no merge commit is necessary. Then run `git diff --name-only origin/main HEAD` → expect exactly 2 paths: `_docs/design.md` and `_docs/plan.md`.
   Proves: the branch is `main` plus the 2 documents, and no pushed commit was rewritten.
2. **Check that the approved documents are in place** → `shasum -a 256 _docs/design.md _docs/plan.md`. If the plan hash is not the approved one, copy the approved file to `_docs/plan.md`, then run `git add _docs/plan.md` and `git commit -m "docs: update the implementation plan"`, and run the hash again → expect `b672a8c5…` for the design, and the sha256 that the plan approval names for the plan.
   Proves: the PR holds the approved documents.

### Change the script

3. **Rewrite `.github/workflows/apps/govulncheck-contribs-v2.sh`** with this content, in this order:
   - `set -euo pipefail` after the shebang.
   - `SCRIPT_DIR` and `source "${SCRIPT_DIR}/go-retry.sh"`, kept as they are.
   - The module list, read in one command substitution in an `if` condition: `if ! module_list=$(grep -E '^\s+\./contrib/' go.work | awk '{print $1}') || [[ -z $module_list ]]; then`. In that branch, print `::error::no ./contrib/ modules found in go.work` and `exit 1`. A comment says why: with `pipefail`, a failed `grep` or `awk` stops the script, and a process substitution would give a short list instead.
   - Then `modules=()` and `while IFS= read -r dir; do modules+=("$dir"); done <<<"$module_list"`. The here-string runs the loop in the main shell.
   - The loop: `failed=()`, `scanned=0`, and `for dir in "${modules[@]}"`.
   - In the loop, first a `case "$dir" in ./contrib/go-chi/chi | ./contrib/go-chi/chi/otelc)`. Its comment says: `GO-2026-4316` has no fixed version for `github.com/go-chi/chi` v1, and the non-blocking Code Scanning SARIF job still scans these modules. The branch prints `::warning::skipping $dir: GO-2026-4316 has no fixed version for github.com/go-chi/chi v1` and runs `continue`.
   - Then in the loop: `echo "Checking $dir"`, `scanned=$((scanned + 1))`, and `if ! retry_on_corruption govulncheck -C "$dir" ./...; then failed+=("$dir"); fi`. Do not use `((scanned++))`: with `set -e`, it stops the script when the old value is `0`.
   - After the loop, if `${#failed[@]}` is greater than `0`: print one `::error::govulncheck failed for $dir` line for each failed module, then `<failed> of <scanned> contrib modules failed`, and `exit 1`.
   - Else: set `skipped=$((${#modules[@]} - scanned))` and print `govulncheck passed for <scanned> contrib modules (<skipped> skipped)`.

   Check → `shellcheck -x --severity=info .github/workflows/apps/govulncheck-contribs-v2.sh` from the repository root, then `grep -nE 'mapfile|readarray|declare -A|local -A|realpath|(^|[^a-z])ls |[|] *while |< <\(' .github/workflows/apps/govulncheck-contribs-v2.sh` → expect no output from both commands, and exit `0` from the first one.
   Proves: the shell lint criterion, no pipeline loop, no process substitution, no `ls` or `realpath`, and no bash 4 feature.
4. **Commit the script** → `git add .github/workflows/apps/govulncheck-contribs-v2.sh`, `git commit -m "ci(govulncheck): fail contrib scan on any module failure"`, then `git diff --name-only origin/main HEAD` → expect 3 paths: the 2 documents and the script.
   Proves: the code change is 1 file.

### Check the script on real trees

5. **Install the latest govulncheck in its own directory** → `GOBIN=<tmp>/bin go install golang.org/x/vuln/cmd/govulncheck@latest`, `export PATH=<tmp>/bin:$PATH`, `govulncheck -version` → expect a `Scanner: govulncheck@v1.11.0` line, or a later version. Write the exact `Go:` and `Scanner:` lines in the verification results.
   Proves: the local runs use a known scanner, not v1.1.3 from `~/go/bin`.
6. **Run the new and the old script on the pre-bump tree** → `git archive 977f164 | tar -x -C <tmp>/old`. Then, in `<tmp>/old`, run `/bin/bash <repo>/.github/workflows/apps/govulncheck-contribs-v2.sh > <tmp>/run-new.log 2>&1; echo $?`. Then, in the same directory, run the old script: `/bin/bash .github/workflows/apps/govulncheck-contribs-v2.sh > <tmp>/run-old.log 2>&1; echo $?`. Each run takes 10 to 20 minutes → expect these results:
   - The new script exits `1`.
   - `grep -c '^Checking ' <tmp>/run-new.log` gives `120`.
   - `grep -c '^::warning::skipping ./contrib/go-chi/chi' <tmp>/run-new.log` gives `2`.
   - The log has `16 of 120 contrib modules failed`.
   - `grep -oE 'Vulnerability #[0-9]+: GO-[0-9]+-[0-9]+' <tmp>/run-new.log | sort | uniq -c` gives only `16 Vulnerability #1: GO-2026-7051`.
   - `grep -cE 'no package patterns provided|realpath' <tmp>/run-new.log` gives `0`.
   - The log has `Checking` lines for the 7 modules in the starting conditions.
   - The old script exits `0`.

   Proves: an early failure with a passing last module now exits `1` (and did not before), the 5 broken modules are scanned, and the skip matches only the 2 exact chi v1 paths.
7. **Run the new script on `main` plus this change** → from the repository root, `/bin/bash .github/workflows/apps/govulncheck-contribs-v2.sh > <tmp>/run-main.log 2>&1; echo $?` → expect exit `0`, 120 `Checking` lines, 2 skip warnings, and `govulncheck passed for 120 contrib modules (2 skipped)`.
   Proves: the gate passes on the bumped tree with only the chi v1 skip.
8. **Run the new script with an empty list and with no list** → `mkdir <tmp>/empty`, write a `go.work` that has only `go 1.26.0` and `use .`, then in that directory run `/bin/bash <repo>/.github/workflows/apps/govulncheck-contribs-v2.sh; echo $?`. Then `mkdir <tmp>/none` and run the same command in that directory, which has no `go.work` → expect `::error::no ./contrib/ modules found in go.work` and `1` from both runs, with no `Checking` line.
   Proves: a gate that finds no module, or cannot read the list, does not pass.

### Remove the design and plan files

9. **Remove `_docs/design.md` and `_docs/plan.md`** → `git rm _docs/design.md _docs/plan.md`, `git commit -m "docs: remove working documents"`, then `git diff --name-only origin/main HEAD` → expect exactly 1 path: `.github/workflows/apps/govulncheck-contribs-v2.sh`.
   Proves: the final PR contains only the script.

### Push and hand off

10. **Check the signatures of the new commits only, and push without force** → `git log --first-parent --format='%h %G? %s' origin/romain.marcadier/fix-contrib-vuln-scan..HEAD` (expect only the commits made in this run, including the merge commit of step 1, each with `G` or `U`; the `main` commits that the merge brings in are not listed and are not checked here), then `git push origin HEAD:romain.marcadier/fix-contrib-vuln-scan`, then `gh pr view 6133 --json baseRefName,headRefOid,files,isDraft` → expect a fast-forward push, base `main`, `headRefOid` equal to `git rev-parse HEAD`, only the script in `files`, and `isDraft` `true`.
    Proves: the PR has the final scope on base `main`, with signed commits and no rewritten history.
11. **Hand off to the Delivery Lead in one comment** → post `Local checks pass; CI running: <PR link>`, followed by the head SHA, the `Go:` and `Scanner:` lines of step 5, and the exit codes and counts of steps 6 to 8 → expect one comment that holds each of these values. Do not wait for CI, and do not leave draft in this run.
    Proves: the local verification results are recorded with the scanner version.

### Steps that the Delivery Lead dispatches

12. **Check CI in the `### PR readiness` audit** (Reviewer) → `gh run list -R DataDog/dd-trace-go --workflow govulncheck.yml --commit <head-sha> --json databaseId,status,conclusion --jq '.[0] // empty'`. If the run is not `completed`, the Delivery Lead sets a readiness wakeup and the audit runs again later; nobody polls. When it is `completed`, run `gh run view <databaseId> -R DataDog/dd-trace-go --log` → expect these results:
    - `conclusion` is `success`.
    - The `govulncheck-tests` log has 120 `Checking ./contrib/` lines, 2 `skipping ./contrib/go-chi/chi` lines, and `govulncheck passed for 120 contrib modules (2 skipped)`.
    - Record the scanner version from the `go: downloading golang.org/x/vuln` line. If the log has no such line, record "installed `@latest`" and the run start time.

    Reason for `--commit`: without it, the audit can read a run of an older head.
    Proves: the CI criterion on base `main`.
13. **`### Leave draft`** (Implementer, in a separate Delivery Lead dispatch, after the Reviewer reports `Readiness: READY` with `Draft docs: draft yes` for the current head) → `gh pr ready 6133`, then `gh pr edit 6133 --add-reviewer DataDog/apm-go`, then `gh pr view 6133 --json isDraft,reviewRequests` → expect `isDraft` `false`, and review requests for `apm-go` and for `dd-trace-go-guild` (from `CODEOWNERS`).
    Proves: the owners of `/contrib/` review the chi v1 skip, as the design asks. Code owners get a request only when the PR is not a draft.

## Safe stop and recovery

- **A step fails before step 10.** Nothing is on GitHub yet. Fix the change, or reset the local branch with `git reset --hard origin/romain.marcadier/fix-contrib-vuln-scan`, and do the steps again. No pushed commit changes.
- **Step 1 shows more than the 2 documents.** The merge used the wrong commits. Run `git reset --hard origin/romain.marcadier/fix-contrib-vuln-scan`, run `git fetch origin`, and do step 1 again.
- **The merge in step 1 has a conflict.** Only the 2 documents and files from `main` can be in it. Keep the version from `main` for each file that is not in `_docs/`, then run `git commit`.
- **`shellcheck` reports a finding in step 3.** Fix the line and run step 3 again. Do not add a `# shellcheck disable` comment.
- **Step 6 gives other counts, but each failed module has a `Vulnerability #` line in its output.** The database changed, not the script. Record the module IDs and continue.
- **A module fails in step 6 with no `Vulnerability #` line.** This is a scan error. Stop, and report the module and its output to the Delivery Lead.
- **Step 7 or step 12 shows a failed module on `main`.** Do not add a skip. Report the module and the ID to the Delivery Lead as a dependency fix for a separate PR. This PR waits until that fix is on `main`. Then do step 1 again with the new `main`, and do steps 7, 10, 11 and 12 again.
- **A new commit in the step 10 list shows a status other than `G` or `U`.** Do not push. Check that `git config --get commit.gpgsign` gives `true` and that signing works under the commit-signature rule of the Implementer instructions. Save a copy of the script outside the repository, run `git reset --hard origin/romain.marcadier/fix-contrib-vuln-scan`, and do steps 1, 2, 4, 9 and 10 again with that copy. The results of steps 5 to 8 stay valid, because the script content is the same. Only local commits that are not pushed change.
- **The push in step 10 is rejected** because the remote branch moved. Do not force. Run `git fetch origin`, check the new remote commits, merge them with `git merge origin/romain.marcadier/fix-contrib-vuln-scan`, and do steps 9 and 10 again.
- **`main` moves and GitHub reports a conflict.** Do step 1 again with a new merge commit, then do steps 10 to 12 again for the new head.
- **The CI run is cancelled** (a new push starts a new run in the same concurrency group, `.github/workflows/govulncheck.yml:40-42`). Do step 12 again with the newest head SHA.
