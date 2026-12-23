#!/usr/bin/env bash
# Downloads the smoke-versions artifact of the GitHub smoke-tests.yml workflow to
# smoke-versions.zip, for scripts/gensupportedversions.
#
# - On a release tag, it waits for the smoke run on the same commit.
# - On main, it takes the newest completed run that has the artifact.
#
# It never fails: without the artifact, supported_versions.json keeps only the go.mod
# versions. GITHUB_TOKEN needs actions:read on DataDog/dd-trace-go.
set -uo pipefail

API="https://api.github.com/repos/DataDog/dd-trace-go/actions"
WORKFLOW="smoke-tests.yml"
ARTIFACT="smoke-versions"
POLL_TIMEOUT="${POLL_TIMEOUT:-2700}" # 45 min; a smoke chunk normally takes 10 to 25 min
POLL_INTERVAL="${POLL_INTERVAL:-60}"
OUT="smoke-versions.zip"

gh_api() {
  curl -fsSL --retry 3 \
    -H "Authorization: Bearer ${GITHUB_TOKEN}" \
    -H "Accept: application/vnd.github+json" \
    "$@"
}

# artifact_url prints the download URL of the smoke-versions artifact of run $1.
artifact_url() {
  gh_api "${API}/runs/$1/artifacts?name=${ARTIFACT}" \
    | jq -r '[.artifacts[] | select(.expired | not)][0].archive_download_url // empty'
}

# wait_for_run prints the id of the smoke run on $CI_COMMIT_SHA once it completes.
wait_for_run() {
  local elapsed=0 run
  while [ "${elapsed}" -lt "${POLL_TIMEOUT}" ]; do
    if run=$(gh_api "${API}/workflows/${WORKFLOW}/runs?head_sha=${CI_COMMIT_SHA}&event=push&per_page=10" \
      | jq -r '.workflow_runs | sort_by(.created_at) | last | select(. != null) | "\(.id) \(.status)"'); then
      echo "Smoke run on ${CI_COMMIT_SHA}: ${run:-none yet}" >&2
      if [ "${run#* }" = "completed" ]; then
        echo "${run%% *}"
        return 0
      fi
    else
      echo "Failed to list the smoke runs, retrying." >&2
    fi
    sleep "${POLL_INTERVAL}"
    elapsed=$((elapsed + POLL_INTERVAL))
  done
  echo "Timed out after ${POLL_TIMEOUT}s waiting for the smoke run." >&2
  return 1
}

# latest_main_url prints the artifact URL of the newest completed main run that has one.
latest_main_url() {
  local ids id url
  ids=$(gh_api "${API}/workflows/${WORKFLOW}/runs?branch=main&status=completed&per_page=5" \
    | jq -r '.workflow_runs[].id') || return 1
  for id in ${ids}; do
    url=$(artifact_url "${id}") || continue
    if [ -n "${url}" ]; then
      echo "Using the smoke run ${id} on main." >&2
      echo "${url}"
      return 0
    fi
  done
  echo "No recent smoke run on main has the ${ARTIFACT} artifact." >&2
  return 1
}

main() {
  local url run_id
  if [[ "${CI_COMMIT_TAG:-}" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    run_id=$(wait_for_run) || return 0
    url=$(artifact_url "${run_id}")
    if [ -z "${url}" ]; then
      echo "The smoke run ${run_id} has no ${ARTIFACT} artifact." >&2
      return 0
    fi
  else
    url=$(latest_main_url) || return 0
  fi
  if gh_api -o "${OUT}" "${url}"; then
    echo "Downloaded ${OUT}."
  else
    echo "Failed to download ${url}." >&2
    rm -f "${OUT}"
  fi
}

main
exit 0
