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

# The work of an earlier command that is still stopping is waited for.
printf 'busy\nbusy\n' >"$TMP/busy"
"${guard[@]}" bash -c '[ ! -s "$TEST_ROOT/busy" ]' || fail 'did not wait for earlier work'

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
