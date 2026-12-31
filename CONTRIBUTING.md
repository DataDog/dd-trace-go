# Contributing

Thanks for your interest in contributing! This is an open source project, so we appreciate community contributions.

Pull requests for bug fixes are welcome, but before submitting new features or changes to current functionalities [open an issue](https://github.com/DataDog/dd-trace-go/issues/new)
and discuss your ideas or propose the changes you wish to make. After a resolution is reached a PR can be submitted for review. PRs created before a decision has been reached may be closed.

For commit messages, try to use the same conventions as most Go projects, for example:

```text
contrib/database/sql: use method context on QueryContext and ExecContext

QueryContext and ExecContext were using the wrong context to create
spans. Instead of using the method's argument they were using the
Prepare context, which was wrong.

Fixes #113
```

## Pull Request Naming

Pull requests should follow [conventional commits](https://www.conventionalcommits.org/en/v1.0.0/) naming format with the following structure:

```text
<type>(scope): <description>
```

Where:

- **type**: The type of change (feat, fix, docs, style, refactor, test, chore)
- **scope**: The package or area affected (e.g., contrib/database/sql, ddtrace/tracer)
- **description**: A brief description of the change

Examples:

- `feat(contrib/http): add support for custom headers`
- `fix(ddtrace/tracer): resolve memory leak in span processor`


All new code is expected to be covered by tests.

## Continuous Integration on Pull Requests

We expect all PR checks to pass before we merge a PR.

The code coverage report has a target of 90%. This is the goal, but is not a hard requirement. Reviewers ultimately make the decision about code coverage and quality and will merge PRs at their discretion. Any divergence from the expected 90% should be communicated by the reviewers to the PR author.

Please feel free to comment on a PR if there is any difficulty or confusion about any of the checks.

### CI Workflows

Our CI pipeline includes several automated checks:

#### Static Checks Workflow

- **Copyright Check**: Verifies all files have proper copyright headers
- **CODEOWNERS Check**: Runs `scripts/check_codeowners.go` to verify every tracked file has an owner in [CODEOWNERS](./CODEOWNERS), and that GitHub and CI Visibility resolve that owner identically. The repository has no catch-all `*` entry, so a new top-level directory or root-level file is unowned until an entry is added. See [CODEOWNERS patterns](#codeowners-patterns) for the accepted syntax. Run locally with `make lint/misc`.
- **Generate Check**: Ensures generated code is up-to-date
- **Module Check**: Validates Go module consistency using `make fix-modules`
- **Lint Check**: Runs comprehensive linting using `golangci-lint`. Nested Go workspace modules (`contrib/*` and the others in `go.work`) are linted by `scripts/lint_go_modules.sh`. It lints only the modules with changed Go files and fails only on issues the change adds, because those modules still carry older findings.
- **Error-logging Lint**: Runs `make lint/errlog`, three `go vet`-compatible analyzers: `constantlogmsg` (rejects non-constant message arguments on `log.Error`, `log.Warn`, and the `telemetrylog.ReportError`/`ReportPanic`/`LogAndReportError`/`LogAndReportPanic` helpers — non-constant messages break dedup and, for the telemetry-reporting functions, risk leaking PII to Error Tracking), `telemetrysafety` (requires `slog.Any`/`slog.String` values passed to telemetry log calls to be PII-safe), and `logformatverbs` (flags unsafe `%v`/`%+v`/`%#v` usage). Run locally with `make lint/errlog`. Before adding a new `ReportError`/`ReportPanic` call site, read "When to report, and when not to" in [`internal/README.md`](./internal/README.md#telemetry) — the short version: our defect (not the caller's environment or externally-controlled input), swallowed, not per-span, and firing on the tracer's own startup/poll path rather than a customer request. `internal/telemetry/log/report_backend_test.go` and `internal/telemetry/telemetrytest.NewCapturingClient` decode the real wire payload offline, so a unit test can already assert the message, error type, stack trace, and dedup count for a new call site. Before merging one, still dogfood it against a real org with [`internal/apps/telemetry-errors`](./internal/apps/telemetry-errors/README.md) — that's for what a unit test genuinely can't verify: whether the production telemetry intake accepts the payload (tier 1) and whether the report actually lands and is searchable in the product (tier 2).
- **Lock Analysis**: Runs `checklocks` to detect potential deadlocks and race conditions
- **Cross-Compile Check**: Runs `scripts/cross_build.sh` to cross-compile the library for every [first class Go port](https://go.dev/wiki/PortingPolicy) (including 32-bit `linux/386`, `windows/386`, `linux/arm`), catching architecture-specific compile regressions. Run locally with `./scripts/cross_build.sh`. Packages that import `go-libddwaf` are skipped until it builds on 32-bit (see DataDog/go-libddwaf#227); they stay covered on 64-bit by the test matrix.

#### Unit and Integration Tests

- **Core Tests**: Tests the main library functionality, including that specific Error Tracking call
  sites (remote-config update-state JSON-parse errors in internal/remoteconfig, and the OTel-process-
  context site in internal/apps/telemetry-errors) produce well-formed telemetry payloads, and that
  sites which deliberately do *not* report (decision-maker parsing in ddtrace/tracer, verified by
  `TestParseDecisionMaker_MalformedValue_LogsLocallyWithoutReporting`; and storeConfig's memfd site in
  internal/apps/telemetry-errors, both externally-triggerable/customer-environment conditions rather
  than SDK defects) still log locally without reporting — see internal/apps/telemetry-errors/README.md
  for the full dogfooding process these regression tests automate tier 0 of.
- **Integration Tests**: Tests against real services using Docker
- **Contrib Tests**: Tests all third-party integrations
- **Race Detection**: Tests with Go race detector enabled

#### Generate Workflow

- **Code Generation**: Ensures all generated code is current and consistent

#### Config Audit Workflow

- **Config Audit**: Runs `make config-audit` to report the migration status of each `DD_*` environment-variable configuration relative to `internal/config`. The check is non-blocking — it does not prevent a PR from merging, but posts the audit results as a PR comment. Run locally with `make config-audit`.

#### Error Tracking Audit Workflow

- **Errtrack Audit**: `errtrack-audit.yml` runs `scripts/errtrackaudit` on pull requests that touch root-module code. It reports the `internal/log` `Error`/`Warn` call sites that have not adopted the Error Tracking reporting API, grouped by `CODEOWNERS` team and labeled with heuristic triage classifications. The check is non-blocking: it uploads the audit as an artifact and posts the results as a PR comment. Run locally with `make errtrack-audit`.

#### Customer Simulation Platform (CuSim)

- **CuSim Deployment**: Scheduled GitLab `deploy_to_reliability_env` (from the one-pipeline template) runs deploy [all Go apps](https://github.com/DataDog/datadog-reliability-env/tree/master/apps/go) to CuSim using the latest dd-trace-go release (`released`), the HEAD of `main` (`candidate`), and custom configurations (`experimental`). The job can be triggered by anyone, but CuSim resources are only accessible to Datadog internal contributors.

#### Release DORA Metrics

- **DORA Metrics**: Generates and publishes DORA metrics whenever a release tag is created to report the time, SHAs, and other tags for each release. This workflow cannot be manually triggered unless it fails the first time.

#### System Tests Workflow

- **Pinned reference**: `system-tests.yml` and `parametric-tests.yml` check out [DataDog/system-tests](https://github.com/DataDog/system-tests) at a fixed commit (`SYSTEM_TESTS_REF`) rather than tracking its default branch, so results stay reproducible across runs.
- **Automated bump**: `update-system-tests.yml` runs weekly and opens a PR bumping `SYSTEM_TESTS_REF` to the latest system-tests commit. Trigger it manually with `gh workflow run "Update System Tests"`, or preview the diff without opening a PR using `gh workflow run "Update System Tests" -f dry-run=true`.
- **Testing against a newer system-tests commit**: if your PR depends on a system-tests change merged after the current pin, either bump `SYSTEM_TESTS_REF` in your branch or re-run the workflow manually with `-f ref=<commit>`.

### Which checks run on a pull request

Most workflows only run when a change could plausibly affect them. Two mechanisms
do this, and which one applies is recorded in
[`.github/ci-components.yml`](./.github/ci-components.yml):

- A **`changes` job** classifies the pull request diff and the workflow's other
  jobs gate on its outputs with `if:`. Skipped jobs still report a check run, and
  the green-CI gate counts a `skipped` conclusion as a pass.
- A native **`on.pull_request.paths`** filter, for workflows scoped to one narrow
  area. A filtered-out workflow reports no check run at all.

`.github/ci-components.yml` maps every path in the repository to the CI work it
requires. It is ordered and first-match-wins, and the one rule that matters is:

> **A path matching no component enables every gate.**

The table is an allowlist of paths that are provably safe to skip, not a denylist
of expensive ones. A new directory is therefore fully tested by default, and
`make lint/misc` fails until someone classifies it — the same no-catch-all
discipline as [CODEOWNERS](#codeowners-patterns).

Some things worth knowing before editing the table:

- **Directory names are a poor proxy for impact.** Every `contrib/` module
  transitively imports 90-100 root-module packages, so a `ddtrace/tracer` change
  really does need all of them. Conversely `datastreams/options` is reachable from
  77 modules while the rest of `datastreams/` is reachable from 8. Check with
  `go list -deps` rather than guessing from the path.
- **`contrib/os/` has no `go.mod`.** It is root-module code living under a
  `contrib/` path, so it escalates to the full suite.
- The `dependent-modules` lists are measured facts, re-derived nightly by
  `go test -tags depgraph ./scripts/ciselect/` in the `Main Branch and Release
  Tests` workflow.
- The merge queue is not gated. Everything gating a pull request still runs in
  full on `mq-working-branch-*` before a commit can land on `main`, unless the
  queue deliberately excludes the lane (see [`.github/AGENTS.md`](./.github/AGENTS.md)).

To see what a change set resolves to, without pushing:

```shell
git diff --name-only origin/main...HEAD | go run ./scripts/ciselect -explain
```

If a workflow was skipped and you believe it should have run, that is a bug in
the table — open an issue or fix the component. To restore full CI for a
component without touching any workflow, set its `gates:` to `[ "@everything" ]`.

### CI Troubleshooting

Sometimes a pull request's checks will show failures that aren't related to its changes. When this happens, you can try the following steps:

1. Look through the GitHub Action logs for an obvious cause
2. Retry the test a few times to see if it flakes
3. For internal contributors, ask the #dd-trace-go channel for help
4. If you are not an internal contributor, [open an issue](https://github.com/DataDog/dd-trace-go/issues/new/choose) or ping @DataDog/apm-go

### Running CI Checks Locally

Before submitting a PR, you can run the same checks locally using make targets:

```shell
# Show all available targets
make help

# Install tools
make tools-install

# Run all linters (same as CI)
make lint

# Format code (recommended before committing)
make format

# Check module consistency
make fix-modules

# Run all tests
make test

# Run integration tests
make test-integration
```

You can also run scripts directly for more control:

```shell
# Run specific linting options
make lint

# Format specific file types
make format/go
make format/shell

# Run specific test configurations
make test/contrib
make test/appsec
```

### Reproducing CI locally

`make ci/run` runs one CI job end to end. The target starts CI's service containers, runs CI's entrypoint inside a container pinned to CI's Go version and Debian base, then stops the containers.

The container runs as a non-root user, like CI's runner. A test that asserts real permission enforcement then behaves the same locally as it does on CI.

`scripts/ci_runner_run.sh` copies your working tree into the container, and copies it back out again, instead of using a bind mount. The copy reflects whatever is on disk at run time, including uncommitted changes.

The copy excludes `.git`, so a commit made while a long run is in progress cannot be overwritten when results come back.

```shell
# Reproduce the test-core job
make ci/run JOB=core

# Reproduce one test-contrib chunk. CI splits contrib across 6 parallel jobs.
# Print the split to find the chunk that holds your module, then run that chunk.
make ci/contrib/chunks | grep gorilla/mux     # -> CHUNK=6
make ci/run JOB=contrib CHUNK=6

# Build tags work the same way as the workflow's `build_tags` input
make ci/run JOB=contrib CHUNK=6 BUILD_TAGS=deadlock

# Test against the other Go version in CI's matrix (default: 1.27)
make ci/run JOB=core GO_VERSION=1.26

# Run the steps one at a time
make ci/services                  # or SERVICES="mysql postgres redis" for a subset
make ci/core                      # or: make ci/contrib CHUNK=6
make ci/services/down
```

`make ci/services` binds the same host ports that CI uses, which include 3306, 5432, 6379, and 9126. If a local service already holds one of those ports, compose fails to bind.

`make ci/core` and `make ci/contrib` build the runner image on first use, through `make ci/runner/build`. They also cache Go's module and build data in named Docker volumes across runs. Remove those volumes with `make ci/cache/clean`.

The runner container forces `--platform linux/amd64` by default, matching CI's architecture. On Apple Silicon, this architecture runs under emulation. Emulation can multiply the wall-clock time of the `-race` detector CI's tests use. Override `CI_RUNNER_PLATFORM`, for example `make ci/run JOB=core CI_RUNNER_PLATFORM=linux/arm64`, for faster, less faithful local iteration.

Running `scripts/ci_test_core.sh` directly, outside the container, still needs bash 4 or later. macOS ships bash 3.2. `make ci/core` and `make ci/run` do not have this requirement, because the container ships bash 5.

To check the job graph, matrix expressions, or step logic before pushing, use [`act`](https://github.com/nektos/act) instead:

```shell
# Install act
brew install act

# Runs the generate.yml job: no services or credentials needed, start here
make act/generate

# static-checks.yml's jobs, minus the reviewdog-wrapped `lint` job (run `make lint/go` for that)
make act/static-checks

# unit-integration-tests.yml
make act/core-tests
make act/contrib-tests CHUNK=3   # find the chunk with `make ci/contrib/chunks`

# List every job act can see
make act/list
```

**By default, none of these test your uncommitted code.** Every checkout step in this repo's workflows pins an explicit `ref:`. That pin makes act's checkout fetch the last commit you *pushed* over the network, and it ignores your working tree. Use these targets to validate a workflow-YAML edit's mechanics. Use `make lint`, `make test`, or `make ci/run` to validate a code change instead. See [.github/act/README.md](./.github/act/README.md) for which workflows are runnable at all, and for the manual "push a scratch branch" recipe for the rare case where you need the real job graph exercised against your actual code.

#### On Apple Silicon

On arm64 macOS, the `ci/*` targets set `DOCKER_DEFAULT_PLATFORM=linux/amd64`. `scripts/test.sh` sets
the same variable for the root service containers.

Two reasons make the setting necessary. First, five of CI's images publish no arm64 manifest:
`elasticsearch:2`, `elasticsearch:5`, `elasticsearch:6.8.13`, `cimg/mysql:8.0`, and
`mssql/server:2019-latest`. Second, the other images do publish arm64 variants, and an arm64 variant
does not reproduce CI, because CI runs amd64.

The platform setting cannot fix two known failures:

- **`elasticsearch6` does not start.** The container exits 78 with `system call filters failed to
  install`, because the seccomp bootstrap check fails under emulation. Contrib tests that need
  Elasticsearch 6 cannot run locally.
- **`cassandra` exits 137.** The kernel OOM-killer stops the container. CI's service containers
  require more memory than a default Docker Desktop VM provides: five Elasticsearch JVMs at 750 MB of
  heap each, plus Cassandra and MSSQL.

Raise the memory that Docker Desktop grants the VM. As an alternative, start a subset with
`make ci/services SERVICES="…"`, then run your module directly.

If `make ci/services` reports `does not provide the specified platform`, an earlier pull cached the
image for the wrong architecture. `docker compose up` does not replace a cached image. To repair the
local image store, run `make ci/services/pull`.

#### Why the two compose files pin different versions

docker-compose.yaml and .github/testservices/docker-compose.yaml diverge on purpose. Do not converge them.

The root file serves local development, so it tracks current upstream versions and Dependabot can update its tags. The CI file holds old versions to cover compatibility matrices. These services must stay pinned: `cassandra`, `redis`, `consul`, `elasticsearch*`, `memcached`, `mysql`, and `postgres`. These pins keep coverage of versions that current images no longer represent. The `ignore` rules in [.github/dependabot.yml](./.github/dependabot.yml) enforce those pins and limit the CI file to digest-only refreshes.

### Reproducing the cross-repository test suites

Three workflows pass control to a harness in another repository, so this repository has no make target for them. Each harness already runs locally. Clone the harness and run it directly.

- **System tests** ([system-tests.yml](./.github/workflows/system-tests.yml)) and **parametric tests** ([parametric-tests.yml](./.github/workflows/parametric-tests.yml)) both check out [DataDog/system-tests](https://github.com/DataDog/system-tests) and call its `./build.sh` and `./run.sh`. To reproduce a failure, clone system-tests and put your dd-trace-go checkout into `binaries/dd-trace-go`. For parametric tests, run `TEST_LIBRARY=golang ./run.sh PARAMETRIC`. For system tests, run `./build.sh golang -i weblog -w <weblog-variant>`, then run `./run.sh <SCENARIO>`. Take the variant and the scenario from the name of the failing job. The system-tests repository documents its own prerequisites.
- **Lambda integration tests** ([lambda-integration-tests.yml](./.github/workflows/lambda-integration-tests.yml)) runs `contrib/aws/datadog-lambda-go/test/integration_tests/run_integration_tests.sh`. The script deploys to a Datadog-owned AWS sandbox through OIDC role chaining. You must have credentials for the AWS sandbox account.

### CODEOWNERS patterns

[CODEOWNERS](./CODEOWNERS) is read by two consumers that do not implement the same matching rules: GitHub, which follows gitignore semantics, and CI Visibility, which uses the simpler matcher in [internal/civisibility/utils](./internal/civisibility/utils/codeowners.go) to attribute test results to teams. A pattern the two interpret differently assigns the right reviewers while silently mis-attributing test ownership.

To keep them in agreement, entries are restricted to the subset on which both behave identically:

| Pattern | Meaning |
| --- | --- |
| `/path/to/dir/` | Anchored at the repository root, applies to everything beneath the directory. The trailing slash is required. |
| `/path/to/file.go` | Anchored at the repository root, matches exactly one file. |
| `/path/to/prefix*` | Anchored filename prefix. Matches files and directories whose names start with `prefix` in that directory, including contents of matching directories. Only one trailing `*` after a nonempty filename prefix is supported. |
| `*suffix` | Matches any path ending in `suffix`, at any depth. Only one leading `*` is supported, and the suffix may not contain `/`. |
| `prefix*suffix` | Matches any file or directory name that starts with `prefix` and ends with `suffix`, at any depth (for example `appsec_*.go`). Only one `*` is supported, and the pattern may not contain `/`. |

Later entries take precedence over earlier ones. There is no catch-all `*` entry: every path is owned explicitly, so **a new top-level directory or root-level file needs a new entry**. `make lint/misc` fails otherwise.

## Getting a PR Reviewed

We try to review new PRs within a week of them being opened. If more than two weeks have passed with no reply, please feel free to comment on the PR to bubble it up.

If a PR sits open for more than a month awaiting work or replies by the author, the PR may be closed due to staleness. If you would like to work on it again in the future, feel free to open a new PR and someone will review.

## Development Scripts

We provide several utility scripts in the `scripts/` directory to help with common development tasks:

### Code Quality Scripts

#### `make lint`

Runs all linters on the codebase to ensure code quality and consistency.

```shell
# Run all linters (default behavior, install tools)
make lint
```

The script runs:

- `goimports` for import formatting
- `golangci-lint` for comprehensive Go linting, in the root module and, through `scripts/lint_go_modules.sh`, in the nested workspace modules changed since `origin/main` (only new issues)
- `checklocks` for lock analysis (with error tolerance)

#### `make format`

Formats Go and shell files in the repository.

```shell
# Format both Go and shell files and install tools (default behavior)
make format

# Format Go files and install tools
make format/go

# Format shell files and install tools
make format/shell
```

#### `./scripts/checklocks.sh`

Analyzes lock usage patterns to detect potential deadlocks and race conditions.

```shell
# Install the managed checklocks binary
make tools-install

# Run checklocks on the default target (./ddtrace/tracer)
./scripts/checklocks.sh

# Run checklocks on a specific directory
./scripts/checklocks.sh ./path/to/target

# Run checklocks and ignore known issues
./scripts/checklocks.sh --ignore-known-issues
```

### Module Management Scripts

#### `make fix-modules`

Maintains Go module consistency across the repository by running `go mod tidy` on all modules and adding missing replace directives for local imports.

```shell
make fix-modules
```

This script:

- Runs the `fixmodules` tool to add missing replace directives
- Executes `go mod tidy` on all Go modules in the repository
- Updates the `go.work.sum` file

### Testing Scripts

#### `make test`

Enhanced testing script with improved output formatting and additional options.

```shell
# Run core tests only
make test/unit

# Run integration tests
make test/integration

# Run contrib tests
make test/contrib

# Run all tests
make test

# Run with AppSec enabled
make test/appsec
```

The script provides:

- Timestamped output for better debugging
- Early failure detection with clear error messages
- Automatic Docker service management for integration tests
- Support for Apple Silicon (M1/M2) Macs

#### Crashtracker

Run focused crashtracker tests with:

```shell
go test -race -count=1 ./crashtracker
```

The end-to-end tests intentionally crash helper processes and validate the
report received by a local intake stub.

## Style Guidelines

A set of [Style guidelines](https://github.com/DataDog/dd-trace-go/wiki/Style-guidelines) was added to our Wiki. Please spend some time browsing it.
It will help tremendously in avoiding comments and speeding up the PR process.

### Comments

Add comments only for non-obvious intent, trade-offs, or constraints the code can't carry. Don't narrate what the diff already shows.

### Local Development

For local development, use make targets as the primary interface:

```shell
# Instead of running golangci-lint directly
make lint

# Instead of running formatters manually
make format

# Instead of running go mod tidy manually
make fix-modules

# Install all development tools
make tools-install
```

For more specific control, you can use scripts directly:

```shell
# Run specific linting configurations
make lint --tools

# Format only specific file types
make format/go

# Run specific test types
make test/contrib
```

### Docker Alternative

If you prefer using Docker for linting:

```shell
docker run --rm -v $(pwd):/app -w /app golangci/golangci-lint:v1.63.3 golangci-lint run -v --timeout 5m
```

## Code quality

### Favor using internal implementations over external

When possible, prioritize creating or using internal implementations for repetitive work instead of importing a new dependency. The tracer already supports replacements for common Go packages. For example:

1. Logging: [internal/log](./internal/log) instead of `fmt`.
2. Locking: [internal/locking](./internal/locking) instead of `sync.mutex`.
3. OS: [internal/env](./internal/env) instead of `os.Getenv`. This is also available at [instrumentation/env](./instrumentation/env/) for those packages that cannot import internal modules.
4. Errors: [instrumentation/errortrace](./instrumentation/errortrace/) instead of `errors`.

### Favor string concatenation and string builders over fmt.Sprintf and its variants

[fmt.Sprintf](https://pkg.go.dev/fmt#Sprintf) can introduce unnecessary overhead when building a string. Favor [string builders](https://pkg.go.dev/strings#Builder), or simple string concatenation, `a + "b" + c` over `fmt.Sprintf` when possible, especially in hot paths.
Sample PR: <https://github.com/DataDog/dd-trace-go/pull/3365>

### Integrations

Please view our contrib [README.md](contrib/README.md) for information on integrations. If you need support for a new integration, please file an issue to discuss before opening a PR.

### Working with environment variables

When working with environment variables, direct use of `os.Getenv` and `os.LookupEnv` is not permitted. Instead, all environment variables must be validated against an [allowed list](./internal/env/supported_configurations.gen.go) using `env.Get` and `env.Lookup` from the [`internal/env`](./internal/env.go) package (or [`instrumentation/env`](./instrumentation/env/env.go) when working on contrib packages). This validation system helps us automatically detect newly introduced variables and ensures they are properly documented and tracked.

Tracer configuration belongs in `internal/config`, the single source of truth (see its [README](./internal/config/README.md)).

Once a new environment variable is added to the codebase, Datadog maintainers will also add it to Datadog's internal configuration registry for tracking and documentation purposes.

Upon each tracer release, new configuration keys are automatically tagged by the GitLab `update_central_configurations_version_range_v2` job (declared in [.gitlab-ci.yml](./.gitlab-ci.yml), extending the one-pipeline template pinned in [.gitlab/one-pipeline.locked.yml](./.gitlab/one-pipeline.locked.yml)) to track when they were introduced.

#### Overriding automatic test retries

`DD_CIVISIBILITY_FLAKY_RETRY_ENABLED` explicitly overrides the automatic test retries setting returned by the CI Visibility backend. When the variable is unset or has an invalid boolean value, the tracer preserves the backend setting. Set it to `true` to enable automatic test retries or `false` to disable them regardless of the backend setting. When the override enables retries that the backend disabled, the backend response provides no retry counts, so the budget comes from `DD_CIVISIBILITY_FLAKY_RETRY_COUNT` (default 5, ignored when duration-based retries are enabled; see below) and `DD_CIVISIBILITY_TOTAL_FLAKY_RETRY_COUNT` (default 1000).

#### Duration-based automatic test retries

`DD_CIVISIBILITY_DYNAMIC_ATR_ENABLED=true` makes automatic test retries pick each test's retry count from the duration of its first execution, and `DD_CIVISIBILITY_FLAKY_RETRY_COUNT` is ignored. It has no effect unless automatic test retries are enabled, and `DD_CIVISIBILITY_TOTAL_FLAKY_RETRY_COUNT` still caps the session. The durations use the Early Flake Detection buckets, but with inclusive upper bounds: up to 5s, up to 10s, up to 30s, up to 5m, and slower. By default each bucket takes the backend's Early Flake Detection slow test retries; buckets the backend leaves empty or at zero use 10, 5, 3, and 2, and tests slower than five minutes get one retry. `DD_CIVISIBILITY_EARLY_FLAKE_DETECTION_MAX_RETRIES` only limits Early Flake Detection and does not change these counts. `DD_CIVISIBILITY_DYNAMIC_ATR_BUCKETS` sets the five counts directly as comma-separated integers from 1 to 20, in bucket order, for example `3,2,1,1,1`. An empty value is the same as unset; any other invalid value logs a warning and falls back to the counts above.

#### Code coverage report flags

`DD_CODE_COVERAGE_FLAGS` attaches a comma-separated list of flags to uploaded code coverage reports. Whitespace around each flag is trimmed, empty entries are discarded, and order and duplicate flags are preserved. A maximum of 32 normalized flags is accepted; if the value contains more, the report is uploaded without flags and a warning is logged.

#### Disabling AppSec features

`DD_APPSEC_DISABLE_FEATURES` takes a comma-separated, case-insensitive list of AppSec feature names that are not started, e.g. `DD_APPSEC_DISABLE_FEATURES=http,grpc`. Accepted names are `http`, `grpc`, `graphql`, `user`, `sqli`, `lfi`, `cmdi`, and `ssrf`. Disabling `http` or `grpc` also stops the WAF from evaluating their request and response data, including HTTP bodies and gRPC messages. The `waf` and `trace` features are required and cannot be disabled; they, and unknown names, are ignored with a warning. See [internal/appsec/README.md](./internal/appsec/README.md) for the feature list.

#### Adding new environment variables using configinverter

The `configinverter` tool provides a command to add new environment variable keys to the `supported_configurations.json` file and regenerate the corresponding Go code.

```sh
go run ./scripts/configinverter/main.go add DD_MY_NEW_KEY
```

`add`, like test auto-detection (below), writes `FIX_ME` placeholders for the key's `type` and `default` in the JSON file. Replace them, set `"sensitive": true` for keys whose values are secrets so configuration telemetry omits them, then run `go run ./scripts/configinverter/main.go generate` again.

After adding it to the codebase the key also needs to be added to the [registry](https://feature-parity.us1.prod.dog/#/configurations?viewType=configurations) by an **internal contributor**.
If the key already exists in the registry because another language already registered it this step can be skipped.
Not adding the key to the registry will fail the CI step in charge of checking the local file against the registry.

#### Auto-detection via tests

All environment variables should be read at least once by a test. When this happens, a helper automatically detects the usage and adds the variable to the [JSON configuration file](./internal/env/supported_configurations.json). Since the variable isn't yet present in the generated code, it won't read any actual environment values initially, but it will be recorded for code generation.

Note that CI jobs will fail if new keys are detected but not properly generated into the code.

You can check for keys that have been added to the JSON file but not yet generated into code:

```sh
go run ./scripts/configinverter/main.go check
```

After the first test run that detects your new environment variable, regenerate the code:

```sh
go run ./scripts/configinverter/main.go generate
```

After adding it to the codebase the key also needs to be added to the [registry](https://feature-parity.us1.prod.dog/#/configurations?viewType=configurations) by an **internal contributor**.
If the key already exists in the registry because another language already registered it this step can be skipped.
Not adding the key to the registry will fail the CI step in charge of checking the local file against the registry.

#### Handling related CI failures

The GitLab `validate_supported_configurations_v2_local_file` job validates the JSON file content against Datadog's [configuration registry](https://feature-parity.us1.prod.dog/#/configurations?viewType=configurations) to ensure every configuration key is properly registered and documented. If keys are missing from the registry, the job will fail and display the list of missing keys in the output. These keys must be added to the internal registry by Datadog maintainers for the check to pass, the key will need to be documented before merging the PR onto main.

Additionally, multiple CI jobs include a [step](./.github/actions/supported_configurations_validation/action.yml) that checks for newly discovered environment variables during test execution and will fail if keys are missing from the generated list. To resolve this failure, use one of the two methods described above to add the key to the generated list.

### Adding Go Modules

When adding a new dependency, especially for `contrib/` packages, prefer the minimum secure versions of any modules rather than the latest versions. This is to avoid forcing upgrades on downstream users for modules such as `google.golang.org/grpc` which often introduce breaking changes within minor versions.

This repository used to omit many dependencies from the `go.mod` file due to concerns around version compatibility [(ref)](https://github.com/DataDog/dd-trace-go/issues/810). As such, you may have configured git to ignore changes to `go.mod` and `go.sum`. To undo this, run

```shell
git update-index --no-assume-unchanged go.*
```

### Upgrading Go Modules

Please also see the section about "Adding Go modules" when it comes to selecting the minimum secure versions of a module rather than the latest versions.

Then start by updating the main `go.mod` file, e.g. by running a `go get` command in the root of the repository like this:

```
go get <import-path>@<new-version>
```

Then run the following commands to update all `go.mod` and `go.sum` files in the repository:

```
make fix-modules
make generate
```

This is necessary because dd-trace-go is a multi-module repository.

### Benchmarks

On a PR, CI runs the registered benchmarks that the change can affect, and comments the results into the PR. See
[`.gitlab/benchmarks/micro/README.md`](./.gitlab/benchmarks/micro/README.md) for how CI selects them.

#### Adding a new benchmark

To register a benchmark, edit [`.gitlab/benchmarks/micro/gitlab-ci.yml`](./.gitlab/benchmarks/micro/gitlab-ci.yml)
and append your top-level benchmark function name (e.g. `BenchmarkMyThing`) to the `BENCHMARKS` variable of one of the
`microbenchmarks-N` groups, using the pipe character (`|`) as the separator.

A few things to keep in mind:

- The value is a top-level benchmark function name (`func BenchmarkMyThing(b *testing.B)`), not a sub-benchmark. It is
  matched with `go test -bench ^BenchmarkMyThing$`, so all of its `b.Run` sub-benchmarks run and are reported individually.
  If more than one package declares the name, see the micro README for the `dir.BenchmarkMyThing` form.
- The benchmark must live in a package that isn't excluded by the runner (it skips `orchestrion`, `civisibility`,
  `scripts`, and `tools`).
- Keep at most `44 / CPUS_PER_BENCHMARK` entries per group (the groups run in parallel across the job's CPUs). Add your
  entry to the smallest group, or create a new `microbenchmarks-N` group if they are full.
- Every benchmark group must appear in the `pr-performance-gates` job's `needs` list, so the gate waits for all
  result uploads. When adding a group, update that list; `go test ./scripts/ciselect/` checks this requirement.
- A benchmark that is new relative to `main` has no baseline, so the runner skips its comparison on the introducing PR and
  starts gating it from the next PR onward.

### Goroutine Leaks

Some core packages are using [uber-go/goleak](https://github.com/uber-go/goleak) to detect goroutine leaks.

To isolate the leak to a single test, you can use the bash script from the goleak README.

If you are experiencing a leak failure in CI that doesn't seem to reproduce locally, try running a local datadog agent. Some test failures only appear when http connections to the agent are created and become idle after the test completes.

Last but not least, you might find a goroutine leak with an unhelpful stack trace:

```
Goroutine 92554 in state IO wait, with internal/poll.runtime_pollWait on top of the stack:
internal/poll.runtime_pollWait(0x7f46dcd5b368, 0x72)
 /opt/hostedtoolcache/go/1.23.11/x64/src/runtime/netpoll.go:351 +0x85
...
net/http.(*persistConn).readLoop(0xc0041c8b40)
 /opt/hostedtoolcache/go/1.23.11/x64/src/net/http/transport.go:2205 +0x354
created by net/http.(*Transport).dialConn in goroutine 92609
 /opt/hostedtoolcache/go/1.23.11/x64/src/net/http/transport.go:1874 +0x29b4
```

In this case, consider editing the stdlib code (e.g. `http/transport.go:1874`) to print a stack trace at the location where the goroutine is being created:

```go
fmt.Printf("Leak start at stack=%s\n", string(debug.Stack()))
```

In practice, leaks often go through `http.(*Client).Do`, so that can be a good place to instrument as well.

Following the advice above, most goroutine leaks should be easy to debug and fix.
