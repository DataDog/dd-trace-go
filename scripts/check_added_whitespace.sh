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
#   - internal/env/supported_configurations.json is skipped: configinverter add
#     writes it without a final newline.
#   - contrib/google.golang.org/api/gen_endpoints.json is skipped: go generate
#     writes it as minified single-line JSON without a final newline.
#   - testdata directories are skipped: fixtures may need exact bytes.
#   - A file that already lacked its final newline and still lacks it is not
#     reported: the change did not introduce it.
#   - CI runs this in the check-whitespace job of .github/workflows/static-checks.yml,
#     and `make lint` (`scripts/lint.sh`) runs it locally.

usage() {
  local rc="${1:-0}"
  local out_fd=1
  if [[ $rc -ne 0 ]]; then
    out_fd=2
  fi
  cat >&"$out_fd" << EOF
Usage: $(basename "${BASH_SOURCE[0]}") <git-revision>

Check the non-Go text files changed since the merge base of <git-revision> and
HEAD, including uncommitted changes to tracked files, for trailing whitespace,
blank lines at the end of a file, and a missing final newline on added lines.

Examples:
  $(basename "${BASH_SOURCE[0]}") origin/main
  $(basename "${BASH_SOURCE[0]}") HEAD~1
EOF
  exit "$rc"
}

if [[ $# -eq 0 ]]; then
  usage 2
fi
if [[ $1 == "-h" || $1 == "--help" ]]; then
  usage 0
fi
rev="$1"
if [[ $rev == -* ]]; then
  echo "invalid git revision: $rev" >&2
  exit 2
fi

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
  ':(exclude)contrib/google.golang.org/api/gen_endpoints.json'
  ':(exclude,glob)**/testdata/**'
)

if git -c core.quotepath=off diff --quiet --no-ext-diff --no-textconv "$base" -- "${pathspec[@]}"; then
  printf "> No added trailing whitespace or missing final newline since %s\n" "$base"
  exit 0
fi

failed=false

# Trailing whitespace on added lines, and blank lines added at the end of a file.
# Explicitly negate space-before-tab, which Git enables by default, and ignore
# conflict-marker diagnostics that can flag literal "=======" separators.
rc=0
whitespace="$(LC_ALL=C git -c core.quotepath=off -c core.whitespace=blank-at-eol,blank-at-eof,-space-before-tab diff --check --no-color --no-ext-diff --no-textconv "$base" -- "${pathspec[@]}")" || rc=$?
if [[ $rc -ne 0 && ($rc -ne 2 || -z $whitespace) ]]; then
  echo "git diff --check failed with status $rc" >&2
  exit "$rc"
fi
if [[ -n $whitespace ]]; then
  whitespace="$(printf '%s\n' "$whitespace" | awk '/^\+/ || !/:[0-9]+: leftover conflict marker$/')"
fi
if [[ -n $whitespace ]]; then
  printf '> Trailing whitespace or blank line at the end of a file on added lines:\n%s\n' "$whitespace"
  failed=true
fi

# A final newline missing from the new version of a file whose old version had
# one (or that is new). With -U0 git prints "\ No newline at end of file" after
# the last line of a side that lacks it: a "+" line for the new version, a "-"
# line for the old one. Symlinks (mode 120000) never end in a newline and are
# skipped. Header parsing is gated on diff-header state so added lines starting
# with "++ " inside hunks cannot spoof file headers.
missing_eol="$(git -c core.quotepath=off -c diff.noprefix=false diff -U0 --no-color --no-ext-diff --no-textconv "$base" -- "${pathspec[@]}" | awk '
  /^diff --git / { in_header = 1; is_symlink = 0; file = ""; prev = ""; next }
  in_header && /^(new file mode|new mode) 120000$/ { is_symlink = 1; next }
  in_header && /^index .* 120000$/ { is_symlink = 1; next }
  in_header && /^\+\+\+ b\// { file = substr($0, 7); sub(/\t$/, "", file); next }
  in_header && /^\+\+\+ "b\// { file = "\"" substr($0, 8); next }
  in_header && /^\+\+\+ \/dev\/null$/ { file = ""; next }
  /^@@ / { in_header = 0; prev = "@"; next }
  !in_header && !is_symlink && file != "" && /^\\ No newline at end of file/ {
    if (prev == "+") { new_without[file] = 1 }
    if (prev == "-") { old_without[file] = 1 }
    next
  }
  !in_header { prev = substr($0, 1, 1) }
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
  printf '\nFix the files above: remove trailing whitespace and end each file with a single newline.\n'
  exit 1
fi
printf "> No added trailing whitespace or missing final newline since %s\n" "$base"
