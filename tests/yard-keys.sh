#!/usr/bin/env bash
# Host-free encrypted-ledger contract: trust, Git exchange, convergence, local-only and quarantine.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=tests/helpers/test-lib.sh
. "$ROOT/tests/helpers/test-lib.sh"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/subyard-yard-keys.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT

# shellcheck source=tests/helpers/credential-context.sh
. "$ROOT/tests/helpers/credential-context.sh"
setup_credential_context "$TMP"

# A source checkout is a valid development/E2E runtime after its explicit build. This fallback must
# not require a release install, while a release runtime remains preferred as soon as one exists.
[ -x "$ROOT/.build/yard" ] || fail 'development engine must be built before credential tests'
YARD_RUNTIME_ROOT="$TMP/missing-runtime" \
SUBYARD_KEYS_SYSTEMD_DIR="$TMP/dev-systemd" \
ASSUME_YES=1 \
  "$ROOT/scripts/install-keys-auto-sync.sh" >/dev/null
grep -Fxq "ExecStart=$ROOT/.build/yard _keys-auto-sync --if-due" \
  "$TMP/dev-systemd/subyard-keys-sync.service" \
  || fail 'credential timer did not accept the explicit development candidate'

# The remaining checks run a repository whose profile declares a synthetic file consumer.
setup_test_repository "$TMP/synthetic" "$ROOT"
ROOT="$TMP/synthetic/runtime"

install -d "$SUBYARD_HOME/runtime/current/bin"
ln -s "$ROOT/bin/yard" "$SUBYARD_HOME/runtime/current/bin/yard"

# A forced/non-login SSH command has no ambient user-bus variables. The installer must address the
# lingered user manager explicitly so real-host initialization can enable its timer from that path.
mkdir -p "$TMP/timer-bin"
cat > "$TMP/timer-bin/systemctl" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
printf '%s|%s|%s\n' "${XDG_RUNTIME_DIR:-}" "${DBUS_SESSION_BUS_ADDRESS:-}" "$*" \
  >> "$SYSTEMCTL_CALLS"
SH
cat > "$TMP/timer-bin/loginctl" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
case "$*" in
  'show-user '*'-p Linger --value') printf 'yes\n' ;;
  *) exit 2 ;;
esac
SH
chmod +x "$TMP/timer-bin/systemctl" "$TMP/timer-bin/loginctl"
unset XDG_RUNTIME_DIR DBUS_SESSION_BUS_ADDRESS
SYSTEMCTL_CALLS="$TMP/systemctl-calls" \
SUBYARD_KEYS_SYSTEMD_DIR="$TMP/live-systemd" \
SUBYARD_KEYS_SYSTEMD_SKIP_ENABLE=0 \
PATH="$TMP/timer-bin:$PATH" \
ASSUME_YES=1 \
  env -u XDG_RUNTIME_DIR -u DBUS_SESSION_BUS_ADDRESS \
  "$ROOT/scripts/install-keys-auto-sync.sh" >/dev/null
expected_runtime="/run/user/$(id -u)"
grep -Fxq "$expected_runtime|unix:path=$expected_runtime/bus|--user show-environment" "$TMP/systemctl-calls" \
  || fail 'credential timer did not address the lingered user manager from a non-login command'
grep -Fxq "$expected_runtime|unix:path=$expected_runtime/bus|--user daemon-reload" "$TMP/systemctl-calls" \
  || fail 'credential timer reload lost the explicit user-bus environment'
grep -Fxq "$expected_runtime|unix:path=$expected_runtime/bus|--user enable --now subyard-keys-sync.timer" \
  "$TMP/systemctl-calls" || fail 'credential timer enable lost the explicit user-bus environment'


# One and two start as stores of a release before post-quantum identities. Init of the second yard on
# host one is that host's update: it adds the post-quantum identity, keeps the classic one, and
# derives nothing from the peer. Two stays on the older release until the post-quantum section.
FAKE_AGE_CLASSIC=1 bootstrap_keys one >/dev/null
initial_actor_one="$(jq -r '.actorId' "$SUBYARD_KEYS_ROOT/one/identity.json")"
initial_age_one="$(jq -r '.ageRecipient' "$SUBYARD_KEYS_ROOT/one/identity.json")"
FAKE_AGE_CLASSIC=1 bootstrap_keys two >/dev/null
bootstrap_keys one_alt >/dev/null
[ "$(jq -r '.ageRecipient' "$SUBYARD_KEYS_ROOT/one/identity.json")" = "$initial_age_one" ] \
  || fail 'the update replaced the classic age identity'
[ "$(stat -c '%a' "$SUBYARD_KEYS_ROOT/one/identity/age-pq.txt")" = 600 ] || fail 'post-quantum identity missing or not private'
jq -e '.kind == "age-pq-recipient" and (.pqRecipient | startswith("age1pq1"))' \
  "$SUBYARD_KEYS_ROOT/one/pq/$initial_actor_one/statement.json" >/dev/null || fail 'the update wrote no own statement'
[ ! -e "$SUBYARD_KEYS_ROOT/two/identity/age-pq.txt" ] || fail 'an older store got a post-quantum identity without its init'
# The same binary serves both hosts; a directory in place of two's key keeps two on the older
# release (each write or refresh warns and stays classic) until the post-quantum section.
mkdir "$SUBYARD_KEYS_ROOT/two/identity/age-pq.txt"
pq_before="$(sha256sum "$SUBYARD_KEYS_ROOT/one/identity/age-pq.txt" "$SUBYARD_KEYS_ROOT/one/pq/$initial_actor_one/statement.json")"
bootstrap_keys one >/dev/null
[ "$(sha256sum "$SUBYARD_KEYS_ROOT/one/identity/age-pq.txt" "$SUBYARD_KEYS_ROOT/one/pq/$initial_actor_one/statement.json")" = "$pq_before" ] \
  || fail 'repeated init changed the post-quantum identity'
ASSUME_YES=1 "$ROOT/scripts/install-keys-auto-sync.sh" >/dev/null
grep -Fxq "ExecStart=$SUBYARD_HOME/runtime/current/bin/yard _keys-auto-sync --if-due" \
  "$SUBYARD_KEYS_SYSTEMD_DIR/subyard-keys-sync.service" \
  || fail 'credential timer did not prefer the release runtime'
[ -r "$SUBYARD_KEYS_ROOT/one/identity/age.txt" ] || fail 'yard one age identity missing'
[ "$(stat -c '%a' "$SUBYARD_KEYS_ROOT/one/identity/age.txt")" = 600 ] || fail 'age identity mode is not 0600'
[ "$(jq -r '.actorId' "$SUBYARD_KEYS_ROOT/one/identity.json")" = "$initial_actor_one" ] \
  || fail 'second local yard did not reuse the host identity'
[ ! -e "$SUBYARD_KEYS_ROOT/one/one_alt" ] || fail 'host ledger created a per-yard child store'
if yard_one_alt keys trust @one --yes >"$TMP/same-host-trust.out" 2>&1; then
  fail 'two contexts on the same host enrolled duplicate cryptographic trust'
fi
grep -Fq 'same key identity' "$TMP/same-host-trust.out" || fail 'same-host trust rejection was unclear'
grep -Fq 'Persistent=true' "$SUBYARD_KEYS_SYSTEMD_DIR/subyard-keys-sync.timer" || fail 'persistent timer missing'
grep -Fq 'OnUnitActiveSec=5h30min' "$SUBYARD_KEYS_SYSTEMD_DIR/subyard-keys-sync.timer" || fail 'timer interval drifted'
grep -Fq '_keys-auto-sync --if-due' "$SUBYARD_KEYS_SYSTEMD_DIR/subyard-keys-sync.service" \
  || fail 'timer service does not synchronize the host ledger'
if grep -Fq -- '--all-contexts' "$SUBYARD_KEYS_SYSTEMD_DIR/subyard-keys-sync.service"; then
  fail 'timer still assumes one ledger per yard context'
fi

# Recover XDG_RUNTIME_DIR for a lingering user manager.
mkdir -m 0700 "$TMP/runtime"
mkdir -p "$TMP/bin"
cat > "$TMP/bin/loginctl" <<'SH'
#!/usr/bin/env bash
case "$*" in *'show-user'*'-p Linger --value'*) printf 'yes\n' ;; *) exit 2 ;; esac
SH
cat > "$TMP/bin/systemctl" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
[ "${XDG_RUNTIME_DIR:-}" = "$EXPECTED_RUNTIME_DIR" ] || exit 80
[ -d "$EXPECTED_RUNTIME_DIR" ] || exit 79
printf '%s\n' "$*" >> "$SYSTEMCTL_LOG"
case "$*" in
  *'is-enabled'*) [ -e "$SYSTEMCTL_ENABLED" ] ;;
  *'enable --now'*) touch "$SYSTEMCTL_ENABLED" ;;
esac
SH
chmod +x "$TMP/bin/loginctl" "$TMP/bin/systemctl"
unset XDG_RUNTIME_DIR DBUS_SESSION_BUS_ADDRESS
SUBYARD_KEYS_SYSTEMD_SKIP_ENABLE=0 \
SUBYARD_KEYS_RUNTIME_DIR="$TMP/runtime" \
EXPECTED_RUNTIME_DIR="$TMP/runtime" \
SYSTEMCTL_LOG="$TMP/systemctl.log" \
SYSTEMCTL_ENABLED="$TMP/systemctl-enabled" \
PATH="$TMP/bin:$PATH" \
ASSUME_YES=1 "$ROOT/scripts/install-keys-auto-sync.sh" >/dev/null
grep -Fxq -- '--user daemon-reload' "$TMP/systemctl.log" \
  || fail 'credential timer did not rediscover the user systemd runtime'
grep -Fxq -- '--user enable --now subyard-keys-sync.timer' "$TMP/systemctl.log" \
  || fail 'credential timer was not enabled through the rediscovered user systemd runtime'
SUBYARD_KEYS_SYSTEMD_SKIP_ENABLE=0 \
SUBYARD_KEYS_RUNTIME_DIR="$TMP/runtime" \
EXPECTED_RUNTIME_DIR="$TMP/runtime" \
SYSTEMCTL_LOG="$TMP/systemctl.log" \
SYSTEMCTL_ENABLED="$TMP/systemctl-enabled" \
PATH="$TMP/bin:$PATH" \
"$ROOT/scripts/install-keys-auto-sync.sh" --check \
  || fail 'credential timer convergence check did not rediscover the user systemd runtime'
# Installing needs root only to enable lingering or to start the user manager.
check_root() {
  SUBYARD_KEYS_SYSTEMD_SKIP_ENABLE=0 SUBYARD_KEYS_RUNTIME_DIR="$1" EXPECTED_RUNTIME_DIR="$TMP/runtime" \
    SYSTEMCTL_LOG="$TMP/check-root.log" SYSTEMCTL_ENABLED="$TMP/check-root-enabled" PATH="$2:$PATH" \
    "$ROOT/scripts/install-keys-auto-sync.sh" --check-root
}
check_root "$TMP/runtime" "$TMP/bin" || fail 'a disabled credential timer alone asks for root'
mkdir "$TMP/no-linger"
ln -s "$TMP/bin/systemctl" "$TMP/no-linger/systemctl"
printf '#!/bin/sh\necho no\n' > "$TMP/no-linger/loginctl"
chmod +x "$TMP/no-linger/loginctl"
if check_root "$TMP/runtime" "$TMP/no-linger"; then fail 'enabling lingering was reported as needing no root'; fi
if check_root "$TMP/no-runtime" "$TMP/bin"; then fail 'starting the user manager was reported as needing no root'; fi

cat > "$TMP/bin/sudo" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
[ "${1:-}" != -- ] || shift
[ "$1 $2" = 'systemctl start' ] || exit 81
mkdir -m 0700 "$EXPECTED_RUNTIME_DIR"
printf '%s\n' "$*" >> "$SUDO_LOG"
SH
chmod +x "$TMP/bin/sudo"
find "$TMP/runtime" -depth -delete
unset XDG_RUNTIME_DIR DBUS_SESSION_BUS_ADDRESS
SUBYARD_KEYS_SYSTEMD_SKIP_ENABLE=0 \
SUBYARD_KEYS_RUNTIME_DIR="$TMP/runtime" \
EXPECTED_RUNTIME_DIR="$TMP/runtime" \
SYSTEMCTL_LOG="$TMP/systemctl.log" \
SYSTEMCTL_ENABLED="$TMP/systemctl-enabled" \
SUDO_LOG="$TMP/sudo.log" \
PATH="$TMP/bin:$PATH" \
ASSUME_YES=1 "$ROOT/scripts/install-keys-auto-sync.sh" >/dev/null
grep -Eq '^systemctl start user@[0-9]+\.service$' "$TMP/sudo.log" \
  || fail 'credential timer did not start a missing lingering user manager'

if yard_one keys init --yes >"$TMP/removed-init.out" 2>&1; then fail 'removed keys init command still succeeds'; fi
grep -Eq 'unknown keys command.*init' "$TMP/removed-init.out" || fail 'removed keys init command has unclear error'

yard_one keys trust @two --yes >/dev/null
jq -e '.manualOnly == false and .trusted == true' "$SUBYARD_KEYS_ROOT/one/peers/two.json" >/dev/null \
  || fail 'trust did not enable automatic sync by default'
actor_one="$(jq -r '.actorId' "$SUBYARD_KEYS_ROOT/one/identity.json")"
actor_two="$(jq -r '.actorId' "$SUBYARD_KEYS_ROOT/two/identity.json")"
[[ "$actor_one" = host-* ]] || fail 'host identity actor is not host-scoped'
jq -e '.identityScope == "host"' "$SUBYARD_KEYS_ROOT/one/identity.json" >/dev/null \
  || fail 'identity scope is not explicit'
jq -e '.transport == "local" and .manualOnly == false and .trusted == true' \
  "$SUBYARD_KEYS_ROOT/one/peers/two.json" >/dev/null || fail 'trust initiator is not active+automatic'
jq -e '.transport == "inbound" and .manualOnly == true and .trusted == true' \
  "$SUBYARD_KEYS_ROOT/two/peers/one.json" >/dev/null || fail 'reciprocal trust side is not passive+respond-only'
grep -q "^$actor_two " "$SUBYARD_KEYS_ROOT/one/allowed_signers" \
  || fail 'initiator did not trust the reciprocal signing identity'
grep -q "^$actor_one " "$SUBYARD_KEYS_ROOT/two/allowed_signers" \
  || fail 'passive side did not trust the initiator signing identity'
cp "$SUBYARD_KEYS_ROOT/two/identity.json" "$TMP/two-identity.json"
jq '.signingPublic="ssh-ed25519 AAAAchanged"' "$TMP/two-identity.json" \
  > "$SUBYARD_KEYS_ROOT/two/identity.json"
chmod 0600 "$SUBYARD_KEYS_ROOT/two/identity.json"
if yard_one keys trust @two --yes >"$TMP/identity-rotation.out" 2>&1; then
  fail 'known peer silently rotated its signing identity'
fi
grep -Eiq 'identity|signing' "$TMP/identity-rotation.out" \
  || fail 'peer identity rotation rejection was unclear'
install -m 0600 "$TMP/two-identity.json" "$SUBYARD_KEYS_ROOT/two/identity.json"
yard_one keys status > "$TMP/active-status.out"
yard_two keys status > "$TMP/passive-status.out"
grep -Eq 'peer +two +role=active +policy=automatic' "$TMP/active-status.out" \
  || fail 'status did not expose the active automatic initiator'
grep -Eq 'peer +one +role=passive +policy=respond-only .*last-success=n/a' "$TMP/passive-status.out" \
  || fail 'status did not expose the passive respond-only side'
grep -Eq '^keys .* pq=yes$' "$TMP/active-status.out" || fail 'status did not show the updated host as post-quantum'
grep -Eq 'peer +two .* pq=no' "$TMP/active-status.out" || fail 'status did not show the older peer without post-quantum'
grep -Eq '^keys .* pq=pending$' "$TMP/passive-status.out" || fail 'status did not show the older host as pending'
if yard_two keys auto-sync resume @one --yes >"$TMP/passive-resume.out" 2>&1; then
  fail 'passive peer enabled auto-sync without a reverse route'
fi
grep -Fq 'passive (respond-only)' "$TMP/passive-resume.out" \
  || fail 'passive auto-sync rejection was unclear'
yard_two keys sync --all --now --yes >/dev/null \
  || fail 'sync --all tried to initiate through a passive peer'
if grep -Fq 'stale' "$TMP/passive-status.out"; then fail 'passive peer was reported as a stale automatic initiator'; fi

# If the reciprocal side later learns its own route, it becomes active too. Its trust-import back
# to the first side must preserve that side's existing outbound route instead of demoting it. The
# passive source name may differ from the local registry alias; promotion deduplicates by actor.
jq '.name="controller-alias"' "$SUBYARD_KEYS_ROOT/two/peers/one.json" \
  > "$SUBYARD_KEYS_ROOT/two/peers/controller-alias.json"
chmod 0600 "$SUBYARD_KEYS_ROOT/two/peers/controller-alias.json"
rm -f "$SUBYARD_KEYS_ROOT/two/peers/one.json"
yard_two keys trust @one --yes >/dev/null
jq -e '.transport == "local" and .manualOnly == false' "$SUBYARD_KEYS_ROOT/two/peers/one.json" >/dev/null \
  || fail 'known reciprocal route did not promote the passive peer to active'
[ ! -e "$SUBYARD_KEYS_ROOT/two/peers/controller-alias.json" ] \
  || fail 'active route promotion left a duplicate actor alias'
jq -e '.transport == "local" and .manualOnly == false' "$SUBYARD_KEYS_ROOT/one/peers/two.json" >/dev/null \
  || fail 'reciprocal inbound refresh demoted an existing active route'

secret='super-secret-static-value'
printf '%s' "$secret" | yard_one keys add shared-file --kind file --zone canonical --consumer none --yes >/dev/null
shared_id="$(yard_one keys list | awk -F '\t' '$8=="shared-file" {print $1}')"
[ -n "$shared_id" ] || fail 'shared credential id missing'
initial_revision="$(yard_one keys history "$shared_id" | awk -F '\t' -v id="$shared_id" '!found && $1==id {print $2; found=1}')"
[ -n "$initial_revision" ] || fail 'initial revision missing from history'
if grep -rFq -- "$secret" "$SUBYARD_KEYS_ROOT"; then fail 'plaintext landed in the credential store'; fi
# record_recipients HOST ID prints the recipients of every head of credential ID on HOST.
record_recipients() {
  jq -rs '[.[] as $r | select(([.[].parents // []] | flatten | index($r.revisionId)) == null) | $r.sops.age[].recipient] | .[]' \
    "$SUBYARD_KEYS_ROOT/$1/shared/records/$2"/*.json
}
# expect_materialized HOST ZONE VALUE: HOST decrypts the file consumer value of ZONE.
expect_materialized() {
  "$ROOT/bin/yard" -Y "$1" keys materialize "$2" --yes >/dev/null || fail "$1 cannot materialize $2"
  [ "$(cat "$TMP/consumer-$1/fixture/$2.env" 2>/dev/null)" = "$3" ] || fail "$1 did not decrypt the $2 value"
}
if grep -q '^age1pq1' <<<"$(record_recipients one "$shared_id")"; then
  fail 'a value went post-quantum while a peer has no post-quantum recipient'
fi

# Production denylist matching examines protected payload values without printing them and cleans temp input.
blocked_prod='dummy-production-token'
printf '%s' "$blocked_prod" | sha256sum | cut -d' ' -f1 > "$TMP/prod-fingerprints"
export SUBYARD_KEYS_PROD_FINGERPRINTS="$TMP/prod-fingerprints"
if printf 'BOT_TOKEN=%s\n' "$blocked_prod" | yard_one keys add blocked-prod --yes >"$TMP/prod.out" 2>&1; then
  fail 'production fingerprint entered the ledger'
fi
grep -Fq 'production fingerprint' "$TMP/prod.out" || fail 'production fingerprint rejection was unclear'
if grep -rFq -- "$blocked_prod" "$TMPDIR" 2>/dev/null; then fail 'rejected production payload remained in a temp file'; fi
if printf 'traversal-dummy' | yard_one keys add bad-zone --zone .. --consumer none --yes >"$TMP/zone.out" 2>&1; then
  fail 'consumer path traversal zone was accepted'
fi
grep -Fq 'invalid credential zone' "$TMP/zone.out" || fail 'invalid zone rejection was unclear'

printf 'host-only-value' | yard_one keys add host-only --local-only --yes >/dev/null
local_id="$(yard_one keys list | awk -F '\t' '$8=="host-only" {print $1}')"
yard_one keys sync @two --now --yes >/dev/null
peer_credentials="$(yard_two keys list)"
grep -Fq shared-file <<<"$peer_credentials" || fail 'shared credential did not reach peer'
# Two mutually active peers that sync each other at once each hold their own ledger lock
# while calling the other. A peer-invoked exchange action waits only a bounded time for the
# lock, so the caller finishes and leaves the delivery to a later sync instead of hanging.
printf 'busy-delivery-value' | yard_one keys add busy-delivery --zone busy-delivery --consumer none --yes >/dev/null
rm -f "$SUBYARD_KEYS_ROOT/two/pq/$initial_actor_one/statement.json" "$SUBYARD_KEYS_ROOT/two/pq/$initial_actor_one/statement.json.sig"
exec {two_lock}>>"$SUBYARD_KEYS_ROOT/two/ledger.lock"
flock "$two_lock"
busy_status=0
SUBYARD_KEYS_PEER_LOCK_SECONDS=1 timeout 20 "$ROOT/bin/yard" -Y one keys sync @two --now --yes {two_lock}>&- >"$TMP/busy-peer.out" 2>&1 \
  || busy_status=$?
exec {two_lock}>&-
[ "$busy_status" = 0 ] || fail "sync with a peer whose ledger is locked did not finish ($busy_status): $(cat "$TMP/busy-peer.out")"
grep -Fq 'peer "two" is busy; post-quantum statements are sent on a later sync' "$TMP/busy-peer.out" \
  || fail 'busy peer statement push was not reported'
grep -Fq 'peer "two" is busy; it applies the synchronized heads on its next sync' "$TMP/busy-peer.out" \
  || fail 'busy peer refresh was not reported'
# Not a full success: status shows the pending delivery, and the peer's checkout lags its ledger.
yard_one keys status >"$TMP/busy-status.out" 2>/dev/null
grep -Eq 'peer +two .*error=delivery pending' "$TMP/busy-status.out" \
  || fail "a sync with a busy peer was recorded as a full success: $(cat "$TMP/busy-status.out")"
two_checkout_head() { git -C "$SUBYARD_KEYS_ROOT/two/shared" rev-parse HEAD; }
two_ledger_head() { git -C "$SUBYARD_KEYS_ROOT/two/shared.git" rev-parse main; }
[ "$(two_checkout_head)" != "$(two_ledger_head)" ] || fail 'the busy peer refreshed its checkout'
[ ! -e "$SUBYARD_KEYS_ROOT/two/pq/$initial_actor_one/statement.json" ] || fail 'the busy peer imported statements'
# The next sync delivers both.
yard_one keys sync @two --now --yes >/dev/null || fail 'the sync after a busy peer failed'
yard_one keys status >"$TMP/busy-status.out" 2>/dev/null
grep -Eq 'peer +two .*last-success=[0-9]+[smhd]? ago' "$TMP/busy-status.out" && ! grep -Fq 'delivery pending' "$TMP/busy-status.out" \
  || fail "the retried sync did not complete the delivery: $(cat "$TMP/busy-status.out")"
[ "$(two_checkout_head)" = "$(two_ledger_head)" ] || fail 'the peer checkout did not catch up after the busy sync'
cmp -s "$SUBYARD_KEYS_ROOT/one/pq/$initial_actor_one/statement.json" "$SUBYARD_KEYS_ROOT/two/pq/$initial_actor_one/statement.json" \
  || fail 'the retried sync did not deliver the post-quantum statement'
grep -Fq busy-delivery <<<"$(yard_two keys list)" || fail 'the value written before the busy sync did not reach the peer'
if grep -Fq "$local_id" <<<"$peer_credentials"; then fail 'local-only credential reached peer'; fi

# Same-value divergent rotations converge automatically.
printf 'same-rotation' | yard_one keys rotate "$shared_id" --yes >/dev/null
printf 'same-rotation' | yard_two keys rotate "$shared_id" --yes >/dev/null
yard_one keys sync @two --now --yes >/dev/null
[ "$(yard_one keys list | awk -F '\t' -v id="$shared_id" '$1==id {print $3}')" = 1 ] \
  || fail 'same-value rotations did not auto-merge'

# Different rotations remain multi-head and never choose silently.
printf 'rotation-A' | yard_one keys rotate "$shared_id" --yes >/dev/null
printf 'rotation-B' | yard_two keys rotate "$shared_id" --yes >/dev/null
yard_one keys sync @two --now --yes >/dev/null
[ "$(yard_one keys list | awk -F '\t' -v id="$shared_id" '$1==id {print $3":"$4}')" = '2:conflict' ] \
  || fail 'different rotations were silently resolved'
if yard_one keys materialize canonical --yes >"$TMP/conflict.out" 2>&1; then
  fail 'multi-head materialization unexpectedly succeeded'
fi
# Explicit resolve collapses every current head.
chosen="$(find "$SUBYARD_KEYS_ROOT/one/shared/records/$shared_id" -name '*.json' -printf '%f\n' | sed 's/\.json$//' | sort | tail -n1)"
yard_one keys resolve "$shared_id" --choose "$chosen" --yes >/dev/null
yard_one keys sync @two --now --yes >/dev/null
[ "$(yard_two keys list | awk -F '\t' -v id="$shared_id" '$1==id {print $3}')" = 1 ] || fail 'explicit resolve did not converge'

# Rollback is a visible new successor, never a Git/history rewrite.
before_rollback_count="$(yard_one keys history "$shared_id" | awk -F '\t' -v id="$shared_id" '$1==id {n++} END{print n+0}')"
yard_one keys rollback "$shared_id" "$initial_revision" --yes >/dev/null
yard_one keys materialize canonical --yes >/dev/null
after_rollback_count="$(yard_one keys history "$shared_id" | awk -F '\t' -v id="$shared_id" '$1==id {n++} END{print n+0}')"
[ "$after_rollback_count" -eq $((before_rollback_count + 1)) ] || fail 'rollback did not append exactly one successor'

# Concurrent revoke versus update is deterministic: revoke wins and cannot resurrect.
printf 'revive-base' | yard_one keys add revoke-race --yes >/dev/null
revoke_id="$(yard_one keys list | awk -F '\t' '$8=="revoke-race" {print $1}')"
yard_one keys sync @two --now --yes >/dev/null
yard_one keys revoke "$revoke_id" --yes >/dev/null
printf 'resurrection-attempt' | yard_two keys rotate "$revoke_id" --yes >/dev/null
yard_one keys sync @two --now --yes >/dev/null
[ "$(yard_one keys list | awk -F '\t' -v id="$revoke_id" '$1==id {print $4}')" = revoked ] \
  || fail 'revoke-vs-update did not converge to revoked'

# Status is read-only and exposes bounded-staleness telemetry.
before="$(git -C "$SUBYARD_KEYS_ROOT/one/shared" rev-parse HEAD)"
yard_one keys status > "$TMP/status.out"
after="$(git -C "$SUBYARD_KEYS_ROOT/one/shared" rev-parse HEAD)"
[ "$before" = "$after" ] || fail 'keys status mutated the ledger'
grep -Fq 'policy=automatic' "$TMP/status.out" || fail 'status omitted auto-sync policy'
grep -Fq 'next-retry=' "$TMP/status.out" || fail 'status omitted retry/backoff telemetry'
yard_one keys auto-sync pause @two --yes >/dev/null
jq -e '.manualOnly == true' "$SUBYARD_KEYS_ROOT/one/peers/two.json" >/dev/null || fail 'auto-sync pause failed'
yard_one keys auto-sync resume @two --yes >/dev/null

# Offline failure is telemetry, not false success; restoring the peer converges without manual merge.
last_success="$(jq -r '.lastSuccess' "$SUBYARD_KEYS_ROOT/one/state/two.json")"
mv "$SUBYARD_KEYS_ROOT/two/shared.git" "$SUBYARD_KEYS_ROOT/two/shared.git.offline"
if yard_one keys sync @two --now --yes >"$TMP/offline.out" 2>&1; then fail 'offline peer reported successful sync'; fi
[ "$(jq -r '.lastSuccess' "$SUBYARD_KEYS_ROOT/one/state/two.json")" = "$last_success" ] \
  || fail 'failed sync overwrote last successful exchange'
jq -e '.error != "" and .consecutiveFailures > 0 and .nextRetry > .lastAttempt' \
  "$SUBYARD_KEYS_ROOT/one/state/two.json" >/dev/null || fail 'offline backoff telemetry is incomplete'
mv "$SUBYARD_KEYS_ROOT/two/shared.git.offline" "$SUBYARD_KEYS_ROOT/two/shared.git"
yard_one keys sync @two --now --yes >/dev/null
jq -e '.error == "" and .consecutiveFailures == 0 and .lastSuccess == .lastAttempt' \
  "$SUBYARD_KEYS_ROOT/one/state/two.json" >/dev/null || fail 'reconnect did not clear failure telemetry'

# Two updates. Passive two runs no sync of its own: the refresh of one's next sync adds its
# post-quantum identity. A sync pulls the peer's signed statement before it verifies fetched history
# and pushes its own, so both sides can verify post-quantum records.
two_actor="$(jq -r '.actorId' "$SUBYARD_KEYS_ROOT/two/identity.json")"
one_actor="$(jq -r '.actorId' "$SUBYARD_KEYS_ROOT/one/identity.json")"
two_statement="$SUBYARD_KEYS_ROOT/two/pq/$two_actor/statement.json"
rmdir "$SUBYARD_KEYS_ROOT/two/identity/age-pq.txt"
yard_two keys status > "$TMP/two-pending.out"
grep -Eq '^keys .* pq=pending$' "$TMP/two-pending.out" || fail 'the updated passive host is not pending'
yard_one keys sync @two --now --yes >/dev/null
[ -s "$two_statement" ] || fail 'the peer refresh did not give the passive host its post-quantum identity'
# Two got one's statement with the reciprocal trust; remove it so only the push can restore it.
rm -f "$SUBYARD_KEYS_ROOT/two/pq/$one_actor/statement.json" "$SUBYARD_KEYS_ROOT/two/pq/$one_actor/statement.json.sig"
yard_one keys sync @two --now --yes >/dev/null
cmp -s "$two_statement" "$SUBYARD_KEYS_ROOT/one/pq/$two_actor/statement.json" \
  || fail 'sync did not import the peer post-quantum statement'
cmp -s "$SUBYARD_KEYS_ROOT/one/pq/$one_actor/statement.json" "$SUBYARD_KEYS_ROOT/two/pq/$one_actor/statement.json" \
  || fail 'sync did not push the own post-quantum statement to the peer'
[ "$(stat -c '%a' "$SUBYARD_KEYS_ROOT/one/pq/$two_actor/statement.json")" = 600 ] \
  || fail 'imported post-quantum statement is not private'
yard_one keys status > "$TMP/pq-status-classic.out"
grep -Fq 'pq-classic credentials=' "$TMP/pq-status-classic.out" || fail 'status did not suggest rotating the classic values'
grep -Fq 'pq-classic credentials=' "$TMP/pq-status-classic.out" && [ "$(grep -c 'pq-classic' "$TMP/pq-status-classic.out")" = 1 ] \
  || fail 'the rotation hint was not a single line'
# The next value is post-quantum; the older classic revisions stay readable on both hosts.
printf 'pq-rotation' | yard_one keys rotate "$shared_id" --yes >/dev/null
grep -vq '^age1pq1' <<<"$(record_recipients one "$shared_id")" && fail 'the rotation after the update stayed classic'
yard_one keys sync @two --now --yes >/dev/null
yard_two keys materialize canonical --yes >/dev/null || fail 'the peer cannot read the post-quantum value'
printf 'TOKEN=pq-one-two' | yard_one keys add pq-one-two --consumer synthetic-consumer --zone pq-one-two --yes >/dev/null
pq_one_two="$(yard_one keys list | awk -F '\t' '$8=="pq-one-two" {print $1}')"
[ "$(record_recipients one "$pq_one_two" | grep -c '^age1pq1')" = 2 ] || fail 'the new value is not post-quantum for both hosts'
yard_one keys sync @two --now --yes >/dev/null
expect_materialized one pq-one-two TOKEN=pq-one-two
expect_materialized two pq-one-two TOKEN=pq-one-two
yard_one keys rollback "$shared_id" "$initial_revision" --yes >/dev/null
grep -vq '^age1pq1' <<<"$(record_recipients one "$shared_id")" && fail 'rollback downgraded the post-quantum history'
yard_one keys materialize canonical --yes >/dev/null || fail 'rollback to a classic revision is unreadable'
yard_one keys status > "$TMP/pq-status.out"
if grep -Eq 'pq-(conflict|identity)|pq=(no|blocked|pending)' "$TMP/pq-status.out"; then
  fail 'a consistent post-quantum statement was reported as a problem'
fi
yard_one keys sync @two --now --yes >/dev/null || fail 'repeated post-quantum statement import failed'

# The SSH/OWNER_YARD_NAME path is exercised host-free with a protocol-preserving ssh shim. Git still
# invokes upload-pack/receive-pack, while owner-host helpers compose `yard -Y four` over control SSH.
cat > "$SUBYARD_CONFIG_HOME/yards/three.env" <<EOF
SSH_PORT=3223
SUBYARD_KEYS_ROOT=$SUBYARD_KEYS_ROOT/three
SUBYARD_KEYS_CONSUMER_ROOT=$TMP/consumer-three
EOF
cat > "$SUBYARD_CONFIG_HOME/yards/four.env" <<EOF
SSH_PORT=3224
SUBYARD_KEYS_ROOT=$SUBYARD_KEYS_ROOT/four
SUBYARD_KEYS_CONSUMER_ROOT=$TMP/consumer-four
EOF
cat > "$SUBYARD_CONFIG_HOME/yards/srv4.env" <<'EOF'
ACCESS_KIND=remote
OWNER_ENDPOINT=fake-owner
OWNER_YARD_NAME=four
SSH_PORT=3225
EOF
cat > "$HOME/.bash_profile" <<EOF
export PATH="$ROOT/bin:\$PATH"
EOF
export SUBYARD_TEST_KNOWN_HOSTS="$TMP/ssh-known-hosts"
printf '%s\n' 'fake-owner ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA fixture' \
  > "$SUBYARD_TEST_KNOWN_HOSTS"
mkdir -p "$TMP/fake-bin"
export PATH="$TMP/fake-bin:$PATH"
cat > "$TMP/fake-bin/ssh" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
if [ "${1:-}" = -G ]; then
  printf 'hostname fake-owner\nport 22\nuserknownhostsfile %s\n' "$SUBYARD_TEST_KNOWN_HOSTS"
  exit 0
fi
printf '%q ' "$@" >> "${SUBYARD_TEST_SSH_LOG:?}"
printf '\n' >> "$SUBYARD_TEST_SSH_LOG"
args=("$@")
i=0
while [ "$i" -lt "${#args[@]}" ]; do
  case "${args[$i]}" in
    -o|-p|-i|-F|-J) i=$((i + 2)) ;;
    -*) i=$((i + 1)) ;;
    *) break ;;
  esac
done
i=$((i + 1)) # destination
[ "${args[$i]:-}" != -- ] || i=$((i + 1))
rest=("${args[@]:$i}")
[ "${#rest[@]}" -gt 0 ] || exit 0
printf -v remote_command '%s ' "${rest[@]}"
exec bash -c "$remote_command"
SH
chmod +x "$TMP/fake-bin/ssh"
export SUBYARD_TEST_SSH_LOG="$TMP/ssh.log"
bootstrap_keys three >/dev/null
bootstrap_keys four >/dev/null
yard_three keys trust @srv4 --yes >/dev/null
printf 'remote-wire-dummy' | yard_three keys add remote-static --yes >/dev/null
yard_three keys sync @srv4 --now --yes >/dev/null
peer_credentials="$(yard_four keys list)"
grep -Fq remote-static <<<"$peer_credentials" || fail 'OWNER_YARD_NAME owner-host exchange did not converge'
grep -Fq 'ConnectTimeout=8' "$SUBYARD_TEST_SSH_LOG" || fail 'SSH/Git exchange omitted its bounded timeout'
grep -Eq 'Y.*four' "$SUBYARD_TEST_SSH_LOG" || fail 'remote helper omitted OWNER_YARD_NAME composition'

# A correctly signed append containing corrupt ciphertext still fails decrypt/MAC validation and is
# quarantined; trusting an actor never means trusting arbitrary record bytes from that actor.
actor_four="$(jq -r '.actorId' "$SUBYARD_KEYS_ROOT/four/identity.json")"
bad_remote_rev="$actor_four-000000900001-deadbeef"
bad_remote_dir="$SUBYARD_KEYS_ROOT/four/shared/records/cred-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
mkdir -p "$bad_remote_dir"
remote_source="$(find "$SUBYARD_KEYS_ROOT/four/shared/records" -name '*.json' -print -quit)"
jq --arg actor "$actor_four" --arg revision "$bad_remote_rev" \
  '.credentialId="cred-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" | .revisionId=$revision | .actorId=$actor |
   .actorCounter=900001 | .parents=[] | .label="corrupt dummy" | .payload="CORRUPT"' \
  "$remote_source" > "$bad_remote_dir/$bad_remote_rev.json"
ssh-keygen -Y sign -q -f "$SUBYARD_KEYS_ROOT/four/identity/signing_ed25519" -n subyard-keys \
  "$bad_remote_dir/$bad_remote_rev.json" >/dev/null
git -C "$SUBYARD_KEYS_ROOT/four/shared" add "records/cred-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
git -C "$SUBYARD_KEYS_ROOT/four/shared" -c user.name="$actor_four" -c user.email="$actor_four@subyard.invalid" \
  -c gpg.format=ssh -c user.signingkey="$SUBYARD_KEYS_ROOT/four/identity/signing_ed25519" \
  -c commit.gpgsign=true commit -S -m 'corrupt ciphertext fixture' >/dev/null
git -C "$SUBYARD_KEYS_ROOT/four/shared" push -q origin main
if yard_three keys sync @srv4 --now --yes >"$TMP/corrupt.out" 2>&1; then fail 'corrupt signed ciphertext was accepted'; fi
find "$SUBYARD_KEYS_ROOT/three/quarantine" -name "$bad_remote_rev.json" -print -quit | grep -a >/dev/null . \
  || fail 'corrupt signed ciphertext was not quarantined'

# Removing a recipient emits successors without that actor and removes reciprocal signing trust.
actor_two="$(jq -r '.actorId' "$SUBYARD_KEYS_ROOT/two/identity.json")"
yard_one keys untrust @two --yes >/dev/null
[ ! -e "$SUBYARD_KEYS_ROOT/one/peers/two.json" ] || fail 'recipient peer metadata survived untrust'
while IFS= read -r cred; do
  heads="$(jq -s '[.[] as $r | select((([.[].parents] | flatten | index($r.revisionId)) == null)) | $r]' \
    "$SUBYARD_KEYS_ROOT/one/shared/records/$cred"/*.json)"
  printf '%s' "$heads" | jq -e --arg actor "$actor_two" 'all(.[]; (.recipientActors | index($actor)) == null)' >/dev/null \
    || fail "current head still authorizes removed recipient for $cred"
done < <(find "$SUBYARD_KEYS_ROOT/one/shared/records" -mindepth 1 -maxdepth 1 -type d -printf '%f\n')
yard_one keys trust @two --yes >/dev/null

yard_one keys delete "$shared_id" --yes >/dev/null
yard_one keys sync @two --now --yes >/dev/null
[ "$(yard_two keys list | awk -F '\t' -v id="$shared_id" '$1==id {print $4}')" = tombstone ] \
  || fail 'tombstone did not synchronize'

# Broad coding-agent OAuth paths are rejected before their contents are read.
mkdir -p "$TMP/.codex"
printf 'oauth-must-not-import' > "$TMP/.codex/auth.json"; chmod 0600 "$TMP/.codex/auth.json"
if yard_one keys import "$TMP/.codex/auth.json" --yes >"$TMP/oauth.out" 2>&1; then
  fail 'coding-agent OAuth store was imported'
fi
grep -Fq 'cannot be imported' "$TMP/oauth.out" || fail 'OAuth rejection was unclear'

# A pair of individually valid signed records with cyclic parents is also rejected and quarantined.
# Otherwise a malicious trusted actor could create a credential with no derived head.
actor_two="$(jq -r '.actorId' "$SUBYARD_KEYS_ROOT/two/identity.json")"
cycle_cred='cred-cccccccccccccccccccccccccccccccc'
cycle_rev_a="$actor_two-000000900001-c0ffee01"
cycle_rev_b="$actor_two-000000900002-c0ffee02"
cycle_dir="$SUBYARD_KEYS_ROOT/two/shared/records/$cycle_cred"
mkdir -p "$cycle_dir"
source_record="$(find "$SUBYARD_KEYS_ROOT/two/shared/records/$shared_id" -name '*.json' -print -quit)"
jq --arg cred "$cycle_cred" --arg actor "$actor_two" --arg revision "$cycle_rev_a" --arg parent "$cycle_rev_b" \
  '.credentialId=$cred | .revisionId=$revision | .actorId=$actor | .actorCounter=900001 |
   .parents=[$parent] | .label="cycle dummy A"' "$source_record" > "$cycle_dir/$cycle_rev_a.json"
jq --arg cred "$cycle_cred" --arg actor "$actor_two" --arg revision "$cycle_rev_b" --arg parent "$cycle_rev_a" \
  '.credentialId=$cred | .revisionId=$revision | .actorId=$actor | .actorCounter=900002 |
   .parents=[$parent] | .label="cycle dummy B"' "$source_record" > "$cycle_dir/$cycle_rev_b.json"
ssh-keygen -Y sign -q -f "$SUBYARD_KEYS_ROOT/two/identity/signing_ed25519" -n subyard-keys \
  "$cycle_dir/$cycle_rev_a.json" >/dev/null
ssh-keygen -Y sign -q -f "$SUBYARD_KEYS_ROOT/two/identity/signing_ed25519" -n subyard-keys \
  "$cycle_dir/$cycle_rev_b.json" >/dev/null
git -C "$SUBYARD_KEYS_ROOT/two/shared" add "records/$cycle_cred"
git -C "$SUBYARD_KEYS_ROOT/two/shared" -c user.name="$actor_two" -c user.email="$actor_two@subyard.invalid" \
  -c gpg.format=ssh -c user.signingkey="$SUBYARD_KEYS_ROOT/two/identity/signing_ed25519" \
  -c commit.gpgsign=true commit -S -m 'cyclic parent fixture' >/dev/null
git -C "$SUBYARD_KEYS_ROOT/two/shared" push -q origin main
if yard_one keys sync @two --now --yes >"$TMP/cycle.out" 2>&1; then fail 'cyclic remote revision graph was accepted'; fi
find "$SUBYARD_KEYS_ROOT/one/quarantine" -name "$cycle_rev_a.json" -print -quit | grep -a >/dev/null . \
  || fail 'cyclic revision graph was not quarantined'

# Untrust must run on every host. Each host keeps counting the revisions a retired actor had in its
# ledger at retirement; a revision written afterwards counts only once a host that trusts its writer
# builds on it.
port=3231
for host in alpha beta gamma; do
  printf 'SSH_PORT=%s\nSUBYARD_KEYS_ROOT=%s\nSUBYARD_KEYS_CONSUMER_ROOT=%s\n' \
    "$port" "$SUBYARD_KEYS_ROOT/$host" "$TMP/consumer-$host" > "$SUBYARD_CONFIG_HOME/yards/$host.env"
  port=$((port + 1))
done
# Alpha and gamma start on a release before post-quantum identities; beta is a new post-quantum-only
# install. Only the pushes of its active peers reach beta: beta is passive throughout.
FAKE_AGE_CLASSIC=1 bootstrap_keys alpha >/dev/null
bootstrap_keys beta >/dev/null
FAKE_AGE_CLASSIC=1 bootstrap_keys gamma >/dev/null
jq -e '.ageRecipient | startswith("age1pq1")' "$SUBYARD_KEYS_ROOT/beta/identity.json" >/dev/null \
  || fail 'a new install is not post-quantum only'
[ ! -e "$SUBYARD_KEYS_ROOT/beta/identity/age-pq.txt" ] || fail 'a post-quantum-only install has a second age identity'
# A directory in place of gamma's key keeps gamma on the older release until its update below.
mkdir "$SUBYARD_KEYS_ROOT/gamma/identity/age-pq.txt"
yard_host() { local host="$1"; shift; "$ROOT/bin/yard" -Y "$host" "$@"; }
# heads_on HOST ID prints the head count `keys list` shows for credential ID on HOST.
heads_on() {
  local listed
  listed="$(yard_host "$1" keys list)" || fail "$1 cannot list credentials"
  awk -F '\t' -v id="$2" '$1==id {print $3}' <<<"$listed"
}
# A passive side verifies pushed history before its fast-forward: gamma refuses the commits of beta
# until it trusts beta too. Enrollment is kept, so the mesh completes with the next trust.
yard_host alpha keys trust @beta --yes >/dev/null
if yard_host alpha keys trust @gamma --yes >"$TMP/three-trust.out" 2>&1; then
  fail 'a passive peer accepted history signed by a host it does not trust'
fi
grep -Fq 'the local bare ledger has a commit without an allowed SSH signature; trust every host' "$TMP/three-trust.out" \
  || fail 'passive verification refusal was unclear'
grep -Fq 'enrollment kept; run trust @beta on gamma, then sync again' "$TMP/three-trust.out" \
  || fail 'trust failure did not name the missing trust'
yard_host gamma keys trust @beta --yes >/dev/null
yard_host gamma keys trust @alpha --yes >/dev/null
printf 'three-host-dummy' | yard_host alpha keys add three-host --zone canonical --consumer none --yes >/dev/null
three_id="$(yard_host alpha keys list | awk -F '\t' '$8=="three-host" {print $1}')"
[ -n "$three_id" ] || fail 'three-host credential id missing'
yard_host alpha keys sync @beta --now --yes >/dev/null
yard_host alpha keys sync @gamma --now --yes >/dev/null
grep -vq '^age1pq1' <<<"$(record_recipients alpha "$three_id")" || fail 'a value went post-quantum before every host updated'
# An updated classic host gets its post-quantum identity with its first write or sync, without
# yard init: alpha's add created it, and gamma's first sync after its update creates it.
[ -e "$SUBYARD_KEYS_ROOT/alpha/identity/age-pq.txt" ] || fail 'the first write did not create the post-quantum identity'
rmdir "$SUBYARD_KEYS_ROOT/gamma/identity/age-pq.txt"
# The syncs push the statements to passive beta, so beta's next value is post-quantum and every
# host can verify and read it.
yard_host alpha keys sync @beta --now --yes >/dev/null
yard_host alpha keys sync @gamma --now --yes >/dev/null
yard_host gamma keys sync @beta --now --yes >/dev/null
[ -e "$SUBYARD_KEYS_ROOT/gamma/identity/age-pq.txt" ] || fail 'the first sync did not create the post-quantum identity'
printf 'beta-rotation-dummy' | yard_host beta keys rotate "$three_id" --yes >/dev/null
yard_host alpha keys sync @beta --now --yes >/dev/null
yard_host gamma keys sync @beta --now --yes >/dev/null
for host in alpha beta gamma; do
  [ "$(record_recipients "$host" "$three_id" | grep -c '^age1pq1')" = 3 ] \
    || fail "$host does not hold the post-quantum value for three hosts"
  yard_host "$host" keys materialize canonical --yes >/dev/null || fail "$host cannot read the post-quantum value"
done
printf 'TOKEN=pq-three' | yard_host beta keys add pq-three --consumer synthetic-consumer --zone pq-three --yes >/dev/null
yard_host alpha keys sync @beta --now --yes >/dev/null
yard_host gamma keys sync @beta --now --yes >/dev/null
for host in alpha beta gamma; do
  expect_materialized "$host" pq-three TOKEN=pq-three
done
actor_alpha="$(jq -r '.actorId' "$SUBYARD_KEYS_ROOT/alpha/identity.json")"
actor_beta="$(jq -r '.actorId' "$SUBYARD_KEYS_ROOT/beta/identity.json")"
beta_head="$(basename "$(find "$SUBYARD_KEYS_ROOT/beta/shared/records/$three_id" -name "$actor_beta-*.json" -print -quit)" .json)"
yard_host alpha keys untrust @beta --yes >"$TMP/three-untrust.out" 2>&1 || fail 'untrust failed'
grep -Fq "on peer \"gamma\", untrust the peer whose actor is $actor_beta (here @beta)" "$TMP/three-untrust.out" \
  || fail 'untrust did not name the peers where it still has to run'
[ ! -e "$SUBYARD_KEYS_ROOT/beta/peers/alpha.json" ] || fail 'the untrusted host kept trusting the initiator'
for side in "alpha $actor_beta" "beta $actor_alpha"; do
  read -r host actor <<<"$side"
  jq -e '.schemaVersion == 2 and (.retiredAt | test("^[0-9a-f]{40,64}$"))' "$SUBYARD_KEYS_ROOT/$host/retired/$actor.json" >/dev/null \
    || fail "$host did not record the retirement commit"
done
# Alpha re-encrypted beta's head without beta; beta keeps the head it wrote; no host forks.
yard_host gamma keys sync @alpha --now --yes >/dev/null
for host in alpha beta gamma; do
  [ "$(heads_on "$host" "$three_id")" = 1 ] || fail "$host has $(heads_on "$host" "$three_id") heads after alpha untrusted beta"
done
[ -e "$SUBYARD_KEYS_ROOT/beta/shared/records/$three_id/$beta_head.json" ] || fail 'beta lost its own head'
beta_now="$(jq -rs '[.[] as $r | select(([.[].parents // []] | flatten | index($r.revisionId)) == null) | $r.revisionId][0]' \
  "$SUBYARD_KEYS_ROOT/beta/shared/records/$three_id"/*.json)"
[ "$beta_now" = "$beta_head" ] || fail 'untrust-import changed the head on the removed host'
# A revision beta writes after its retirement reaches alpha through gamma's ledger but is ignored until
# a host that trusts its writer builds on it: here gamma's own untrust re-encrypts it without beta.
printf 'beta-late-dummy' | yard_host beta keys add beta-late --zone canonical --consumer none --yes >/dev/null
yard_host gamma keys sync @beta --now --yes >/dev/null || fail 'gamma could not sync the peer it still trusts'
yard_host alpha keys sync @gamma --now --yes >"$TMP/three-late-sync.out" 2>&1 \
  || fail "a revision of the retired actor refused the whole sync: $(cat "$TMP/three-late-sync.out")"
[ -n "$(find "$SUBYARD_KEYS_ROOT/alpha/shared/records" -name "$actor_beta-*.json" -newer "$TMP/three-untrust.out" -print -quit)" ] \
  || fail 'the late revision did not reach alpha'
listed="$(yard_host alpha keys list)" || fail 'alpha cannot read the ledger with an ignored revision'
if grep -Fq beta-late <<<"$listed"; then fail 'alpha counted a revision the retired actor wrote after untrust'; fi
yard_host gamma keys untrust @beta --yes >/dev/null || fail 'untrust on the third host failed'
yard_host alpha keys sync @gamma --now --yes >/dev/null || fail 'history of the retired actor broke sync'
for host in alpha gamma; do
  [ "$(heads_on "$host" "$three_id")" = 1 ] || fail "$host has $(heads_on "$host" "$three_id") heads after gamma untrusted beta"
done
listed="$(yard_host alpha keys list)" || fail 'alpha cannot read the ledger after gamma built on it'
grep -Fq beta-late <<<"$listed" || fail 'alpha ignored a revision gamma built on'
for host in alpha gamma; do
  listed="$(yard_host "$host" keys list)" || fail "$host cannot read the ledger after untrust"
  grep -Fq three-host <<<"$listed" || fail "$host lost the credential after untrust"
done
# A host that enrolls later imports the retired keys of the peers it trusts and verifies their history.
unverified_history='peer "alpha" has a commit without an allowed SSH signature'
printf 'SSH_PORT=3234\nSUBYARD_KEYS_ROOT=%s\nSUBYARD_KEYS_CONSUMER_ROOT=%s\n' \
  "$SUBYARD_KEYS_ROOT/delta" "$TMP/consumer-delta" > "$SUBYARD_CONFIG_HOME/yards/delta.env"
bootstrap_keys delta >/dev/null
# Alpha's history also carries gamma's commits, so the first sync waits for delta to trust gamma.
if yard_host delta keys trust @alpha --yes >"$TMP/delta-trust.out" 2>&1; then
  fail 'delta verified commits of a host it does not trust'
fi
grep -Fq "$unverified_history; trust every host whose history it carries; enrollment kept" "$TMP/delta-trust.out" \
  || fail "delta trust failed: $(cat "$TMP/delta-trust.out")"
grep -Fq "import the keys of retired actor(s) $actor_beta from @alpha" "$TMP/delta-trust.out" \
  || fail "trust plan did not name the imported retired actor: $(cat "$TMP/delta-trust.out")"
jq -e --arg actor "$actor_beta" '.actorId == $actor' \
  "$SUBYARD_KEYS_ROOT/delta/retired/$actor_beta.json" >/dev/null || fail 'delta did not import the retired keys'
yard_host delta keys trust @gamma --yes >/dev/null || fail 'delta could not trust the third host'
yard_host delta keys sync @alpha --now --yes >/dev/null || fail 'delta could not verify the retired history'
[ -n "$(find "$SUBYARD_KEYS_ROOT/delta/shared/records/$three_id" -name "$actor_beta-*.json" -print -quit)" ] \
  || fail 'the retired history did not reach delta'
listed="$(yard_host delta keys list)" || fail 'delta cannot read the ledger with retired history'
grep -Fq three-host <<<"$listed" || fail 'delta does not list the credential with retired history'
[ "$(heads_on delta "$three_id")" = 1 ] || fail 'delta forked the credential with retired history'

# A host without a post-quantum recipient (an older release) gets a clear trust refusal in both
# directions while post-quantum values exist, and is accepted once it updates.
printf 'SSH_PORT=3235\nSUBYARD_KEYS_ROOT=%s\nSUBYARD_KEYS_CONSUMER_ROOT=%s\n' \
  "$SUBYARD_KEYS_ROOT/epsilon" "$TMP/consumer-epsilon" > "$SUBYARD_CONFIG_HOME/yards/epsilon.env"
FAKE_AGE_CLASSIC=1 bootstrap_keys epsilon >/dev/null
if yard_host alpha keys trust @epsilon --yes >"$TMP/epsilon-trust.out" 2>&1; then
  fail 'a host without a post-quantum recipient was trusted into a post-quantum ledger'
fi
grep -Fq "$three_id" "$TMP/epsilon-trust.out" && grep -Fq 'yard keys sync or yard init there' "$TMP/epsilon-trust.out" \
  || fail "trust refusal of an older host was unclear: $(cat "$TMP/epsilon-trust.out")"
[ ! -e "$SUBYARD_KEYS_ROOT/alpha/peers/epsilon.json" ] || fail 'the refused trust enrolled the older host'
if yard_host epsilon keys trust @alpha --yes >"$TMP/epsilon-reverse.out" 2>&1; then
  fail 'a post-quantum ledger accepted reciprocal trust from a host without a post-quantum recipient'
fi
grep -Fq 'yard keys sync or yard init there' "$TMP/epsilon-reverse.out" \
  || fail "reciprocal trust refusal of an older host was unclear: $(cat "$TMP/epsilon-reverse.out")"
[ ! -e "$SUBYARD_KEYS_ROOT/alpha/peers/epsilon.json" ] || fail 'the refused reciprocal trust enrolled the older host'
bootstrap_keys epsilon >/dev/null
# The updated host is enrolled; its first sync waits until it trusts every host whose
# history alpha carries, as for delta above.
if yard_host alpha keys trust @epsilon --yes >"$TMP/epsilon-updated.out" 2>&1; then
  fail 'epsilon verified commits of hosts it does not trust'
fi
grep -Fq 'has a commit without an allowed SSH signature; trust every host whose history it carries; enrollment kept; run trust @delta, trust @gamma on epsilon, then sync again' \
  "$TMP/epsilon-updated.out" || fail "trust of the updated host failed: $(cat "$TMP/epsilon-updated.out")"
if grep -Fq 'post-quantum' "$TMP/epsilon-updated.out"; then
  fail "the updated host was still refused: $(cat "$TMP/epsilon-updated.out")"
fi
jq -e '.trusted == true' "$SUBYARD_KEYS_ROOT/alpha/peers/epsilon.json" >/dev/null || fail 'the updated host was not enrolled'
# Trusting delta still finds gamma's commits; the enrollment is kept and gamma completes it.
if yard_host epsilon keys trust @delta --yes >"$TMP/epsilon-delta.out" 2>&1; then
  fail 'epsilon verified commits of gamma before trusting it'
fi
grep -Fq 'has a commit without an allowed SSH signature; trust every host whose history it carries' "$TMP/epsilon-delta.out" \
  || fail "epsilon trust of delta failed: $(cat "$TMP/epsilon-delta.out")"
yard_host epsilon keys trust @gamma --yes >"$TMP/epsilon-gamma.out" 2>&1 \
  || fail "epsilon could not trust gamma: $(cat "$TMP/epsilon-gamma.out")"
yard_host alpha keys sync @epsilon --now --yes >"$TMP/epsilon-sync.out" 2>&1 \
  || fail "alpha could not sync the updated host: $(cat "$TMP/epsilon-sync.out")"
listed="$(yard_host epsilon keys list)" || fail 'epsilon cannot read the ledger'
grep -Fq three-host <<<"$listed" || fail 'the post-quantum credential did not reach the updated host'
grep -q '^age1pq1' <<<"$(record_recipients epsilon "$three_id")" || fail 'the updated host did not receive the post-quantum head'
printf 'TOKEN=pq-epsilon' | yard_host alpha keys add pq-epsilon --consumer synthetic-consumer --zone pq-epsilon --yes >/dev/null
pq_epsilon="$(yard_host alpha keys list | awk -F '\t' '$8=="pq-epsilon" {print $1}')"
yard_host alpha keys sync @epsilon --now --yes >/dev/null || fail 'alpha could not send the new value to the updated host'
grep -vq '^age1pq1' <<<"$(record_recipients epsilon "$pq_epsilon")" && fail 'the value for the updated host is not post-quantum'
expect_materialized epsilon pq-epsilon TOKEN=pq-epsilon

# No failed/interrupted operation may leave plaintext in command output or the private temp root.
assert_credential_outputs_private "$secret" "$blocked_prod" remote-wire-dummy

printf 'ok: encrypted credential ledgers sync, converge safely, isolate local-only data and quarantine tampering\n'
