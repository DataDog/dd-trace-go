#!/usr/bin/env bash

set -o pipefail
export LC_ALL=C

# Keep the roots and flags in sync with .github/workflows/static-checks.yml.
if [[ ! -d scripts || ! -d .github ]]; then
  printf '%s\n' 'Run shellcheck from the repository root' >&2
  exit 2
fi

out=$(mktemp) || exit 2
err=$(mktemp) || {
  rm -f "$out"
  exit 2
}
trap 'rm -f "$out" "$err"' EXIT

files=()
if [[ $# -gt 0 ]]; then
  files=("$@")
else
  if ! find scripts .github -type f -name '*.sh' -print0 > "$out"; then
    printf '%s\n' 'Cannot find shell scripts' >&2
    exit 2
  fi
  while IFS= read -r -d '' file; do
    files+=("$file")
  done < "$out"
fi

if [[ ${#files[@]} -eq 0 ]]; then
  printf '%s\n' 'No shell scripts found' >&2
  exit 2
fi

bytes=0
for file in "${files[@]}"; do
  checked=$file
  case "$OSTYPE" in
    msys* | cygwin*) checked=${file//\\//} ;;
  esac
  if [[ "$file" == [a-zA-Z]:* || "$file" == \\* || "$checked" == /* || "$file" == -* || ! -f "$checked" ]]; then
    printf 'Invalid shell script: %s\n' "$file" >&2
    exit 2
  fi
  remaining=$checked
  current=""
  while :; do
    part=${remaining%%/*}
    if [[ "$part" == '..' ]]; then
      printf 'Invalid shell script: %s\n' "$file" >&2
      exit 2
    fi
    current="${current:+$current/}$part"
    if [[ -L "$current" ]]; then
      printf 'Invalid shell script: %s\n' "$file" >&2
      exit 2
    fi
    [[ "$remaining" == */* ]] || break
    remaining=${remaining#*/}
  done
  bytes=$((bytes + ${#file} + 1))
done
if [[ $bytes -gt 131072 ]]; then
  printf '%s\n' 'Shell script paths exceed 131072 bytes' >&2
  exit 2
fi

if command -v shellcheck > /dev/null 2>&1; then
  runner=(shellcheck)
else
  runner=(docker run --rm --volume "$(pwd):/mnt" koalaman/shellcheck:stable)
fi

echo "Linting ${#files[@]} shell scripts"
"${runner[@]}" --external-sources --severity=warning "${files[@]}"
status=$?
if [[ $status -ge 2 ]]; then
  exit 2
fi
result=$status
"${runner[@]}" -f diff "${files[@]}" > "$out" 2> "$err"
status=$?
if [[ $status -ge 2 ]]; then
  cat "$err" >&2
  cat "$out"
  exit 2
fi
if [[ -s "$out" ]]; then
  cat "$out"
  printf '%s\n' 'CI fails on these shellcheck fixes' >&2
  result=1
fi
exit "$result"
