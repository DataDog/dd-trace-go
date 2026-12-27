#!/usr/bin/env bash

set -eu

report_error=0
BUILD_TAGS="${BUILD_TAGS:-}"
CORE_SHARD="${CORE_SHARD:-all}"
case "$CORE_SHARD" in
  all | gotesting | other) ;;
  *)
    echo "Invalid CORE_SHARD: $CORE_SHARD (expected all, gotesting, or other)" >&2
    exit 1
    ;;
esac

TEST_RESULTS="${TEST_RESULTS:-.}"
mkdir -p "$TEST_RESULTS"

GO_CMD="${GO_CMD:-go}"
echo "Running tests with $GO_CMD"

# Packages that don't support -shuffle on yet
NO_SHUFFLE_PATTERN="(github\.com/DataDog/dd-trace-go/v2/ddtrace/tracer|\
github\.com/DataDog/dd-trace-go/v2/internal/civisibility/utils|\
github\.com/DataDog/dd-trace-go/v2/instrumentation/appsec/dyngo|\
github\.com/DataDog/dd-trace-go/v2/instrumentation/httptrace)$"

# go list ./... lists the packages of the root module only. The contrib
# packages with a go.mod of their own are tested by ci_test_contrib.sh, and the
# ones without, such as contrib/confluentinc/confluent-kafka-go/kafkatrace,
# belong to the root module and are tested here.
GOTESTING_PKG="github.com/DataDog/dd-trace-go/v2/internal/civisibility/integrations/gotesting"
ALL_PACKAGES="$($GO_CMD list ./...)"
mapfile -t SHUFFLE_PACKAGES < <(grep -Ev "$NO_SHUFFLE_PATTERN" <<< "$ALL_PACKAGES" || true)
mapfile -t NO_SHUFFLE_PACKAGES < <(grep -E "$NO_SHUFFLE_PATTERN" <<< "$ALL_PACKAGES" || true)
if [[ ${#SHUFFLE_PACKAGES[@]} -eq 0 || ${#NO_SHUFFLE_PACKAGES[@]} -eq 0 ]]; then
  echo "go list ./... returned unexpected empty package group" >&2
  exit 1
fi

case "$CORE_SHARD" in
  gotesting)
    SELECTED_PACKAGES="$(printf '%s\n' "${SHUFFLE_PACKAGES[@]}" | grep -Fx "$GOTESTING_PKG")" || {
      echo "CORE_SHARD=$CORE_SHARD selected no packages: $GOTESTING_PKG not found" >&2
      exit 1
    }
    mapfile -t SHUFFLE_PACKAGES <<< "$SELECTED_PACKAGES"
    ;;
  other)
    SELECTED_PACKAGES="$(printf '%s\n' "${SHUFFLE_PACKAGES[@]}" | grep -Fxv "$GOTESTING_PKG")" || {
      echo "CORE_SHARD=$CORE_SHARD selected no packages" >&2
      exit 1
    }
    mapfile -t SHUFFLE_PACKAGES <<< "$SELECTED_PACKAGES"
    ;;
esac

# Build and cache covdata before parallel coverage runs to avoid ETXTBSY (golang/go#78204).
"$GO_CMD" tool -n covdata > /dev/null

# Set +e so that we run all test commands even if one fails
set +e

# Opt-in flaky-failure retry; only the dynamic-analysis workflow sets it. A
# rerun overwrites -coverprofile with its partial profile, so any caller that
# uploads coverage must leave RERUN_FAILS unset. gotestsum still exits non-zero
# when a test fails every attempt, and keeps each one in the JUnit XML.
# Only "" and "0" mean off; any other value is passed through verbatim, so a
# boolean-ish "true" fails gotestsum at flag-parse time rather than disabling
# retries.
# ${RERUN_ARGS[@]+...} guards bash 3.2, which treats "${ARR[@]}" on an empty
# array as unbound under `set -u` and aborts.
RERUN_ARGS=()
if [[ -n "${RERUN_FAILS:-}" && "${RERUN_FAILS}" != "0" ]]; then
  RERUN_ARGS=(--rerun-fails="${RERUN_FAILS}")
  echo "Retrying failed tests up to ${RERUN_FAILS} time(s); coverage from a rerun is not trustworthy"
fi

# Build the tags argument if BUILD_TAGS is set
TAGS_ARG="-tags="
if [[ -n "$BUILD_TAGS" ]]; then
  TAGS_ARG="-tags=$BUILD_TAGS"
  echo "Running tests for core packages with build tags: $BUILD_TAGS"
else
  echo "Running standard tests for core packages"
fi

# Same opt-in pattern as RERUN_ARGS: only the dynamic-analysis lanes set
# GO_TEST_TIMEOUT. A degraded runner can slow -race debug/deadlock
# instrumented binaries several-fold, exhausting Go's default 10m per-binary
# budget; --rerun-fails can't rescue a whole-binary timeout, so the lane raises
# it (30m). Unset keeps the default for every other caller.
TIMEOUT_ARGS=()
if [[ -n "${GO_TEST_TIMEOUT:-}" ]]; then
  TIMEOUT_ARGS=(-timeout="$GO_TEST_TIMEOUT")
  echo "Raising per-binary test timeout to ${GO_TEST_TIMEOUT}"
fi

gotestsum --raw-command ${RERUN_ARGS[@]+"${RERUN_ARGS[@]}"} --junitfile "${TEST_RESULTS}/gotestsum-report.xml" -- "$GO_CMD" test -json -v -race "$TAGS_ARG" -shuffle=on -coverprofile=coverage.txt -covermode=atomic ${TIMEOUT_ARGS[@]+"${TIMEOUT_ARGS[@]}"} "${SHUFFLE_PACKAGES[@]}"
test_exit=$?
[[ $test_exit -ne 0 ]] && report_error=1

if [[ "$CORE_SHARD" != "gotesting" ]]; then
  gotestsum --raw-command ${RERUN_ARGS[@]+"${RERUN_ARGS[@]}"} --junitfile "${TEST_RESULTS}/gotestsum-report-noshuffle.xml" -- "$GO_CMD" test -json -v -race "$TAGS_ARG" -coverprofile=coverage-noshuffle.txt -covermode=atomic ${TIMEOUT_ARGS[@]+"${TIMEOUT_ARGS[@]}"} "${NO_SHUFFLE_PACKAGES[@]}"
  test_exit=$?
  [[ $test_exit -ne 0 ]] && report_error=1

  cd ./internal/exectracetest
  gotestsum --raw-command ${RERUN_ARGS[@]+"${RERUN_ARGS[@]}"} --junitfile "${TEST_RESULTS}/gotestsum-report-exectrace.xml" -- "$GO_CMD" test -json -v -race "$TAGS_ARG" -coverprofile=coverage.txt -covermode=atomic ${TIMEOUT_ARGS[@]+"${TIMEOUT_ARGS[@]}"} ./...
  test_exit=$?
  [[ $test_exit -ne 0 ]] && report_error=1
fi

exit $report_error
