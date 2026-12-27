#!/usr/bin/env bash
# Exact CODING_TOOL_INTEGRATIONS selection controls guest home creation; resolver tests own derived persistence.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=tests/helpers/test-lib.sh
. "$ROOT/tests/helpers/test-lib.sh"

tmp="$(mktemp -d)"
trap 'find "$tmp" -depth -delete' EXIT
# shellcheck source=tests/helpers/test-context.sh
. "$ROOT/tests/helpers/test-context.sh"
setup_test_context "$tmp"
export ASSUME_YES=1 TEST_TRACE="$tmp/trace" SUBYARD_PREVIEW_ENDPOINT=tcp:127.0.0.1:8080
mkdir "$tmp/bin"
cat > "$tmp/bin/incus" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
case "$1" in
  info|config) ;;
  list) printf '%s,RUNNING\n' "$2" ;;
  exec)
    case " $* " in
      *' -- true ') ;;
      *' -- sh -s -- apply ') cat >/dev/null ;;
      *' subyard-guest-work bash -euo pipefail -s ')
        printf '%s\n' "$@" >> "$TEST_TRACE"
        cat > "$TEST_TRACE.payload"
        exit "${TEST_CAPTURE_STATUS:-73}" ;;
      *) exit 92 ;;
    esac ;;
  *) exit 91 ;;
esac
MOCK
chmod 0700 "$tmp/bin/incus"
export PATH="$tmp/bin:$PATH"

# Stop at the guest transport before the adapter refreshes installed runtime.
for selected in '' 'codex opencode'; do
  : > "$TEST_TRACE"
  rc=0
  CODING_TOOL_INTEGRATIONS="$selected" bash "$ROOT/scripts/04-provision-subyard.sh" >/dev/null || rc=$?
  [ "$rc" = 73 ] || fail "core provisioning did not reach guest transport"
  grep -Fxq "CODING_TOOL_INTEGRATIONS=$selected" "$TEST_TRACE" || fail "incorrect guest integration selection"
  ! grep -Eq '\.(claude|codex)\b' "$TEST_TRACE.payload" || fail "core provisioning owns integration homes"
done

# Hooks are discovered by selected integration identifier. The fake guest
# records what is shipped and never executes a hook.
printf 'selected-hook\n' > "$tmp/selected"
printf 'unselected-hook\n' > "$tmp/unselected"
: > "$TEST_TRACE"
TEST_CAPTURE_STATUS=0 CODING_TOOL_INTEGRATIONS=fixture \
  AGENT_fixture_PROVISION="$tmp/selected" AGENT_fixture_extra_PROVISION="$tmp/unselected" \
  bash "$ROOT/scripts/reconcile-integrations.sh" >/dev/null
cat "$ROOT/scripts/lib/download.sh" "$tmp/selected" | cmp -s - "$TEST_TRACE.payload" || fail "selected provision hook was not delivered"
[ "$(grep -Fxc exec "$TEST_TRACE")" = 1 ] || fail "unselected provision hook was delivered"

printf 'ok: exact agent selection\n'
