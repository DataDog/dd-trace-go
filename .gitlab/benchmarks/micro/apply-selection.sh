# shellcheck shell=bash
# Sourced by each microbenchmarks-N job before bp-runner.
#
# Replaces BENCHMARKS with the items that microbenchmarks-selection selected
# for this job. Writes the job manifest that pr-performance-gates checks.
# Exits the job when no item is left.

items_file="benchmark-selection/${CI_JOB_NAME}.items"
if [ -f "$items_file" ]; then
  BENCHMARKS=$(cat "$items_file")
  echo "Selected benchmarks: ${BENCHMARKS:-none}"
else
  echo "No selection file. Running every registered benchmark of this job."
fi
export BENCHMARKS

mkdir -p benchmark-run
{
  echo "pipeline=${CI_PIPELINE_ID}"
  echo "group=${GROUP_ID}"
  printf '%s\n' "$BENCHMARKS" | tr '|' '\n'
} > "benchmark-run/${CI_JOB_NAME}.txt"

if [ -z "$BENCHMARKS" ]; then
  echo "No benchmarks selected. Skipping bp-runner."
  exit 0
fi
