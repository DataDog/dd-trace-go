#!/usr/bin/env bash
# Cross-compile dd-trace-go for every first-class Go port to catch
# architecture-specific compile regressions (e.g. 32-bit size assertions,
# issue #4984). Runs on a normal amd64 runner — portability is a compile-time
# property, so no native 32-bit machine is needed.
#
# CGO is disabled: this is a pure-Go portability smoke test. cgo paths are
# covered by the native multi-OS test matrix (multios-unit-tests.yml).
#
# Packages importing go-libddwaf are skipped: it does not yet build on 32-bit
# ports (upstream fix: DataDog/go-libddwaf#227). They are still
# built and tested on 64-bit by the native matrix. Test-only packages are
# skipped (nothing to build, and they error when passed explicitly to go build).
#
# Usage: ./scripts/cross_build.sh [--list-ports | GOOS/GOARCH ...]
# With no arguments, builds all default first-class ports below. Passing one or
# more GOOS/GOARCH arguments overrides the default list; --list-ports prints it.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=.github/workflows/apps/go-retry.sh
source "${SCRIPT_DIR}/../.github/workflows/apps/go-retry.sh"

# First-class ports: https://go.dev/wiki/PortingPolicy
platforms=(
  linux/386 linux/amd64 linux/arm linux/arm64
  darwin/amd64 darwin/arm64
  windows/386 windows/amd64
)
if [[ $# -eq 1 && $1 == "--list-ports" ]]; then
  printf '%s\n' "${platforms[@]}"
  exit 0
fi
if [[ $# -gt 0 ]]; then
  platforms=("$@")
fi
for p in "${platforms[@]}"; do
  if [[ ! $p =~ ^[^/[:space:]]+/[^/[:space:]]+$ ]]; then
    echo "invalid port: $p (expected GOOS/GOARCH)" >&2
    exit 1
  fi
done

pkgs_file=$(mktemp)
trap 'rm -f "$pkgs_file"' EXIT
retry_on_corruption_to_file "$pkgs_file" go list -f '{{.ImportPath}}|{{if .GoFiles}}Y{{end}}|{{join .Deps " "}}' ./...
mapfile -t pkgs < <(awk -F'|' '$2 == "Y" && $3 !~ /go-libddwaf/ { print $1 }' "$pkgs_file")
[[ ${#pkgs[@]} -gt 0 ]] || {
  echo "no packages discovered" >&2
  exit 1
}
echo "Cross-compiling ${#pkgs[@]} package(s) across ${#platforms[@]} port(s)"

rc=0
for p in "${platforms[@]}"; do
  if GOOS="${p%/*}" GOARCH="${p#*/}" CGO_ENABLED=0 retry_on_corruption go build "${pkgs[@]}"; then
    echo "ok   $p"
  else
    echo "FAIL $p"
    rc=1
  fi
done
exit "$rc"
