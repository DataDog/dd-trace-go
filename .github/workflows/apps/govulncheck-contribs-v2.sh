#!/bin/bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=.github/workflows/apps/go-retry.sh
source "${SCRIPT_DIR}/go-retry.sh"

# Use go.work as the authoritative module list — avoids nested test go.mod files.
# A process substitution would hide a failed list producer and permit a partial scan.
if ! module_list=$(grep -E '^\s+\./contrib/' go.work | awk '{print $1}') || [[ -z $module_list ]]; then
  echo "::error::no ./contrib/ modules found in go.work"
  exit 1
fi

modules=()
while IFS= read -r dir; do
  modules+=("$dir")
done <<< "$module_list"

failed=()
scanned=0
for dir in "${modules[@]}"; do
  case "$dir" in
    ./contrib/go-chi/chi | ./contrib/go-chi/chi/otelc)
      # GO-2026-4316 has no fix for chi v1; the SARIF job still scans these modules.
      # https://github.com/DataDog/dd-trace-go/issues/5116 tracks removal of chi v1.
      echo "::warning::skipping $dir: GO-2026-4316 has no fixed version for github.com/go-chi/chi v1"
      continue
      ;;
  esac

  echo "Checking $dir"
  scanned=$((scanned + 1))
  if ! retry_on_corruption govulncheck -C "$dir" ./...; then
    failed+=("$dir")
  fi
done

if [[ ${#failed[@]} -gt 0 ]]; then
  for dir in "${failed[@]}"; do
    echo "::error::govulncheck failed for $dir"
  done
  echo "${#failed[@]} of $scanned contrib modules failed"
  exit 1
fi

skipped=$((${#modules[@]} - scanned))
echo "govulncheck passed for $scanned contrib modules ($skipped skipped)"
