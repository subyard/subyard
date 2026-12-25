#!/usr/bin/env bash
# scripts/lib/guest-work.sh with a fake service manager: a process group stands for the scope.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/subyard-guest-work.XXXXXX")"
trap 'rm -rf -- "$TMP"' EXIT
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
mkdir "$TMP/bin"
export TEST_ROOT="$TMP"

cat >"$TMP/bin/systemd-run" <<'SH'
#!/usr/bin/env bash
[ ! -s "$TEST_ROOT/no-bus" ] || { sed -i 1d "$TEST_ROOT/no-bus"; exit 1; }
[ "${*: -1}" != true ] || exit 0
while [ "$1" != -- ]; do shift; done
shift
exec python3 -c '
import os, sys
os.setpgid(0, 0)
with open(os.environ["TEST_ROOT"] + "/scope", "w") as scope:
    scope.write(str(os.getpid()))
os.execvp(sys.argv[1], sys.argv[1:])' "$@"
SH
cat >"$TMP/bin/systemctl" <<'SH'
#!/usr/bin/env bash
scope="$(cat "$TEST_ROOT/scope" 2>/dev/null)" || scope=
case "$1" in
  show) [ ! -s "$TEST_ROOT/busy" ] || { echo deactivating; sed -i 1d "$TEST_ROOT/busy"; } ;;
  is-system-running) cat "$TEST_ROOT/state" ;;
  stop) [ -z "$scope" ] || kill -KILL -- "-$scope" 2>/dev/null ;;
esac
exit 0
SH
cat >"$TMP/bin/dpkg" <<'SH'
#!/usr/bin/env bash
if [ "$1" = --audit ]; then cat "$TEST_ROOT/unfinished" 2>/dev/null; exit 0; fi
printf 'dpkg %s\n' "$*" >>"$TEST_ROOT/packages"
: >"$TEST_ROOT/unfinished"
SH
cat >"$TMP/bin/apt-get" <<'SH'
#!/usr/bin/env bash
printf 'apt-get %s\n' "$*" >>"$TEST_ROOT/packages"
SH
# Only the guard's own wait passes at once.
printf '#!/bin/sh\n[ "$1" = 0.5 ] || exec /bin/sleep "$@"\n' >"$TMP/bin/sleep"
chmod +x "$TMP"/bin/*
echo initializing >"$TMP/state"
export PATH="$TMP/bin:$PATH"
guard=(bash -c "$(cat "$ROOT/scripts/lib/guest-work.sh")" subyard-guest-work)

ended() { local stat; stat="$(cat "/proc/$1/stat" 2>/dev/null)" || return 0; case "${stat##*) }" in Z*|X*) ;; *) return 1 ;; esac; }
eventually() { local n; for ((n = 0; n < 200; n++)); do "$@" && return 0; sleep 0.05; done; return 1; }

# Input, output and status belong to the command.
status=0
output="$(printf 'cat; exit 7\nfrom stdin\n' | "${guard[@]}" bash -s)" || status=$?
[ "$status" = 7 ] && [ "$output" = 'from stdin' ] || fail "status $status, output '$output'"
[ ! -e "$TMP/packages" ] || fail 'finished packages were repaired'

# Unfinished packages are finished before the command runs, without its input.
echo 'half-configured' >"$TMP/unfinished"
output="$(echo input | "${guard[@]}" bash -c 'cat; cat "$TEST_ROOT/packages"' 2>/dev/null)"
case "$output" in input*'--configure -a'*'-f install'*) ;; *) fail "repair before work: $output" ;; esac

# The work of an earlier command that is still stopping is waited for.
printf 'busy\nbusy\n' >"$TMP/busy"
"${guard[@]}" bash -c '[ ! -s "$TEST_ROOT/busy" ]' || fail 'did not wait for earlier work'

# The system bus of a starting yard is waited for, and briefly one that is being restarted.
lines() { local n; for ((n = 0; n < $1; n++)); do echo x; done; }
for late in degraded:5 initializing:20; do
  echo "${late%:*}" >"$TMP/state"
  lines "${late#*:}" >"$TMP/no-bus"
  : >"$TMP/scope"
  output="$("${guard[@]}" cat "$TMP/scope" 2>&1)" || fail "$late: a late bus was refused"
  [ -n "$output" ] && [ "$output" = "$(cat "$TMP/scope")" ] || fail "$late: no scope: $output"
done

# A start that never ends is refused as such, and the work does not start.
lines 200 >"$TMP/no-bus"
status=0
output="$("${guard[@]}" echo ran 2>&1)" || status=$?
[ "$status" = 75 ] && [ "$output" = 'the yard has not finished starting; run the command again' ] || fail "unfinished start: $status, $output"

# A started yard without a bus still does the work, even its own repair, and says what is lost.
echo degraded >"$TMP/state"
echo 'half-configured' >"$TMP/unfinished"
: >"$TMP/packages"
status=0
output="$(echo input | "${guard[@]}" bash -c 'cat; exit 7' 2>&1)" || status=$?
[ "$status" = 7 ] && grep -q 'configure -a' "$TMP/packages" || fail "no bus: $status, $output"
case "$output" in *'its work may go on in the yard'*input) ;; *) fail "no bus: $output" ;; esac
: >"$TMP/no-bus"

# A signal and a kill of the one process Incus knows both end all of the work.
for signal in TERM KILL; do
  : >"$TMP/work"
  "${guard[@]}" bash -c '(trap "" HUP INT TERM; echo $BASHPID >"$TEST_ROOT/work"; while :; do sleep 0.1; done) & wait' &
  guest=$!
  eventually test -s "$TMP/work" || fail 'work did not start'
  kill "-$signal" "$guest"
  status=0
  wait "$guest" 2>/dev/null || status=$?
  if [ "$signal" = TERM ]; then
    [ "$status" = 143 ] || fail "TERM status $status"
    ended "$(cat "$TMP/work")" || fail 'returned while its work was running'
  fi
  eventually ended "$(cat "$TMP/work")" || fail "work survived $signal"
done
printf 'ok: stopping guest work leaves nothing running\n'
