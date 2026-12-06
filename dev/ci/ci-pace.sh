#!/usr/bin/env bash
set -euo pipefail

usage() {
  printf '%s\n' 'Usage: ci-pace.sh [--max-queued N] [--timeout SECONDS] -- CMD [ARG...]' \
    'From a Git checkout, run a command that starts CI in subyard/subyard.' \
    'Defaults: 1 queued, 1800 seconds for capacity, launch, and the new run leaving the queue.'
}

max_queued=1
limit=1800
while (($#)); do
  case "$1" in
    --max-queued|--timeout)
      [[ ${2-} =~ ^(0|[1-9][0-9]{0,8})$ ]] || { usage >&2; exit 2; }
      if [[ $1 == --max-queued ]]; then max_queued=$2; else limit=$2; fi
      shift 2 ;;
    --help) usage; exit 0 ;;
    --) shift; break ;;
    *) usage >&2; exit 2 ;;
  esac
done
(( $# && limit > 0 )) || { usage >&2; exit 2; }

repo=subyard/subyard
runs="repos/$repo/actions/runs"
deadline=$((SECONDS + limit))
phase='acquiring the checkout lock'
trap 'if [[ $? == 124 ]]; then printf "ci-pace: timed out %s\n" "$phase" >&2; fi' EXIT

bounded() {
  local remaining=$((deadline - SECONDS)) status=0
  (( remaining > 0 )) || return 124
  timeout --kill-after=5 "$remaining" "$@" 9>&- || status=$?
  if (( status == 137 && SECONDS >= deadline )); then return 124; fi
  return "$status"
}

# Linked worktrees share this lock. GitHub and other checkouts can still start runs independently.
common_dir="$(git rev-parse --path-format=absolute --git-common-dir)"
exec 9>"$common_dir/ci-pace.lock"
flock -E 124 -w "$limit" 9

api() {
  bounded subyard-github run -- gh api "$@"
}

launch=("$@")
if [[ $1 == subyard-github && ${2-} == run && ${3-} == -- && ${4-} == gh ]]; then
  shift 3
elif [[ $1 == gh ]]; then
  launch=(subyard-github run -- "$@")
fi

event=
branch=
old_head=
push=false
case "$1 ${2-} ${3-}" in
  'gh workflow run') event=workflow_dispatch ;;
  'gh pr update-branch')
    phase='looking up the PR head'
    pr_args=()
    for arg in "${@:4}"; do
      [[ $arg == --rebase || $arg == --rebase=* ]] || pr_args+=("$arg")
    done
    pr="$(bounded subyard-github run -- gh pr view -R "$repo" "${pr_args[@]}" \
      --json headRefName,headRefOid)"
    branch="$(jq -er '.headRefName' <<<"$pr")"
    old_head="$(jq -er '.headRefOid' <<<"$pr")"
    event=pull_request ;;
  'git push '*)
    launch=(git push --porcelain "${@:3}")
    push=true ;;
esac

recent() {
  api "$runs" --method GET --paginate --slurp -f per_page=100 -f "created=>=$since" |
    jq -ce '[.[].workflow_runs[]]'
}

phase='waiting for queue capacity'
while :; do
  queued="$(api "$runs?status=queued&per_page=1" --jq .total_count)"
  [[ $queued =~ ^[0-9]+$ ]] || { printf 'ci-pace: invalid queue count\n' >&2; exit 1; }
  (( queued <= max_queued )) && break
  bounded sleep 30
done
# The snapshot also covers runs created in the same second as the command.
since="$(date -u -d '1 minute ago' +%FT%TZ)"
before="$(recent | jq -c 'map(.id)')"

phase='running the launch command'
status=0
output="$(bounded "${launch[@]}")" || status=$?
[[ -z $output ]] || printf '%s\n' "$output"
(( status == 0 )) || exit "$status"

phase='waiting for the new CI run to leave the queue'
run_url='^https://github\.com/subyard/subyard/actions/runs/([0-9]+)$'
if [[ ${output,,} =~ $run_url ]]; then
  run_id="${BASH_REMATCH[1]}"
  while :; do
    status="$(api "$runs/$run_id" --jq .status)"
    [[ $status == in_progress || $status == completed ]] && exit 0
    bounded sleep 30
  done
fi

heads='null'
if "$push"; then
  # Git reports the source refs it actually pushed, even with an explicit destination refspec.
  heads="$(awk -F '\t' '$1 ~ /^[ +*]$/ && $2 ~ /:refs\/heads\// {print $2}' <<<"$output" |
    while IFS=: read -r source target; do
      sha="$(git rev-parse --verify "$source^{commit}")" || exit
      printf '%s\t%s\n' "${target#refs/heads/}" "$sha"
    done | jq -Rsc 'split("\n") | map(select(length > 0) | split("\t"))')"
fi

while :; do
  # Without a run URL, correlate new runs using the launch event and any known PR/push head.
  current="$(recent)"
  if jq -e --argjson before "$before" --argjson heads "$heads" \
    --arg event "$event" --arg branch "$branch" --arg old_head "$old_head" '
    map(select(.id as $id | ($before | index($id)) == null)
      | select(if $event == "" then .event == "push" or .event == "pull_request" or .event == "workflow_dispatch"
               else .event == $event end)
      | select(($branch == "" or .head_branch == $branch) and .head_sha != $old_head)
      | select($heads == null or (.event == "push" or .event == "pull_request") and
          ([.head_branch, .head_sha] as $head | any($heads[]; . == $head))))
    | length > 0 and all(.[]; .status == "in_progress" or .status == "completed")' <<<"$current" >/dev/null; then
    exit 0
  else
    status=$?
    (( status == 1 )) || exit "$status"
  fi
  bounded sleep 30
done
