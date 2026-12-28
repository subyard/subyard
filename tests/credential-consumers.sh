#!/usr/bin/env bash
# Host-free credential consumers: materialization on two hosts, convergence of concurrent changes and
# an exclusive credential that another yard takes over.
set -euo pipefail
export TMPDIR="${SUBYARD_RUN_TEMP:-/tmp}"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
# shellcheck source=tests/helpers/credential-context.sh
. "$ROOT/tests/helpers/credential-context.sh"
setup_credential_context "$TMP"
setup_test_repository "$TMP/synthetic" "$ROOT"
ROOT="$TMP/synthetic/runtime"
for context in one two one_alt; do bootstrap_keys "$context" >/dev/null; done
yard_one keys trust @two --yes >/dev/null
yard_two keys trust @one --yes >/dev/null
actor_one="$(jq -r '.actorId' "$SUBYARD_KEYS_ROOT/one/identity.json")"

secret='super-secret-static-value'
printf '%s' "$secret" | yard_one keys add consumer-file --kind file --zone canonical --consumer synthetic-consumer --yes >/dev/null
shared_id="$(yard_one keys list | awk -F '\t' '$8=="consumer-file" {print $1}')"
[ -n "$shared_id" ] || fail 'shared credential id missing'
initial_revision="$(yard_one keys history "$shared_id" | awk -F '\t' -v id="$shared_id" '!found && $1==id {print $2; found=1}')"
[ -n "$initial_revision" ] || fail 'initial revision missing from history'
if grep -rFq -- "$secret" "$SUBYARD_KEYS_ROOT"; then fail 'plaintext landed in the credential store'; fi

# Production denylist matching examines protected payload values without printing them and cleans temp input.
blocked_prod='dummy-production-token'
printf '%s' "$blocked_prod" | sha256sum | cut -d' ' -f1 > "$TMP/prod-fingerprints"
export SUBYARD_KEYS_PROD_FINGERPRINTS="$TMP/prod-fingerprints"
if printf 'BOT_TOKEN=%s\n' "$blocked_prod" | yard_one keys add blocked-prod --yes >"$TMP/prod.out" 2>&1; then
  fail 'production fingerprint entered the ledger'
fi
grep -Fq 'production fingerprint' "$TMP/prod.out" || fail 'production fingerprint rejection was unclear'
if grep -rFq -- "$blocked_prod" "$TMPDIR" 2>/dev/null; then fail 'rejected production payload remained in a temp file'; fi
if printf 'traversal-dummy' | yard_one keys add bad-zone --zone .. --consumer synthetic-consumer --yes >"$TMP/zone.out" 2>&1; then
  fail 'consumer path traversal zone was accepted'
fi
grep -Fq 'invalid credential zone' "$TMP/zone.out" || fail 'invalid zone rejection was unclear'

printf 'host-only-value' | yard_one keys add host-only --local-only --yes >/dev/null
local_id="$(yard_one keys list | awk -F '\t' '$8=="host-only" {print $1}')"
yard_one keys sync @two --now --yes >/dev/null
peer_credentials="$(yard_two keys list)"
grep -Fq consumer-file <<<"$peer_credentials" || fail 'shared credential did not reach peer'
if grep -Fq "$local_id" <<<"$peer_credentials"; then fail 'local-only credential reached peer'; fi

yard_one keys materialize canonical --yes >/dev/null
[ "$(cat "$TMP/consumer-one/fixture/canonical.env")" = "$secret" ] || fail 'local materialized content differs'
[ "$(cat "$TMP/consumer-two/fixture/canonical.env")" = "$secret" ] || fail 'peer did not materialize after sync refresh'
[ "$(stat -c '%a' "$TMP/consumer-one/fixture/canonical.env")" = 600 ] || fail 'consumer mode is not 0600'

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
[ -r "$TMP/consumer-one/fixture/canonical.env" ] || fail 'verified consumer disappeared before conflict test'
last_verified="$(cat "$TMP/consumer-one/fixture/canonical.env")"
[ "$(yard_one keys list | awk -F '\t' -v id="$shared_id" '$1==id {print $3":"$4}')" = '2:conflict' ] \
  || fail 'different rotations were silently resolved'
if yard_one keys materialize canonical --yes >"$TMP/conflict.out" 2>&1; then
  fail 'multi-head materialization unexpectedly succeeded'
fi
[ "$(cat "$TMP/consumer-one/fixture/canonical.env")" = "$last_verified" ] \
  || fail 'conflict changed the last verified consumer'

# Explicit resolve collapses every current head.
chosen="$(find "$SUBYARD_KEYS_ROOT/one/shared/records/$shared_id" -name '*.json' -printf '%f\n' | sed 's/\.json$//' | sort | tail -n1)"
yard_one keys resolve "$shared_id" --choose "$chosen" --yes >/dev/null
yard_one keys sync @two --now --yes >/dev/null
[ "$(yard_two keys list | awk -F '\t' -v id="$shared_id" '$1==id {print $3}')" = 1 ] || fail 'explicit resolve did not converge'

# Rollback is a visible new successor, never a Git/history rewrite.
before_rollback_count="$(yard_one keys history "$shared_id" | awk -F '\t' -v id="$shared_id" '$1==id {n++} END{print n+0}')"
yard_one keys rollback "$shared_id" "$initial_revision" --yes >/dev/null
yard_one keys materialize canonical --yes >/dev/null
[ "$(cat "$TMP/consumer-one/fixture/canonical.env")" = "$secret" ] || fail 'rollback did not restore historical value'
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

# Exclusive ciphertext may replicate, but only the assigned yard materializes it and passes the start guard.
# Another yard takes the credential over when it is deleted and added there, on another host or on this one.
printf 'exclusive-bot-token' | yard_one keys add exclusive-bot --kind telegram --zone exclusive \
  --consumer synthetic-consumer --exclusive --yes >/dev/null
exclusive_id="$(yard_one keys list | awk -F '\t' '$8=="exclusive-bot" {print $1}')"
exclusive_head="$(find "$SUBYARD_KEYS_ROOT/one/shared/records/$exclusive_id" -name '*.json' -print -quit)"
[ "$(jq -r '.assignedYard' "$exclusive_head")" = "$actor_one/one" ] \
  || fail 'exclusive assignment does not qualify the yard with its host identity'
yard_one keys materialize exclusive --yes >/dev/null
yard_one keys sync @two --now --yes >/dev/null
[ -r "$TMP/consumer-one/fixture/exclusive.env" ] || fail 'assigned exclusive consumer was not materialized'
[ ! -e "$TMP/consumer-two/fixture/exclusive.env" ] || fail 'unassigned peer materialized an exclusive consumer'
yard_one keys check-exclusive exclusive >/dev/null || fail 'exclusive owner failed the start guard'
if yard_two keys check-exclusive exclusive >"$TMP/unassigned.out" 2>&1; then fail 'unassigned yard passed the start guard'; fi

take_over() { # OLD NEW: one exclusive credential goes from yard OLD to yard NEW
  if printf 'exclusive-bot-token' | "yard_$2" keys add taken --kind telegram --zone exclusive \
    --consumer synthetic-consumer --exclusive --yes >"$TMP/early-add.out" 2>&1; then
    fail "yard $2 added an exclusive consumer that yard $1 holds"
  fi
  "yard_$1" keys delete "$exclusive_id" --yes >/dev/null
  [ ! -e "$TMP/consumer-${1/_/-}/fixture/exclusive.env" ] || fail "yard $1 kept the deleted exclusive consumer"
  yard_one keys sync @two --now --yes >/dev/null
  printf 'exclusive-bot-token' | "yard_$2" keys add taken --kind telegram --zone exclusive \
    --consumer synthetic-consumer --exclusive --yes >/dev/null
  exclusive_id="$("yard_$2" keys list | awk -F '\t' '$8=="taken" && $4=="active" {print $1}')"
  "yard_$2" keys materialize exclusive --yes >/dev/null
  yard_one keys sync @two --now --yes >/dev/null
  [ "$(cat "$TMP/consumer-${2/_/-}/fixture/exclusive.env")" = exclusive-bot-token ] || fail "yard $2 has no exclusive consumer"
  "yard_$2" keys check-exclusive exclusive >/dev/null || fail "yard $2 failed the start guard"
  if "yard_$1" keys check-exclusive exclusive >"$TMP/old-owner.out" 2>&1; then fail "yard $1 passed the start guard"; fi
}
take_over one two
take_over two one
take_over one one_alt

# Yards without a consumer root of their own share the default one. No command of another yard, nor the
# timer, which runs in the default yard, removes the file of the yard that holds the exclusive credential.
for context in left right; do printf 'SSH_PORT=%s\n' "$((3240 + ${#context}))" >"$SUBYARD_CONFIG_HOME/yards/$context.env"; done
yard_left() { "$ROOT/bin/yard" -Y left "$@"; }
yard_right() { "$ROOT/bin/yard" -Y right "$@"; }
printf 'SSH_PORT=3246\nSUBYARD_KEYS_ROOT=%s\nSUBYARD_KEYS_CONSUMER_ROOT=%s\n' "$SUBYARD_KEYS_ROOT/peer" "$TMP/consumer-peer" \
  >"$SUBYARD_CONFIG_HOME/yards/peer.env"
for context in default peer; do bootstrap_keys "$context" >/dev/null; done
yard_left keys trust @peer --yes >/dev/null
"$ROOT/bin/yard" -Y peer keys trust @left --yes >/dev/null
shared_file="$SUBYARD_CONFIG_HOME/generated/fixture/shared-root.env"
hold() { # YARD VALUE: YARD gets the exclusive credential and its file
  printf '%s' "$2" | "yard_$1" keys add shared-root --kind telegram --zone shared-root \
    --consumer synthetic-consumer --exclusive --yes >/dev/null
  held_id="$("yard_$1" keys list | awk -F '\t' '$8=="shared-root" && $4=="active" {print $1}')"
  "yard_$1" keys materialize --all --yes >/dev/null
}
others_keep() { # OTHER VALUE
  "yard_$1" keys materialize --all --yes >/dev/null
  [ "$(cat "$shared_file" 2>/dev/null)" = "$2" ] || fail "materialize in yard $1 changed the file of another yard"
  "yard_$1" keys sync @peer --now --yes >/dev/null
  [ "$(cat "$shared_file" 2>/dev/null)" = "$2" ] || fail "a sync in yard $1 changed the file of another yard"
  state="$SUBYARD_CONFIG_HOME/keys/state/peer.json"
  due="$(jq '.lastAttempt=0 | .lastSuccess=0 | .nextRetry=0' "$state")"
  printf '%s\n' "$due" >"$state"
  "$ROOT/bin/yard" _keys-auto-sync --if-due --yes >/dev/null
  [ "$(jq -r .lastSuccess "$state")" -gt 0 ] || fail 'the timer did not sync'
  [ "$(cat "$shared_file" 2>/dev/null)" = "$2" ] || fail 'the timer changed the file of another yard'
}
hold left exclusive-left-token
others_keep right exclusive-left-token
if yard_right keys check-exclusive shared-root >/dev/null 2>&1; then fail 'the shared root passes the start guard of another yard'; fi
yard_right keys delete "$held_id" --yes >/dev/null
[ ! -e "$shared_file" ] || fail 'the deleted exclusive credential kept its file in the shared root'
hold right exclusive-right-token
others_keep left exclusive-right-token
# The holder is no longer registered here: its file goes.
mv "$SUBYARD_CONFIG_HOME/yards/right.env" "$TMP/right.env"
yard_left keys materialize --all --yes >/dev/null
[ ! -e "$shared_file" ] || fail 'the file of a removed yard stayed'

yard_one keys delete "$shared_id" --yes >/dev/null
[ ! -e "$TMP/consumer-one/fixture/canonical.env" ] || fail 'tombstone kept the local consumer copy'
yard_one keys sync @two --now --yes >/dev/null
[ ! -e "$TMP/consumer-two/fixture/canonical.env" ] || fail 'tombstone kept the peer consumer copy'
[ "$(yard_two keys list | awk -F '\t' -v id="$shared_id" '$1==id {print $4}')" = tombstone ] \
  || fail 'tombstone did not synchronize'

assert_credential_outputs_private "$secret" "$blocked_prod" exclusive-bot-token exclusive-left-token exclusive-right-token
printf 'ok: credential consumers converge and another yard takes an exclusive one over\n'
