#!/bin/bash

set +e

# This script is used to test the contrib submodules in the apps directory.
# It is run by the GitHub Actions CI workflow defined in
# .github/workflows/unit-integration-tests.yml.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=.github/workflows/apps/go-retry.sh
source "${SCRIPT_DIR}/../.github/workflows/apps/go-retry.sh"

[[ -d ./contrib ]] || exit 0

# See issue #5815.
[[ "$1" == default ]] && export GOWORK=off

BUILD_TAGS="${BUILD_TAGS:-}"

if [ $# -eq 2 ]; then
  CONTRIBS="$2"
  INSTRUMENTATION_SUBMODULES=""
else
  CONTRIBS=$(find ./contrib -mindepth 2 -type f -name go.mod -exec dirname {} \;)
  INSTRUMENTATION_SUBMODULES=$(find ./instrumentation -mindepth 2 -type f -name go.mod -exec dirname {} \;)
fi

export DD_APPSEC_ENABLED=1
export DD_APPSEC_WAF_TIMEOUT=1m
export __DD_TRACE_SQL_TEST=true

report_error=0

run_gotestsum_with_covdata() {
  # Build and cache covdata before parallel coverage runs to avoid ETXTBSY (golang/go#78204).
  # Runs inside retry_on_corruption so a cache wipe on retry still warms covdata.
  go tool -n covdata > /dev/null || return 1
  gotestsum "$@"
}

# Opt-in flaky-failure retry; see ci_test_core.sh for the coverprofile,
# off-switch and bash 3.2 caveats. Packages move to --packages below because --rerun-fails
# rejects them as go test args after `--`.
RERUN_ARGS=()
if [[ -n "${RERUN_FAILS:-}" && "${RERUN_FAILS}" != "0" ]]; then
  RERUN_ARGS=(--rerun-fails="${RERUN_FAILS}")
  echo "Retrying failed tests up to ${RERUN_FAILS} time(s); coverage from a rerun is not trustworthy"
fi

# Build the tags argument if BUILD_TAGS is set
TAGS_ARG="-tags="
if [[ -n "$BUILD_TAGS" ]]; then
  TAGS_ARG="-tags=$BUILD_TAGS"
  echo "Running contrib tests with build tags: $BUILD_TAGS"
else
  echo "Running standard contrib tests"
fi

smoke_upgrade() {
  # set +e is in effect, so capture dependency-upgrade/tidy failures explicitly — otherwise a
  # failed `go get -u` (the whole point of smoke mode) would be silently ignored as long as the
  # tests still happen to pass.
  #
  # Dependency versions `go get -u` must not upgrade to: it picks the latest version
  # that is not excluded, so later releases are still tested. Remove an entry once a
  # later release fixes it.
  # - github.com/valyala/fasthttp@v1.82.0 releases a hijacked RequestCtx when the
  #   response closes the connection (valyala/fasthttp#2653), which
  #   TestAppSecHijackAdaptorKeepsContext catches.
  if ! go mod edit -exclude=github.com/valyala/fasthttp@v1.82.0 go.mod; then
    report_error=1
    return 1
  fi
  retry_on_corruption go get -u -t ./... || report_error=1
}

# record_smoke_versions writes the Go version and the module versions a contrib was just
# tested with to $TEST_RESULTS/smoke-versions/<id>.txt, for scripts/gensupportedversions.
# The first line names the contrib directory, the second the Go version, and each other
# line is "<module path> <version>".
record_smoke_versions() {
  local dir="${1#./}"
  local out="${TEST_RESULTS}/smoke-versions/$2.txt"
  mkdir -p "${TEST_RESULTS}/smoke-versions"
  {
    echo "contrib ${dir%/}"
    echo "go $(go env GOVERSION)"
    go list -m -f '{{if .Replace}}{{.Path}} {{.Replace.Version}}{{else}}{{.Path}} {{.Version}}{{end}}' all
  } > "${out}.tmp" && mv "${out}.tmp" "${out}"
}

for contrib in $CONTRIBS; do
  echo "Testing contrib module: $contrib"
  contrib_id=$(echo "$contrib" | sed 's/^\.\///g;s/[\/\.]/_/g')
  # Track this contrib's errors apart from the others, to record only passing contribs.
  previous_error=$report_error
  report_error=0
  cd "$contrib" || exit 1
  if [[ "$1" = "smoke" ]]; then
    smoke_upgrade
  fi
  if [[ "$1" = "smoke" && "$contrib" = "./contrib/k8s.io/client-go/" ]]; then
    # This is a temporary workaround due to this issue in apimachinery: https://github.com/kubernetes/apimachinery/issues/190
    # When the issue is resolved, this line can be removed.
    retry_on_corruption go get k8s.io/kube-openapi@v0.0.0-20250628140032-d90c4fd18f59 || report_error=1
    # Another temporary workaround caused by the upgrade introduced by this commit: https://github.com/kubernetes/client-go/commit/f4d210639bbc61f2f2a8596662d7ad50abaa6544
    retry_on_corruption go get k8s.io/client-go@v0.35.0 || report_error=1
  fi
  if [[ "$1" = "smoke" && "$contrib" = "./contrib/gin-gonic/gin/" ]]; then
    # Temporary workaround, see: https://github.com/gin-gonic/gin/issues/4441
    retry_on_corruption go get github.com/quic-go/qpack@v0.5.1 || report_error=1
  fi
  retry_on_corruption go mod tidy || report_error=1
  retry_on_corruption run_gotestsum_with_covdata ${RERUN_ARGS[@]+"${RERUN_ARGS[@]}"} --junitfile "${TEST_RESULTS}/gotestsum-report-$contrib_id.xml" --packages=./... -- -v -race "$TAGS_ARG" -coverprofile="coverage-$contrib_id.txt" -covermode=atomic
  test_exit=$?
  [[ $test_exit -ne 0 ]] && report_error=1
  if [[ "$1" = "smoke" && $report_error -eq 0 ]]; then
    record_smoke_versions "$contrib" "$contrib_id" || echo "Failed to record the smoke-test versions of $contrib"
  fi
  report_error=$((previous_error | report_error))
  cd - > /dev/null || exit 1
done

for mod in $INSTRUMENTATION_SUBMODULES; do
  echo "Testing instrumentation submodule: $mod"
  mod_id=$(echo "$mod" | sed 's/^\.\///g;s/[\/\.]/_/g')
  cd "$mod" || exit 1
  if [[ "$1" = "smoke" ]]; then
    smoke_upgrade
  fi
  retry_on_corruption run_gotestsum_with_covdata ${RERUN_ARGS[@]+"${RERUN_ARGS[@]}"} --junitfile "${TEST_RESULTS}/gotestsum-report-$mod_id.xml" --packages=./... -- -v -race "$TAGS_ARG" -coverprofile="coverage-$mod_id.txt" -covermode=atomic
  test_exit=$?
  [[ $test_exit -ne 0 ]] && report_error=1
  cd - > /dev/null || exit 1
done

exit $report_error
