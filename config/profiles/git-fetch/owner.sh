#!/usr/bin/env bash
# Existing owner-service transport; the fetch timer itself lives only in the yard.
set -euo pipefail
profile="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
root="$(cd "$profile/../../.." && pwd)"
# shellcheck source=scripts/lib/engine-context.sh
. "$root/scripts/lib/engine-context.sh"
# shellcheck source=scripts/lib-power.sh
. "$root/scripts/lib-power.sh"
subyard_require_engine_context || exit 2
selected=${SUBYARD_PROFILE_SELECTED:-0}
mode=apply
removal=0
extra=()
[ "$#" -ge 1 ] || exit 2
case "$1" in
  --yes) ;;
  --check) mode=check ;;
  --startup-check) mode=startup ;;
  --remove) selected=0; removal=1 ;;
  --pause) mode=pause ;;
  --resume) mode=resume ;;
  --observe) [ "$#" = 2 ] || exit 2; mode=observe; extra=("$2") ;;
  --refresh) [ "$#" = 5 ] || exit 2; mode=refresh; extra=("${@:2}") ;;
  --identity-observe) [ "$#" = 4 ] || exit 2; mode=identity-observe; extra=("${@:2}") ;;
  --identity-apply) [ "$#" = 3 ] || exit 2; mode=identity-apply; extra=("${@:2}") ;;
  --custody-observe) [ "$#" = 2 ] || exit 2; mode=custody-observe; extra=("${@:2}") ;;
  --custody-refresh) [ "$#" = 7 ] || exit 2; mode=custody-refresh; extra=("${@:2}") ;;
  --custody-fence) [ "$#" = 5 ] || exit 2; mode=custody-fence; extra=("${@:2}") ;;
  *) exit 2 ;;
esac
case "$mode" in observe|refresh|custody-*|identity-*) ;; *) [ "$#" = 1 ] || exit 2 ;; esac
# Core shows this one line of a developer-rename refusal and hides other stderr.
identity_refusal() {
  [[ "$mode" != identity-* ]] || printf 'Git-fetch identity: %s\n' "$1" >&2
}
state="$(power_state "$INCUS_PROJECT" "$YARD_INSTANCE_NAME")" || { identity_refusal 'the yard state could not be read from Incus'; exit 2; }
case "$state" in
  RUNNING) ;;
  ''|STOPPED)
    if [ "$mode" = startup ]; then
      printf '{"state":"drift"}\n'
    elif [ "$mode" = observe ]; then
      if [ -z "$state" ]; then printf '{"state":"absent"}\n'; else printf '{"state":"deferred"}\n'; fi
    elif [ "$mode" = refresh ] || { [[ "$mode" = custody-* ]] || [[ "$mode" = identity-* ]]; }; then
      identity_refusal 'the yard is not running'
      exit 2
    fi
    exit 0 ;;
  *) identity_refusal "the yard is in state $state"
     printf 'git-fetch: yard is not ready for profile reconciliation\n' >&2; exit 2 ;;
esac
# The fetch timer lives only in the yard; a guest init never provisioned has
# none to remove, pause or resume.
if [ "${SUBYARD_GUEST_NEVER_PROVISIONED:-0}" = 1 ] && { [ "$removal" = 1 ] || [ "$mode" = pause ] || [ "$mode" = resume ]; }; then
  exit 0
fi
startup_environment=()
if [ "$mode" = startup ] && [[ "${SUBYARD_STARTUP_REMAINING_MS:-}" =~ ^[0-9]{1,9}$ ]]; then
  startup_environment=(--env "SUBYARD_STARTUP_REMAINING_MS=$SUBYARD_STARTUP_REMAINING_MS")
fi
rc=0
output="$(tar -C "$profile" -cf - guest.py fetch.py subyard-git-fetch.service.in subyard-git-fetch.timer -C "$root/config/identity" authority.py \
  | incus exec "$YARD_INSTANCE_NAME" --project "$INCUS_PROJECT" "${startup_environment[@]}" -- bash -euo pipefail -c '
    bundle="$(mktemp -d /tmp/subyard-git-fetch.XXXXXX)"
    trap '\''rm -rf -- "$bundle"'\'' EXIT
    tar -xf - -C "$bundle"
    python3 -B "$bundle/guest.py" "$@"
  ' subyard "$mode" "$selected" "$DEV_USER" "${SUBYARD_PROFILE_STOPPED:-0}" "${extra[@]}")" || rc=$?
# A successful guest check emits only a measured-drift token. Transport failures
# never share expected-drift exit1, even when Incus itself exits1.
if [ "$rc" != 0 ]; then
  # The guest program exits 2 after its own refusal.
  [ "$rc" = 2 ] || identity_refusal "the command in the yard ended with status $rc"
  exit 2
fi
if [ "$mode" = check ]; then
  case "$output" in '' ) exit 0 ;; git-fetch-drift) exit 1 ;; *) exit 2 ;; esac
fi
if [ "$mode" = observe ] && [ "${SUBYARD_PROFILE_DIAGNOSTICS:-0}" != 1 ] && [ -n "$output" ]; then
  output="$(jq -c 'del(.diagnostics)' <<<"$output")"
fi
[ -z "$output" ] || printf '%s\n' "$output"
