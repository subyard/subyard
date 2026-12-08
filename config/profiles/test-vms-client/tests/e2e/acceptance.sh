#!/usr/bin/env bash
# Delivery into a real Hermes-preset yard on one leased VM, then a live shared-client
# lease from an installed copy outside any Subyard checkout: acquire, root exec in two
# separate processes of one lease, release, then the transport boundary through the
# runner built on the same client, and a one-vCPU custom shape. The leases are sequential.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../../.." && pwd)"
PROFILE="$ROOT/config/profiles/test-vms-client"
slot=''
usage() { printf 'usage: acceptance.sh --slot N | --preflight\n' >&2; exit 2; }
preflight() {
  env -u SUBYARD_E2E_LANE -u SUBYARD_E2E_LEASE_IMAGE bash "$PROFILE/tests/fixtures.sh"
}
if [ "$#" = 1 ] && [ "$1" = --preflight ]; then
  preflight
  exit 0
fi
while [ "$#" -gt 0 ]; do
  case "$1" in
    --slot) [ "$#" -ge 2 ] && [ -z "$slot" ] || usage; slot="$2"; shift 2 ;;
    *) usage ;;
  esac
done
[[ "$slot" =~ ^[1-9][0-9]*$ ]] || usage
fail() { printf 'test-vms-client acceptance: %s\n' "$*" >&2; exit 1; }
preflight
route=()
if [ -n "${SUBYARD_E2E_ROLLOUT_YARD:-}" ]; then
  [[ "$SUBYARD_E2E_ROLLOUT_YARD" =~ ^[a-z0-9][a-z0-9_-]*$ ]] || usage
  route=(--yard "$SUBYARD_E2E_ROLLOUT_YARD")
fi

bash "$ROOT/dev/agent-e2e.sh" "${route[@]}" --slot "$slot" --vm-count 1 --purpose test-vms-client-yard --vm 1 -- \
  timeout --signal=TERM --kill-after=120 3600 bash config/profiles/test-vms-client/tests/e2e/hermes-yard.sh

work="$(mktemp -d "${TMPDIR:-/tmp}/subyard-test-vms-client.XXXXXX")"
handle=''
finish() {
  local rc=$?
  trap - EXIT
  set +e
  if [ -n "$handle" ]; then bash "$client" release "$handle" || rc=3; fi
  find "$work" -depth -delete
  printf 'TEST_VMS_CLIENT_RESULT exit_code=%s\n' "$rc"
  exit "$rc"
}
trap finish EXIT
# Install the shipped skill content the way profile provisioning delivers it.
mkdir -p "$work/home"
python3 -B "$ROOT/config/skills/deliver.py" apply --provider profile-test-vms-client \
  --source "$PROFILE/skills" --home "$work/home" --uid "$(id -u)" --gid "$(id -g)" --root "$work/root" --extra
client="$work/root/usr/local/share/subyard/skills/subyard-test-vms/client.sh"
cd "$work"

has_error_journal="$(bash "$client" status "${route[@]}" --json \
  | jq -er '((.capabilities // []) | index("error-journal-v1") != null) | tostring')" \
  || fail 'could not determine the broker error journal capability'
bash "$client" status "${route[@]}" | tee "$work/status"
if [ "$has_error_journal" = true ]; then
  grep -Eq '^broker errors in the last 24 h: ' "$work/status" || fail 'status did not summarize the broker error journal'
  bash "$client" errors "${route[@]}" -n 20 --json | jq -e 'type == "array"' >/dev/null \
    || fail 'the installed client could not read the pool error journal'
else
  if bash "$client" errors "${route[@]}" -n 20 --json >/dev/null 2> "$work/errors"; then
    fail 'errors succeeded on a broker without the error journal'
  fi
  grep -Fq 'operator runtime update required' "$work/errors" \
    || fail 'errors did not report that the operator runtime update is required'
fi
handle="$(bash "$client" acquire "${route[@]}" --slot "$slot" --purpose test-vms-client)"
token="$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n')"
bash "$client" exec "$handle" -- sh -c 'id -u > /root/client-check && printf "%s\n" "$1" >> /root/client-check' check "$token"
[ "$(bash "$client" exec "$handle" -- cat /root/client-check)" = "0"$'\n'"$token" ] \
  || fail 'the second exec did not run as root in the same leased VM'
bash "$client" leases | grep -E "^$handle .* active " >/dev/null || fail 'leases does not show the active handle'
bash "$client" release "$handle"
released="$handle"
handle=''
if bash "$client" exec "$released" -- true 2>/dev/null; then fail 'exec succeeded after release'; fi
# A custom shape needs shape-v1. One vCPU stays within every pool's ceiling and memory.
if bash "$client" status "${route[@]}" --json | jq -e '(.capabilities // []) | index("shape-v1") != null' >/dev/null; then
  handle="$(bash "$client" acquire "${route[@]}" --slot "$slot" --purpose test-vms-client-shape --cpu 1)"
  [ "$(bash "$client" exec "$handle" -- nproc)" = 1 ] || fail 'the leased VM did not get the requested vCPU count'
  bash "$client" release "$handle"
  handle=''
  shape_result='custom shape applied'
else
  if bash "$client" acquire "${route[@]}" --slot "$slot" --purpose test-vms-client-shape --cpu 1 >/dev/null 2> "$work/shape"; then
    fail 'a custom shape was acquired from a broker without shape-v1'
  fi
  grep -Fq 'shape-v1' "$work/shape" || fail 'the client did not name the missing shape-v1 capability'
  shape_result='custom shape refused by an older broker'
fi

bash "$ROOT/dev/agent-e2e.sh" "${route[@]}" --slot "$slot" --vm-count 1 --purpose test-vms-client-boundary --verify-boundary
printf 'ok: Hermes yard delivery and retirement; installed client checked error journal support, leased, ran root commands across calls, released; %s; boundary verified\n' "$shape_result"
