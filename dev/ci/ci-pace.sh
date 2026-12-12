#!/usr/bin/env bash
set -euo pipefail

usage() {
  printf '%s\n' 'Usage: ci-pace.sh [--max-queued N] [--timeout SECONDS] -- CMD [ARG...]' \
    'From a Git checkout, run a command that starts CI in subyard/subyard.' \
    'Defaults: 1 queued and 1800 seconds to wait for queue capacity, including lock acquisition.' \
    'If the gate stops the launch, it reports that and exits 124.' \
    'After launch, return the command status following a 15-second cooldown.'
}

phase='validating arguments'
trap '
  if [[ $? == 124 ]]; then printf "ci-pace: timed out %s\n" "$phase" >&2; fi
  printf "ci-pace: command not launched\n" >&2
  exit 124
' EXIT

max_queued=1
limit=1800
while (($#)); do
  case "$1" in
    --max-queued|--timeout)
      [[ ${2-} =~ ^(0|[1-9][0-9]{0,8})$ ]] || { usage >&2; exit 2; }
      if [[ $1 == --max-queued ]]; then max_queued=$2; else limit=$2; fi
      shift 2 ;;
    --help) usage; trap - EXIT; exit 0 ;;
    --) shift; break ;;
    *) usage >&2; exit 2 ;;
  esac
done
(( $# && limit > 0 )) || { usage >&2; exit 2; }

deadline=$((SECONDS + limit))

bounded() {
  local remaining=$((deadline - SECONDS)) status=0
  (( remaining > 0 )) || return 124
  timeout --kill-after=5 "$remaining" "$@" 9>&- || status=$?
  if (( status == 137 && SECONDS >= deadline )); then return 124; fi
  return "$status"
}

queue_errors=0
runs='repos/subyard/subyard/actions/runs'
declare -A jobless=()
has_capacity() {
  local queue queued id attempt name url key jobs status ignored=''
  if queue="$(bounded subyard-github run -- gh api "$runs?status=queued&per_page=100" --paginate --slurp |
    jq -r '
      (now - 86400) as $cutoff |
      .[0].total_count,
      ([.[].workflow_runs[]] | unique_by(.id)[] |
        select(((.run_started_at // .created_at) | fromdateiso8601?) < $cutoff) |
        [.id, .run_attempt, (.name // "Run \(.id)"), .html_url] | @tsv)
    ')"; then
    queue_errors=0
    {
      read -r queued
      [[ $queued =~ ^[0-9]+$ ]] || { printf 'ci-pace: invalid queue count\n' >&2; exit 1; }
      while IFS=$'\t' read -r id attempt name url; do
        key="$id:$attempt"
        if [[ -z ${jobless[$key]+x} ]]; then
          jobless[$key]=0
          if jobs="$(bounded subyard-github run -- gh api "$runs/$id/jobs?per_page=1" --jq .total_count)"; then
            if [[ $jobs == 0 ]]; then
              jobless[$key]=1
              ignored+="${ignored:+, }$name ($url)"
            fi
          else
            status=$?
            (( status != 124 )) || exit 124
          fi
        fi
        queued=$((queued - jobless[$key]))
      done
    } <<<"$queue"
    if [[ -n $ignored ]]; then
      printf 'ci-pace: ignoring queued runs older than one day with no jobs (delete in GitHub): %s\n' "$ignored" >&2
    fi
    (( queued <= max_queued ))
  else
    status=$?
    (( status != 124 )) || exit 124
    queue_errors=$((queue_errors + 1))
    if (( queue_errors >= 3 )); then
      printf 'ci-pace: could not read the queue after 3 attempts\n' >&2
      exit 1
    fi
    return 1
  fi
}

# Linked worktrees share this lock. GitHub and other checkouts can still start runs independently.
phase='opening the checkout lock'
common_dir="$(git rev-parse --path-format=absolute --git-common-dir)"
exec 9>"$common_dir/ci-pace.lock"

phase='waiting for queue capacity'
while :; do
  if has_capacity; then
    phase='acquiring the checkout lock'
    remaining=$((deadline - SECONDS))
    (( remaining > 0 )) || exit 124
    flock -E 124 -w "$remaining" 9
    phase='rechecking queue capacity'
    if has_capacity; then break; fi
    flock -u 9
    phase='waiting for queue capacity'
  fi
  bounded sleep 30
done
trap - EXIT
if [[ $1 == gh ]]; then
  set -- subyard-github run -- "$@"
fi
status=0
"$@" 9>&- || status=$?
# Hold the lock while GitHub registers any runs created by the command.
sleep 15 9>&- || :
exit "$status"
