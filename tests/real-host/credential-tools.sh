#!/usr/bin/env bash
# Opt-in real age/SOPS contract over two local synthetic peer ledgers.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
TOOLS_DIR="${SUBYARD_REAL_KEYS_TOOLS_DIR:-}"
case "$TOOLS_DIR" in /*) ;; *) printf 'credential-tools: set SUBYARD_REAL_KEYS_TOOLS_DIR to an absolute pinned-tool directory\n' >&2; exit 2 ;; esac
for tool in age age-keygen sops; do
  [ -x "$TOOLS_DIR/bin/$tool" ] \
    || { printf 'credential-tools: missing executable %s/bin/%s\n' "$TOOLS_DIR" "$tool" >&2; exit 2; }
done

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { printf 'credential-tools: %s\n' "$*" >&2; exit 1; }

# shellcheck source=tests/helpers/test-context.sh
. "$ROOT/tests/helpers/test-context.sh"
setup_test_context "$TMP"
setup_test_repository "$TMP" "$ROOT"
export HOME="$TMP/home"
export SUBYARD_NO_AUDIT=1
keys_base="$SUBYARD_CONFIG_HOME/key-hosts"
export SUBYARD_KEYS_TOOLS_DIR="$TOOLS_DIR"
export TMPDIR="$TMP/tmp"
mkdir -p "$HOME" "$TMPDIR" "$SUBYARD_CONFIG_HOME/yards/one" "$SUBYARD_CONFIG_HOME/yards/two" "$SUBYARD_CONFIG_HOME/yards/three"

cat > "$SUBYARD_CONFIG_HOME/yards/one/config.env" <<EOF
SSH_PORT=3221
SUBYARD_KEYS_ROOT=$keys_base/one
SUBYARD_KEYS_CONSUMER_ROOT=$TMP/consumer-one
EOF
cat > "$SUBYARD_CONFIG_HOME/yards/two/config.env" <<EOF
SSH_PORT=3222
SUBYARD_KEYS_ROOT=$keys_base/two
SUBYARD_KEYS_CONSUMER_ROOT=$TMP/consumer-two
EOF
cat > "$SUBYARD_CONFIG_HOME/yards/three/config.env" <<EOF
SSH_PORT=3223
SUBYARD_KEYS_ROOT=$keys_base/three
SUBYARD_KEYS_CONSUMER_ROOT=$TMP/consumer-three
EOF
unset SUBYARD_KEYS_ROOT ACCESS_KIND YARD_INSTANCE_NAME INCUS_PROJECT SSH_HOST

yard_one() { "$TMP/runtime/bin/yard" -Y one "$@"; }
yard_two() { "$TMP/runtime/bin/yard" -Y two "$@"; }
bootstrap_keys() {
  "$TMP/runtime/bin/yard" -Y "$1" _keys-init
}

bootstrap_keys one >/dev/null
bootstrap_keys two >/dev/null
yard_one keys trust @two --yes >/dev/null

expected="$TMP/expected"
printf 'subyard-synthetic-real-crypto-fixture\n' > "$expected"
chmod 0600 "$expected"
yard_one keys add real-crypto --kind file --zone real-crypto --consumer synthetic-consumer --file "$expected" --yes >/dev/null
credential="$(yard_one keys list | awk -F '\t' '$8=="real-crypto" {print $1}')"
[ -n "$credential" ] || fail 'synthetic credential was not created'
record="$(find "$keys_base/one/shared/records/$credential" -type f -name '*.json' -print -quit)"
[ -n "$record" ] || fail 'encrypted revision is missing'
jq -e '.payload != "" and (.sops.age | length) == 2 and all(.sops.age[]; .recipient | startswith("age1"))' \
  "$record" >/dev/null || fail 'real SOPS output has an unexpected age envelope'
if grep -R -F -q -- 'subyard-synthetic-real-crypto-fixture' "$keys_base"; then
  fail 'synthetic plaintext reached the credential ledger'
fi

yard_one keys sync @two --now --yes >/dev/null
yard_two keys materialize real-crypto --yes >/dev/null
cmp -s "$expected" "$TMP/consumer-two/fixture/real-crypto.env" \
  || fail 'real age/SOPS payload did not decrypt on the trusted peer'
yard_one keys revoke "$credential" --yes >/dev/null
yard_one keys sync @two --now --yes >/dev/null
yard_two keys materialize real-crypto --yes >/dev/null
[ ! -e "$TMP/consumer-two/fixture/real-crypto.env" ] \
  || fail 'revoked synthetic credential remained materialized'

jq -e 'all(.sops.age[]; .recipient | startswith("age1pq1"))' "$record" >/dev/null \
  || fail 'a new store did not encrypt to post-quantum recipients'

# A store created by a release before post-quantum writes has a classic identity. After the
# update it keeps reading its classic records with age.txt and writes new values to its
# post-quantum identity in age-pq.txt.
# The wrapper stands in for that release: it creates classic keys and has no post-quantum one.
cat > "$TMP/age-keygen-classic" <<EOF
#!/bin/sh
[ "\$*" != -pq ] || exit 1
for arg; do shift; [ "\$arg" = -pq ] || set -- "\$@" "\$arg"; done
exec "$TOOLS_DIR/bin/age-keygen" "\$@"
EOF
chmod 0700 "$TMP/age-keygen-classic"
SUBYARD_AGE_KEYGEN_BIN="$TMP/age-keygen-classic" "$TMP/runtime/bin/yard" -Y three _keys-init >/dev/null
[ ! -e "$keys_base/three/identity/age-pq.txt" ] || fail 'the classic store already has a post-quantum identity'
yard_three() { "$TMP/runtime/bin/yard" -Y three "$@"; }
printf 'classic-before\n' > "$TMP/before"
printf 'post-quantum-after\n' > "$TMP/after"
printf 'rotated-value\n' > "$TMP/rotated"
chmod 0600 "$TMP/before" "$TMP/after" "$TMP/rotated"
SUBYARD_AGE_KEYGEN_BIN="$TMP/age-keygen-classic" yard_three keys add before --kind file --zone before --consumer synthetic-consumer --file "$TMP/before" --local-only --yes >/dev/null
before_id="$(yard_three keys list | awk -F '\t' '$8=="before" {print $1}')"
[ -n "$before_id" ] || fail 'classic credential was not created'
classic_record="$(find "$keys_base/three/local/records/$before_id" -type f -name '*.json' -print -quit)"
jq -e '(.sops.age | length) == 1 and (.sops.age[0].recipient | startswith("age1pq1") | not)' "$classic_record" >/dev/null \
  || fail 'the store from an older release did not write a classic record'
# The updated host gets its post-quantum identity with its first write, without yard init.
yard_three keys add after --kind file --zone after --consumer synthetic-consumer --file "$TMP/after" --local-only --yes >/dev/null
[ -f "$keys_base/three/identity/age-pq.txt" ] || fail 'the first write after the update did not create the post-quantum identity'
yard_three keys rotate "$before_id" --file "$TMP/rotated" --yes >/dev/null
for label in before after; do
  id="$(yard_three keys list | awk -F '\t' -v label="$label" '$8==label {print $1}')"
  heads="$(jq -rs '[.[] as $r | select(([.[].parents // []] | flatten | index($r.revisionId)) == null) | $r.sops.age[].recipient] | .[]' \
    "$keys_base/three/local/records/$id"/*.json)"
  grep -q '^age1pq1' <<<"$heads" || fail "the new $label value is not post-quantum"
done
yard_three keys materialize before --yes >/dev/null
yard_three keys materialize after --yes >/dev/null
cmp -s "$TMP/rotated" "$TMP/consumer-three/fixture/before.env" || fail 'the rotated post-quantum value did not decrypt'
cmp -s "$TMP/after" "$TMP/consumer-three/fixture/after.env" || fail 'the new post-quantum value did not decrypt'
SOPS_AGE_KEY_FILE="$keys_base/three/identity/age.txt" "$TOOLS_DIR/bin/sops" decrypt "$classic_record" >"$TMP/classic.out" \
  || fail 'the classic record is not readable with age.txt after the update'
jq -r .payload "$TMP/classic.out" | base64 -d | cmp -s "$TMP/before" - || fail 'the classic record lost its value'

# SOPS wraps the data key for each age recipient separately, so a hybrid and a classic
# recipient may share one record and each identity opens it alone.
"$TOOLS_DIR/bin/age-keygen" -pq -o "$TMP/mixed-pq.txt" 2>/dev/null
"$TOOLS_DIR/bin/age-keygen" -o "$TMP/mixed-classic.txt" 2>/dev/null
printf '{"payload":"mixed-recipients"}\n' > "$TMP/mixed.json"
mixed_recipients="$("$TOOLS_DIR/bin/age-keygen" -y "$TMP/mixed-pq.txt"),$("$TOOLS_DIR/bin/age-keygen" -y "$TMP/mixed-classic.txt")"
"$TOOLS_DIR/bin/sops" encrypt --age "$mixed_recipients" "$TMP/mixed.json" > "$TMP/mixed.enc.json" \
  || fail 'SOPS refused a mixed hybrid and classic recipient set'
for key in mixed-pq mixed-classic; do
  SOPS_AGE_KEY_FILE="$TMP/$key.txt" "$TOOLS_DIR/bin/sops" decrypt "$TMP/mixed.enc.json" >"$TMP/$key.out" \
    || fail "the $key identity cannot open a mixed record"
  grep -Fq mixed-recipients "$TMP/$key.out" || fail "the $key identity read a wrong value"
done

printf 'ok: real pinned age/SOPS encrypt, sync, decrypt, revoke and post-quantum upgrade contract\n'
