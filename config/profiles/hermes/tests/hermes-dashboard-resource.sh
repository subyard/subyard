#!/usr/bin/env bash
# Host-free contract for the Hermes owner-side browser route.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../../" && pwd)"
PROFILE="$ROOT/config/profiles/hermes"
DESCRIPTOR="$PROFILE/resources/dashboard.res"
HANDLER="$PROFILE/resources/dashboard/handler.sh"
TMP="$(mktemp -d)"
trap 'rm -rf -- "$TMP"' EXIT
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

[ -x "$HANDLER" ] || fail 'dashboard route handler is missing or not executable'
[ -r "$DESCRIPTOR" ] || fail 'dashboard route descriptor is missing'

if grep -Eiq 'service|auth|provider|telegram|whisper|cron' \
  "$DESCRIPTOR"; then
  fail 'descriptor crosses the infrastructure/application boundary'
fi

if grep -Eq '/srv/hermes|/home/dev/.hermes|\.env|config\.yaml|python|systemctl|journalctl|nft|provider|telegram|whisper|cron|HERMES_[A-Z_]*AUTH' \
  "$HANDLER"; then
  fail 'route handler knows about Hermes configuration, components or processes'
fi
# shellcheck source=tests/helpers/test-context.sh
. "$ROOT/tests/helpers/test-context.sh"
setup_test_context "$TMP"
if [ "${1:-}" = --prepare-parser-fixture ]; then
  export INCUS_PROJECT=subyard-hermes-bootstrap-5b9fe2b7ea30
  export YARD_INSTANCE_NAME=yard-hermes-bootstrap-5b9fe2b7ea30
fi
export HOME="$TMP/home" PATH="$TMP/bin:$PATH"
export HERMES_DASHBOARD_ADVERTISE_HOST=owner.example-tailnet.ts.net
export HERMES_DASHBOARD_HOST_PORT=19119
export HERMES_ROUTE_TEST_ROOT="$TMP"
mkdir -p "$TMP/bin"
touch "$TMP/guest-ready"

cat >"$TMP/bin/incus" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
root="${HERMES_ROUTE_TEST_ROOT:?}"
printf '%s\n' "$*" >>"$root/incus.log"
advance_revision() {
  local revision=0
  [ ! -f "$root/revision" ] || revision="$(cat "$root/revision")"
  printf '%s\n' "$((revision + 1))" >"$root/revision"
}
# Fail once the reads left in fail-<read>-after are used up.
fail_after() {
  local left
  [ -f "$root/fail-$1-after" ] || return 0
  left="$(cat "$root/fail-$1-after")"
  [ "$left" -gt 0 ] || exit 1
  printf '%s\n' "$((left - 1))" >"$root/fail-$1-after"
}
restore_pending() {
  local actual expected
  actual="$(cat "$root/revision")"; expected="$(cat "$root/restore-etag")"
  if [ "$actual" != "$expected" ]; then
    printf 'RESTORE expected-etag=%s actual-etag=%s result=etag-mismatch\n' "$expected" "$actual" >>"$root/incus.log"
  else
    cp "$root/restore-route" "$root/route"
    printf 'hermes-dashboard\n' >"$root/route-name"
    rm -f "$root/deferred"
    advance_revision
    printf 'RESTORE expected-etag=%s actual-etag=%s result=committed\n' "$expected" "$actual" >>"$root/incus.log"
    if [ -f "$root/restore-foreign" ]; then
      sed -i '3c tcp:127.0.0.1:9999' "$root/route"
      advance_revision
    fi
  fi
}
case "${1:-}" in
  info) exit 0 ;;
  query)
    fail_after query
    [ "${2:-}" = "/1.0/instances/$YARD_INSTANCE_NAME?project=$INCUS_PROJECT" ] && [ ! -f "$root/fail-query" ] || exit 1
    [ ! -f "$root/fail-query-published" ] || [ ! -f "$root/route" ] || exit 1
    if [ -f "$root/route" ]; then
      jq -Rn --arg name "$(cat "$root/route-name")" --arg extra "$(cat "$root/route-extra" 2>/dev/null)" '[inputs] as [$type, $listen, $connect, $bind] |
        {devices: {($name): ({$type, $listen, $connect, $bind} + if $extra == "" then {} else {proxy_protocol: $extra} end)}}' "$root/route"
    else printf '{"devices":{}}\n'; fi
    ;;
  list) printf '%s,RUNNING\n' "$2" ;;
  config)
    case "${2:-}" in
      device)
        case "${3:-}" in
          add)
            [ ! -f "$root/fail-add" ] || exit 1
            listen= connect= bind=
            for argument in "$@"; do
              case "$argument" in
                listen=*) listen="${argument#listen=}" ;;
                connect=*) connect="${argument#connect=}" ;;
                bind=*) bind="${argument#bind=}" ;;
              esac
            done
            printf '%s\n' "${5:-}" >"$root/route-name"
            printf '%s\n%s\n%s\n%s\n' "${6:-}" "$listen" "$connect" "$bind" >"$root/route"
            advance_revision
            ;;
          remove)
            [ ! -f "$root/fail-remove" ] || exit 1
            [ ! -f "$root/ignore-remove" ] || exit 0
            [ "${5:-}" = "$(cat "$root/route-name")" ] || exit 1
            rm -f -- "$root/route" "$root/route-name" "$root/route-extra"
            advance_revision
            ;;
        esac
        ;;
      get)
        case "${4:-}" in
          user.subyard.resource.hermes-dashboard) fail_after get; [ ! -f "$root/ownership" ] || cat "$root/ownership" ;;
          user.subyard.deferred_publication.hermes-dashboard)
            if [ -f "$root/restore-before" ]; then rm "$root/restore-before"; restore_pending; fi
            [ ! -f "$root/deferred" ] || cat "$root/deferred"
            ;;
        esac
        ;;
      set)
        if [ "${4:-}" = user.subyard.deferred_publication.hermes-dashboard ]; then
          printf '%s' "${5:-}" >"$root/deferred"; advance_revision; exit 0
        fi
        [ ! -f "$root/fail-marker-set" ] || exit 1
        case "${5:-}" in
          v1:pending:*) ;;
          *) [ ! -f "$root/fail-active-marker" ] || exit 1 ;;
        esac
        printf '%s\n' "${5:-}" >"$root/ownership"
        advance_revision
        ;;
      unset)
        if [ "${4:-}" = user.subyard.deferred_publication.hermes-dashboard ]; then
          [ ! -f "$root/fail-journal-unset" ] || exit 1
          if [ -f "$root/deferred" ]; then rm "$root/deferred"; advance_revision; fi
          if [ -f "$root/restore-after" ]; then rm "$root/restore-after"; restore_pending; fi
          exit 0
        fi
        [ ! -f "$root/fail-marker-unset" ] || exit 1
        rm -f -- "$root/ownership"
        advance_revision
        ;;
    esac
    ;;
  exec)
    case " $* " in
      *' ss -Hltn '*)
        [ -f "$root/guest-ready" ] || exit 1
        if [ -f "$root/guest-wildcard" ]; then
          printf 'LISTEN 0 5 0.0.0.0:9119 0.0.0.0:*\n'
        else
          printf 'LISTEN 0 5 127.0.0.1:9119 0.0.0.0:*\n'
        fi
        ;;
      *) exit 1 ;;
    esac
    ;;
esac
MOCK

cat >"$TMP/bin/tailscale" <<'MOCK'
#!/usr/bin/env sh
root="${HERMES_ROUTE_TEST_ROOT:?}"
[ "${1:-} ${2:-}" = 'ip -4' ] || exit 2
[ ! -f "$root/tailscale-fail" ] || exit 1
if [ -f "$root/tailscale-ips" ]; then cat "$root/tailscale-ips"; else printf '100.64.1.20\n'; fi
MOCK
cat >"$TMP/bin/getent" <<'MOCK'
#!/usr/bin/env sh
[ "${1:-}" = ahostsv4 ] || exit 2
root="${HERMES_ROUTE_TEST_ROOT:?}"
if [ -f "$root/dns-ips" ]; then
  while IFS= read -r address; do printf '%s STREAM %s\n' "$address" "${2:-}"; done <"$root/dns-ips"
else
  printf '100.64.1.20 STREAM %s\n' "${2:-}"
fi
[ ! -f "$root/dns-extra" ] || printf '203.0.113.10 STREAM %s\n' "${2:-}"
MOCK
cat >"$TMP/bin/ip" <<'MOCK'
#!/usr/bin/env sh
root="${HERMES_ROUTE_TEST_ROOT:?}"
if [ -f "$root/active-ips" ]; then cat "$root/active-ips"; else printf 'tailscale0 UP 100.64.1.20/32\n'; fi
MOCK
cat >"$TMP/bin/ss" <<'MOCK'
#!/usr/bin/env sh
[ ! -f "${HERMES_ROUTE_TEST_ROOT:?}/port-occupied" ] \
  || printf 'LISTEN 0 5 100.64.1.20:19119 0.0.0.0:*\n'
exit 0
MOCK
cat >"$TMP/bin/timeout" <<'MOCK'
#!/usr/bin/env sh
[ ! -f "${HERMES_ROUTE_TEST_ROOT:?}/owner-not-ready-remove-route" ] \
  || { rm -f -- "$HERMES_ROUTE_TEST_ROOT/route" "$HERMES_ROUTE_TEST_ROOT/route-name"; exit 1; }
[ ! -f "${HERMES_ROUTE_TEST_ROOT:?}/owner-not-ready-fail-query" ] || { touch "$HERMES_ROUTE_TEST_ROOT/fail-query"; exit 1; }
[ ! -f "${HERMES_ROUTE_TEST_ROOT:?}/owner-not-ready" ] || exit 1
[ -f "${HERMES_ROUTE_TEST_ROOT:?}/route" ]
MOCK
cat >"$TMP/bin/sleep" <<'MOCK'
#!/usr/bin/env sh
exit 0
MOCK
chmod 0755 "$TMP/bin/"*

SUBYARD_RESOURCE_MODE=prepare "$HANDLER" up >"$TMP/up-plan.json"
if [ "${1:-}" = --prepare-parser-fixture ]; then
  cp "$TMP/up-plan.json" "$2/up.json"
  for verb in up down; do
    [ "$verb" = up ] || SUBYARD_RESOURCE_MODE=prepare "$HANDLER" "$verb" > "$2/$verb.json"
    # The parser contract captures its approved plan before native apply runs.
    printf '%s-plan\n' "$verb"
    IFS= read -r approval
    [ "$approval" = apply ] || fail 'parser fixture did not approve native apply'
    SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION="$verb" SUBYARD_OPERATION_ID=hermes-parser-fixture \
      SUBYARD_RESOURCE_BINDING="$(jq -r .binding "$2/$verb.json")" \
      SUBYARD_RESOURCE_STEPS="$(jq -c .steps "$2/$verb.json")" "$HANDLER" "$verb" > "$TMP/$verb.out"
    SUBYARD_RESOURCE_MODE=verify "$HANDLER" "$verb" > "$2/$verb-verified.json"
    SUBYARD_RESOURCE_MODE=prepare "$HANDLER" "$verb" > "$2/$verb-noop.json"
    printf '%s-verified\n' "$verb"
  done
  exit 0
fi
grep -Fq '"action":"up","changed":true' "$TMP/up-plan.json" \
  || fail 'up prepare did not describe the route change'
[ ! -e "$TMP/route" ] || fail 'up prepare mutated the route'
jq -e '.schema == "yard.resource-action-assessment.v2" and (.binding|test("^[0-9a-f]{64}$")) and .steps[0].decision == "apply"' \
  "$TMP/up-plan.json" >/dev/null || fail 'up lacks a bounded exact native plan'
if SUBYARD_RESOURCE_MODE=verify "$HANDLER" up >"$TMP/before-verify.json"; then
  jq -e '.changed == true' "$TMP/before-verify.json" >/dev/null \
    || fail 'native verify claimed an absent route converged'
fi

SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=up SUBYARD_OPERATION_ID=op-up \
  "$HANDLER" up >"$TMP/up.out"
[ "$(sed -n '1p' "$TMP/route")" = proxy ] || fail 'route is not a proxy device'
grep -Fxq 'tcp:100.64.1.20:19119' "$TMP/route" \
  || fail 'route did not bind the exact Tailscale address'
grep -Fxq 'tcp:127.0.0.1:9119' "$TMP/route" \
  || fail 'route did not target guest loopback'
[ "$(sed -n '4p' "$TMP/route")" = host ] || fail 'route is not host-bound'
grep -Eq '^config device add [^ ]+ hermes-dashboard proxy .*listen=tcp:100\.64\.1\.20:19119 .*connect=tcp:127\.0\.0\.1:9119 .*bind=host' \
  "$TMP/incus.log" || fail 'route add did not use the exact declared device name and type'
[ "$(<"$TMP/ownership")" = \
  'v1:d839b683e89c7f8706a2e0131fe0c5fd421031a09781e01b0ffede6239c54f26' ] \
  || fail 'route ownership metadata does not fingerprint the exact created device'
SUBYARD_RESOURCE_MODE=verify "$HANDLER" up >"$TMP/up-verify.json"
jq -e '.changed == false and .steps[0].decision == "skip" and .steps[0].observed == .steps[0].desired' \
  "$TMP/up-verify.json" >/dev/null || fail 'up native verify did not prove convergence'
[ "$(jq -r .binding "$TMP/up-plan.json")" = "$(jq -r .binding "$TMP/up-verify.json")" ] \
  || fail 'up verify changed the approved target/desired binding'

SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=is-up SUBYARD_OPERATION_ID=op-is-up \
  "$HANDLER" is-up

# Ownership must survive mutable endpoint reconfiguration and authorize replacement of only
# the exact route previously created by this resource.
old_ownership="$(<"$TMP/ownership")"
export HERMES_DASHBOARD_HOST_PORT=19120
SUBYARD_RESOURCE_MODE=prepare "$HANDLER" up >"$TMP/reconfigure-plan.json"
grep -Fq '"action":"up","changed":true' "$TMP/reconfigure-plan.json" \
  || fail 'route reconfiguration was not assessed as a change'
touch "$TMP/fail-remove"
if SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=up \
  SUBYARD_OPERATION_ID=op-reconfigure-remove-failure \
  "$HANDLER" up >"$TMP/reconfigure-remove-failure.out" 2>&1; then
  fail 'route reconfiguration accepted an injected removal failure'
fi
grep -Fxq 'tcp:100.64.1.20:19119' "$TMP/route" \
  || fail 'failed replacement changed the existing route'
[ "$(<"$TMP/ownership")" = "$old_ownership" ] \
  || fail 'failed replacement cleared ownership of a still-live route'
rm -f -- "$TMP/fail-remove"
SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=up SUBYARD_OPERATION_ID=op-reconfigure \
  "$HANDLER" up >"$TMP/reconfigure.out"
grep -Fxq 'tcp:100.64.1.20:19120' "$TMP/route" \
  || fail 'owned route was not replaced after its port changed'
[ "$(<"$TMP/ownership")" != "$old_ownership" ] \
  || fail 'route ownership metadata did not track the replacement device'

printf true >"$TMP/route-extra"
if SUBYARD_RESOURCE_MODE=prepare "$HANDLER" up >"$TMP/extra-option.out" 2>&1; then
  fail 'route with an unexpected proxy option retained trusted ownership'
fi
rm -f -- "$TMP/route-extra"

unset HERMES_DASHBOARD_ADVERTISE_HOST HERMES_DASHBOARD_HOST_PORT
SUBYARD_RESOURCE_MODE=prepare "$HANDLER" down >"$TMP/down-plan.json"
grep -Fq '"action":"down","changed":true' "$TMP/down-plan.json" \
  || fail 'route withdrawal was not available after settings were cleared'
SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=down SUBYARD_OPERATION_ID=op-down \
  "$HANDLER" down >"$TMP/down.out"
[ ! -e "$TMP/route" ] || fail 'down left the owned route attached'
[ ! -e "$TMP/ownership" ] || fail 'down left route ownership metadata behind'
SUBYARD_RESOURCE_MODE=verify "$HANDLER" down >"$TMP/down-verify.json"
jq -e '.changed == false and .steps[0].observed == "absent" and .steps[0].desired == "absent"' \
  "$TMP/down-verify.json" >/dev/null || fail 'down native verify did not prove absence'

export HERMES_DASHBOARD_ADVERTISE_HOST=owner.example-tailnet.ts.net
export HERMES_DASHBOARD_HOST_PORT=19119

export HERMES_DASHBOARD_ADVERTISE_HOST=127.0.0.1
printf '127.0.0.1\n' >"$TMP/dns-ips"
if SUBYARD_RESOURCE_MODE=prepare "$HANDLER" up >"$TMP/loopback-owner.out" 2>&1; then
  fail 'up accepted localhost for a Tailscale-only owner route'
fi
rm -f -- "$TMP/dns-ips"

export HERMES_DASHBOARD_ADVERTISE_HOST=public.example.net
printf '203.0.113.10\n' >"$TMP/dns-ips"
if SUBYARD_RESOURCE_MODE=prepare "$HANDLER" up >"$TMP/public-owner.out" 2>&1; then
  fail 'up accepted a public non-Tailscale owner address'
fi
rm -f -- "$TMP/dns-ips"

export HERMES_DASHBOARD_ADVERTISE_HOST=owner.example-tailnet.ts.net
printf 'eth0 UP 192.0.2.10/24\n' >"$TMP/active-ips"
if SUBYARD_RESOURCE_MODE=prepare "$HANDLER" up >"$TMP/inactive-owner.out" 2>&1; then
  fail 'up accepted a Tailscale address that is not active on the owner host'
fi
rm -f -- "$TMP/active-ips"

touch "$TMP/tailscale-fail"
if SUBYARD_RESOURCE_MODE=prepare "$HANDLER" up >"$TMP/missing-tailscale.out" 2>&1; then
  fail 'up accepted an unavailable Tailscale identity source'
fi
rm -f -- "$TMP/tailscale-fail"

touch "$TMP/port-occupied"
if SUBYARD_RESOURCE_MODE=prepare "$HANDLER" up >"$TMP/occupied-port.out" 2>&1; then
  fail 'up accepted an occupied owner-host port'
fi
rm -f -- "$TMP/port-occupied"

# Publishing records pending ownership before adding the public device. Every partial-failure path
# must either remove the device or retain matching metadata so a later down can recover it.
touch "$TMP/fail-marker-set"
if SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=up SUBYARD_OPERATION_ID=op-marker-failure \
  "$HANDLER" up >"$TMP/marker-failure.out" 2>&1; then
  fail 'route publication accepted a pending-marker failure'
fi
[ ! -e "$TMP/route" ] && [ ! -e "$TMP/ownership" ] \
  || fail 'pending-marker failure published a route or retained metadata'
rm -f -- "$TMP/fail-marker-set"

touch "$TMP/fail-add"
if SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=up SUBYARD_OPERATION_ID=op-add-failure \
  "$HANDLER" up >"$TMP/add-failure.out" 2>&1; then
  fail 'route publication accepted a device-add failure'
fi
[ ! -e "$TMP/route" ] && [ ! -e "$TMP/ownership" ] \
  || fail 'device-add failure retained route state'
rm -f -- "$TMP/fail-add"

touch "$TMP/fail-active-marker"
if SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=up SUBYARD_OPERATION_ID=op-active-marker-failure \
  "$HANDLER" up >"$TMP/active-marker-failure.out" 2>&1; then
  fail 'route publication accepted an active-marker failure'
fi
[ ! -e "$TMP/route" ] && [ ! -e "$TMP/ownership" ] \
  || fail 'active-marker failure was not rolled back completely'
rm -f -- "$TMP/fail-active-marker"

touch "$TMP/owner-not-ready" "$TMP/fail-remove"
if SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=up SUBYARD_OPERATION_ID=op-rollback-failure \
  "$HANDLER" up >"$TMP/rollback-failure.out" 2>&1; then
  fail 'endpoint-readiness and rollback failure was accepted'
fi
[ -e "$TMP/route" ] && [ "$(<"$TMP/ownership")" = \
  'v1:d839b683e89c7f8706a2e0131fe0c5fd421031a09781e01b0ffede6239c54f26' ] \
  || fail 'incomplete rollback lost ownership of the still-live route'
rm -f -- "$TMP/owner-not-ready" "$TMP/fail-remove"
SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=down SUBYARD_OPERATION_ID=op-recover-down \
  "$HANDLER" down >"$TMP/recover-down.out"
[ ! -e "$TMP/route" ] && [ ! -e "$TMP/ownership" ] \
  || fail 'down did not recover an incomplete publication rollback'

# A device read that fails during the publication or its rollback still reaches the closing message.
for fault in fail-query-published owner-not-ready-fail-query; do
  touch "$TMP/$fault"
  if SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=up SUBYARD_OPERATION_ID=op-rollback-read \
    "$HANDLER" up >"$TMP/rollback-read.out" 2>&1; then
    fail "up accepted a failed device read ($fault)"
  fi
  rm -f -- "$TMP/$fault" "$TMP/fail-query"
  grep -Fq 'rollback is incomplete; retry dashboard down' "$TMP/rollback-read.out" \
    || { cat "$TMP/rollback-read.out" >&2; fail "a failed read hid the incomplete rollback ($fault)"; }
  SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=down SUBYARD_OPERATION_ID=op-rollback-read-down \
    "$HANDLER" down >/dev/null || fail "down did not recover from a failed read ($fault)"
  [ ! -e "$TMP/route" ] && [ ! -e "$TMP/ownership" ] || fail "down left the route of a failed up ($fault)"
done

# Down reports success only when a read shows that the device is gone. A failed read, a device
# that stays attached and a failed removal all fail, and none of them drops the receipt.
SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=up SUBYARD_OPERATION_ID=op-stuck-up \
  "$HANDLER" up >/dev/null || fail 'up before the stuck device cases failed'
# The first or a later read of the route or its receipt fails: status goes on and calls the route
# unknown, and up and down name the failed read. None of them calls the route foreign or absent.
for read in query get; do
  for left in 0 1; do
    for verb in up down status; do
      # Status reads the receipt once.
      [ "$verb-$read-$left" != status-get-1 ] || continue
      mode=prepare; [ "$verb" != status ] || mode=apply
      printf '%s\n' "$left" >"$TMP/fail-$read-after"
      result=0
      SUBYARD_RESOURCE_MODE="$mode" SUBYARD_RESOURCE_ACTION="$verb" SUBYARD_OPERATION_ID=op-unread \
        "$HANDLER" "$verb" >"$TMP/unread.out" 2>&1 || result=$?
      rm -f -- "$TMP/fail-$read-after"
      expected='could not read'
      if [ "$verb" = status ]; then
        expected='whether it is published is unknown'
        [ "$result" -eq 0 ] && grep -Fq 'loopback endpoint is listening' "$TMP/unread.out" || result=0-expected
      else [ "$result" -ne 0 ] || result=0-refused; fi
      [[ "$result" != 0-* ]] && grep -Fq "$expected" "$TMP/unread.out" &&
        ! grep -Eq 'foreign|without matching|absent|divergent|jq:' "$TMP/unread.out" \
        || { cat "$TMP/unread.out" >&2; fail "$verb misreported a failed $read after $left reads"; }
    done
  done
done
for fault in ignore-remove fail-remove fail-query; do
  touch "$TMP/$fault"
  if SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=down SUBYARD_OPERATION_ID=op-stuck-down \
    "$HANDLER" down >"$TMP/stuck-down.out" 2>&1; then
    fail "down reported success while the route was attached ($fault)"
  fi
  [ "$fault" = fail-query ] || grep -Fq 'its port is still published' "$TMP/stuck-down.out" \
    || fail "down did not say that the port is still published ($fault)"
  [ -e "$TMP/route" ] && [ -s "$TMP/ownership" ] || fail "a failed down dropped the route receipt ($fault)"
  rm -f -- "$TMP/$fault"
done
# An earlier release's down could drop the receipt and leave the route published: down removes
# such a leftover of exactly this route's shape, and up names that command.
rm -f -- "$TMP/ownership"
if SUBYARD_RESOURCE_MODE=prepare "$HANDLER" up >"$TMP/leftover-up.out" 2>&1; then
  fail 'up took over a route without a receipt'
fi
grep -Fq 'dashboard down' "$TMP/leftover-up.out" || fail 'up did not name the command that removes a leftover route'
SUBYARD_RESOURCE_MODE=prepare "$HANDLER" down | jq -e '.changed == true' >/dev/null || fail 'down did not plan a leftover route'
SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=down SUBYARD_OPERATION_ID=op-leftover-down \
  "$HANDLER" down >/dev/null || fail 'down refused a leftover route of its own shape'
[ ! -e "$TMP/route" ] || fail 'down left the leftover route published'

# If the proxy disappears during readiness rollback, a simultaneous metadata-unset failure must
# be reported as incomplete rather than claiming that the route and its ownership were removed.
touch "$TMP/owner-not-ready-remove-route" "$TMP/fail-marker-unset"
if SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=up \
  SUBYARD_OPERATION_ID=op-readiness-device-race \
  "$HANDLER" up >"$TMP/readiness-device-race.out" 2>&1; then
  fail 'readiness rollback accepted an externally disappeared route'
fi
grep -Fq 'rollback is incomplete' "$TMP/readiness-device-race.out" \
  || fail 'readiness rollback masked stale ownership metadata removal failure'
[ ! -e "$TMP/route" ] && [ -e "$TMP/ownership" ] \
  || fail 'readiness race did not retain only the recoverable ownership marker'
rm -f -- "$TMP/owner-not-ready-remove-route" "$TMP/fail-marker-unset"
SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=down \
  SUBYARD_OPERATION_ID=op-readiness-device-race-recovery \
  "$HANDLER" down >"$TMP/readiness-device-race-recovery.out"
[ ! -e "$TMP/ownership" ] || fail 'down did not recover readiness-race metadata'

printf '%s\n' disk 'tcp:100.64.1.20:19119' 'tcp:127.0.0.1:9119' host >"$TMP/route"
printf '%s\n' hermes-dashboard >"$TMP/route-name"
foreign_before="$(sha256sum "$TMP/route")"
if SUBYARD_RESOURCE_MODE=prepare "$HANDLER" up >"$TMP/foreign-prepare.out" 2>&1; then
  fail 'up prepare accepted a foreign same-name device'
fi
[ "$(sha256sum "$TMP/route")" = "$foreign_before" ] \
  || fail 'foreign-device prepare changed the device'
if SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=up SUBYARD_OPERATION_ID=op-foreign-up \
  "$HANDLER" up >"$TMP/foreign-up.out" 2>&1; then
  fail 'up replaced a foreign same-name device'
fi
[ "$(sha256sum "$TMP/route")" = "$foreign_before" ] \
  || fail 'failed foreign-device up changed the device'
if SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=down SUBYARD_OPERATION_ID=op-foreign-down \
  "$HANDLER" down >"$TMP/foreign-down.out" 2>&1; then
  fail 'down removed a foreign same-name device'
fi
[ "$(sha256sum "$TMP/route")" = "$foreign_before" ] \
  || fail 'failed foreign-device down changed the device'
for shape in 'tcp:100.64.1.20:19119 tcp:127.0.0.1:22 host' 'tcp:0.0.0.0:19119 tcp:127.0.0.1:9119 host' \
  'tcp:100.64.1.20:19119 tcp:127.0.0.1:9119 instance'; do
  printf 'proxy\n%s\n' "${shape// /$'\n'}" >"$TMP/route"
  if SUBYARD_RESOURCE_MODE=prepare "$HANDLER" down >/dev/null 2>&1; then
    fail "down accepted a foreign device without a receipt ($shape)"
  fi
done
rm -f -- "$TMP/route" "$TMP/route-name"

touch "$TMP/dns-extra"
if SUBYARD_RESOURCE_MODE=prepare "$HANDLER" up >"$TMP/ambiguous.out" 2>&1; then
  fail 'up accepted a hostname with mixed Tailscale and public IPv4 answers'
fi
[ ! -e "$TMP/route" ] || fail 'ambiguous DNS refusal changed the route'
rm -f -- "$TMP/dns-extra"

rm -f -- "$TMP/guest-ready"
if SUBYARD_RESOURCE_MODE=prepare "$HANDLER" up >"$TMP/not-ready.out" 2>&1; then
  fail 'up accepted an absent guest loopback endpoint'
fi
[ ! -e "$TMP/route" ] || fail 'failed readiness check changed the route'

touch "$TMP/guest-ready" "$TMP/guest-wildcard"
if SUBYARD_RESOURCE_MODE=prepare "$HANDLER" up >"$TMP/wildcard.out" 2>&1; then
  fail 'up accepted a wildcard guest listener'
fi
[ ! -e "$TMP/route" ] || fail 'wildcard refusal changed the route'

rm -f "$TMP/guest-wildcard"
for race in before after foreign failed-revoke contradictory; do
  SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=up SUBYARD_OPERATION_ID=seed-cancel-race "$HANDLER" up >/dev/null
  cp "$TMP/route" "$TMP/restore-route"
  saved="$(jq -cn --arg marker "$(cat "$TMP/ownership")" --arg listen "$(sed -n '2p' "$TMP/route")" \
    '{version:1,ownership:$marker,device:{type:"proxy",bind:"host",listen:$listen,connect:"tcp:127.0.0.1:9119"}}')"
  incus config set "$YARD_INSTANCE_NAME" user.subyard.deferred_publication.hermes-dashboard "$saved" --project "$INCUS_PROJECT" >/dev/null
  incus config device remove "$YARD_INSTANCE_NAME" hermes-dashboard >/dev/null
  cp "$TMP/revision" "$TMP/restore-etag"
  printf 'running\n' >"$TMP/desired-power"
  case "$race" in
    before) touch "$TMP/restore-before" ;;
    after) touch "$TMP/restore-after" ;;
    foreign) touch "$TMP/restore-before" "$TMP/restore-foreign" ;;
    failed-revoke) touch "$TMP/fail-journal-unset" ;;
    contradictory) jq '.ownership="foreign"' "$TMP/deferred" >"$TMP/changed"; mv "$TMP/changed" "$TMP/deferred" ;;
  esac
  : >"$TMP/incus.log"
  if [ "$race" = foreign ] || [ "$race" = failed-revoke ] || [ "$race" = contradictory ]; then
    if SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=down SUBYARD_OPERATION_ID=cancel-race "$HANDLER" down >"$TMP/cancel-$race.out" 2>&1; then
      fail "Hermes cancellation accepted $race"
    fi
    [ -f "$TMP/ownership" ] || fail 'failed cancellation lost the recovery receipt'
    if [ "$race" = foreign ]; then
      grep -Fxq 'tcp:127.0.0.1:9999' "$TMP/route" || fail 'cancellation removed a just-diverged device'
    else
      [ -f "$TMP/deferred" ] && [ ! -f "$TMP/route" ] || fail 'failed revoke changed recoverable state'
    fi
    rm -f "$TMP/route" "$TMP/route-name" "$TMP/deferred" "$TMP/ownership" "$TMP/restore-foreign" "$TMP/fail-journal-unset"
  else
    SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=down SUBYARD_OPERATION_ID=cancel-race "$HANDLER" down >/dev/null
    [ ! -f "$TMP/route" ] && [ ! -f "$TMP/deferred" ] && [ ! -f "$TMP/ownership" ] \
      || fail "Hermes cancellation left a just-restored or restorable route: $race"
    expected=committed; [ "$race" != after ] || expected=etag-mismatch
    grep -Fq "result=$expected" "$TMP/incus.log" || fail 'fixture did not exercise required ETag ordering'
    SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=down SUBYARD_OPERATION_ID=repeat-cancel "$HANDLER" down >/dev/null
  fi
  [ "$(cat "$TMP/desired-power")" = running ] || fail 'cancellation changed desired power'
  if grep -Eq 'config (set|unset) [^ ]+ user.subyard.desired_power' "$TMP/incus.log"; then fail 'cancellation mutated desired power'; fi
done

printf 'ok: Hermes route is infrastructure-only and fail-closed\n'
