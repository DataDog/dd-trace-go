#!/usr/bin/env bash
set -euo pipefail

# Fails when a change adds trailing whitespace, a blank line at the end of a
# file, or a missing final newline to a non-Go text file (shell, YAML, JSON,
# CUE, Makefile). Only the lines and files the change adds are checked, so
# existing violations never fail.
#
# Origin of the rule: reviewers repeatedly ask authors to remove trailing
# whitespace or add the final newline in newly added scripts and CI config.
# gofmt covers Go files only, and the trailing-whitespace and end-of-file-fixer
# hooks in .pre-commit-config.yaml run only on a developer's machine, so
# nothing in CI caught these before a human did.
#
# Scope notes:
#   - Markdown is skipped: two trailing spaces are a hard line break there.
#   - internal/env/supported_configurations.json is skipped on purpose: the
#     configinverter check compares it byte for byte and it has no final
#     newline.
#   - testdata directories are skipped: fixtures may need exact bytes.
#   - A file that already lacked its final newline and still lacks it is not
#     reported: the change did not introduce it.
#   - CI runs this through scripts/lint_go_modules.sh, the `golangci-lint (nested
#     modules)` step of the `lint` job in static-checks.yml, and `make lint` runs
#     it locally. That job is gated by .github/ci-components.yml (`static-lint`),
#     so a change that edits only .github/workflows/*.yml or .gitlab/** (which
#     enable `static-actions` only) does not reach it. A change that also touches
#     Go files, scripts/**, contrib/** or .github/workflows/apps/** does.

usage() {
  cat << EOF
Usage: $(basename "${BASH_SOURCE[0]}") <git-revision>

Check the non-Go text files changed since the merge base of <git-revision> and
HEAD, including uncommitted changes to tracked files, for trailing whitespace,
blank lines at the end of a file, and a missing final newline on added lines.

Examples:
  $(basename "${BASH_SOURCE[0]}") origin/main
  $(basename "${BASH_SOURCE[0]}") HEAD~1
EOF
  exit 0
}

if [[ $# -eq 0 || $1 == "-h" || $1 == "--help" ]]; then
  usage
fi
rev="$1"

root="$(git rev-parse --show-toplevel)"
cd "$root"
base="$(git merge-base "$rev" HEAD)"

pathspec=(
  '*.sh'
  '*.bash'
  '*.yml'
  '*.yaml'
  '*.json'
  '*.cue'
  ':(glob)**/Makefile'
  ':(exclude)internal/env/supported_configurations.json'
  ':(exclude,glob)**/testdata/**'
)

failed=false

# Trailing whitespace on added lines, and blank lines added at the end of a file.
rc=0
whitespace="$(git -c core.quotepath=off -c core.whitespace=blank-at-eol,blank-at-eof diff --check "$base" -- "${pathspec[@]}")" || rc=$?
if [[ -n $whitespace ]]; then
  printf '> Trailing whitespace or blank line at the end of a file on added lines:\n%s\n' "$whitespace"
  failed=true
elif [[ $rc -ne 0 ]]; then
  echo "git diff --check failed with status $rc" >&2
  exit "$rc"
fi

# A final newline missing from the new version of a file whose old version had
# one (or that is new). With -U0 git prints "\ No newline at end of file" after
# the last line of a side that lacks it: a "+" line for the new version, a "-"
# line for the old one.
missing_eol="$(git -c core.quotepath=off diff -U0 --no-color "$base" -- "${pathspec[@]}" | awk '
  /^\+\+\+ / { file = substr($0, 7); next }
  /^\\ No newline at end of file/ {
    if (prev == "+") { new_without[file] = 1 }
    if (prev == "-") { old_without[file] = 1 }
    next
  }
  { prev = substr($0, 1, 1) }
  END {
    for (f in new_without) {
      if (!(f in old_without)) { print f }
    }
  }
' | sort)"
if [[ -n $missing_eol ]]; then
  printf '> Missing final newline at the end of the file:\n%s\n' "$missing_eol"
  failed=true
fi

if [[ $failed == true ]]; then
  printf '\nFix the files above: remove trailing whitespace and end each file with a single newline.\n' >&2
  exit 1
fi
printf "> No added trailing whitespace or missing final newline since %s\n" "$base"
