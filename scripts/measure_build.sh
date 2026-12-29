#!/usr/bin/env bash
# Unless explicitly stated otherwise all files in this repository are licensed
# under the Apache License Version 2.0.
# This product includes software developed at Datadog (https://www.datadoghq.com/).
# Copyright 2026 Datadog, Inc.
set -euo pipefail

# measure_build.sh — measure build time and binary size for Orchestrion integration samples
#
# Usage: scripts/measure_build.sh [OPTIONS]
#
# Options:
#   --sample NAME         Sample to build (default: net_http)
#   --mode MODE           Build mode: standard, orchestrion, or otelc (required)
#   --output PATH         Output JSON file path (default: stdout)
#   --cache MODE          Build cache: cold or warm (default: cold)
#   --repeats N           Number of build repeats (default: 3)
#   -h, --help            Show this help message
#
# Output JSON includes all build_duration_samples (one per repeat) and a single
# binary_size_bytes taken from the last build. In standard mode, if `gsa`
# (go-size-analyzer) is on PATH, the JSON also includes dependency_sizes: the
# top 10 vendor (third-party) packages contributing to that binary's size,
# attributing size to specific dependencies instead of just the binary total.
#
# Examples:
#   scripts/measure_build.sh --sample net_http --mode standard
#   scripts/measure_build.sh --sample net_http --mode orchestrion --output /tmp/metrics.json

usage() {
  cat << EOF
Usage: $(basename "${BASH_SOURCE[0]}") [OPTIONS]

Measure build time and binary size for Orchestrion integration samples.
Cold builds measure full compilation cost. Warm builds reuse the Go build cache.

Options:
  --sample NAME         Sample to build (default: net_http)
  --mode MODE           Build mode: standard, orchestrion, or otelc (required)
  --output PATH         Output JSON file path (default: stdout)
  --cache MODE          Build cache: cold or warm (default: cold)
  --repeats N           Number of build repeats (default: 3)
  -h, --help            Show this help message

Examples:
  $(basename "${BASH_SOURCE[0]}") --sample net_http --mode standard
  $(basename "${BASH_SOURCE[0]}") --sample net_http --mode orchestrion --output /tmp/metrics.json
EOF
  exit 0
}

message() {
  echo "[$(date '+%Y-%m-%d %H:%M:%S')] $*" >&2
}

die() {
  message "ERROR: $*"
  exit 1
}

# Defaults
SAMPLE="net_http"
MODE=""
OUTPUT=""
REPEATS=3
CACHE_MODE="cold"

# Parse arguments
while [[ $# -gt 0 ]]; do
  case "$1" in
    --sample)
      SAMPLE="$2"
      shift 2
      ;;
    --mode)
      MODE="$2"
      shift 2
      ;;
    --output)
      OUTPUT="$2"
      shift 2
      ;;
    --cache)
      CACHE_MODE="$2"
      shift 2
      ;;
    --repeats)
      REPEATS="$2"
      shift 2
      ;;
    -h | --help)
      usage
      ;;
    *)
      die "Unknown argument: $1"
      ;;
  esac
done

# Validate required arguments
if [[ -z "$MODE" ]]; then
  die "--mode is required (standard, orchestrion, or otelc)"
fi

if [[ "$MODE" != "standard" && "$MODE" != "orchestrion" && "$MODE" != "otelc" ]]; then
  die "--mode must be 'standard', 'orchestrion', or 'otelc', got: $MODE"
fi

if [[ "$CACHE_MODE" != "cold" && "$CACHE_MODE" != "warm" ]]; then
  die "--cache must be 'cold' or 'warm', got: $CACHE_MODE"
fi

if [[ ! "$REPEATS" =~ ^[1-9][0-9]*$ ]]; then
  die "--repeats must be a positive integer, got: $REPEATS"
fi

# Match the integration workflows for module resolution and cache ownership.
export GOWORK=off
export GOCACHEPROG=""

# Find repo root
REPO_ROOT="$(git rev-parse --show-toplevel)"
INTEGRATION_DIR="$REPO_ROOT/internal/orchestrion/_integration"

# Validate sample exists
if [[ ! -d "$INTEGRATION_DIR/$SAMPLE" ]]; then
  die "Sample directory not found: $INTEGRATION_DIR/$SAMPLE"
fi

# Output directory for binaries
OUT_DIR="$(mktemp -d)"
trap 'rm -rf "$OUT_DIR"' EXIT

message "Build configuration:"
message "  Sample: $SAMPLE"
message "  Mode: $MODE"
message "  Repeats: $REPEATS"
message "  Integration dir: $INTEGRATION_DIR"
message "  Output dir: $OUT_DIR"

cd "$INTEGRATION_DIR" || die "Failed to cd to $INTEGRATION_DIR"

# Retry helper for the untimed, network-bound steps below. They talk to the module proxy and
# the checksum database, and none are retried by the go command itself (golang/go#28194), so a
# single dropped HTTP/2 stream part-way through would otherwise fail the whole measurement.
# shellcheck source=.github/workflows/apps/go-retry.sh
source "$REPO_ROOT/.github/workflows/apps/go-retry.sh"

# HTTP/2 is off for module fetches only. It avoids INTERNAL_ERROR resets.
# http2client=0 goes last because Go uses the last value of a repeated GODEBUG key.
fetch_go() {
  retry_on_corruption env "GODEBUG=${GODEBUG:+$GODEBUG,}http2client=0" go "$@"
}

# Warm module cache (untimed)
message "Warming module download cache..."
fetch_go mod download || die "go mod download failed"

# For orchestrion mode, ensure the binary is installed (untimed)
if [[ "$MODE" == "orchestrion" ]]; then
  message "Installing orchestrion binary..."
  fetch_go install "github.com/DataDog/orchestrion" || die "Failed to install orchestrion"
  ORCHESTRION_VERSION="$(go list -m -f '{{.Version}}' github.com/DataDog/orchestrion)"
  message "  Orchestrion version: $ORCHESTRION_VERSION"
fi

# For otelc mode, clone and install the otelc binary (untimed)
if [[ "$MODE" == "otelc" ]]; then
  OTELC_VERSION="${OTELC_VERSION:?pin from .github/workflows/otelc.yml, set by the workflow}"
  if command -v otelc &> /dev/null; then
    message "Using otelc already on PATH..."
  else
    message "Installing otelc binary..."
    fetch_go install "go.opentelemetry.io/otelc/tool/cmd/otelc@$OTELC_VERSION" || die "Failed to install otelc"
  fi
  message "  Otelc version: $OTELC_VERSION"
fi

# Get Go version
GO_VERSION="$(go version | awk '{print $3}' | sed 's/go//')"
message "  Go version: $GO_VERSION"

if [[ "$CACHE_MODE" == "warm" ]]; then
  GOCACHE="${GOCACHE:-$(go env GOCACHE)}"
  export GOCACHE
fi

# Build function
do_build() {
  local bin_path="$OUT_DIR/$SAMPLE-$MODE.test"

  if ! rm -f "$bin_path"; then
    message "  Failed to remove previous binary; recording null metrics for this run"
    echo "null null"
    return 1
  fi
  if [[ "$CACHE_MODE" == "cold" ]]; then
    message "Cleaning build cache..."
    if ! go clean -cache >&2; then
      message "  Failed to clean build cache; recording null metrics for this run"
      echo "null null"
      return 1
    fi
  fi
  # Invocation artifacts must not carry over, even when Go's build cache does.
  local otelc_work="$OUT_DIR/otelc-work"
  if ! rm -rf "$otelc_work"; then
    message "  Failed to clean otelc work directory; recording null metrics for this run"
    echo "null null"
    return 1
  fi

  # Timed build
  message "Building $SAMPLE with $MODE toolchain..."
  local start_time
  start_time=$(date +%s.%N 2> /dev/null || date +%s)

  local build_status=0
  if [[ "$MODE" == "standard" ]]; then
    go test -c -o "$bin_path" "./$SAMPLE" || build_status=$?
  elif [[ "$MODE" == "orchestrion" ]]; then
    go test -c -toolexec='orchestrion toolexec' -o "$bin_path" "./$SAMPLE" || build_status=$?
  else
    otelc --work-dir "$otelc_work" go test -c -o "$bin_path" "./$SAMPLE" || build_status=$?
  fi >&2

  if [[ "$build_status" -ne 0 ]]; then
    message "  Build failed ($MODE, exit $build_status); recording null metrics for this run"
    echo "null null"
    return 1
  fi

  local end_time
  end_time=$(date +%s.%N 2> /dev/null || date +%s)
  local duration
  duration=$(awk "BEGIN {print $end_time - $start_time}")

  # Binary size
  local size
  if ! size=$(stat -c %s "$bin_path" 2> /dev/null || stat -f %z "$bin_path" 2> /dev/null); then
    message "  Failed to stat binary; recording null size for this run"
    echo "$duration null"
    return 1
  fi

  message "  Duration: ${duration}s"
  message "  Size: $size bytes"
  if ! mv -f "$bin_path" "$OUT_DIR/last-good.test"; then
    message "  Failed to preserve built binary; recording null size for this run"
    echo "$duration null"
    return 1
  fi

  echo "$duration $size"
}

# A failed build or stat is not fatal: do_build reports it as "null null" (or
# "<duration> null"), which we record as null in the output.
message "Performing $REPEATS builds..."
durations=()
size="null"
failures=0
for i in $(seq 1 "$REPEATS"); do
  message "Build $i/$REPEATS:"
  build_output="$(do_build)" || failures=$((failures + 1))
  read -r d s <<< "$build_output"
  durations+=("$d")
  if [[ "$s" != "null" ]]; then
    size="$s"
  fi
done
message "Durations: ${durations[*]}, size: $size bytes"
if [[ "$failures" -gt 0 ]]; then
  message "WARNING: $failures/$REPEATS build(s) failed; recorded as null in output"
fi

# Dependency size attribution (standard mode only — orchestrion mode builds the
# same source, so re-running the analysis there would just duplicate this data)
DEPENDENCY_SIZES="[]"
bin_path="$OUT_DIR/last-good.test"
if [[ "$MODE" == "standard" && "$size" != "null" && -f "$bin_path" ]] && command -v gsa &> /dev/null; then
  message "Attributing binary size to dependencies with gsa..."
  gsa_json="$OUT_DIR/gsa.json"
  if gsa "$bin_path" -f json --compact --no-disasm -o "$gsa_json"; then
    DEPENDENCY_SIZES=$(jq '[
      .packages
      | to_entries
      | map(select(.value.type == "vendor"))
      | sort_by(-.value.size)
      | .[0:10]
      | .[]
      | { name: .key, metric_key: (.key | ascii_downcase | gsub("[^a-z0-9_]+"; "_")), size_bytes: .value.size }
    ]' "$gsa_json")
  else
    message "  gsa analysis failed; continuing without dependency_sizes"
  fi
else
  message "Skipping dependency attribution (gsa not found or mode is not standard)"
fi

# Build JSON output — durations as array, size as single value
message "Generating JSON output..."
DURATION_ARRAY=$(printf '%s\n' "${durations[@]}" | jq -R 'if . == "null" then null else tonumber end' | jq -s '.')
JSON=$(jq -n \
  --arg sample "$SAMPLE" \
  --arg mode "$MODE" \
  --arg cache_mode "$CACHE_MODE" \
  --argjson durations "$DURATION_ARRAY" \
  --argjson size "$size" \
  --argjson dependency_sizes "$DEPENDENCY_SIZES" \
  --arg go_version "$GO_VERSION" \
  '{ sample: $sample, mode: $mode, cache_mode: $cache_mode, metrics: { build_duration_samples: $durations, binary_size_bytes: $size, dependency_sizes: $dependency_sizes }, go_version: $go_version }')

# Add orchestrion version if in orchestrion mode
if [[ "$MODE" == "orchestrion" ]]; then
  JSON=$(echo "$JSON" | jq --arg orch_version "$ORCHESTRION_VERSION" '. + {orchestrion_version: $orch_version}')
fi

# Add otelc version if in otelc mode
if [[ "$MODE" == "otelc" ]]; then
  JSON=$(echo "$JSON" | jq --arg otelc_version "$OTELC_VERSION" '. + {otelc_version: $otelc_version}')
fi

# Output
if [[ -z "$OUTPUT" ]]; then
  echo "$JSON"
else
  echo "$JSON" > "$OUTPUT"
  message "Wrote JSON to $OUTPUT"
fi

message "Done."

[[ "$failures" -lt "$REPEATS" ]] || exit 1
