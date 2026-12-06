#!/usr/bin/env bash
# Profile-owned resource lifecycle and real dispatcher coverage.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

# shellcheck source=tests/helpers/test-context.sh
. "$ROOT/tests/helpers/test-context.sh"
setup_test_context "$TMP"
export HOME="$TMP/home" SUBYARD_NO_AUDIT=1 PATH="$TMP/bin:$PATH"
mkdir -p "$HOME" "$TMP/bin"

# shellcheck source=config/profiles/orca/release.env
. "$ROOT/config/profiles/orca/release.env"
export ORCA_TEST_VERSION="$ORCA_VERSION"
cp "$ROOT/config/profiles/orca/tests/daemon-manager-fixture.bash" "$TMP/daemon-manager-fixture.bash"
cat > "$TMP/bin/incus" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
state_root="$(cd "$(dirname "$0")/.." && pwd)"
log="$state_root/incus.log"
printf '%s\n' "$*" >> "$log"
case "${1:-}" in
  info) [ -e "$state_root/up" ] ;;
  list) [ -e "$state_root/up" ] && printf '%s,RUNNING\n' "$2" ;;
  config)
    if [ "${2:-}" = get ]; then
      [ ! -f "$state_root/config-${4:-}" ] || cat "$state_root/config-${4:-}"
      exit 0
    elif [ "${2:-}" = set ]; then
      printf '%s' "${5:-}" > "$state_root/config-${4:-}"
      exit 0
    elif [ "${2:-}" = unset ]; then
      rm -f -- "$state_root/config-${4:-}"
      exit 0
    fi
    case "${2:-} ${3:-}" in
      'device list')
        if [ -e "$state_root/up" ]; then
          printf 'unrelated-device\n'
          # Device lists can arrive in chunks; consumers must not close the pipe early.
          sleep 0.02
          [ -e "$state_root/missing-orca-route" ] || printf 'orca-server\n'
        fi
        ;;
      'device get')
        [ -e "$state_root/up" ] && [ ! -e "$state_root/missing-orca-route" ] || exit 1
        [ "${5:-}" = orca-server ] || exit 1
        case "${6:-}" in
          type) printf 'proxy\n' ;;
          bind) printf 'host\n' ;;
          listen) printf 'tcp:127.0.0.1:17678\n' ;;
          connect) printf 'tcp:127.0.0.1:6768\n' ;;
          *) exit 1 ;;
        esac
        ;;
      'device show')
        [ -e "$state_root/up" ] || exit 1
        printf 'unrelated-device:\n  type: disk\n  path: /unrelated\n'
        if [ ! -e "$state_root/missing-orca-route" ]; then
          printf 'orca-server:\n  type: proxy\n  bind: host\n  listen: tcp:127.0.0.1:17678\n  connect: tcp:127.0.0.1:6768\n'
        fi
        ;;
      'device remove')
        [ -e "$state_root/up" ] && [ ! -e "$state_root/missing-orca-route" ] || exit 1
        [ "${5:-}" = orca-server ] || exit 1
        touch "$state_root/missing-orca-route"
        ;;
      *) exit 1 ;;
    esac ;;
  exec)
    [ -e "$state_root/up" ] || exit 1
    case " $* " in
      *' bash -se -- dev list '*|*' bash -se -- dev stop '*)
        . "$state_root/daemon-manager-fixture.bash"
        daemon_manager_fixture "$state_root" "${*: -1}"
        ;;
      *' systemctl show -p InvocationID --value subyard-orca.service '*)
        printf '%032x\n' 1 ;;
      *' systemctl is-active --quiet subyard-orca.service '*)
        [ -e "$state_root/service-active" ] ;;
      *' systemctl is-active --quiet subyard-orca-discovery.timer '*)
        [ -e "$state_root/discovery-active" ] ;;
      *' systemctl is-active --quiet subyard-orca-discovery.service '*) exit 1 ;;
      *' systemctl stop subyard-orca-discovery.timer '*)
        rm -f "$state_root/discovery-active" ;;
      *' systemctl disable --now subyard-orca.service '*)
        rm -f "$state_root/service-active" "$state_root/listening" ;;
      *' nft list chain inet subyard_orca input '*)
        [ -e "$state_root/ingress" ] || exit 1
        printf 'chain input { comment "subyard-orca-managed"; }\n' ;;
      *' /usr/local/libexec/subyard/orca-ingress down '*)
        rm -f "$state_root/ingress" ;;
      *' /usr/bin/python3 -B /usr/local/libexec/subyard/orca-registration/main.py status --host-name '*)
        printf '%s\n' '{"ready":true,"registered":2,"total":2,"errors":[],"warnings":[],"scopeDigest":"0000000000000000000000000000000000000000000000000000000000000001","catalogDigest":"0000000000000000000000000000000000000000000000000000000000000002"}' ;;
      *' /usr/bin/python3 -B /usr/local/libexec/subyard/orca-registration/settings.py --check '*)
        [ ! -e "$state_root/codex-default-drift" ] ;;
      *' ss -Hltn '*) [ -e "$state_root/listening" ] ;;
      *' dpkg --print-architecture '*) printf 'amd64\n' ;;
      *' dpkg-query -W '*orca-ide*) printf '%s\n' "$ORCA_TEST_VERSION" ;;
      *' bash -se -- dev /usr/bin/orca-ide /srv/agents/orca ') printf '0 0\n' ;;
      *' bash -se -- '*'orca-registration.sha256'*)
        cat >/dev/null
        printf '{"state":"current","actual":"%064d","desired":"%064d"}\n' 0 0 ;;
    esac ;;
  file) : ;;
esac
MOCK
cat > "$TMP/bin/curl" <<'MOCK'
#!/usr/bin/env bash
exit 0
MOCK
cat > "$TMP/bin/ss" <<'MOCK'
#!/usr/bin/env bash
exit 0
MOCK
chmod 755 "$TMP/bin/incus" "$TMP/bin/curl" "$TMP/bin/ss"
export RESOURCE_TEST_LOG="$TMP/incus.log"
touch "$TMP/up" "$TMP/listening" "$TMP/service-active" "$TMP/discovery-active" "$TMP/ingress" "$TMP/codex-default-drift"
orca_handler="$ROOT/config/profiles/orca/resources/orca/handler.sh"
# shellcheck source=tests/helpers/resource-lifecycle.sh
. "$ROOT/tests/helpers/resource-lifecycle.sh"

check_resource_help "$orca_handler"
check_resource_usage "$orca_handler" logs --unknown

check_resource_stopped "$orca_handler"
: > "$RESOURCE_TEST_LOG"
SUBYARD_RESOURCE_MODE=prepare "$orca_handler" status >"$TMP/orca-status-plan.json" </dev/null
grep -Fq '"action":"status","changed":false' "$TMP/orca-status-plan.json" \
  || fail 'Orca status prepare did not emit a read-only assessment'
ORCA_ADVERTISE_HOST=127.0.0.1 ORCA_HOST_PORT=17678 SUBYARD_RESOURCE_MODE=prepare \
  "$orca_handler" up >"$TMP/orca-up-plan.json" </dev/null
touch "$TMP/missing-orca-route"
if ORCA_ADVERTISE_HOST=127.0.0.1 ORCA_HOST_PORT=17678 SUBYARD_RESOURCE_MODE=prepare \
  "$orca_handler" pair >"$TMP/orca-pair-missing-route.out" 2>&1 </dev/null; then
  fail 'Orca pair prepare accepted a missing owner route'
fi
grep -Fq 'endpoint settings are not applied' "$TMP/orca-pair-missing-route.out" \
  || fail 'Orca pair missing-route rejection was not actionable'
rm -f "$TMP/missing-orca-route"
ORCA_ADVERTISE_HOST=127.0.0.1 ORCA_HOST_PORT=17678 SUBYARD_RESOURCE_MODE=prepare \
  "$orca_handler" pair >"$TMP/orca-pair-plan.json" </dev/null
SUBYARD_RESOURCE_MODE=prepare \
  "$orca_handler" restart >"$TMP/orca-restart-plan.json" </dev/null
SUBYARD_RESOURCE_MODE=prepare "$orca_handler" sync >"$TMP/orca-sync-plan.json" </dev/null
SUBYARD_RESOURCE_MODE=prepare "$orca_handler" down >"$TMP/orca-down-plan.json" </dev/null
SUBYARD_RESOURCE_MODE=prepare "$orca_handler" is-up >"$TMP/orca-is-up-plan.json" </dev/null
SUBYARD_RESOURCE_MODE=prepare "$orca_handler" logs >"$TMP/orca-logs-plan.json" </dev/null
jq -e '.action == "up" and .changed == true' "$TMP/orca-up-plan.json" >/dev/null || fail 'Orca up action is unreachable'
jq -e '.action == "pair" and .changed == true' "$TMP/orca-pair-plan.json" >/dev/null || fail 'Orca pair action is unreachable'
jq -e '.action == "restart" and .changed == true' "$TMP/orca-restart-plan.json" >/dev/null \
  || fail 'Orca restart action is unreachable'
jq -e '.action == "sync" and .changed == true' "$TMP/orca-sync-plan.json" >/dev/null || fail 'explicit Orca sync must run its bounded reconciliation'
jq -e '.action == "down" and .changed == true' "$TMP/orca-down-plan.json" >/dev/null || fail 'Orca down action is unreachable'
grep -Fq '"action":"is-up","changed":false' "$TMP/orca-is-up-plan.json" || fail 'Orca is-up read is unreachable'
grep -Fq '"action":"logs","changed":false' "$TMP/orca-logs-plan.json" || fail 'Orca logs action is unreachable'
if grep -Eq 'file push|subyard-install-file|docker (run|start|stop|rm|build)|systemctl (enable|start|restart|disable)|config device (add|remove)' \
  "$RESOURCE_TEST_LOG"; then
  fail 'read-only prepare mutated profile resource state'
fi

# Apply rejects a stale/mismatched action before resource mutation.
: > "$RESOURCE_TEST_LOG"
if SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=up SUBYARD_OPERATION_ID=op-mismatch \
  "$orca_handler" down >"$TMP/orca-mismatch.out" 2>&1; then
  fail 'Orca apply accepted a mismatched prepared action'
fi
if grep -Eq 'docker (start|stop|rm)|systemctl (start|restart|disable)|config device (add|remove)' \
  "$RESOURCE_TEST_LOG"; then
  fail 'mismatched resource apply mutated profile state'
fi
if grep -Eq 'proceed_or_die|announce_confirm' "$orca_handler"; then
  fail 'Orca handler retains action-local confirmation'
fi

check_resource_probe "$orca_handler"
"$ROOT/bin/yard" orca down --yes >/dev/null
grep -Fq 'systemctl disable --now subyard-orca.service' "$RESOURCE_TEST_LOG" \
  || fail 'Orca down did not reach its profile-owned service'
[ ! -e "$TMP/service-active" ] && [ ! -e "$TMP/discovery-active" ] \
  && [ ! -e "$TMP/ingress" ] && [ -e "$TMP/missing-orca-route" ] \
  || fail 'Orca down did not converge all captured native targets'
incus config device show yard | grep -F 'unrelated-device:' >/dev/null \
  || fail 'Orca down removed an unrelated device'
# The native dispatcher must cancel detached publication intent even when every
# guest target and the live device are already absent.
receipt="v1:$(printf 'v1\nbind=host\nconnect=tcp:127.0.0.1:6768\nlisten=tcp:100.64.1.20:17678\ntype=proxy\n' | sha256sum | awk '{print $1}')"
saved="$(jq -cn --arg owner "$receipt" '{version:1,ownership:$owner,device:{type:"proxy",bind:"host",listen:"tcp:100.64.1.20:17678",connect:"tcp:127.0.0.1:6768"}}')"
printf '%s' "$receipt" >"$TMP/config-user.subyard.resource.orca-server"
printf '%s' "$saved" >"$TMP/config-user.subyard.deferred_publication.orca-server"
SUBYARD_RESOURCE_MODE=prepare "$orca_handler" down >"$TMP/deferred-down.json"
jq -e '.changed and all(.steps[]; if .id == "route" then .decision == "apply" else .decision == "skip" end)' \
  "$TMP/deferred-down.json" >/dev/null || fail 'detached-only down was incorrectly a native no-op'
# A valid changed endpoint/receipt after authorization must invalidate the plan.
alternate="v1:$(printf 'v1\nbind=host\nconnect=tcp:127.0.0.1:6768\nlisten=tcp:100.64.1.20:17679\ntype=proxy\n' | sha256sum | awk '{print $1}')"
printf '%s' "$alternate" >"$TMP/config-user.subyard.resource.orca-server"
jq -cn --arg owner "$alternate" '{version:1,ownership:$owner,device:{type:"proxy",bind:"host",listen:"tcp:100.64.1.20:17679",connect:"tcp:127.0.0.1:6768"}}' \
  >"$TMP/config-user.subyard.deferred_publication.orca-server"
if SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=down SUBYARD_OPERATION_ID=stale-deferred-down \
  SUBYARD_RESOURCE_BINDING="$(jq -r .binding "$TMP/deferred-down.json")" \
  SUBYARD_RESOURCE_STEPS="$(jq -c .steps "$TMP/deferred-down.json")" \
  "$orca_handler" down >"$TMP/stale-deferred-down.out" 2>&1; then fail 'down accepted changed saved intent'; fi
grep -Fq 'plan_stale' "$TMP/stale-deferred-down.out" || fail 'saved intent drift lost stale-plan diagnostic'
printf '%s' "$receipt" >"$TMP/config-user.subyard.resource.orca-server"
if SUBYARD_RESOURCE_MODE=prepare "$orca_handler" down >"$TMP/contradictory-down.out" 2>&1; then
  fail 'down accepted contradictory saved ownership'
fi
[ -f "$TMP/config-user.subyard.deferred_publication.orca-server" ] || fail 'invalid ownership lost saved intent'
printf '%s' "$saved" >"$TMP/config-user.subyard.deferred_publication.orca-server"
"$ROOT/bin/yard" orca down --yes >/dev/null
[ ! -e "$TMP/config-user.subyard.deferred_publication.orca-server" ] \
  && [ ! -e "$TMP/config-user.subyard.resource.orca-server" ] \
  && [ -e "$TMP/missing-orca-route" ] || fail 'native down left restorable canceled intent'
SUBYARD_RESOURCE_MODE=prepare "$orca_handler" down >"$TMP/deferred-down-noop.json"
jq -e '.changed == false' "$TMP/deferred-down-noop.json" >/dev/null || fail 'canceled down was not idempotent'

# Detached scopes still require down when the system service and route are gone.
touch "$TMP/daemon-scope" "$TMP/foreign-scope" "$TMP/linger"
SUBYARD_RESOURCE_MODE=prepare "$orca_handler" down >"$TMP/scope-down.json"
jq -e '.changed and (.steps | any(.id == "daemon-scopes" and .decision == "apply" and (.consequence | contains("running agent terminals"))))' \
  "$TMP/scope-down.json" >/dev/null || fail 'scope-only down omitted terminal stop consent'
for fault in fail-scope-stop ignore-scope-stop fail-user-bus fail-manager-state; do
  touch "$TMP/$fault" "$TMP/service-active" "$TMP/ingress"
  if "$ROOT/bin/yard" orca down --yes >"$TMP/$fault.out" 2>&1; then fail "down accepted $fault"; fi
  [ -e "$TMP/daemon-scope" ] || fail "$fault unexpectedly removed the scope"
  [ ! -e "$TMP/service-active" ] && [ ! -e "$TMP/ingress" ] \
    || fail "$fault kept the service or ingress published: $(cat "$TMP/$fault.out")"
  rm -f "$TMP/$fault"
done
touch "$TMP/fail-scope-verify"
if "$ROOT/bin/yard" orca down --yes >"$TMP/fail-scope-verify.out" 2>&1; then fail 'down accepted failed scope readback'; fi
grep -Fq 'could not be stopped and verified' "$TMP/fail-scope-verify.out" \
  || fail 'scope readback failure lost its diagnostic'
rm -f "$TMP/fail-scope-verify" "$TMP/fail-user-bus"
# A terminal collected before its stop fails the call, but the readback is clean.
touch "$TMP/daemon-scope" "$TMP/collected-scope-stop"
"$ROOT/bin/yard" orca down --yes >/dev/null || fail 'down rejected a terminal that exited before its stop'
[ ! -e "$TMP/daemon-scope" ] || fail 'collected-terminal down left the scope running'
rm -f "$TMP/collected-scope-stop"
touch "$TMP/daemon-scope"
"$ROOT/bin/yard" orca down --yes >"$TMP/scope-down.out"
[ ! -e "$TMP/daemon-scope" ] && [ -e "$TMP/foreign-scope" ] && [ -e "$TMP/linger" ] \
  || fail 'down did not stop exactly Orca scopes while retaining lingering'
if grep -Fq 'already down' "$TMP/scope-down.out"; then fail 'scope-only down reported already down'; fi
for manager in present absent; do
  [ "$manager" = present ] || touch "$TMP/no-user-manager"
  SUBYARD_RESOURCE_MODE=prepare "$orca_handler" down >"$TMP/no-scope-down.json"
  jq -e '.changed == false and (.steps | any(.id == "daemon-scopes" and .decision == "skip"))' \
    "$TMP/no-scope-down.json" >/dev/null || fail "empty $manager manager requires changes"
  "$ROOT/bin/yard" orca down --yes >"$TMP/no-scope-down.out"
  SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=down SUBYARD_OPERATION_ID=empty-manager-down \
    "$orca_handler" down >"$TMP/no-scope-handler.out"
  grep -Fq 'already down' "$TMP/no-scope-handler.out" || fail 'empty manager down was not idempotent'
done
printf 'ok: Orca prepare, silent probes and dispatcher reverse lifecycle\n'
