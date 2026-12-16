# Plan: make the CI shellcheck step lint every shell script under `scripts/` and `.github/`

## Execution brief

- **Goal:** apply the approved design (`_docs/design.md`, sha256 `36eedf5a1adcc47c4b0fc11e890b4e8baff339e0f8043603f746a59915781747`) on draft PR [DataDog/dd-trace-go#6170](https://github.com/DataDog/dd-trace-go/pull/6170), and prove each of its success criteria.
- **Files that change (5):** `.github/workflows/static-checks.yml`, `.github/ci-components.yml`, `scripts/shellcheck.sh`, the new `scripts/ciselect/shellcheck_paths_test.go`, and the new `scripts/actiontest/shellcheck_test.go`. A separate first commit deletes `_docs/design.md` and `_docs/plan.md`.
- **New ShellCheck findings are fixed in this PR.** After the design approval, the repository owner asked (2026-12-16) that this PR fixes each new finding of the check. So a finding in a covered script, found locally on the current `main` or in a CI run, is fixed with the procedure "Fix a new ShellCheck finding" below, in a separate commit. This replaces the design exclusion "No change to the 30 scripts" for the scripts that have a finding. Today the 30 scripts have 0 findings, so the expected PR has only the 5 files. In this plan, "the PR files" means the 5 files plus each script that this procedure fixed.
- **Contracts:** the approved design has the contracts of the 3 new or changed items: `TestShellcheckPathsEnableStaticLint` (under "Gates: each selected path runs `lint`"), `scripts/shellcheck.sh` and `TestShellcheckScript` (under "Local lint"). This plan does not repeat them. All design choices are closed, and the merge-queue exception is approved with the design.
- **Order:**
  1. Delete the 2 documents first, because a tracked `_docs/` file fails a `scripts/ciselect` test.
  2. Change the CI step, because the gate test reads its roots from the step.
  3. Change the component table and add the gate test.
  4. Change local lint and add its test.
  5. Run the local proofs and make 1 implementation commit.
  6. Push with a temporary canary commit on top. Then remove only the canary commit and push again.
- **Sessions:** the work has 3 sessions, because a session can have at most one blocking CI wait, and no command may keep running after a session ends.
  1. Session 1 (steps 1 to 22): build the change, prove it locally, push it with the canary commit, wait one time for the canary result, and hand off.
  2. Session 2 (steps 23 to 26): remove the canary commit, push the final head, update the PR description, wait one time for the final Static Checks result, and hand off. The PR readiness review then collects the result of the other checks, with the rules of "Red checks" in "Safe stop and recovery".
  3. Session 3 (steps 27 and 28): after the merge, read the merge-queue run. It has no wait.
  A hand-off is a report to the person who coordinates this work. It gives the state, the evidence, the run links and the next step. That person schedules the next session. No session waits for a result in the background.
- **Time:** about 2 to 3 hours of local work. Each CI wait has a limit of 20 minutes. Static Checks runs of a PR with all gates on took 2 to 6 minutes (5 runs of [DataDog/dd-trace-go#6133](https://github.com/DataDog/dd-trace-go/pull/6133), 2026-12-11 to 2026-12-14). The plan needs 2 signed pushes, so the repository owner must be at the keyboard for each GPG prompt.
- **Riskiest step:** step 21 (session 1), the canary run. It is the only proof that the action reads the new YAML values. If an earlier step of the `lint` job fails, the `shellcheck` step does not run, and that run proves nothing.
- **Shell rules:** run each command block in `bash` with `set -o pipefail`, so an earlier failure in a pipe is not hidden (repository `AGENTS.md:9`).
- **Scratch files:** `<scratch>` is a directory outside the repository checkout, for example `../shellcheck-scratch`. Put all downloaded tools and temporary files there.

## Starting conditions

- Verified: PR #6170 is open, a draft, based on `main`, and not from a fork (`gh pr view 6170 --json isDraft,isCrossRepository,baseRefName` on 2026-12-16: `true`, `false`, `main`). Its head `d1f8efa` changes only `_docs/design.md`.
- Verified: `.github/ci-components.yml` does not name `_docs` (`grep -n _docs` exits 1). So a tracked `_docs/` file fails `TestEveryTopLevelEntryIsNamed` (`scripts/ciselect/coverage_test.go:73`), which `go test ./scripts/ciselect/` runs locally and in the CI jobs `check-github-actions` and `copyright`. Step 1 deletes the 2 documents for this reason.
- Verified: the files that this plan reads or changes (`.github/workflows/static-checks.yml`, `.github/ci-components.yml`, `scripts/shellcheck.sh`, `scripts/lint.sh`, `Makefile`, `scripts/ciselect/`, `scripts/actiontest/`) are the same on the PR base `0cc2be1eb`, on `4a354a74d` (the design baseline) and on `main` at `69241af1b` (GitHub compare on 2026-12-16).
- Verified: 30 tracked `.sh` files are under `scripts/` and `.github/`, and none of them is a symbolic link (`git ls-files -s` at `69241af1b`). Steps 4, 5, 14, 15 and 19 use the count `<N>` from `git ls-files` at run time, so a covered script that `main` adds after 2026-12-16 does not break them.
- Verified: ShellCheck 0.12.0 and 0.11.0 on the 30 files: `--external-sources --severity=warning` exits 0 with no output; `-f diff` exits 1 with 0 bytes of output and `none were auto-fixable` on standard error, because the 2 info notes have no fix (local run on 2026-12-16).
- Verified: the dd-octo-sts policy of the step gives `pull_requests: write` and `checks: write` (`.github/chainguard/self.static-checks-shellcheck.sts.yaml`), so reviewdog can post review comments on a same-repository PR.
- Verified: Docker works on the local machine, and `koalaman/shellcheck:stable` is ShellCheck 0.12.0. With `--volume "$(pwd):/mnt"` and relative paths, it checks `scripts/test.sh` with exit 0, and it exits 2 for a missing file (local run on 2026-12-16).
- Verified: the local machine is darwin/arm64 (`go version`). ShellCheck 0.12.0 is at `/opt/homebrew/bin/shellcheck`. The ShellCheck 0.11.0 archive downloads with `curl`, reviewdog `v0.21.3` installs with `go install`, and `timeout` is on `PATH` (local runs on 2026-12-16). On another platform, step 2 uses the ShellCheck archive name for that platform.
- Verified: `make lint/action` runs `actionlint` from `_tools/go.mod` (v1.7.12), and `make lint/shell` runs `scripts/lint.sh --shell` (`Makefile:70-80`). `actionlint` v1.7.12 passes on `main` and on `main` with the new step of the design (local run on 2026-12-16).
- Verified: `devflow/mergegate` stays `IN_PROGRESS` on PR #6170 (`gh pr checks 6170` on 2026-12-16). So `gh pr checks --watch` does not end by itself when all other checks pass. Steps 21 and 25 give it a time limit and a stop condition.
- Verified: a merge-queue commit has a different SHA from the commit that lands on `main`, and its message has a JSON part with `pullRequestNumber` and `headSha`. Example: queue run 49786180060 tested `104bc88` with `"pullRequestNumber":"6091"`, and `main` got `0cc2be1eb` for that PR (`gh api repos/DataDog/dd-trace-go/commits/104bc88`, 2026-12-16). Step 28 uses this JSON part.
- Verified: `gh pr checks 6170 --required` lists 6 required checks on 2026-12-16: `PR Unit and Integration Tests / test-contrib`, `PR Unit and Integration Tests / test-core`, `Orchestrion Integration Tests`, `all-jobs-are-green`, `check-title` and `devflow/mergegate`. `all-jobs-are-green` fails when any other check run fails, except the names in its ignore list: `devflow/merge`, `devflow/mergegate`, `label_issues`, `check-title`, `dd-gitlab/.*`, `DDCI Status` and `errtrack-audit` (`.github/workflows/all-green.yml:34-41`). So each red check that is not on this ignore list also blocks the merge.
- Assumed: the repository owner is at the keyboard when a commit must be signed. If this is false, follow "Safe stop and recovery".
- Assumed: the request that starts session 1, from the person who coordinates this work, explicitly asks to remove `_docs/design.md` and `_docs/plan.md`, and says that both approved documents are stored outside the repository. Check: read that request before step 1. If it does not ask for the removal, do not start step 1: hand off and ask for the removal request, because the documents must stay on the branch until that request.
- Unknown: the time of `make tools-install` on a cold machine. Read-only check: none before the run; step 2 records it. No step depends on the value.
- Unknown: whether [DataDog/dd-trace-go#6107](https://github.com/DataDog/dd-trace-go/pull/6107) merges first. Read-only check: `gh pr view 6107 --repo DataDog/dd-trace-go --json state --jq .state`. If it is `MERGED`, merge `main` into the branch before step 20, and expect `version: 0.12.0` instead of `version: 0.11.0` in the CI logs. The 2 changes edit different lines of the step.

## Steps

### Fix a new ShellCheck finding (used by steps 5, 21 and 25)

A new finding is a ShellCheck warning or error, or a fix from `shellcheck -f diff`, in a covered script (a `.sh` file under `scripts/` or `.github/`). Step 5 finds it locally. Steps 21 and 25 find it in CI, as a `shellcheck` review comment or as a `lint` job annotation on a `.sh` path. The 3 `SC2034` warnings of the canary files in step 21 are expected, and are not new findings. A comment on a canary path in step 25 is a kept canary thread, and is not a new finding either. A finding is never a reason to stop the plan or to call it out of scope.

- Get the details: `shellcheck --external-sources --severity=warning <file>` and `shellcheck -f diff <file>` with both binaries of step 2.
- Change the script so that the finding goes away and the behavior stays the same, for example quote a variable or add `|| exit 1` after a `cd`. For a fix from `-f diff`, write the diff to a file first, because ShellCheck exits 1 when it prints a valid diff, so a pipe to `patch` fails under `pipefail`. Run the block below from the repository root → expect `diff exit 1` and `patch exit 0`, then read the changed lines. `diff exit 1` with an empty file means that the finding has no automatic fix: change the script by hand. `diff exit 0` means that the file has no finding. A `diff exit` of 2 or more is an execution error.

   ```sh
   set -o pipefail
   shellcheck -f diff <file> > <scratch>/fix.diff; st=$?; echo "diff exit $st"
   if [ "$st" -eq 1 ] && [ -s <scratch>/fix.diff ]; then patch -p1 < <scratch>/fix.diff; echo "patch exit $?"; fi
   ```

- Use a `# shellcheck disable=SC<code>` line only for a false positive, on the line before the finding, with a comment that gives the reason. Reason: such a line also hides each future real finding of that code on that line.
- Do not change the 5 files of the brief to hide a finding, for example the roots, the flags, `pattern` or an `exclude` line.
- If the only fix changes the behavior of the script, make the smallest such change, and name it in the hand-off and in the PR description.
- Check: run step 5 again, then `go test ./scripts/actiontest/`, and `make lint/action` if a workflow runs the script → expect a clean step 5, `ok`, and exit 0.
- Commit: put all script fixes in one signed commit with the subject `fix(scripts): fix new shellcheck findings`. Before step 18, it goes between the commits of steps 1 and 18. After step 18, it goes on top of the commit of step 18, under the canary commit if the canary commit is on the branch. For a finding from step 5, do not push yet: step 20 pushes it. For a finding from step 21 or 25, push, and hand off with "the next session reads the run of the new head with the block of step 21", because a session has at most one CI wait.

### Remove the design and plan files

1. **Delete the 2 documents.** The PR branch, only when the request that starts session 1 explicitly asks for the removal (starting conditions) → delete `_docs/design.md` and `_docs/plan.md` in one commit with the subject `chore: remove design and plan documents`; do not push yet; then run `git ls-files _docs` → expect no output, and the commit lists exactly these 2 deleted files. In a jj workspace, the removal commit must be the parent of the working copy, because `git ls-files` reads the index of the Git `HEAD`.
   Proves: no tracked `_docs/` file can fail `TestEveryTopLevelEntryIsNamed` in steps 9, 10, 21 and 25.

### Set up

2. **Check the PR and the tools.** PR #6170 and the local machine → run the block below → expect `isDraft: true`, `isCrossRepository: false`, `version: 0.12.0` and `version: 0.11.0` from the 2 ShellCheck binaries, `0.21.3` from reviewdog, a Docker server version, and exit 0 from `make tools-install` (write down its time).
   Proves: the local checks below use the same ShellCheck and reviewdog versions as the pinned action.

   ```sh
   set -o pipefail
   gh pr view 6170 --repo DataDog/dd-trace-go --json isDraft,isCrossRepository --jq '{isDraft,isCrossRepository}'
   mkdir -p <scratch>/bin
   shellcheck --version | sed -n 2p
   curl -fsSL https://github.com/koalaman/shellcheck/releases/download/v0.11.0/shellcheck-v0.11.0.darwin.aarch64.tar.xz | tar -xJ -C <scratch>
   <scratch>/shellcheck-v0.11.0/shellcheck --version | sed -n 2p
   GOBIN=<scratch>/bin go install github.com/reviewdog/reviewdog/cmd/reviewdog@v0.21.3 && <scratch>/bin/reviewdog -version
   docker info --format '{{.ServerVersion}}'
   time make tools-install
   ```

### Change the CI step

3. **Change the `shellcheck` step.** `.github/workflows/static-checks.yml:407-415` → replace the `with:` block with the "Step configuration" block of the design (the `reporter` expression, `path: |` with `./scripts` and `./.github`, `pattern: "*.sh"`, `shellcheck_flags: --external-sources --severity=warning`, and the 2 comments), then run `make lint/action` → expect exit 0, and `git diff -- .github/workflows/static-checks.yml` shows changes only inside this step.
   Proves: the workflow is valid with the new values.

4. **Check the file list.** The repository root → run the block below → expect no output from `diff`, then `selected <N> of <N> tracked`, where `<N>` is the count of tracked `.sh` files under `scripts/` and `.github/` from `git ls-files`; then 4 counts. Today `<N>` is 30 and the 4 counts are `21`, `5`, `3` and `1`, as the design says. If `main` added a covered script after the design (see "Safe stop and recovery"), `<N>` and the 4 counts are higher, and the empty `diff` output is the proof. Write down `<N>` for steps 5, 14, 15 and 19.
   Proves: design criterion "File list".

   ```sh
   set -o pipefail
   find ./scripts ./.github -not -path '*/.git/*' -type f \( -name '*.sh' \) -print | sed 's|^\./||' | sort > <scratch>/find.txt
   git ls-files -- 'scripts/*.sh' '.github/*.sh' | sort > <scratch>/git.txt
   diff <scratch>/find.txt <scratch>/git.txt
   echo "selected $(wc -l < <scratch>/find.txt | tr -d ' ') of $(wc -l < <scratch>/git.txt | tr -d ' ') tracked"
   for p in scripts/ .github/workflows/apps/ .github/actions/ .github/scripts/; do grep -c "^$p" <scratch>/find.txt; done
   ```

5. **Check the clean baseline.** The `<N>` files of step 4, with no canary file on the branch or in the working copy (the canary files exist only from step 19 to step 23) → run the block below → expect `files <N>`; then, for each of the 2 binaries: `lint exit 0` with no finding, `diff exit 1` (or `diff exit 0` if the 2 info notes are gone), `0` bytes, and `none were auto-fixable` on standard error. A `lint exit 1` or a diff with more than 0 bytes is a new finding: use "Fix a new ShellCheck finding", then run this step again. A `lint exit` or a `diff exit` of 2 or more is an execution error: fix its cause and run this step again.
   Proves: design criterion "Clean baseline", after the fixes of new findings, if any.

   ```sh
   set -o pipefail
   files=(); while IFS= read -r f; do files+=("$f"); done < <scratch>/find.txt
   echo "files ${#files[@]}"
   for sc in shellcheck <scratch>/shellcheck-v0.11.0/shellcheck; do
     "$sc" --external-sources --severity=warning "${files[@]}"; echo "lint exit $?"
     "$sc" -f diff "${files[@]}" > <scratch>/diff.out 2> <scratch>/diff.err; echo "diff exit $?"
     wc -c < <scratch>/diff.out
     cat <scratch>/diff.err
   done
   ```

6. **Check push mode locally.** A scratch git directory with a canary file (`#!/usr/bin/env bash` and `canary_unused=1`) and a clean file (`#!/usr/bin/env bash` and `echo ok`) → run the main-run command of the action (`script.sh:101-115`) with a push event → expect a `::warning file=canary.sh` line and `statuses 1 1` for the canary file, and no output and `statuses 0 0` for the clean file.
   Proves: design criterion "Push mode".

   ```sh
   set -o pipefail
   mkdir -p <scratch>/push && cd <scratch>/push && git init -q .
   printf '#!/usr/bin/env bash\ncanary_unused=1\n' > canary.sh
   printf '#!/usr/bin/env bash\necho ok\n' > clean.sh
   for f in canary.sh clean.sh; do
     ../shellcheck-v0.11.0/shellcheck -f checkstyle --external-sources --severity=warning "$f" \
       | GITHUB_ACTIONS=true GITHUB_EVENT_NAME=push ../bin/reviewdog -f=checkstyle -name=shellcheck \
           -reporter=github-pr-annotations -filter-mode=nofilter -fail-level=warning -fail-on-error=false -level=error
     echo "statuses ${PIPESTATUS[0]} ${PIPESTATUS[1]}"
   done
   cd -
   ```

### Change the component table and add the gate test

7. **Close the 3 gate gaps.** `.github/ci-components.yml:361-376` → in `github-meta`, change `.github/ISSUE_TEMPLATE/**` to `.github/ISSUE_TEMPLATE/*.yml` and `.github/DISCUSSION_TEMPLATE/**` to `.github/DISCUSSION_TEMPLATE/*.yml`; in `system-tests-updater`, set `gates: [ static-actions, static-lint ]` and add to `why:` that `static-lint` runs `shellcheck` on the script → expect `git diff -- .github/ci-components.yml` to change only these 2 components.
   Proves: the table has the design change and nothing else.

8. **Check single paths with `ciselect`.** The 3 paths of the design → run the block below → expect `.github/ISSUE_TEMPLATE/probe.sh: static-actions=true static-lint=true`, `.github/scripts/update_reference.sh: static-actions=true static-lint=true`, and `.github/ISSUE_TEMPLATE/config.yml: static-actions=false static-lint=false`.
   Proves: design criterion "Single-path gates".

   ```sh
   set -o pipefail
   for p in .github/ISSUE_TEMPLATE/probe.sh .github/scripts/update_reference.sh .github/ISSUE_TEMPLATE/config.yml; do
     printf '%s\n' "$p" > <scratch>/changed.txt
     out=$(go run ./scripts/ciselect -changed-files <scratch>/changed.txt -github-output) || echo "ciselect failed for $p"
     echo "$p: $(printf '%s\n' "$out" | grep -E '^static-(actions|lint)=' | tr '\n' ' ')"
   done
   ```

9. **Add the gate test.** New file `scripts/ciselect/shellcheck_paths_test.go` with the copyright header of the other test files, and `TestShellcheckPathsEnableStaticLint` as the design contract defines it (it uses `parseWorkflow`, `trackedFiles`, `testTable` and `tab.classify`) → run `go test ./scripts/ciselect/ -run TestShellcheckPathsEnableStaticLint -v`, then `go test ./scripts/ciselect/` → expect `--- PASS: TestShellcheckPathsEnableStaticLint`, then `ok`.
   Proves: design criterion "Gate test", first and last parts.

10. **Prove that the gate test fails on the gap.** `.github/ci-components.yml` → set the `github-meta` pattern back to `.github/ISSUE_TEMPLATE/**`, run `go test ./scripts/ciselect/ -run TestShellcheckPathsEnableStaticLint`, then set the pattern to `.github/ISSUE_TEMPLATE/*.yml` again and run the test again → expect the first run to fail with a message that names `.github/ISSUE_TEMPLATE/shellcheck-probe.sh` and `github-meta`, and the second run to pass.
    Proves: design criterion "Gate test", negative part.

### Change local lint and add its test

11. **Rewrite `scripts/shellcheck.sh`.** `scripts/shellcheck.sh` → write it to the design contract: roots `scripts` and `.github`, the path rule with the symbolic-link check of each component, the 131,072-byte limit, the `Linting <N> shell scripts` line, the 2 passes with their status rules, `mktemp` files removed by an `EXIT` trap, exit statuses 0, 1 and 2, the same Docker command as today, and a comment that names `.github/workflows/static-checks.yml` → run `/bin/bash -n scripts/shellcheck.sh; echo "syntax exit $?"`, then `shellcheck --external-sources --severity=warning scripts/shellcheck.sh; echo "lint exit $?"` → expect `syntax exit 0`, then no finding and `lint exit 0`.
    Proves: the script is valid bash 3.2 syntax and has no lint finding.

12. **Add the stub test.** New file `scripts/actiontest/shellcheck_test.go` with the copyright header, and `TestShellcheckScript` with each case of the design contract. Use a stub-only `PATH`, as `scripts/actiontest/setup_go_resolve_version_test.go:60` does. The clean case must check the arguments of each pass: `--external-sources --severity=warning` and the files for pass 1, and `-f diff` and the files, with no other flag, for pass 2 → run `go test ./scripts/actiontest/ -run TestShellcheckScript -v`, then `go test ./scripts/actiontest/` → expect one `--- PASS` line for each case and no `--- SKIP` line, including the case "pass 2 status 2 with no diff" and the 2 symbolic-link cases, then `ok`.
    Proves: design criterion "Local lint contract", and the flags part of design criterion "Same rules in both places".

13. **Lint the new Go files.** The 2 test packages → run `gofmt -l scripts/ciselect scripts/actiontest`, `go vet ./scripts/ciselect/ ./scripts/actiontest/`, `bin/golangci-lint run ./scripts/ciselect/... ./scripts/actiontest/...` and `go run ./scripts/check_copyright.go`, each as a separate command → expect no output from `gofmt`, exit 0 from `go vet`, `0 issues.` from golangci-lint, and exit 0 from the copyright check.
    Proves: the golangci-lint and copyright jobs of CI have nothing to report on the new files.

### Prove local lint

14. **Check the clean run.** The repository root → run `/bin/bash scripts/shellcheck.sh; echo "exit $?"`, then `make lint/shell; echo "exit $?"` → expect `Linting <N> shell scripts` (with `<N>` from step 4) and `exit 0`, then `exit 0`.
    Proves: design criterion "Local lint passes", and the roots part of design criterion "Same rules in both places" (the script finds the same `<N>` files as step 4).

15. **Check the Docker run.** A `PATH` with Docker and without ShellCheck → run the block below → expect no output and `lookup exit 1` from `command -v shellcheck`, then `Linting <N> shell scripts` and `exit 0`.
    Proves: design criterion "Docker run".

   ```sh
   set -o pipefail
   mkdir -p <scratch>/dockeronly && ln -sf "$(command -v docker)" <scratch>/dockeronly/docker
   PATH=<scratch>/dockeronly:/usr/bin:/bin command -v shellcheck; echo "lookup exit $?"
   PATH=<scratch>/dockeronly:/usr/bin:/bin /bin/bash scripts/shellcheck.sh; echo "exit $?"
   ```

16. **Check the symbolic-link rule.** A link `scripts/link.sh` to `test.sh` → run `ln -s test.sh scripts/link.sh; /bin/bash scripts/shellcheck.sh scripts/link.sh; echo "exit $?"; rm scripts/link.sh` → expect an error that names `scripts/link.sh`, then `exit 2`.
    Proves: design criterion "Local lint fails with the exact status", symbolic-link part.

17. **Check the step values in the workflow.** `.github/workflows/static-checks.yml` → run the block below → expect the printed block to show the `reporter` expression, `fail_level: warning`, `path: |`, `./scripts`, `./.github`, `pattern: "*.sh"`, `shellcheck_flags: --external-sources --severity=warning` and `filter_mode: nofilter`; then `1` for each of the 5 exact-line counts; then both flag strings found in `scripts/shellcheck.sh`.
    Proves: design criterion "Same rules in both places", workflow part (steps 12 and 14 prove the script part).

   ```sh
   set -o pipefail
   wf=.github/workflows/static-checks.yml
   sed -n '/^      - name: shellcheck$/,/^          filter_mode:/p' "$wf"
   for line in '          path: |' '            ./scripts' '            ./.github' '          pattern: "*.sh"' '          shellcheck_flags: --external-sources --severity=warning'; do
     grep -c -x -F -- "$line" "$wf"
   done
   grep -n -F -e '--external-sources --severity=warning' -e '-f diff' scripts/shellcheck.sh
   ```

18. **Commit the change.** The 5 files of the brief → make one signed commit on top of the commit of step 1 (or of the fix commit, if step 5 needed one), with the subject `ci(lint): run shellcheck on scripts/ and .github/ shell scripts` and a body that says why (the step lints no file today, the scripts under `.github/` have no lint, and the merge queue does not check the step) → expect the commit to list exactly the 5 files, with no `_docs/` file, no canary file and no fixed script. Do not push yet.
    Proves: the implementation commit has only the planned files.

19. **Check failures with canary files.** Add `scripts/shellcheck-canary.sh`, `.github/workflows/apps/shellcheck-canary.sh` and `.github/actions/setup-go/shellcheck-canary.sh`, each with `#!/usr/bin/env bash` and `canary_unused=1` → run `/bin/bash scripts/shellcheck.sh; echo "exit $?"`, then add `canary_value=$1` and `echo $canary_value` to `scripts/shellcheck-canary.sh` and run it again, then remove these 2 lines, then run `make lint/shell; echo "exit $?"` → expect `Linting <N+3> shell scripts (with `<N>` from step 4, plus the 3 canary files)`, `SC2034` for each of the 3 canary paths and `exit 1`; then a diff for `scripts/shellcheck-canary.sh` and `exit 1`; then `Command failed: ./scripts/shellcheck.sh` and a non-zero exit from `make`.
    Proves: design criteria "Local lint fails with the exact status" (canary and fix parts) and "The target stops on a failure".

### Prove it in CI with a canary (end of session 1)

A session has at most one blocking CI wait: `timeout 1200 gh pr checks 6170 --repo DataDog/dd-trace-go --watch --fail-fast --interval 60`. `--fail-fast` ends the call at the first failed check. The 20-minute limit ends it when no check fails, because `devflow/mergegate` stays pending (starting conditions). After the call, only non-blocking reads follow. Do not run the call again in the same session.

20. **Push the change and the canary.** The 3 canary files of step 19 (each with 2 lines only) → make one signed commit with the subject `test(ci): add temporary shellcheck canary files`, on top of the commit of step 18, and push the branch → expect `gh pr view 6170 --repo DataDog/dd-trace-go --json headRefOid,files --jq '{headRefOid,files:[.files[].path]}'` to show the canary commit as the head, the PR files and the 3 canary paths, and no `_docs/` path (the PR added and then deleted the 2 documents, so they are not in its diff).
    Proves: the canary run tests the implementation commit plus only the canary files.

21. **Read the canary run (the one wait of session 1).** The Static Checks run of the canary head → run the block below → expect `checks exit 1` within about 10 minutes, with `lint` as a failed check; the `lint` job with `conclusion: failure` and only `shellcheck` in its failed steps; the log lines `INPUT_REPORTER: github-pr-review`, `Running shellcheck`, `version: 0.11.0` and `found at least one issue with severity greater than or equal to the given level: warning`; the comment query to print exactly the 3 canary paths, each with `SC2034`; and the annotation query to print no `.sh` path. This red `lint` check is the expected result of the canary, so "Red checks" does not apply to it, and `all-jobs-are-green` needs no action when it is red only because of it. Other results:
    - A `shellcheck` comment or a `lint` annotation on any other `.sh` path is a new finding: use "Fix a new ShellCheck finding".
    - Each other red check of this head (a required check, or a check that makes `all-jobs-are-green` red): apply "Red checks".
    - `checks exit 124`: no check failed in 20 minutes. Use the recovery "The canary run does not fail".
    - Another check failed first, and the `lint` job is not complete: do not wait again. Go to step 22, and give the run link and "session 2 starts with the reads of step 21 (from `run=`)" as the next step.
    Proves: design criterion "The canary run fails".

   ```sh
   set -o pipefail
   sha=$(gh pr view 6170 --repo DataDog/dd-trace-go --json headRefOid --jq .headRefOid)
   timeout 1200 gh pr checks 6170 --repo DataDog/dd-trace-go --watch --fail-fast --interval 60; echo "checks exit $?"
   run=$(gh run list --repo DataDog/dd-trace-go --workflow static-checks.yml --commit "$sha" --event pull_request --json databaseId --jq '.[0].databaseId')
   gh run view "$run" --repo DataDog/dd-trace-go --json status,conclusion,url,jobs \
     --jq '{status, conclusion, url, jobs: [.jobs[] | {name, status, conclusion, failed: [.steps[] | select(.conclusion != "success" and .conclusion != "skipped") | .name]}]}'
   job=$(gh run view "$run" --repo DataDog/dd-trace-go --json jobs --jq '.jobs[] | select(.name == "lint") | .databaseId')
   gh api --allow-escape-sequences "repos/DataDog/dd-trace-go/actions/jobs/$job/logs" | tr -d '\033' \
     | grep -E 'INPUT_REPORTER|Running shellcheck|version: 0\.1|found at least one issue|No matching files'
   gh api --paginate repos/DataDog/dd-trace-go/pulls/6170/comments \
     --jq '.[] | select(.body | contains("[shellcheck")) | "\(.path) \((([.body | match("SC[0-9]+").string] | .[0]) // "no-code"))"' | sort
   gh api "repos/DataDog/dd-trace-go/check-runs/$job/annotations" --jq '.[] | "\(.path):\(.start_line) \(.annotation_level) \(.message | split("\n")[0])"'
   ```

22. **Hand off session 1.** The hand-off report → write the head SHA, the Static Checks run link, the `checks exit` value, the `lint` job result and its failed steps, the matched log lines, the comment and annotation lists, each new finding and its fix, each red check and the action taken, and the next step ("session 2: step 23"), then end the session → expect no command still running, the canary commit still on the branch, and the PR still a draft.
    Proves: the canary evidence is recorded outside the repository, and no wait stays open after session 1.

### Finish the PR (session 2)

23. **Remove the canary commit.** The branch → if session 1 ended before the reads of step 21, do those reads first (from `run=`, with no wait), and continue only if they give the expected result. Then remove the canary commit from the branch (abandon it; do not add a revert commit), and push the branch (a force push, because the canary commit is gone) → expect `gh pr view 6170 --repo DataDog/dd-trace-go --json headRefOid,files --jq '{headRefOid,files:[.files[].path]}'` to show the top commit under the old canary commit as the head, and exactly the PR files, with no canary path and no `_docs/` path.
    Proves: the PR diff has no canary path, as the design assumption "the canary run uses the same configuration as the merged change" requires.

24. **Update the PR description.** PR #6170 → rewrite the body with the repository template. Under "What does this PR do?", describe the 5 files and each script fix, if any, and end with the line `CI covers this change.`, then one line for the only check that CI cannot run: the Docker fallback of `scripts/shellcheck.sh` with the real `koalaman/shellcheck:stable` image (CI tests this path only with a stub `docker`). Under "Motivation", give the reasons (the step lints no file, the `.github/` scripts have no lint, the merge queue does not check the step) and the approved exception (the merge queue does not block fixes below warning level). Do not list CI runs or tests, and do not mention the documents, their review or a tracker key. Put the CI evidence in the hand-off reports of steps 22 and 26, outside the repository → expect `gh pr view 6170 --repo DataDog/dd-trace-go --json body --jq .body | grep -niE 'design|plan\.md|_docs|actions/runs/|reviewdog run|push-mode|[A-Z]+-[0-9]+'` to print nothing and exit 1.
    Proves: the PR body follows the repository description rules and has no CI list.

25. **Read the final run (the one wait of session 2).** The Static Checks run of the new head → run the block of step 21 again → expect `checks exit 124` (no failed check in 20 minutes) or `checks exit 0`; the Static Checks run with `status: completed` and `conclusion: success`, and each job `success` or `skipped`, with `lint`, `check-github-actions` and `copyright` as `success`; the log lines `INPUT_REPORTER: github-pr-review` and `Running shellcheck`, and no `No matching files found to check.`; the comment query to print nothing, because reviewdog deletes its old comments that have no reply; and the annotation query to print no `.sh` path. Stop conditions:
    - A comment line for one of the 3 canary paths (`scripts/shellcheck-canary.sh`, `.github/workflows/apps/shellcheck-canary.sh`, `.github/actions/setup-go/shellcheck-canary.sh`) is a canary thread that reviewdog kept, because someone replied to it. It is not a new finding. Use the recovery "A canary review thread stays after step 25".
    - A `shellcheck` comment on any other `.sh` path, or a `lint` annotation on a `.sh` path: a new finding. Use "Fix a new ShellCheck finding".
    - `checks exit 1`: a check failed. Read its name and run link with `gh pr checks 6170 --repo DataDog/dd-trace-go`, and apply "Red checks" in "Safe stop and recovery".
    - The Static Checks run is not complete after the call: do not wait again. Go to step 26, and give the run link and "the next session starts with the reads of step 21 (from `run=`) for this head" as the next step.
    Proves: design criterion "The final run passes", and the 2 new tests pass in CI.

26. **Hand off session 2.** The hand-off report → write the final head SHA, the Static Checks run link and its job results, the matched log lines, the comment and annotation lists, each new finding and its fix, the state of each red check and the action taken under "Red checks", each canary thread that stays, and the next step ("PR readiness review; the other checks can take up to about 3 hours, because the OTelc matrix runs about 2.5 hours, `.github/workflows/all-green.yml:23-25`"), then end the session → expect no command still running, the PR head equal to the head of step 23 (or of a newer fix push), and no canary path in the PR.
    Proves: the final evidence is recorded outside the repository, and no wait stays open after session 2.

### After the merge (session 3)

27. **Check that the PR merged.** PR #6170 → run `gh pr view 6170 --repo DataDog/dd-trace-go --json state,mergedAt,headRefOid --jq '{state,mergedAt,headRefOid}'` → expect `state: MERGED`, a `mergedAt` time, and the head SHA that the queue tested. Stop condition: if the state is not `MERGED`, hand off with the state and do not do step 28.
    Proves: the next step reads the queue run of the merged change.

28. **Read the merge-queue run.** The `mq-working-branch-*` push runs of Static Checks → run the block below, then hand off the result → expect at least one run whose commit message has `"pullRequestNumber":"6170"` and the `headSha` of step 27; for the newest such run with `conclusion: success`, a `success` `shellcheck` step and the log lines `INPUT_REPORTER: github-pr-annotations` and `Running shellcheck`. Stop condition: if no run matches in the last 100 queue push runs, hand off "merge-queue run not found" with the searched run IDs; do not match a run by its title.
    Proves: design criterion "The merge-queue run checks".

   ```sh
   set -o pipefail
   gh run list --repo DataDog/dd-trace-go --workflow static-checks.yml --event push --limit 100 \
     --json databaseId,headBranch,headSha,createdAt,conclusion \
     --jq '.[] | select(.headBranch | startswith("mq-working-branch-")) | "\(.databaseId) \(.headSha) \(.createdAt) \(.conclusion)"' > <scratch>/mq-runs.txt
   while read -r id mqsha created conclusion; do
     msg=$(gh api "repos/DataDog/dd-trace-go/commits/$mqsha" --jq .commit.message) || continue
     if printf '%s\n' "$msg" | grep -F '"pullRequestNumber":"6170"' > /dev/null; then
       echo "$id $created $conclusion $(printf '%s\n' "$msg" | grep -oE '"headSha":"[0-9a-f]+"')"
     fi
   done < <scratch>/mq-runs.txt
   # Then, for the selected run ID:
   job=$(gh run view <run-id> --repo DataDog/dd-trace-go --json jobs --jq '.jobs[] | select(.name == "lint") | .databaseId')
   gh api --allow-escape-sequences "repos/DataDog/dd-trace-go/actions/jobs/$job/logs" | tr -d '\033' \
     | grep -E 'INPUT_REPORTER|Running shellcheck|No matching files'
   ```

## Safe stop and recovery

- **A commit signature fails.** Stop before the push. Check `pmset -g assertions` for `UserIsActive`. If it is 1, try again, up to 3 attempts in total. Else hand off: the push waits for the repository owner. The local commits stay as they are, and nothing changes on the PR.
- **`git ls-files _docs` still lists a file after step 1.** In a jj workspace, make the removal commit the parent of the working copy, then run the check again. Do not run steps 9 and 10 until it prints nothing.
- **`make lint/action`, a test or a lint check fails in steps 3 to 17.** Fix the cause in the same file and run the step again. Do not change a design decision to make a check pass. Change a shell script only with "Fix a new ShellCheck finding". If a check can pass only with such a change, stop and hand off with the command and its output.
- **ShellCheck reports a new finding (step 5, 21 or 25).** Use "Fix a new ShellCheck finding". Do not stop the plan for it, and do not treat it as out of scope.
- **Docker fails in step 15 because a credential helper is missing from `PATH`.** Add a link to that helper in `<scratch>/dockeronly`, as for `docker`, and run step 15 again.
- **The canary run does not fail (step 21: `checks exit 124`, or the `lint` job is `success`).** The action did not select the files, or it did not read the values. Keep the canary commit. Read the `INPUT_PATH`, `INPUT_PATTERN` and `INPUT_SHELLCHECK_FLAGS` lines of the `lint` log, and compare them with step 3. Fix the step in the commit of step 18, push again, and hand off with "session 1 continues at step 21 for the new head". Do not go to step 23 until step 21 gives the expected result.
- **Red checks.** These rules apply to each red check in steps 21 and 25, and in the PR readiness review, except the expected canary `lint` failure of step 21.
  - **Required checks come first.** The required checks are the checks that `gh pr checks 6170 --repo DataDog/dd-trace-go --required` lists (6 on 2026-12-16, starting conditions). This list has priority over the ignore list of `all-jobs-are-green`: `check-title` and `devflow/mergegate` are required, although `all-jobs-are-green` ignores them. `devflow/mergegate` stays pending until the merge queue; pending is not red.
  - **A required check is red, and the cause is in this PR** (its log names one of the PR files, a new test fails, or it is a new ShellCheck finding): fix the cause in the matching commit (a new finding with "Fix a new ShellCheck finding", other causes in the commit of step 18), push again, and hand off with "the next session reads the run of the new head with the block of step 21". A push in session 1 keeps the canary commit on top.
  - **A required check is red, and the cause is transient** (a runner loss, a network or registry error, a time-out, or a test that does not use the PR files and passes on `main`): run the failed jobs one time again with `gh run rerun <run-id> --repo DataDog/dd-trace-go --failed`, and hand off with the run link and "the next session reads the rerun result". Do not wait for the rerun in the same session.
  - **A required check is red, and the cause is outside the scope of this PR** (it also fails on `main`, or it fails again after one rerun and its log does not name the PR files): do not change the PR for it. Stop and hand off an escalation with the check name, the run link, the error lines, and the result of the same check on `main`.
  - **The required check `all-jobs-are-green` is red.** It is red because one or more other checks failed that are not on its ignore list. Find them in `gh pr checks 6170 --repo DataDog/dd-trace-go` (red, and not on the ignore list), and apply the 3 rules above to each of them, because the required check stays red until they pass.
  - **Any other red check** (not required, and not a cause of a red `all-jobs-are-green`, for example `dd-gitlab/*`, `DDCI Status` or `errtrack-audit`): do nothing for it, unless a reviewer asks about it. Write only its name in the hand-off.
- **The `lint` job fails at an earlier step, so the `shellcheck` step is skipped (step 21 or 25).** Apply "Red checks". The step is not complete: its hand-off names step 21 or 25 as the next step, for the run of the new head or of the rerun.
- **No review comments in step 21, and the log says that the token does not have write permission.** The design criterion fails. Stop and hand off with the log line, because the token policy is outside this PR.
- **A canary review thread stays after step 25.** This occurs only when someone replied to it, because reviewdog then does not delete it. Record it in the hand-off of step 26 as fixed (the canary commit is gone). Resolve the thread only after that record, and only when the PR readiness review asks for its resolution or reports its state as unknown.
- **Session 1 ends after step 20 without step 22.** The PR must not leave draft state while the canary commit is on the branch. The next session does the reads of step 21 first, and then step 22 or step 23.
- **`main` changes one of the files of the starting conditions, or adds or changes a covered `.sh` file, before the merge.**
  - If the canary commit is on the branch (after step 20 and before step 23), first remove it from the branch, as step 23 does (abandon it; do not add a revert commit), and delete the 3 canary files from the working copy. Reason: steps 4 and 5 must not see the canary files, or step 5 treats their expected `SC2034` warnings as new findings.
  - Merge `main` into the branch with a merge commit, then run steps 3 to 17 again.
  - If the canary commit was removed in the first item, do steps 19 and 20 again: they create the canary files and the canary commit again on top, and push. Then do step 21 for the new head, in the same session only if that session has not used its CI wait yet; else hand off with "the next session starts at step 21 for the new head".
  - If the canary commit was already removed by step 23, push the merge, and hand off with "the next session reads the run of the new head with the block of step 21, as in step 25".
  - A new finding in a covered script from `main` is fixed with "Fix a new ShellCheck finding", in the run of steps 3 to 17 above.
- **The merge-queue run fails on the `shellcheck` step (step 28).** The queue does not merge the PR. Read the annotations in the log. A finding there is a new finding: fix it on the PR with "Fix a new ShellCheck finding", and send the PR to the queue again.
- **A problem appears after the merge.** Revert the merge commit of the PR with one revert PR. This restores the old step, the old table and the old local script together.
