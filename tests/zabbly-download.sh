#!/usr/bin/env bash
# Host-free coverage of the shared download helper with a fake curl.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=tests/helpers/test-lib.sh
. "$ROOT/tests/helpers/test-lib.sh"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/subyard-zabbly-download.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT

mkdir -p "$TMP/bin" "$TMP/keyrings"
cat > "$TMP/bin/curl" <<'SH'
#!/usr/bin/env bash
set -euo pipefail

output=
arguments="$*"
while [ "$#" -gt 0 ]; do
  case "$1" in
    --output) output="$2"; shift 2 ;;
    --write-out) shift 2 ;;
    *) shift ;;
  esac
done
[ -n "$output" ] || exit 2
printf '%s\n' "$arguments" >> "$ZABBLY_TEST_CURL_LOG"
count=0
[ ! -s "$ZABBLY_TEST_COUNT" ] || count="$(cat "$ZABBLY_TEST_COUNT")"
count=$((count + 1))
printf '%s\n' "$count" > "$ZABBLY_TEST_COUNT"
case "$ZABBLY_TEST_SCENARIO" in
  curl-*|http-*)
    if [ "$count" -lt 3 ]; then
      code="${ZABBLY_TEST_SCENARIO#*-}"
      case "$ZABBLY_TEST_SCENARIO" in http-*) printf '%s' "$code"; exit 22 ;; esac
      printf '000'
      exit "$code"
    fi
    printf 'new-key\n' > "$output"
    printf '200'
    ;;
  exhausted)
    printf '000'
    exit 28
    ;;
  permanent-http)
    printf 'not found\n' > "$output"
    printf '404'
    exit 22
    ;;
  permanent-tls)
    printf '000'
    exit 60
    ;;
  empty)
    : > "$output"
    printf '200'
    ;;
  partial)
    printf 'partial' > "$output"
    printf '200'
    exit 18
    ;;
  resume) # Each attempt adds one word; a server that cannot continue refuses once.
    case "$count" in
      1) printf 'lost ' >> "$output"; printf '200'; exit 18 ;;
      2) printf '200'; exit 33 ;;
      3) printf 'new-' >> "$output"; printf '200'; exit 28 ;;
      *) printf 'key\n' >> "$output"; printf '206' ;;
    esac
    ;;
  changed) # The file changed between two parts, so only a whole one is right.
    case "$count" in
      1) printf 'old-' >> "$output"; printf '200'; exit 18 ;;
      *) printf 'key\n' >> "$output"; printf '206' ;;
    esac
    ;;
  refused-*)
    printf '302'
    exit "${ZABBLY_TEST_SCENARIO#*-}"
    ;;
  hang)
    printf 'partial' > "$output"
    : > "$ZABBLY_TEST_COUNT.started"
    exec sleep 30
    ;;
  success)
    printf 'new-key\n' > "$output"
    printf '200'
    ;;
  *) exit 2 ;;
esac
SH
chmod 0755 "$TMP/bin/curl"
export PATH="$TMP/bin:$PATH"

# shellcheck source=scripts/lib/download.sh
. "$ROOT/scripts/lib/download.sh"
sleep() { printf '%s\n' "$1" >> "$ZABBLY_TEST_SLEEP_LOG"; }

run_scenario() { # SCENARIO DESTINATION [HELPER OPTIONS]
  local scenario="$1" destination="$2"
  shift 2
  export ZABBLY_TEST_SCENARIO="$scenario"
  export ZABBLY_TEST_COUNT="$TMP/$scenario.count"
  export ZABBLY_TEST_CURL_LOG="$TMP/$scenario.curl.log"
  export ZABBLY_TEST_SLEEP_LOG="$TMP/$scenario.sleep.log"
  : > "$ZABBLY_TEST_SLEEP_LOG"
  rm -f "$ZABBLY_TEST_COUNT"
  rm -f "$ZABBLY_TEST_CURL_LOG"
  subyard_download_https_atomic "$@" \
    'https://pkgs.zabbly.com/key.asc?token=canary' "$destination" 0640 "$(id -u)" "$(id -g)" 2>"$TMP/err"
}

key="$TMP/keyrings/zabbly.asc"
for scenario in curl-7 curl-16 curl-35 http-403 http-429 http-503 http-522; do
  run_scenario "$scenario" "$key"
  [ "$(cat "$key")" = new-key ] || fail "$scenario success did not publish the payload"
  [ "$(cat "$ZABBLY_TEST_COUNT")" -eq 3 ] || fail "$scenario failure did not retry to success"
  [ "$(paste -sd, "$ZABBLY_TEST_SLEEP_LOG")" = 5,15 ] || fail "$scenario pauses are wrong"
done
[ "$(stat -c '%a' "$key")" = 640 ] || fail "published key has the wrong mode"
[ "$(stat -c '%u:%g' "$key")" = "$(id -u):$(id -g)" ] \
  || fail "published key has the wrong owner"
grep -Fq -- \
  '--fail --silent --show-error --location --max-redirs 5 --proto =https --proto-redir =https --tlsv1.2 --connect-timeout 20 --max-time 60 --output' \
  "$ZABBLY_TEST_CURL_LOG" \
  || fail "curl invocation drifted from the HTTPS and per-attempt timeout contract"

for scenario in exhausted permanent-http permanent-tls empty partial; do
  printf 'known-good\n' > "$key"
  status=0
  run_scenario "$scenario" "$key" || status=$?
  [ "$status" = 1 ] || fail "$scenario failure returned $status"
  [ "$(cat "$key")" = known-good ] || fail "$scenario failure replaced the existing key"
  case "$scenario" in permanent-*) attempts=1 ;; *) attempts=5 ;; esac
  [ "$(cat "$ZABBLY_TEST_COUNT")" -eq "$attempts" ] || fail "$scenario failure did not end after $attempts attempts"
  grep -Fq 'could not download https://pkgs.zabbly.com/key.asc (curl exit' "$TMP/err" \
    || fail "$scenario failure does not name its URL"
  ! grep -Fq canary "$TMP/err" || fail "$scenario failure shows the query of its URL"
done

# A checksum allows a slow file to continue; a wrong one is final and publishes nothing.
sha="$(printf 'new-key\n' | sha256sum | cut -d' ' -f1)"
run_scenario resume "$key" --checksum "$sha" --max-bytes 100 || fail "a stalled download did not continue: $(cat "$TMP/err")"
[ "$(cat "$key")" = new-key ] || fail 'a continued download is damaged'
grep -Fq -- '--connect-timeout 20 --speed-limit 1024 --speed-time 120 --continue-at - --max-filesize 100 --output' \
  "$ZABBLY_TEST_CURL_LOG" || fail 'a verified download lost its stall or size limit'
run_scenario success "$key" --checksum "$(printf 'new-key\n' | sha1sum | cut -d' ' -f1)" || fail 'a SHA-1 checksum was refused'
run_scenario changed "$key" --checksum "$(printf 'key\n' | sha256sum | cut -d' ' -f1)" \
  || fail "a file that changed between two parts was not fetched whole: $(cat "$TMP/err")"
[ "$(cat "$key")" = key ] && [ "$(cat "$ZABBLY_TEST_COUNT")" = 3 ] || fail 'a changed file was not fetched whole once'
printf 'known-good\n' > "$key"
status=0
run_scenario changed "$key" --checksum "$(printf '%064d' 0)" || status=$?
[ "$status" = 3 ] && [ "$(cat "$key")" = known-good ] && [ "$(cat "$ZABBLY_TEST_COUNT")" = 3 ] \
  || fail 'a wrong whole file after a restart was accepted or retried'
status=0
run_scenario success "$key" --checksum "$(printf '%064d' 0)" || status=$?
[ "$status" = 3 ] && [ "$(cat "$key")" = known-good ] && [ "$(cat "$ZABBLY_TEST_COUNT")" = 1 ] \
  || fail 'a wrong checksum was accepted or retried'

for expected in '1 redirected to an address that is not https' '63 the file is larger than allowed'; do
  status=0
  run_scenario "refused-${expected%% *}" "$key" || status=$?
  [ "$status" = 1 ] && [ "$(cat "$ZABBLY_TEST_COUNT")" = 1 ] && grep -Fq "${expected#* }" "$TMP/err" \
    || fail "curl exit ${expected%% *} has the wrong hint: $(cat "$TMP/err")"
done

# Requests that are refused before any connection.
refused() { # MESSAGE ARGUMENTS
  local message="$1" status=0
  shift
  rm -f "$ZABBLY_TEST_CURL_LOG"
  subyard_download_https_atomic "$@" 2>"$TMP/err" || status=$?
  [ "$status" = 2 ] && [ ! -e "$ZABBLY_TEST_CURL_LOG" ] && grep -Fq -- "$message" "$TMP/err" \
    || fail "not refused ($message): $(cat "$TMP/err")"
}
refused 'http://pkgs.zabbly.com/key.asc is not an https:// URL' http://pkgs.zabbly.com/key.asc "$key"
for scheme in https:// http:// HTTPS:// https:/ ''; do
  refused 'the URL contains credentials' "${scheme}user:canary@pkgs.zabbly.com/key.asc" "$key"
  ! grep -Fq canary "$TMP/err" || fail "a refusal shows the credentials of a $scheme URL"
done
(set +e; refused '--max-bytes has no value' --max-bytes) || exit 1
refused 'the checksum is not valid' --checksum '' https://pkgs.zabbly.com/key.asc "$key"
(command() { return 1; }; refused 'curl is missing; install it' https://pkgs.zabbly.com/key.asc "$key") || exit 1

# An interruption publishes nothing and leaves no partial file.
for signal in TERM HUP; do
  export ZABBLY_TEST_SCENARIO=hang ZABBLY_TEST_COUNT="$TMP/hang-$signal.count"
  setsid bash -c '. "$1"; subyard_download_https_atomic https://pkgs.zabbly.com/key.asc "$2"' \
    download "$ROOT/scripts/lib/download.sh" "$key" 2>/dev/null &
  child=$!
  for _ in $(seq 100); do [ ! -e "$ZABBLY_TEST_COUNT.started" ] || break; command sleep 0.1; done
  kill "-$signal" -- "-$child"
  if wait "$child" 2>/dev/null; then fail "$signal was ignored"; fi
  partial() { find "$TMP/keyrings" -name '.zabbly.asc.tmp.*'; }
  for _ in $(seq 100); do [ -n "$(partial)" ] || break; command sleep 0.1; done
  [ -z "$(partial)" ] && [ "$(cat "$key")" = known-good ] || fail "$signal left a partial file"
done

# A script that is streamed without the helper names it.
for script in config/agents/{ccusage,claude,codex,opencode}/provision.sh config/profiles/herdr/resources/herdr/install-core.sh; do
  loader="$(grep -A1 '^declare -F subyard_download_https_atomic' "$ROOT/$script")" || fail "$script has no loader"
  if printf '%s\n' "$loader" | bash -euo pipefail -s 2>"$TMP/err"; then fail "$script accepted a missing helper"; fi
  grep -Fq 'needs scripts/lib/download.sh in front of it' "$TMP/err" || fail "$script: $(cat "$TMP/err")"
done

# The lint finds a direct call in an argument list, but no package list.
git init -q "$TMP/tree"
mkdir -p "$TMP/tree/internal" "$TMP/tree/scripts"
printf '%s\n' 'exec.Command("curl", url)' 'exec.Command("curl", "-f")' 'packages := []string{"curl", "jq"}' > "$TMP/tree/internal/a.go"
printf '%s\n' 'run(["curl", url])' 'run(["wget", *arguments])' 'packages = ["curl", "jq"]' > "$TMP/tree/scripts/a.py"
if (cd "$TMP/tree" && python3 "$ROOT/dev/lint-downloads.py") 2>"$TMP/err"; then fail 'the lint accepted direct downloads'; fi
[ "$(cut -d: -f1,2 "$TMP/err" | paste -sd' ')" = 'internal/a.go:1 internal/a.go:2 scripts/a.py:1 scripts/a.py:2' ] \
  || fail "the lint found other lines: $(cat "$TMP/err")"

printf 'PASS: bounded atomic HTTPS downloads\n'
