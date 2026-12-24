#!/usr/bin/env bash
# Host-free pinned age/SOPS installer: artifact selection, checksums, atomic replacement, idempotence.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=tests/helpers/test-lib.sh
. "$ROOT/tests/helpers/test-lib.sh"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/subyard-key-tools.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT

mkdir -p "$TMP/fixture/age" "$TMP/bin" "$TMP/home"
cat > "$TMP/fixture/age/age" <<'SH'
#!/usr/bin/env bash
case "${KEY_TOOL_PROBE:-normal}" in
  normal) echo 'age 9.9.1' ;;
  silent) exit 0 ;;
  blank) printf '\n' ;;
  failure) exit 23 ;;
  noisy-failure) echo 'could not read version' >&2; exit 23 ;;
  mismatch) printf 'age 1.0.0\nage 9.9.1\n' ;;
  large) printf 'age 9.9.1\n'; printf 'extra output\n%.0s' {1..16384} ;;
  *) exit 99 ;;
esac
SH
cat > "$TMP/fixture/age/age-keygen" <<'SH'
#!/usr/bin/env bash
echo 'age-keygen 9.9.1'
SH
cat > "$TMP/fixture/sops" <<'SH'
#!/usr/bin/env bash
echo 'sops 8.8.2'
SH
chmod +x "$TMP/fixture/age/age" "$TMP/fixture/age/age-keygen" "$TMP/fixture/sops"
tar -czf "$TMP/fixture/age.tar.gz" -C "$TMP/fixture" age
age_sha="$(sha256sum "$TMP/fixture/age.tar.gz" | cut -d' ' -f1)"
sops_sha="$(sha256sum "$TMP/fixture/sops" | cut -d' ' -f1)"

cat > "$TMP/bin/curl" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
out=''; url=''; speed=''; seconds=''; resume=''
while [ $# -gt 0 ]; do
  case "$1" in
    -o|--output) out="$2"; shift 2 ;;
    --speed-limit) speed="$2"; shift 2 ;;
    --speed-time) seconds="$2"; shift 2 ;;
    --continue-at) resume="$2"; shift 2 ;;
    -w|--write-out) shift 2 ;;
    --max-time|--retry-max-time) exit 91 ;;
    -*) shift ;;
    *) url="$1"; shift ;;
  esac
done
[ "$speed:$seconds:$resume" = '1024:120:-' ]
[ -n "$out" ] && [ -n "$url" ]
printf '%s\n' "$url" >> "$KEY_TOOL_CURL_LOG"
if [ "$(wc -l < "$KEY_TOOL_CURL_LOG")" -le "${KEY_TOOL_REFUSALS:-0}" ]; then
  printf '%s' "$KEY_TOOL_REFUSAL"
  exit "${KEY_TOOL_REFUSAL_EXIT:-22}"
fi
printf 200
case "$url" in
  *age-v9.9.1-linux-amd64.tar.gz) cp "$KEY_TOOL_AGE_FIXTURE" "$out" ;;
  *sops-v8.8.2.linux.amd64) cp "$KEY_TOOL_SOPS_FIXTURE" "$out" ;;
  *) exit 22 ;;
esac
SH
cat > "$TMP/bin/sleep" <<'SH'
#!/usr/bin/env bash
printf '%s\n' "$1" >> "$KEY_TOOL_SLEEP_LOG"
SH
chmod +x "$TMP/bin/curl" "$TMP/bin/sleep"

# shellcheck source=tests/helpers/test-context.sh
. "$ROOT/tests/helpers/test-context.sh"
setup_test_context "$TMP"
export HOME="$TMP/home"
export SUBYARD_OPERATOR_HOME="$HOME"
export SUBYARD_CONFIG_HOME="$TMP/config"
export SUBYARD_HOME="$TMP/data"
export SUBYARD_KEYS_TOOLS_DIR="$TMP/tools"
export SUBYARD_AGE_VERSION=9.9.1
export SUBYARD_SOPS_VERSION=8.8.2
export SUBYARD_AGE_SHA256_AMD64="$age_sha"
export SUBYARD_SOPS_SHA256_AMD64="$sops_sha"
export KEY_TOOL_CURL_LOG="$TMP/curl.log"
export KEY_TOOL_SLEEP_LOG="$TMP/sleep.log"
export KEY_TOOL_AGE_FIXTURE="$TMP/fixture/age.tar.gz"
export KEY_TOOL_SOPS_FIXTURE="$TMP/fixture/sops"

PATH="$TMP/bin:$PATH" bash "$ROOT/scripts/install-key-tools.sh" --yes >/dev/null
[ "$("$SUBYARD_KEYS_TOOLS_DIR/bin/age" --version)" = 'age 9.9.1' ] || fail 'age version mismatch'
[ "$("$SUBYARD_KEYS_TOOLS_DIR/bin/sops" --version)" = 'sops 8.8.2' ] || fail 'SOPS version mismatch'
[ "$(stat -c '%a' "$SUBYARD_KEYS_TOOLS_DIR/bin/sops")" = 755 ] || fail 'SOPS mode mismatch'
[ "$(wc -l < "$KEY_TOOL_CURL_LOG")" = 2 ] || fail 'installer fetched unexpected artifact count'

PATH="$TMP/bin:$PATH" bash "$ROOT/scripts/install-key-tools.sh" --yes >/dev/null
[ "$(wc -l < "$KEY_TOOL_CURL_LOG")" = 2 ] || fail 'converged installer downloaded again'

receipt="$SUBYARD_KEYS_TOOLS_DIR/bin/.subyard-native-tools.json"
[ "$(stat -c '%a' "$receipt")" = 600 ] || fail 'native tool receipt is not protected'
while read -r probe expected; do
  status=0
  KEY_TOOL_PROBE="$probe" PATH="$TMP/bin:$PATH" bash "$ROOT/scripts/install-key-tools.sh" --check || status=$?
  [ "$status" -eq "$expected" ] || fail "version probe $probe: expected exit $expected, got $status"
done <<'PROBES'
normal 0
silent 0
blank 1
failure 23
noisy-failure 23
mismatch 1
large 0
PROBES
# The same operator may invoke yard through sg with a different primary group.
KEY_TOOL_REAL_ID="$(command -v id)"
export KEY_TOOL_REAL_ID
cat > "$TMP/bin/id" <<'SH'
#!/usr/bin/env bash
if [ "$*" = '-g' ]; then printf '4294967294\n'; else exec "$KEY_TOOL_REAL_ID" "$@"; fi
SH
chmod 0755 "$TMP/bin/id"
receipt_inode="$(stat -c '%i' "$receipt")"
PATH="$TMP/bin:$PATH" bash "$ROOT/scripts/install-key-tools.sh" --check
PATH="$TMP/bin:$PATH" bash "$ROOT/scripts/install-key-tools.sh" --yes >/dev/null
[ "$(wc -l < "$KEY_TOOL_CURL_LOG")" = 2 ] || fail 'changed primary group downloaded trusted tools again'
[ "$(stat -c '%i' "$receipt")" = "$receipt_inode" ] || fail 'changed primary group rewrote trusted receipt'
printf '\n# replaced bytes, same reported version\n' >> "$SUBYARD_KEYS_TOOLS_DIR/bin/age"
if PATH="$TMP/bin:$PATH" bash "$ROOT/scripts/install-key-tools.sh" --check; then fail 'replaced native bytes accepted by version only'; fi
PATH="$TMP/bin:$PATH" bash "$ROOT/scripts/install-key-tools.sh" --yes >/dev/null
[ "$(wc -l < "$KEY_TOOL_CURL_LOG")" = 4 ] || fail 'replaced tool did not use verified archive repair'
receipt_before="$(sha256sum "$receipt" | cut -d' ' -f1)"
wrong_pin="$(printf '0%.0s' {1..64})"
if SUBYARD_AGE_SHA256_AMD64="$wrong_pin" PATH="$TMP/bin:$PATH" bash "$ROOT/scripts/install-key-tools.sh" --check; then fail 'same-version changed pin accepted'; fi
if SUBYARD_AGE_SHA256_AMD64="$wrong_pin" PATH="$TMP/bin:$PATH" bash "$ROOT/scripts/install-key-tools.sh" --yes > "$TMP/same-version-pin.out" 2>&1; then fail 'unchecked same-version replacement installed'; fi
[ "$(sha256sum "$receipt" | cut -d' ' -f1)" = "$receipt_before" ] || fail 'failed pin verification replaced trusted receipt'
PATH="$TMP/bin:$PATH" bash "$ROOT/scripts/install-key-tools.sh" --check

# NAME REFUSALS HTTP EXIT DOWNLOADS PAUSES: a passing refusal is waited out, a lasting one ends.
while read -r name refusals http expected downloads pauses; do
  : > "$KEY_TOOL_CURL_LOG"; : > "$KEY_TOOL_SLEEP_LOG"
  status=0
  KEY_TOOL_REFUSALS="$refusals" KEY_TOOL_REFUSAL="$http" SUBYARD_KEYS_TOOLS_DIR="$TMP/$name-tools" \
    PATH="$TMP/bin:$PATH" bash "$ROOT/scripts/install-key-tools.sh" --yes > "$TMP/$name.out" 2>&1 || status=$?
  [ "$status" = "$expected" ] || fail "$name: expected exit $expected, got $status"
  [ "$(wc -l < "$KEY_TOOL_CURL_LOG")" = "$downloads" ] || fail "$name: unexpected download count"
  [ "$(paste -sd, "$KEY_TOOL_SLEEP_LOG")" = "${pauses#none}" ] || fail "$name: unexpected pauses"
  [ "$pauses" = none ] || grep -Fq "HTTP $http" "$TMP/$name.out" || fail "$name: the wait does not name its reason"
  if [ "$expected" = 0 ]; then
    [ -x "$TMP/$name-tools/bin/age" ] || fail "$name: age was not installed"
  else
    grep -Fq 'could not download age v9.9.1' "$TMP/$name.out" || fail "$name: failure diagnostic missing"
    [ ! -e "$TMP/$name-tools/bin/age" ] || fail "$name: a failed download published a binary"
  fi
done <<'REFUSALS'
passing 4 403 0 6 5,15,40,60
lasting 5 403 1 5 5,15,40,60
missing 5 404 1 1 none
REFUSALS

# Hosted checks: archives kept by dev/ci/key-tool-archives.sh outlast a refusal of any length, on the
# runner and in a leased guest. The direct download still runs first, and only a refusal is replaced.
mkdir -p "$TMP/ci-bin" "$TMP/cold/bin" "$TMP/runner/bin" "$TMP/guest/bin"
printf '#!/bin/sh\nshift\nexec "$@"\n' > "$TMP/ci-bin/sudo"
printf '#!/bin/sh\necho amd64\n' > "$TMP/ci-bin/dpkg"
chmod +x "$TMP/ci-bin/sudo" "$TMP/ci-bin/dpkg"
export SUBYARD_E2E_REAL_CURL="$TMP/bin/curl"
keep_archives() { # PREFIX REFUSALS
  : > "$KEY_TOOL_CURL_LOG"; : > "$TMP/github-output"
  GITHUB_OUTPUT="$TMP/github-output" GITHUB_ENV="$TMP/github-env" KEY_TOOL_REFUSALS="$2" KEY_TOOL_REFUSAL=403 \
    PATH="$TMP/ci-bin:$TMP/bin:$PATH" bash "$ROOT/dev/ci/key-tool-archives.sh" "$TMP/archive-cache" "$1" > "$TMP/keep.out" 2>&1 \
    || fail "keeping the archives failed: $(cat "$TMP/keep.out")"
  cat "$TMP/github-output"
}
hosted_install() { # NAME PREFIX HTTP
  : > "$KEY_TOOL_CURL_LOG"; : > "$KEY_TOOL_SLEEP_LOG"
  KEY_TOOL_REFUSALS=999 KEY_TOOL_REFUSAL="$3" SUBYARD_KEYS_TOOLS_DIR="$TMP/$1-tools" \
    PATH="$2/bin:$TMP/bin:$PATH" bash "$ROOT/scripts/install-key-tools.sh" --yes > "$TMP/$1.out" 2>&1
}
[ "$(keep_archives "$TMP/cold" 999)" = complete=false ] || fail 'a refused fill counts as a complete archive set'
[ "$(ls "$TMP/cold/lib/subyard-key-tool-archives")" = curl ] || fail 'an unverified archive was kept'
[ "$(keep_archives "$TMP/runner" 0)" = complete=true ] && [ "$(wc -l < "$KEY_TOOL_CURL_LOG")" = 2 ] \
  || fail 'the archives were not downloaded'
printf 'damaged\n' >> "$TMP/archive-cache/sops-v8.8.2.linux.amd64"
[ "$(keep_archives "$TMP/runner" 0)" = complete=true ] && [ "$(wc -l < "$KEY_TOOL_CURL_LOG")" = 1 ] \
  || fail 'a damaged cached archive was not replaced, or a verified one was downloaded again'
eval "$(sed -n '/^stage_key_tool_archives() {/,/^}$/p' "$ROOT/dev/agent-e2e.sh")"
guest() { shift; PATH="$TMP/ci-bin:$PATH" "$@"; }
export SUBYARD_E2E_KEY_TOOL_ARCHIVES="$TMP/runner/lib/subyard-key-tool-archives"
grep -Fqx "SUBYARD_E2E_KEY_TOOL_ARCHIVES=$SUBYARD_E2E_KEY_TOOL_ARCHIVES" "$TMP/github-env" || fail 'lane controllers do not get the archives'
(guest() { return 1; }; KEY_TOOL_PREFIX="$TMP/guest" stage_key_tool_archives 1) 2> "$TMP/stage.err" || fail 'a failed archive copy failed the lane'
grep -Fq 'warning: VM1 did not get the key tool archives' "$TMP/stage.err" || fail 'a failed archive copy was silent'
KEY_TOOL_PREFIX="$TMP/guest" stage_key_tool_archives 1
while read -r host http; do
  name="$host-$http"
  hosted_install "$name" "$TMP/$host" "$http" || fail "$name: a lasting refusal failed the installer: $(cat "$TMP/$name.out")"
  [ -x "$TMP/$name-tools/bin/sops" ] && [ ! -s "$KEY_TOOL_SLEEP_LOG" ] || fail "$name: the stored archives were not used at once"
  [ "$(wc -l < "$KEY_TOOL_CURL_LOG")" = 2 ] || fail "$name: the direct download was not tried first"
done <<'REFUSED'
runner 403
guest 403
runner 429
runner 503
REFUSED
if hosted_install missing-file "$TMP/runner" 404; then fail 'a stored archive hid a missing release file'; fi
if KEY_TOOL_REFUSAL_EXIT=18 hosted_install truncated "$TMP/runner" 200; then fail 'a stored archive replaced a truncated download'; fi
[ "$(wc -l < "$KEY_TOOL_CURL_LOG")" = 5 ] || fail 'a truncated download was not retried by the installer'
printf 'damaged\n' >> "$TMP/guest/lib/subyard-key-tool-archives/sops-v8.8.2.linux.amd64"
if hosted_install damaged "$TMP/guest" 403; then fail 'a damaged stored archive was installed'; fi
grep -Fq 'checksum mismatch for SOPS' "$TMP/damaged.out" || fail 'the installer did not verify a stored archive'

export SUBYARD_KEYS_TOOLS_DIR="$TMP/bad-tools"
SUBYARD_AGE_SHA256_AMD64="$(printf '0%.0s' {1..64})"
export SUBYARD_AGE_SHA256_AMD64
if PATH="$TMP/bin:$PATH" bash "$ROOT/scripts/install-key-tools.sh" --yes >"$TMP/bad.out" 2>&1; then
  fail 'checksum mismatch unexpectedly succeeded'
fi
[ ! -e "$SUBYARD_KEYS_TOOLS_DIR/bin/age" ] || fail 'checksum failure published a binary'
grep -Fq 'checksum mismatch' "$TMP/bad.out" || fail 'checksum failure diagnostic missing'

printf 'ok: pinned age/SOPS installer is checksum-verified, atomic and idempotent\n'
