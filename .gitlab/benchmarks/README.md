# Benchmarks

This directory contains the configuration for the performance benchmarks that
run on the [Datadog Benchmarking Platform](https://datadoghq.atlassian.net/wiki/spaces/APMINT/pages/2419261562/Benchmarking+Platform)
via GitLab CI, plus the macrobenchmarks from the Speedlab project. Benchmarks
are split into complementary suites plus the shared performance-gate
configuration.

## Layout

- **`micro/`** — Go microbenchmarks (`go test -bench`) executed on every PR.
  Each PR is compared against a baseline (`main`) and the pipeline fails on
  regressions above the configured thresholds. See `micro/README.md` for how
  to add, run, or mark benchmarks as flaky, and how to run the pipeline
  locally with `bp-runner`.
- **`test-apps/`** — Long-running test applications (e.g. `unit-of-work`)
  used to capture profiles and validate behavior over extended runs
  (~10+ minutes). Triggered manually; useful for investigating issues that
  short benchmarks cannot reproduce.
- **`pr-gate.thresholds.yml`** — Regression thresholds enforced by the
  `pr-performance-gates` job for microbenchmark PR runs.

## Macrobenchmarks: Speedlab

The top-level `.gitlab-ci.yml` includes the Speedlab macrobenchmark jobs from
[`DataDog/apm-reliability/speedlab`](https://gitlab.ddbuild.io/DataDog/apm-reliability/speedlab)
in the `macrobenchmarks` stage. They measure this pipeline's commit: each
benchmark job builds the workload against `CI_COMMIT_SHA` on its own EC2 host,
and its convert job turns the results into Benchmarking Platform format.

| Include | Workload |
| --- | --- |
| `ci-sdk-go-go-prof-app.yml` | `go-prof-app` built with Orchestrion, against a no-tracer baseline |
| `ci-sdk-go-go-prof-app-matrix.yml` | `go-prof-app` on Go stable and oldstable, `io-bound`, `cpu-bound`, `cgo-cpu-bound` and `cpu-bound-x-client-ip`, with tracer, profiler and AppSec combinations |
| `ci-sdk-go-envoy-ext-proc.yml` | Envoy with the service extension (`ext_proc`) |
| `ci-sdk-go-haproxy-spoa.yml` | HAProxy with the SPOA agent |

The jobs are allowed to fail. Setting `SPEEDLAB_RUN=true` on a pipeline starts
them; `SPEEDLAB_RUN_JOBS`, a job-name regex, limits that to matching jobs and
leaves the others manual. The `workflow:rules` in `.gitlab-ci.yml` set these
variables per pipeline:

| Pipeline | Benchmark jobs started |
| --- | --- |
| `main`, daily schedule (05:00 UTC) | all |
| `release-v*` branches | all |
| `main`, any other pipeline (e.g. push) | `speedlab-go-go-prof-app` and the `speedlab-go-go-prof-app-matrix-stable-*` jobs |
| `graphite-base/*`, `mq-working-branch/*`, PRs and other branches, tags | none (manual) |

Convert and check jobs run after their benchmark job succeeds.

To start them on another pipeline, trigger it with
`/ddci trigger --variable SPEEDLAB_RUN=true`, optionally adding
`--variable SPEEDLAB_RUN_JOBS=/regex/` to start only the matching jobs.
Pipeline variables take precedence over the `workflow:rules` ones; on `main`,
a triggered pipeline still gets the `SPEEDLAB_RUN_JOBS` subset above unless it
also passes `--variable SPEEDLAB_RUN_JOBS=/.*/`.

`speedlab-check-*` jobs compare `go-prof-app` and the
`cgo-cpu-bound` matrix families with thresholds committed in Speedlab.
Suites, conditions and thresholds are maintained in Speedlab; see its
`docs/sdk-ci.md` and `docs/grid.md`.

## How it fits together

1. On every PR, `micro/gitlab-ci.yml` runs the microbenchmarks suite and
   compares results against `main` using `pr-gate.thresholds.yml`.
2. The Speedlab macrobenchmarks run against the pipeline's commit on `main`
   and release branches, and on demand elsewhere (manual, or
   `SPEEDLAB_RUN=true`).
3. `test-apps/test-apps.yml` provides manual jobs for deeper investigation
   when micro/macro signals are not sufficient.

The microbenchmark and test-apps suites pin their own CI image and run on
dedicated bare-metal GitLab runners to keep results stable:

- **Microbenchmarks** use `MICROBENCHMARKS_CI_IMAGE` and **test-apps** use `TESTAPPS_BENCHMARKS_CI_IMAGE`:
  `registry.ddbuild.io/ci/benchmarking-platform:dd-trace-go-<job-id>`,
  built from `micro/container/` (a `golang` base plus `bp-runner` tooling
  installed via `bp-install`).

For details on running, extending, or debugging a specific suite, see the
README inside each subdirectory.
