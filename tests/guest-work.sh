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
case "$*" in
  *--remove*) : >"$TEST_ROOT/cut-off" ;;
esac
# As in dpkg, a package that must be reinstalled keeps the rest unfinished.
[ -s "$TEST_ROOT/cut-off" ] || : >"$TEST_ROOT/unfinished"
SH
cat >"$TMP/bin/dpkg-query" <<'SH'
#!/usr/bin/env bash
# cut-off: package and, if it was configured before, that version
case "$*" in
  *Eflag*) echo 'ok sound 1'; sed 's/^/reinstreq /' "$TEST_ROOT/cut-off" 2>/dev/null ;;
  *Abbrev*) printf 'ii  sound\nrc  removed\n'; sed 's/^/iUR /; s/ [0-9]*$//' "$TEST_ROOT/cut-off" 2>/dev/null ;;
esac
SH
cat >"$TMP/bin/apt-get" <<'SH'
#!/usr/bin/env bash
printf 'apt-get %s\n' "$*" >>"$TEST_ROOT/packages"
case "$*" in
  *' update') : >"$TEST_ROOT/no-lists" ;;
  *--reinstall*) [ -s "$TEST_ROOT/no-lists" ] || [ -s "$TEST_ROOT/no-archive" ] || : >"$TEST_ROOT/cut-off" ;;
esac
[ -s "$TEST_ROOT/cut-off" ] || : >"$TEST_ROOT/unfinished"
SH
chmod +x "$TMP"/bin/*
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

# A package whose unpacking was cut off is reinstalled, and no other one. If apt has no
# archive, it reads its lists again; then only a package that never worked is removed.
cut_off() { # NAME PACKAGE_AND_VERSION FILE EXPECTED_CALLS EXPECTED_MESSAGE
  : >"$TMP/no-lists"; : >"$TMP/no-archive"; : >"$TMP/packages"
  echo "$2" >"$TMP/cut-off"
  echo 'must be reinstalled' >"$TMP/unfinished"
  [ -z "$3" ] || echo yes >"$TMP/$3"
  output="$("${guard[@]}" echo ran 2>&1)" || fail "$1: status $?"
  calls="$(sed -n 's/^dpkg .*--remove /remove /p; s/^apt-get .* update$/update/p; s/^apt-get .*--reinstall /reinstall /p' "$TMP/packages" | tr '\n' ' ')"
  [ "$calls" = "$4" ] || fail "$1: calls '$calls'"
  [ "$output" = "finishing an interrupted package installation in the yard
${5}ran" ] || fail "$1: output '$output'"
}
cut_off 'an archive' 'cut' '' 'reinstall cut ' ''
cut_off 'no package lists' 'cut' no-lists 'reinstall cut update reinstall cut ' ''
cut_off 'a new package without an archive' 'cut' no-archive 'reinstall cut update reinstall cut remove cut ' ''
cut_off 'an upgrade without an archive' 'cut 1' no-archive 'reinstall cut update reinstall cut reinstall cut ' \
  'the yard still has unfinished packages; run there as root: apt-get -f install --reinstall cut
'
: >"$TMP/cut-off"; : >"$TMP/unfinished"

# The work of an earlier command that is still stopping is waited for.
printf 'busy\nbusy\n' >"$TMP/busy"
"${guard[@]}" bash -c '[ ! -s "$TEST_ROOT/busy" ]' || fail 'did not wait for earlier work'

# These cases run on a clock of their own: a pause passes at once, and a probe that
# hangs takes its five seconds. Each line of no-bus is a failing probe and the yard's state.
clocked=(bash -c 'unset SECONDS; SECONDS=0 # no longer counts real time
sleep() { ((SECONDS += 1)); }
timeout() {
  [ ! -s "$TEST_ROOT/no-bus" ] || sed -n "1{s/ .*//;p}" "$TEST_ROOT/no-bus" >"$TEST_ROOT/state"
  if grep -qs "^[a-z]* hangs" <(head -n 1 "$TEST_ROOT/no-bus"); then
    ((SECONDS += 5)); sed -i 1d "$TEST_ROOT/no-bus"; return 124
  fi
  "${@:2}"
}
'"$(cat "$ROOT/scripts/lib/guest-work.sh")" subyard-guest-work)
lines() { local n; for ((n = 0; n < $1; n++)); do echo "$2"; done; }
waiting='waiting for the yard to finish starting'
warning='its work may go on in the yard'
# case: the expected status, message and use of a scope for the probes in no-bus
expect() {
  local name="$1" want="$2" message="$3" scoped="$4" status=0 output
  : >"$TMP/scope"
  : >"$TMP/ran"
  output="$(echo input | "${clocked[@]}" bash -c 'cat >"$TEST_ROOT/ran"; exit 7' 2>&1)" || status=$?
  [ "$status" = "$want" ] || fail "$name: status $status, $output"
  # shellcheck disable=SC2254 # the message may be a pattern
  case "$output" in $message) ;; *) fail "$name: message '$output'" ;; esac
  if [ "$want" = 7 ]; then [ "$(cat "$TMP/ran")" = input ]; else [ ! -s "$TMP/ran" ]; fi || fail "$name: work and refusal disagree"
  if [ "$scoped" = yes ]; then [ -s "$TMP/scope" ]; else [ ! -s "$TMP/scope" ]; fi || fail "$name: scope, expected $scoped"
}
lines 2 initializing >"$TMP/no-bus"
expect 'a normal start' 7 '' yes
{ lines 100 initializing; lines 100 starting; } >"$TMP/no-bus"
expect 'a slow start' 7 "$waiting" yes
{ lines 10 'starting hangs'; echo 'running hangs'; } >"$TMP/no-bus"
expect 'a bus that is still starting' 7 "$waiting" yes
: >"$TMP/no-bus"
echo starting >"$TMP/state"
expect 'a boot job that hangs beside a working bus' 7 '' yes
lines 300 'starting hangs' >"$TMP/no-bus"
expect 'an endless start' 75 "$waiting
the yard has not finished starting; run the command again" no
[ "$(wc -l <"$TMP/no-bus")" = 149 ] || fail "an endless start: $(wc -l <"$TMP/no-bus") probes left"
lines 9 stopping >"$TMP/no-bus"
expect 'a yard that goes down' 75 'the yard is shutting down; run the command again when it has started' no
lines 3 degraded >"$TMP/no-bus"
expect 'a bus that is being restarted' 7 '' yes
lines 99 'degraded hangs' >"$TMP/no-bus"
expect 'a bus that hangs' 7 "*$warning" no
[ "$(wc -l <"$TMP/no-bus")" = 97 ] || fail "a bus that hangs: $(wc -l <"$TMP/no-bus") probes left"

# A started yard without a bus still finishes its packages, which may be the repair.
lines 99 degraded >"$TMP/no-bus"
echo 'half-configured' >"$TMP/unfinished"
: >"$TMP/packages"
expect 'no bus' 7 "*$warning*" no
grep -q 'configure -a' "$TMP/packages" || fail 'no bus: packages were not finished'
: >"$TMP/no-bus"

# Earlier work that never ends is refused after half a minute.
lines 99 busy >"$TMP/busy"
expect 'endless earlier work' 75 'earlier work is still running*' no
[ "$(wc -l <"$TMP/busy")" = 68 ] || fail "endless earlier work: $(wc -l <"$TMP/busy") reads left"
: >"$TMP/busy"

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
