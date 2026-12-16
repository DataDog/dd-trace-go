# Design: make the CI shellcheck step lint every shell script under `scripts/` and `.github/`

## 1. Problem statement

### Current behavior

All facts are for `main` at `4a354a74d`, read on 2026-12-16, unless a line says otherwise. The action files are at the pinned commit [`950c9d7`](https://github.com/reviewdog/action-shellcheck/tree/950c9d71535c8c49e5c029c33a438ade63b9009c) (`v1.35.1`). The reviewdog files are at [`v0.21.3`](https://github.com/reviewdog/reviewdog/tree/v0.21.3), the version that the action installs (`action.yml:72`).

- **The step lints no file (observed).** The `shellcheck` step (`.github/workflows/static-checks.yml:407-415`) sets `path: ./scripts` and `pattern: "**/*.sh"`. The action gives each `pattern` line to `find -name` (`script.sh:49-68`). `-name` compares only the base name of a file, so `**/*.sh` matches no file. The action then prints `No matching files found to check.` and exits 0 (`script.sh:79-83`). The CI log of a PR run has this line ([job 153359320488 of run 49779522894](https://github.com/DataDog/dd-trace-go/actions/runs/49779522894/job/153359320488), 2026-12-16, ShellCheck 0.11.0).
- **Scripts under `.github/` are not in `path` (observed).** `.github/` has 9 `.sh` files: 5 in `.github/workflows/apps/`, 3 in `.github/actions/`, and `.github/scripts/update_reference.sh`. Some are CI scripts that can block a merge, for example `govulncheck-contribs-v2.sh` and `go-retry.sh`.
- **The action runs ShellCheck 2 times (observed).** The main run uses `shellcheck_flags` (default `--external-sources`, `action.yml:63-66`, `script.sh:89`) and gives the result to reviewdog with `fail_level`. With `reporter: github-pr-review`, it uses `script.sh:86-100`. With another reporter, it uses `script.sh:101-115`. The suggestion run always uses `shellcheck -f diff` with no flags, `reporter: github-pr-review` and the same `fail_level` (`script.sh:118-131`). `shellcheck_flags` and `reporter` have no effect on the suggestion run.
- **How `fail_level: warning` judges a result (observed).** reviewdog maps the ShellCheck levels `error`, `warning` and `info` to the same severities. It maps `style` to "unknown" (`parser/parser.go:62-74`). Each suggested fix also has the severity "unknown" (`parser/diff.go:45-48`). At `fail_level: warning`, "unknown" fails, the same as a warning or an error (`fail_level.go:66-73`). I ran reviewdog `v0.21.3` and ShellCheck 0.11.0 locally with `-filter-mode=nofilter -fail-level=warning`:
  - A warning (`SC2034`) fails the main run, with and without `--severity=warning`.
  - A style note with a fix (`SC2006`) fails the main run without `--severity=warning`, and passes it with `--severity=warning`. Its fix fails the suggestion run.
  - An info note with a fix (`SC2086`) passes the main run. Its fix fails the suggestion run.
- **Each selected file counts (observed).** With `filter_mode: nofilter`, reviewdog reports results also for files that the PR does not change (`filter/diff_filter.go:128-139`). Each reported result can fail the step (`reviewdog.go:133`). With `github-pr-review`, a result in a file that the PR changes becomes a PR review comment. A result in a file that the PR does not change becomes an annotation in the Actions log, not a PR comment (`service/github/github.go:144-154`).
- **The step does not check merge-queue pushes (observed).** With `github-pr-review`, reviewdog prints `this is not PullRequest build.` and exits 0 when the event is not a PR (`cmd/reviewdog/main.go:351-358`). The `lint` job runs on each push to `mq-working-branch-**` and `release-*` (`static-checks.yml:4-7,303`). In the merge-queue [job 153382184038 of run 49786180060](https://github.com/DataDog/dd-trace-go/actions/runs/49786180060/job/153382184038) (2026-12-16), the 2 golangci-lint reviewdog steps print this line, and the `shellcheck` step prints `No matching files found to check.` The project rule says that each PR gate also runs in full on the merge queue (`CONTRIBUTING.md:139-141`, `.github/AGENTS.md:10`).
- **Local lint (observed).** `make lint` and `make lint/shell` run `scripts/shellcheck.sh` (`Makefile:60,70-72`, `scripts/lint.sh:56-59`). With no argument, it runs `shellcheck --severity=warning scripts/*.sh` (`scripts/shellcheck.sh:6,12`). It does not lint `.github/`. CI does not call it.
- **Change gates (observed).** `scripts/ciselect` gives each changed path to the first component that matches it. A path that matches no component enables all gates (`.github/ci-components.yml:3-12`). The `lint` job runs on a PR only when the `static-lint` gate is on (`static-checks.yml:61,303`). I gave a probe file `<dir>/shellcheck-probe.sh` for each tracked directory under `scripts/` and `.github/` to `ciselect` alone, and each tracked `.sh` file alone. 3 paths do not enable `static-lint`:
  - `.github/ISSUE_TEMPLATE/shellcheck-probe.sh` and `.github/DISCUSSION_TEMPLATE/shellcheck-probe.sh`. The `github-meta` component claims each file in these 2 directories, and it has no gates (`ci-components.yml:369-376`).
  - `.github/scripts/update_reference.sh`. Its component `system-tests-updater` enables only `static-actions` (`ci-components.yml:361-367`).

### Baseline with the proposed file set

I selected files with the `find` expression of the action, the roots `./scripts` and `./.github`, `pattern: "*.sh"`, and the default `exclude`. The result is 30 files: 21 under `scripts/` and 9 under `.github/`. This is the same list as `git ls-files '*.sh'` for these 2 trees. ShellCheck 0.11.0 (the pinned action) and 0.12.0 (the bump in [DataDog/dd-trace-go#6107](https://github.com/DataDog/dd-trace-go/pull/6107)) give the same results:

- With `--external-sources --severity=warning`: 0 findings.
- With `--external-sources` (the action default): 2 info notes. They are `SC2012` at `.github/workflows/apps/govulncheck-contribs-sarif.sh:33` and `SC2329` at `scripts/apidiff.sh:124`. There are 0 style notes.
- With `-f diff` (the suggestion run): no output.

An earlier count found 8 info notes. The other 6 are `SC1091` notes. They occur only when ShellCheck checks `scripts/` with no `-x` and without `go-retry.sh` as an input. With the CI flags and the CI file list, they do not occur (observed).

No script needs a fix for this change.

### Impact

- No shell script gets a CI lint today. A warning in a CI script that can block a merge, or in a `scripts/` file, merges with a green check.
- `make lint/shell` does not check the 9 `.github/` scripts.
- If the step only starts to select files, 3 path types can still merge a warning without a `lint` run. That warning then fails each later PR that runs `lint`, because of `nofilter`.

### Goals

- The `shellcheck` step lints the 30 `.sh` files under `scripts/` and `.github/`, and each new `.sh` file there.
- The step fails on a PR, and on a merge-queue push, when a selected file has a warning or an error.
- Each path that the step can select enables `static-lint` when a PR changes only that path. A test keeps this true.
- `scripts/shellcheck.sh` checks the same files with the same rules as the CI step, and its exit status tells a finding from an execution error. `make lint/shell` fails when the script fails.
- The PR proves in CI that the step selects files from each root and fails on a warning, with the ShellCheck version that the action installs.

### Exclusions

- No change to the action pin. [DataDog/dd-trace-go#6107](https://github.com/DataDog/dd-trace-go/pull/6107) bumps it to `v1.36.0`. That bump changes only the ShellCheck version to 0.12.0 ([compare `v1.35.1...v1.36.0`](https://github.com/reviewdog/action-shellcheck/compare/v1.35.1...v1.36.0)), and the baseline is clean with 0.12.0. The 2 changes edit different lines.
- No change to the 30 scripts.
- No change to the 2 golangci-lint steps, which also do not check merge-queue pushes.
- No lint for the 12 `.sh` files outside `scripts/` and `.github/`, for example under `.gitlab/` and `contrib/`.
- No change to the Docker image of the local fallback (`koalaman/shellcheck:stable`).
- No test that compares the roots of the step with the roots of `scripts/shellcheck.sh`.

## 2. Proposed solution

### Components

- **Change:** the `shellcheck` step in `.github/workflows/static-checks.yml:407-415`.
- **Change:** the `github-meta` and `system-tests-updater` components in `.github/ci-components.yml:361-376`.
- **Add:** a test in `scripts/ciselect/` that checks the gate of each path that the step can select.
- **Change:** `scripts/shellcheck.sh`.
- **Add:** `scripts/actiontest/shellcheck_test.go`, a test of `scripts/shellcheck.sh` with stub programs. It uses the pattern of `scripts/actiontest/select_orchestrion_suites_test.go`, which runs a script with `bash`.
- **Reuse, no change:** the action pin, the dd-octo-sts token step (`static-checks.yml:399-405`), `scripts/lint.sh`, and the `Makefile` targets. `make lint/misc` already runs `go test ./scripts/ciselect/` and `go test ./scripts/actiontest/` (`scripts/lint.sh:68-69`). CI runs both in the `copyright` job (gate `static-copyright`) and in `check-github-actions` (`static-checks.yml:186-189`).

### How the step selects and judges files

```mermaid
flowchart LR
  A["path lines: ./scripts and ./.github"] --> B["find: regular files named *.sh"]
  B -->|"0 files"| Z["exit 0 with no check"]
  B -->|"30 files today"| C["main run: shellcheck --external-sources --severity=warning"]
  B -->|"30 files today"| D["suggestion run: shellcheck -f diff, no flags"]
  C -->|"pull request"| E1["reporter github-pr-review"]
  C -->|"push"| E2["reporter github-pr-annotations"]
  E1 --> E{"warning or error?"}
  E2 --> E
  D -->|"pull request"| F{"any fix?"}
  D -->|"push"| P["exit 0: not a pull request"]
  E -->|yes| X["step fails"]
  F -->|yes| X
  E -->|no| G["step passes"]
  F -->|no| G
```

### Step configuration

The step becomes:

```yaml
      - name: shellcheck
        uses: reviewdog/action-shellcheck@950c9d71535c8c49e5c029c33a438ade63b9009c # v1.35.1
        with:
          github_token: ${{ steps.generate-token.outputs.token || secrets.GITHUB_TOKEN }}
          # A pull request gets review comments. Other events (merge-queue and
          # release pushes) get log annotations, because github-pr-review does
          # not check anything when there is no pull request.
          reporter: ${{ github.event_name == 'pull_request' && 'github-pr-review' || 'github-pr-annotations' }}
          fail_level: warning
          # Keep these roots and flags the same as in scripts/shellcheck.sh.
          path: |
            ./scripts
            ./.github
          pattern: "*.sh"
          shellcheck_flags: --external-sources --severity=warning
          filter_mode: nofilter
```

- **One step.** Reason: 2 steps have the same reviewdog tool names (`script.sh:93,123`). Each step then deletes the review comments of the other step as old comments (`service/github/github.go:225-233,345-365`). The action reads each line of `path` as one `find` root (`script.sh:44-47`), so one step covers both trees.
- **`pattern: "*.sh"`.** Reason: `find -name` compares the base name, so `*.sh` matches each `.sh` file at each depth below the roots.
- **Root `./.github`, not a list of its sub-directories.** Reasons:
  - It covers all 9 `.github` scripts in one line.
  - A new script directory under `.github/` gets the lint with no change to the step. The 5 `apps/` scripts had no lint because `path` did not name their directory. A root for the whole tree removes this type of gap.
  - The gate gaps that this root opens are closed below, and a test keeps them closed.
- **`shellcheck_flags: --external-sources --severity=warning`.** Reasons:
  - `--severity=warning` is the local rule (`scripts/shellcheck.sh:12`), and it agrees with `fail_level: warning`.
  - Without it, a style note fails the main run (style becomes "unknown"), but an info note does not. Authors cannot see this rule, and local lint does not apply it.
  - Without it, each info or style note in a file that the PR changes becomes a PR comment that needs no action, because of `nofilter`.
  - `--external-sources` stays because this input replaces the action default. With it, ShellCheck follows the 9 `# shellcheck source=` lines, as the action does today with no input.
- **Reporter by event: `github-pr-review` on a PR, `github-pr-annotations` on other events.** Reasons:
  - The project rule says that a PR gate also runs in full on the merge queue (`CONTRIBUTING.md:139-141`). With `github-pr-review` only, the step checks nothing on a merge-queue push.
  - With `github-pr-annotations` and `nofilter`, reviewdog writes GitHub Actions annotations and needs no pull request, no diff and no API call (`cmd/reviewdog/main.go:335-341`). `fail_level` applies as on a PR. I ran this locally with a push event, reviewdog `v0.21.3` and ShellCheck 0.11.0: a `SC2034` warning printed a `::warning file=...` annotation and exited 1; a clean file, a style note and an info note exited 0.
  - A PR keeps review comments and suggested fixes, which authors can apply in one action.
- **The suggestion run fails on a fix of any severity, on a PR only.** No input of the action changes this. The run has no flags, its reporter is fixed to `github-pr-review` (`script.sh:126`), and `fail_level` applies to both runs. A `.shellcheckrc` cannot set the severity: ShellCheck 0.11.0 ignores a `severity=warning` line in it (observed). Decision: keep this behavior, and make local lint apply the same rule (below). Reasons: for a file that the PR changes, the review comment shows the fix; for another file, the Actions log shows an annotation with the file and the line; the baseline has no fix today.
  - On a push, the suggestion run exits 0 (observed locally: `this is not PullRequest build.`). So the merge queue checks warnings and errors, but not fixes below warning level. The PR run of each queued change already failed on each such fix in that change. But 2 queued changes together can make a new fix below warning level that no PR run saw, and the queue does not block it. This is an exception to the project rule. The escalation under "Assumptions and risks" asks for its approval.
- **No `check_all_files_with_shebangs`.** Reason: no file under the 2 roots has a shell shebang and a name without `.sh` (observed with the `awk` test of `script.sh:75-76`). Local lint uses the same name rule.

### Gates: each selected path runs `lint`

Rule: each path that the step can select must enable `static-lint` when a PR changes only that path, and its other gates must stay. Reason: with `nofilter`, a warning that merges without a `lint` run fails each later PR that runs `lint`.

- **`github-meta`:** change its 2 directory patterns from `.github/ISSUE_TEMPLATE/**` and `.github/DISCUSSION_TEMPLATE/**` to `.github/ISSUE_TEMPLATE/*.yml` and `.github/DISCUSSION_TEMPLATE/*.yml`. Reasons:
  - The 3 tracked files there are `.yml` files (`1-bug-report.yml`, `config.yml`, `feature-request.yml`), so they keep no gates.
  - A `.sh` file there then matches no component, so it enables all gates, as the table rule requires for a path that is not provably safe to skip (`ci-components.yml:8-12`). Also, `TestEveryTrackedPathIsClassified` (`scripts/ciselect/coverage_test.go:41`) fails until someone classifies the file, and the new test below then requires `static-lint` for it.
  - No gate is removed. A future `.md` template there goes to the `docs` component, which adds only `static-docs`.
- **`system-tests-updater`:** set its gates to `[ static-actions, static-lint ]`. Add to its `why:` text that `static-lint` runs `shellcheck` on the script. Reason: it keeps `static-actions`, and the cost is one `lint` job of about 4 to 5 minutes (3 PR runs on 2026-12-16), only on a PR that changes only this script.
- I made both changes locally. Then the probe scan above found 0 paths without `static-lint`. `ciselect` gave `static-lint=true` for `.github/ISSUE_TEMPLATE/probe.sh` alone, no gates for `.github/ISSUE_TEMPLATE/config.yml` alone, and `static-actions=true` and `static-lint=true` for `.github/scripts/update_reference.sh` alone. `go test ./scripts/ciselect/` passed.

Contract of the new test `TestShellcheckPathsEnableStaticLint(t *testing.T)` in `scripts/ciselect/`:

1. **Signature or shape:** a Go test with no input. It reads the `shellcheck` step from `.github/workflows/static-checks.yml` with the existing `parseWorkflow` helper (`scripts/ciselect/workflows_test.go:26`). The step is the one in job `lint` whose `uses` starts with `reviewdog/action-shellcheck@`. The roots are the non-empty lines of its `path` value, without a leading `./`. For each root, the test makes this probe list:
   - `<root>/shellcheck-probe.sh`;
   - `<dir>/shellcheck-probe.sh` for each directory under the root that has a tracked file (`trackedFiles`, `coverage_test.go:17`);
   - for each component pattern: `<prefix>/shellcheck-probe.sh` for a `prefix/**` pattern whose prefix is under the root; the exact path for an exact pattern under the root that ends with `.sh`; `<dir>/<name>` for a `dir/glob` pattern whose directory is under the root, and `<root>/<name>` for a `**/glob` pattern, where `<name>` is the glob with each `*` replaced by `shellcheck-probe` and each `?` replaced by `p`, only if `<name>` ends with `.sh`;
   - each tracked `.sh` file under the root.
   For each probe, the test calls `tab.classify([]string{probe}, graph)` alone, and requires `Gates["static-lint"]` to be true.
2. **Limits:** if the step is missing, if `path` has no root, or if `pattern` is not `*.sh`, the test fails with a message. Reason: the probe names assume the `*.sh` rule. The probe list has about 100 entries today; a duplicate probe is checked once.
3. **Errors:** for each failing probe, `t.Errorf` names the probe, the component that claims it (or "no component"), and its gates. The test does not stop at the first failure. A `classify` error fails the test with `t.Fatalf`.
4. **Memory and size:** it holds the tracked file list and the probe set in memory, about the size of `git ls-files` output (the existing coverage test does the same).
5. **Concurrency:** it only reads files and does not call `t.Parallel`, as the other table tests.

### Local lint: `scripts/shellcheck.sh`

Decision: with no argument, the script lints the same files with the same rules as the CI step on a PR. Reason: with `nofilter`, CI fails on a result in any selected file. A developer who runs `make lint/shell` before a push must get the same result as CI.

Contract of the changed command:

1. **Signature or shape:** `scripts/shellcheck.sh [FILE...]`, run from the repository root.
   - No argument: the files are each regular file named `*.sh` under `scripts` and `.github`, found with `find scripts .github -type f -name '*.sh' -print0`. The paths are relative, for example `scripts/test.sh`.
   - With arguments: each argument is one file path, passed as given (`"$@"`). The only caller (`scripts/lint.sh:58`) gives no argument.
   - A valid path is relative, does not start with `-`, has no `..` segment, and names a regular file that exists. The file and each parent directory in the path must not be a symbolic link. The script checks each component of the path from the current directory with `[[ -L ... ]]`. The same rule applies to the native run and to the Docker run. Reasons:
     - The Docker run mounts only the current directory at `/mnt`, the working directory of the image (`WORKDIR /mnt` in the [`Dockerfile.multi-arch`](https://github.com/koalaman/shellcheck/blob/master/Dockerfile.multi-arch) of ShellCheck). So an absolute path or a path outside the repository does not exist there.
     - A symbolic link can point to a host path outside `/mnt`. Then the native run passes and the Docker run fails with status 2 (observed in review with the `stable` image).
     - The `find` of the action and of the no-argument mode does not select a symbolic link to a file and does not enter a symbolic link to a directory (observed locally: `find -type f` without `-L`). So the CI step never lints a symbolic link.
     - No tracked file under `scripts/` or `.github/` is a symbolic link (`git ls-files -s`).
     - One rule gives the same result in both modes.
   - Runner: the native `shellcheck` if `command -v shellcheck` finds it, else `docker run --rm --volume "$(pwd):/mnt" koalaman/shellcheck:stable`, as today.
   - Output: first the line `Linting <N> shell scripts`, where `<N>` is the file count. Then the output of each pass.
   - Pass 1: `<runner> --external-sources --severity=warning <files>`. Status 0 passes. Status 1 is a finding. Status 2 or more is an execution error.
   - Pass 2: `<runner> -f diff <files>`, with no other flag, as in the suggestion run of the action. Its standard output goes to a temporary file, and its standard error goes to a second temporary file. Status 0 passes. Status 1 with empty output passes: ShellCheck exits 1 when a note exists and has no fix, and prints `none were auto-fixable` to standard error (observed). Status 0 or 1 with output is a fix: the script prints the diff and a line that says that CI fails on these fixes. Status 2 or more is an execution error, also when the output is empty: the script prints the saved standard error and the output, if any. ShellCheck exits 2 for a file that it cannot read, and 3 or 4 for bad options (ShellCheck manual, "Return values"). Docker exits 125, 126 or 127 when it cannot run the container. So "2 or more" covers all of these.
   - The script runs pass 2 also when pass 1 fails, unless pass 1 had an execution error. Reason: one run shows all findings.
   - Exit status: 2 if an input check failed or a pass had an execution error; else 1 if a pass had a finding or a fix; else 0. Reason: a caller and a test can tell a lint result from a broken run. Only a direct call shows this exact status: `scripts/lint.sh` changes each non-zero status to 1 (`scripts/lint.sh:11-19`), and `make` then reports the failed recipe with status 2.
2. **Limits:**
   - The current directory must be the repository root, as today (`Makefile` and `scripts/lint.sh` run it there). If `scripts` or `.github` is not a directory, the script writes an error to standard error and exits 2. Reason: this is the sign of a wrong directory.
   - An empty file list: exit 2 with an error. Reason: a lint that checks no file must not pass.
   - An invalid argument: exit 2 with an error that names the argument. ShellCheck does not run.
   - Oversized input: if the file paths have more than 131,072 bytes in total, the script exits 2 with an error before ShellCheck runs. Reason: this is far below the argument limit of macOS (`getconf ARG_MAX` gives 1,048,576) and of Linux. Today the 30 paths have 988 bytes, and the longest path has 54 characters. If the operating system still rejects the command, the status is 2 or more, so the script exits 2.
   - Diff size: no cap. The diff goes to a temporary file, not to a shell variable, and the script prints it in full, because a developer needs the complete diff to apply it. Its size is in proportion to the input: each output line is a header, an input line or a fixed line. Today the 30 input files have 109,333 bytes.
3. **Errors:** the script changes no tracked file. On an error, the state is the same as before the run, except the output. When neither `shellcheck` nor Docker is available, the shell or Docker returns status 127 or 125, so the script exits 2.
4. **Memory and size:** one bash array of file paths (30 entries today) and 2 temporary files from `mktemp`. An `EXIT` trap removes the temporary files on each exit path. The Docker fallback uses `--rm`, so Docker removes each container.
5. **Concurrency:** each run makes its own temporary files with `mktemp` and only reads the scripts, so 2 runs at the same time are safe.

The script must work with bash 3.2 (macOS `/bin/bash`): no `mapfile`, and no expansion of an empty array under `set -u`. It reads the `find -print0` output in a loop, so file names with spaces stay intact. A prototype of the no-argument path printed `Linting 30 shell scripts` and exited 0 under bash 3.2 with ShellCheck 0.11.0. Outside the repository root, it wrote an error and exited non-zero.

Contract of the new test `scripts/actiontest/shellcheck_test.go`:

1. **Signature or shape:** a table test `TestShellcheckScript(t *testing.T)`. Each case makes a directory with `t.TempDir()` that has `scripts/` and `.github/` with `.sh` files, and runs the real `scripts/shellcheck.sh` with `bash` in that directory. A stub `shellcheck` comes first on `PATH`. The stub writes its arguments to a file. It answers pass 1 and pass 2 (it finds `-f diff` in its arguments) with a status, an output and a standard error from the case. One Docker case puts only a stub `docker` and links to the needed system programs on `PATH`, with no `shellcheck`.
2. **Limits:** the cases are:
   - clean: exit 0, and the stub got the expected files and flags in each pass;
   - pass 1 status 1: exit 1;
   - pass 2 status 1 with a diff: exit 1, and the diff is in the output;
   - pass 2 status 1 with no diff: exit 0;
   - pass 2 status 2 with no diff: exit 2, and the saved standard error is in the output;
   - pass 1 status 3: exit 2;
   - an absolute path, a path with `..`, a path that starts with `-`, a missing file, a symbolic link to a file, and a file under a symbolic link to a directory as an argument: exit 2, an error that names the argument, and the stub did not run;
   - a directory without `scripts/`: exit 2;
   - no `.sh` file: exit 2;
   - Docker mode: the stub `docker` got `run --rm --volume <dir>:/mnt koalaman/shellcheck:stable` and then the same flags and files as the native passes, and the exit status follows the same rules as in native mode.
3. **Errors:** each case reports the exit status, standard output and standard error of the script with `t.Errorf`.
4. **Memory and size:** each case uses a few small files in its own `t.TempDir()`, which the test framework removes.
5. **Concurrency:** each case has its own directory and `PATH`, so the cases can run with `t.Parallel()`.

### Verification approach

Decision: prove the PR behavior of the step with a temporary canary commit on the PR. Prove the file list and the push behavior locally. Reasons:

- The step exits 0 when it selects no file, so a green check alone proves nothing.
- Only a CI run proves that the action reads the YAML values as written: the 2 lines of the `path` block, the 2 words of `shellcheck_flags`, and the `reporter` expression.
- A CI run on a push cannot occur before the merge without a push to a `release-*` or `mq-working-branch-*` branch, which the merge queue and the release process own. So the push behavior is proven locally with the same reviewdog and ShellCheck versions, and then observed on the merge-queue run of this PR.

The canary commit adds 3 files: `scripts/shellcheck-canary.sh`, `.github/workflows/apps/shellcheck-canary.sh` and `.github/actions/setup-go/shellcheck-canary.sh`. Each file has 2 lines: `#!/usr/bin/env bash` and `canary_unused=1`. Each file gives exactly 1 `SC2034` warning and no fix (observed with ShellCheck 0.11.0). The 3 files cover both roots and 2 sub-trees of `.github`. Their paths already match components (`release-tooling` and `universal`), so the `scripts/ciselect` tests still pass, and `ciselect` gives `static-lint=true` for each path (local run). No cache key uses `.sh` files in `.github/actions/setup-go/` (`hashFiles` calls in `.github/actions/`).

The PR must use a branch in `DataDog/dd-trace-go`, not a fork. Reason: a fork PR gets a read-only token (`static-checks.yml:400,410`), so reviewdog writes the results to the log instead of review comments (`service/github/github.go:202-211`). The PR author pushes the canary commit, records the CI result, and then removes the commit before the review request. On the next run, reviewdog deletes its old comments that have no reply (`service/github/github.go:225-233`).

## 3. Edge cases and invariants

- The step must select at least 1 file. Today it selects 30. The action does not enforce this (it exits 0 on an empty list), so the proof is the `Running shellcheck` line in the final CI run. The local script fails on an empty list.
- Each path that the step can select enables `static-lint` alone. The new `scripts/ciselect` test enforces this for each tracked directory, each component pattern and each tracked `.sh` file under the roots. A new directory is covered as soon as it has a tracked file.
- The CI step and `scripts/shellcheck.sh` use the same 2 roots, the same name rule and the same flags. Each file has a comment that names the other file.
- `path` must be a block with one root on each line. One line with 2 roots is one `find` root that does not exist.
- If a root does not exist, `find` prints an error, but the action does not check the `find` status (`script.sh:66-68`). It then lints the files of the other root. The local script exits 2 in this case, and the `scripts/ciselect` test fails if the step has no root.
- The `shellcheck` step is the last step of the `lint` job. If an earlier step fails, the `shellcheck` step does not run. The canary run needs the earlier steps to pass.
- On a push (merge queue or release branch), the step fails on a warning or an error, and ignores fixes below warning level.
- Symbolic links: the CI step and the no-argument mode skip them, and an explicit argument with a symbolic link in its path exits 2.
- A call through `workflow_call` uses the event of the caller, so it gets `github-pr-review` only when the caller runs for a pull request.

## 4. Alternatives considered

- **2 steps, one for each tree.** Rejected: each step deletes the review comments of the other step.
- **Roots `./scripts` and `./.github/workflows/apps` only.** Rejected: 4 `.github` scripts stay without a lint, and each new script directory needs a change to the step again.
- **One root for each `.github` sub-directory.** Rejected: the gap of this issue comes back for each new directory.
- **Root `./.github` with no gate change.** Rejected: a PR that changes only one of the 3 gap paths could merge a warning that then fails later PRs that do not touch it.
- **Add `static-lint` to `github-meta`.** Rejected: each change to an issue template or to `dependabot.yml` would run a 4 to 5 minute `lint` job for files that ShellCheck does not read.
- **A new component for `.sh` files under `.github/`.** Rejected: the matcher has no `prefix/**/*.sh` form (`scripts/ciselect/match.go:15-25`). A `**/*.sh` component before `universal` would remove the other gates of the `apps/` and `actions/` scripts. After `universal`, it would give only 2 gates to a new `.sh` path that matches no component today and so enables all gates.
- **An `exclude` line for `.github/ISSUE_TEMPLATE` and `.github/scripts`.** Rejected: it adds a third list to keep in step, and a CI script stays without a lint.
- **A manual `ciselect` check only.** Rejected: the table changes often, and a later change could open the gap again with no failure.
- **No `shellcheck_flags`, so the default style severity.** Rejected: style notes fail but info notes do not, info notes become PR comments, and local lint is different.
- **`fail_level: error`.** Rejected: a warning then does not fail the step, which removes the purpose of the step.
- **`github-pr-review` on all events, with a PR-only exception.** Rejected: the project rule requires each PR gate on the merge queue, and the fix costs one expression.
- **`github-check` on push.** Rejected: it calls the Checks API or the reviewdog server (`cmd/reviewdog/main.go:320-323`) and adds a check run. Annotations need neither.
- **A second step on push that runs `make lint/shell`.** Rejected: the ShellCheck version then comes from the runner image or from `koalaman/shellcheck:stable`, not from the pin, and the file list would be set in a third place.
- **CI calls `make lint/shell` instead of the action.** Rejected: it removes the PR comments and the suggested fixes, and the ShellCheck version is not pinned.
- **Local lint without pass 2.** Rejected: CI would fail on an info note with a fix, and `make lint/shell` would pass.
- **Accept a symbolic link that points inside the repository.** Rejected: the CI step does not lint symbolic links, so local lint would then check a file that CI does not check. It also needs a path resolution that differs between macOS and Linux tools.
- **Read the exit status of pass 2 only, or its output only.** Rejected: status 1 also means "notes with no fix", and an empty output also occurs for an execution error (status 2, observed for a missing file).
- **A permanent CI self-test with a fixture that has a warning.** Rejected: it posts a review comment on each PR and adds CI time, for a configuration that changes rarely.
- **Local proof only for the PR behavior.** Rejected: it does not prove how the action reads the YAML values. The current defect (a pattern that matches no file) passed CI with no error.

## 5. Assumptions and risks

- **Risk: new failures on open PRs.** After the merge, a PR that runs `lint` fails if a selected file has a warning, an error or a fix. Today the 30 files are clean (baseline above). For a file that the PR changes, the author gets a review comment with the location and, for a fix, the change to apply. For another file, the result is an annotation in the Actions log.
- **Risk: new failures in the merge queue.** A merge-queue entry now fails on a warning or an error. Before an entry gets to the queue, its PR run passed the same check. A failure in the queue then means that 2 queued changes together make a warning, or that a PR merged without a `lint` run. The gate test makes the second case unlikely.
- **Escalation: the merge queue does not check fixes below warning level.** `CONTRIBUTING.md:139-141` says that each PR gate runs in full on the merge queue. With this design, the queue runs the warning and error check, but not the check for fixes below warning level. So 2 queued changes together can put such a fix on `main`. The agents cannot approve an exception to a project rule. Recommendation: approve this exception with the design. Reasons:
  - The action fixes the reporter of the suggestion run to `github-pr-review` (`script.sh:126`). A check on push needs a second ShellCheck install outside the pin, or a fork of the action.
  - Each PR run still fails on each fix in its own change. Only a combination of queued changes can make a new one, and ShellCheck results depend on the content of each file, so this case is rare.
  - If it occurs, the next PR that runs `lint` fails on it because of `nofilter`, and its log shows the file and the line. No warning or error can reach `main` this way.
- **Risk: a note with a fix fails CI.** Frequent notes, such as `SC2086`, have a fix. Mitigation: `make lint/shell` shows the same diff before the push. An author can also add a `# shellcheck disable=` line with a reason.
- **Risk: the 2 lists of roots become different.** Mitigation: a comment in each file, and the review item in the success criteria. The gate test reads its roots from the workflow, so it follows the step.
- **Risk: a different ShellCheck version or configuration on a developer machine.** CI uses 0.11.0, or 0.12.0 after [DataDog/dd-trace-go#6107](https://github.com/DataDog/dd-trace-go/pull/6107). Local lint uses the installed `shellcheck`, or `koalaman/shellcheck:stable` in Docker. A personal `~/.shellcheckrc` applies to the native run only. Another version can give other findings. The baseline is clean with 0.11.0 and 0.12.0.
- **Inferred: the `stable` image has `WORKDIR /mnt`.** I read it in the `Dockerfile.multi-arch` of the default branch of ShellCheck. The script works today with relative paths and no `-w` option, which agrees. Check: the Docker run in the success criteria. If it is false, the script adds `--workdir /mnt`.
- **Assumption: the canary run uses the same configuration as the merged change.** The canary commit adds only the 3 canary files. Check: after the removal, the PR diff has no canary path.
- **Assumption: Linux CI gives the same baseline as my macOS runs.** Check: the final CI run passes.

## 6. Success criteria

Each item has its check type in brackets. `local` is a run on a developer machine. `CI` is a GitHub Actions run. `test` is a Go test that CI runs. `review` is a reading of the diff.

- **[local] File list.** From the repository root, the `find` expression of the action with the new values (`find ./scripts ./.github -not -path '*/.git/*' -type f \( -name '*.sh' \) -print`) prints 30 paths: 21 under `scripts/`, 5 under `.github/workflows/apps/`, 3 under `.github/actions/` and 1 under `.github/scripts/`. This list is equal to the output of `git ls-files '*.sh'` for the 2 trees.
- **[local] Clean baseline.** ShellCheck 0.11.0 and 0.12.0 with `--external-sources --severity=warning` on the 30 files print nothing and exit 0. `shellcheck -f diff` on the 30 files prints nothing to standard output.
- **[local] Single-path gates.** `go run ./scripts/ciselect -github-output` with only `.github/ISSUE_TEMPLATE/probe.sh` as the changed path gives `static-lint=true`. With only `.github/scripts/update_reference.sh`, it gives `static-lint=true` and `static-actions=true`. With only `.github/ISSUE_TEMPLATE/config.yml`, it gives `static-lint=false`.
- **[local] Push mode.** The main-run command of `script.sh:101-115` with `-reporter=github-pr-annotations`, a push event, reviewdog `v0.21.3` and ShellCheck 0.11.0 exits 1 and prints a `::warning file=` annotation for a canary file. It exits 0 for a clean file.
- **[local] Local lint passes.** `scripts/shellcheck.sh` with no argument prints `Linting 30 shell scripts` and exits 0. `make lint/shell` exits 0.
- **[local] Local lint fails with the exact status.** With the 3 canary files present, `scripts/shellcheck.sh` with no argument exits 1 and names each canary file with `SC2034`. With the 2 lines `canary_value=$1` and `echo $canary_value` added to one canary file, it also prints a diff for that file and exits 1. With `scripts/link.sh` as a symbolic link to `scripts/test.sh`, `scripts/shellcheck.sh scripts/link.sh` exits 2 and names the argument.
- **[local] Docker run.** With Docker available and no `shellcheck` on `PATH`, `scripts/shellcheck.sh` with no argument prints `Linting 30 shell scripts` and exits 0.
- **[local] The target stops on a failure.** With the 3 canary files present, `make lint/shell` exits non-zero and prints `Command failed: ./scripts/shellcheck.sh`. This check does not test the exact status, because `scripts/lint.sh` and `make` change it.
- **[test] Gate test.** `TestShellcheckPathsEnableStaticLint` passes. With the `github-meta` patterns set back to `.github/ISSUE_TEMPLATE/**`, it fails and names `.github/ISSUE_TEMPLATE/shellcheck-probe.sh` and `github-meta`. `go test ./scripts/ciselect/` passes.
- **[test] Local lint contract.** `go test ./scripts/actiontest/` passes, and `-v` shows each case of `TestShellcheckScript` as passed, not skipped. This includes the case with pass 2 status 2 and no diff, and the 2 symbolic link cases, which must each exit 2.
- **[CI] The canary run fails.** On a `pull_request` run of a same-repository PR with the canary commit, the `shellcheck` step fails. Its log has `Running shellcheck` and `found at least one issue with severity greater than or equal to the given level: warning`. The PR has a `shellcheck` review comment with `SC2034` on each of the 3 canary paths.
- **[CI] The final run passes.** On the PR head without the canary commit, the `shellcheck` step passes. Its log has `Running shellcheck` and does not have `No matching files found to check.`
- **[CI] The merge-queue run checks.** On the `mq-working-branch-*` push run for this PR, the `shellcheck` step passes. Its log has `INPUT_REPORTER: github-pr-annotations` in the environment of the action script, and `Running shellcheck`. The action does not print the reviewdog command, but it prints its environment (today: `INPUT_REPORTER: github-pr-review` in the [merge-queue job 153382184038](https://github.com/DataDog/dd-trace-go/actions/runs/49786180060/job/153382184038)).
- **[review] Same rules in both places.** The `path` lines of the step and the roots in `scripts/shellcheck.sh` are the same. Both use `--external-sources --severity=warning` for pass 1, and `-f diff` with no other flag for pass 2.
