#!/usr/bin/env bash
set -euo pipefail

usage() { printf '%s\n' 'Usage: await-run.sh RUN_ID' 'Wait for a subyard/subyard run and its Periodic E2E Intel retries.'; }
if [[ ${1-} == --help ]]; then usage; exit 0; fi
[[ $# == 1 && $1 =~ ^[1-9][0-9]*$ ]] || { usage >&2; exit 2; }

repo=subyard/subyard
actions="repos/$repo/actions"
run=$1
result=0

api() {
  local attempt output
  for attempt in 1 2 3; do
    if output="$(timeout 60s subyard-github run -- gh api "$@")"; then
      printf '%s\n' "$output"
      return 0
    fi
    if (( attempt < 3 )); then sleep 30; fi
  done
  printf 'await-run: could not read %s after 3 attempts\n' "$1" >&2
  return 2
}

watch() {
  local id=$1 status details state conclusion failures=0
  while :; do
    # Renew the GitHub App authorization during runs longer than an installation token's lifetime.
    if timeout 50m subyard-github run -- gh run watch "$id" -i 60 --exit-status -R "$repo"; then
      return 0
    else
      status=$?
    fi
    details="$(api "$actions/runs/$id")"
    state="$(jq -er '.status | strings | select(length > 0)' <<<"$details")" || return 2
    if [[ $state == completed ]]; then
      conclusion="$(jq -er '.conclusion | strings | select(length > 0)' <<<"$details")" || return 2
      if [[ $conclusion != success ]]; then
        printf 'await-run: run %s completed with %s\n' "$id" "$conclusion" >&2
        result=1
      fi
      return 0
    fi
    if (( status == 124 )); then
      failures=0
    else
      failures=$((failures + 1))
      if (( failures >= 3 )); then
        printf 'await-run: lost watch for run %s after 3 attempts; last status: %s\n' "$id" "$state" >&2
        return 2
      fi
      sleep 30
    fi
  done
}

metadata="$(api "$actions/runs/$run")"
path="$(jq -er .path <<<"$metadata")"
if [[ $path != .github/workflows/periodic-e2e.yml ]]; then
  watch "$run"
  exit "$result"
fi

title_prefix='Nested VM checks on Intel, attempt [0-9]+, for run '
title_suffix='( \([^()]+\))?$'
retry_title="^${title_prefix}([1-9][0-9]*)${title_suffix}"
display_title="$(jq -er .display_title <<<"$metadata")"
if [[ $display_title =~ $retry_title ]]; then
  run="${BASH_REMATCH[1]}"
  metadata="$(api "$actions/runs/$run")"
fi
branch="$(jq -er .head_branch <<<"$metadata")"
created="$(jq -er .created_at <<<"$metadata")"
title="^${title_prefix}${run}${title_suffix}"

retries() {
  api "$actions/workflows/periodic-e2e.yml/runs" --method GET --paginate --slurp \
    -f event=workflow_dispatch -f per_page=100 -f "branch=$branch" -f "created=>=$created" |
    jq -r --arg title "$title" '[.[].workflow_runs[] | select(.display_title | test($title))]
      | sort_by(.created_at, .id) | .[].id'
}

declare -A watched=()
watch "$run"
watched[$run]=1
grace=false
while :; do
  ids="$(retries)"
  found=false
  for id in $ids; do
    [[ -z ${watched[$id]+x} ]] || continue
    watched[$id]=1
    watch "$id"
    found=true
  done
  if "$found"; then
    grace=false
  elif "$grace"; then
    break
  else
    # The reschedule job dispatches before completion, but the list can lag behind.
    grace=true
    sleep 30
  fi
done
exit "$result"
