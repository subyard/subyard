#!/usr/bin/env bash
# Android share lane: an agent shares its explicit lease with `android-broker share`; a plain
# operator laptop (a separate VM account with only ssh, adb and scrcpy) runs the two printed
# commands verbatim through the owner's SSH and the owner's yard alias.
set -euo pipefail
fail() { printf 'android-share: %s\n' "$*" >&2; exit 1; }
[ "$#" -eq 4 ] || fail 'usage: script ROOT STATE PROJECT INSTANCE'
root="$1" state="$2" project="$3" instance="$4"
[ "$(cat "$state/.marker" 2>/dev/null)" = subyard-android-pool-runtime-v1 ] || fail 'state is not the Android fixture'
[ "${SUBYARD_E2E_VM:-}" = 1 ] && [ -r /run/subyard-e2e-lease.json ] || fail 'requires the allocated Android E2E VM'
here="$root/config/profiles/android/tests/e2e"
incus_binary=(/usr/bin/incus)
if [ -S /var/lib/incus/unix.socket ] && [ ! -w /var/lib/incus/unix.socket ]; then incus_binary=(sudo -n /usr/bin/incus); fi
yard_root() { "${incus_binary[@]}" --project "$project" exec "$instance" -- "$@"; }
yard_dev() {
  "${incus_binary[@]}" --project "$project" exec "$instance" --user 1000 --group 1000 --env HOME=/home/dev -- \
    env PATH=/srv/cache/android-sdk/.subyard/bin:/srv/cache/android-sdk/platform-tools:/usr/bin:/bin "$@"
}
laptop=subyard-share-laptop
as_laptop() { sudo -n -u "$laptop" -H "$@"; }
# The laptop account reads the tools and framebuffer here; /var/tmp is traversable by every account.
work="$(mktemp -d -p /var/tmp subyard-share.XXXXXX)"
chmod 0755 "$work"
lease=/home/dev/share-lease.json
display=:77
pids=()
cleanup() {
  local status=$?
  set +e
  for pid in "${pids[@]}"; do kill "$pid" 2>/dev/null; done
  # The laptop account exists only for this lane: stop its ssh, Xvfb and scrcpy together.
  sudo -n pkill -u "$laptop" 2>/dev/null
  yard_dev android-broker unshare --lease-file "$lease" >/dev/null 2>&1
  yard_dev android-broker release --lease-file "$lease" >/dev/null 2>&1
  [ -s "$work/result.json" ] && printf 'android-share result: %s\n' "$(cat "$work/result.json")"
  exit "$status"
}
trap cleanup EXIT

# --- owner route published by core setup.
route="$(yard_root sh -euc 'f=/etc/subyard/ssh.json; [ "$(stat -c %a:%u:%g "$f")" = 644:0:0 ]; cat "$f"')" \
  || fail 'core setup did not publish a root-owned 0644 /etc/subyard/ssh.json'
owner_user="$(printf '%s' "$route" | python3 -c 'import json,sys; r=json.load(sys.stdin); assert r["version"] == 1 and r["host"] and r["alias"]; print(r["user"])')" \
  || fail "owner SSH route is incomplete: $route"
[ "$owner_user" = "$(id -un)" ] || fail "owner SSH route user $owner_user is not the setup account $(id -un)"
# The owner hop runs `ssh ALIAS` as the setup account: its own ~/.ssh must resolve the yard alias.
owner_alias="$(printf '%s' "$route" | python3 -c 'import json,sys; print(json.load(sys.stdin)["alias"])')"
ssh -G "$owner_alias" | grep -x 'hostname 127.0.0.1' >/dev/null \
  || fail "the setup account's SSH config does not resolve the yard alias $owner_alias"

# --- preflight before any lease: the owner sshd must forward TCP and Unix sockets for the setup account.
forwarding="$(sudo -n /usr/sbin/sshd -T -C "user=$owner_user,host=localhost,addr=127.0.0.1")" || fail 'owner sshd -T failed'
for option in allowtcpforwarding allowstreamlocalforwarding; do
  grep -Ex "$option (yes|all|local)" <<<"$forwarding" >/dev/null \
    || fail "owner sshd does not allow $option for $owner_user: $(grep "^$option " <<<"$forwarding")"
done
owner_endpoint="$(printf '%s' "$route" | python3 -c 'import json,sys; r=json.load(sys.stdin); print(r["host"], r["port"])')"
read -r owner_host owner_port <<<"$owner_endpoint"
timeout 10 bash -c 'exec 3<>"/dev/tcp/$1/$2"' _ "$owner_host" "$owner_port" \
  || fail "owner sshd is not listening on the published $owner_host:$owner_port"

# --- laptop dependencies, with bounded retries, before the lease.
phase() {
  local name="$1" started=$SECONDS result=0
  shift
  printf 'E2E_PHASE phase=fixture/share-dependencies-%s state=start duration_seconds=0 exit_code=0\n' "$name"
  "$@" || result=$?
  printf 'E2E_PHASE phase=fixture/share-dependencies-%s state=end duration_seconds=%s exit_code=%s\n' \
    "$name" "$((SECONDS - started))" "$result"
  return "$result"
}
phase packages-update sudo -n env DEBIAN_FRONTEND=noninteractive timeout 300 apt-get -o Acquire::Retries=3 update -qq
phase packages-install sudo -n env DEBIAN_FRONTEND=noninteractive timeout 300 \
  apt-get -o Acquire::Retries=3 install -y -qq xvfb xdotool >/dev/null
tools="$work/scrcpy"
install -d -m 0755 "$tools"
phase scrcpy-download curl -fLsS --retry 3 --retry-all-errors --connect-timeout 15 --max-time 180 \
  https://github.com/Genymobile/scrcpy/releases/download/v4.1/scrcpy-linux-x86_64-v4.1.tar.gz -o "$tools/release.tar.gz"
printf '%s  %s\n' ad56ae8bfeedf41e824945c11dbf55fcb092b3e615b9b486f48a50e30d389635 "$tools/release.tar.gz" | sha256sum -c - >/dev/null
tar -xzf "$tools/release.tar.gz" --strip-components=1 -C "$tools"
[ -x "$tools/scrcpy" ] && [ -x "$tools/adb" ] || fail "portable scrcpy layout differs: $(ls "$tools")"

# --- plain laptop: its own account and key, authorized only for the owner login.
id "$laptop" >/dev/null 2>&1 || sudo -n useradd -m -s /bin/bash "$laptop"
as_laptop sh -euc 'install -d -m 0700 ~/.ssh; [ -f ~/.ssh/id_ed25519 ] || ssh-keygen -q -t ed25519 -N "" -f ~/.ssh/id_ed25519
printf "Host *\n  BatchMode yes\n  StrictHostKeyChecking accept-new\n  LogLevel DEBUG1\n" > ~/.ssh/config'
install -d -m 0700 "$HOME/.ssh"
# Debug output of the owner hop reaches the laptop terminal; it is printed only when the chain fails.
printf 'Host *\n  LogLevel DEBUG1\n' >> "$HOME/.ssh/config"
as_laptop sh -c 'cat ~/.ssh/id_ed25519.pub' >> "$HOME/.ssh/authorized_keys"
chmod 0600 "$HOME/.ssh/authorized_keys"
install -m 0644 "$here/android-share-viewer.py" "$work/viewer.py"

# --- agent: explicit lease, renewed while working, then shared.
started=$SECONDS
# Incus's launcher can be outside the guest PID namespace; keep a visible requester.
yard_dev python3 -c 'import subprocess,sys; sys.exit(subprocess.call(sys.argv[1:]))' \
  android-broker acquire --device phone --api 36 --purpose android-share --lease-file "$lease" > "$work/acquire.json"
printf 'android-share: lease acquired in %ss\n' "$((SECONDS - started))"
(while sleep 240; do yard_dev android-broker renew --lease-file "$lease" >/dev/null 2>&1 || true; done) &
pids+=("$!")
oom_before="$(yard_root sh -c 'cat /sys/fs/cgroup/system.slice/subyard-android-slot-*[0-9].service/memory.events' | awk '$1 == "oom_kill" {s += $2} END {print s + 0}')"
yard_dev android-broker share --control --lease-file "$lease" > "$work/share.txt"
yard_dev android-broker share --control --lease-file "$lease" | cmp -s - "$work/share.txt" || fail 'repeated share printed other commands'
cat "$work/share.txt"
tunnel="$(sed -n '/^1\./{n;s/^ *//;p}' "$work/share.txt")"
viewer="$(sed -n '/^2\./{n;s/^ *//;p}' "$work/share.txt")"
[[ "$tunnel" == ssh\ * && "$viewer" == ANDROID_ADB_SERVER_PORT=*\ scrcpy\ * ]] || fail 'share did not print both commands'
adb_port="${viewer%% *}"; adb_port="${adb_port#*=}"

# --- laptop terminal 1, kept open with a terminal as an operator would.
as_laptop setsid -w script -qfec "$tunnel" /dev/null > "$work/tunnel.log" 2>&1 < /dev/null &
# The background job is root's sudo; follow the laptop account's own ssh.
laptop_running() { pgrep -u "$laptop" -x ssh >/dev/null; }
for _ in $(seq 100); do ss -H -ltn "sport = :$adb_port" | grep >/dev/null . && break; sleep 0.2; done
ss -H -ltn "sport = :$adb_port" | grep >/dev/null . || { tr -d "\r" < "$work/tunnel.log" >&2; fail 'laptop SSH command did not forward'; }
# One host:version probe per link, printed when the chain does not answer.
cat > "$work/probe.py" <<'PY'
import socket, sys
try:
    family, address = ((socket.AF_INET, ('127.0.0.1', int(sys.argv[1]))) if sys.argv[1].isdigit()
                       else (socket.AF_UNIX, sys.argv[1]))
    with socket.socket(family) as stream:
        stream.settimeout(15)
        stream.connect(address)
        stream.sendall(b'000chost:version')
        print(f'probe {sys.argv[1]}: {stream.recv(12)!r}')
except Exception as exc:
    print(f'probe {sys.argv[1]}: {exc!r}')
PY
chain_diagnostics() {
  (
    set +e
    printf 'android-share diagnostics: laptop command running=%s\n' "$(laptop_running && echo yes || echo no)"
    printf -- '--- laptop command output\n'; tr -d '\r' < "$work/tunnel.log"
    printf -- '--- owner sockets\n'; ls -la "$HOME/.cache/subyard-emu" "$HOME"/.cache/subyard-emu/* 2>&1
    printf -- '--- owner processes\n'; ps -eo pid,ppid,user,etimes,args | grep -E '[s]sh |[s]h -c umask|[_]share' || true
    for socket_path in "$HOME"/.cache/subyard-emu/*/adb.sock; do [ -S "$socket_path" ] && python3 "$work/probe.py" "$socket_path"; done
    printf -- '--- yard share\n'
    yard_dev sh -c 'ls -la "$1"; cat "$1/record.json"; echo' _ "$lease.share" 2>&1
    yard_root ps -eo pid,ppid,user,etimes,args | grep -E '[s]shd|[_]share' || true
    yard_dev python3 - "$lease.share/adb.sock" < "$work/probe.py" 2>&1
    python3 "$work/probe.py" "$adb_port"
    printf -- '--- owner sshd journal\n'; sudo -n journalctl --no-pager -q -t sshd -t sshd-session --since=-10min | tail -60
    printf -- '--- yard sshd journal\n'; yard_root journalctl --no-pager -q -t sshd -t sshd-session --since=-10min | tail -60
  ) >&2
}
# A different laptop adb would stop the agent's server; the share relay refuses that request.
# The laptop port listens before the owner hop has bound its sockets: wait for the whole chain first.
python3 - "$adb_port" <<'PY' || { chain_diagnostics; fail 'shared ADB relay did not refuse host:kill'; }
import socket, sys, time
port = int(sys.argv[1])
started = time.monotonic()
while True:
    try:
        with socket.create_connection(('127.0.0.1', port), timeout=10) as stream:
            stream.sendall(b'000chost:version')
            reply = stream.recv(4)
        if reply == b'OKAY':
            break
        outcome = f'reply {reply!r}'
    except OSError as exc:
        outcome = repr(exc)
    print(f'android-share: chain attempt at {time.monotonic() - started:.1f}s: {outcome}', file=sys.stderr)
    if time.monotonic() > started + 60:
        sys.exit('the shared ADB relay did not answer through the laptop command')
    time.sleep(0.5)
with socket.create_connection(('127.0.0.1', port), timeout=30) as stream:
    stream.sendall(b'0009host:kill')
    sys.exit(0 if stream.recv(4) == b'FAIL' else 1)
PY
as_laptop env ANDROID_ADB_SERVER_PORT="$adb_port" timeout 60 "$tools/adb" wait-for-device shell \
  'while [ "$(getprop sys.boot_completed)" != 1 ]; do sleep 1; done; cat /proc/loadavg' \
  || fail 'laptop adb did not reach the shared device after host:kill'
# First boot keeps optimizing packages; wait for a quieter guest before measuring.
for _ in $(seq 42); do
  load="$(as_laptop env ANDROID_ADB_SERVER_PORT="$adb_port" timeout 20 "$tools/adb" shell cat /proc/loadavg | cut -d' ' -f1)" || load=9
  case "$load" in [0-1].*|2.[0-4]*) break ;; esac
  sleep 10
done
printf 'android-share: guest_load1=%s\n' "$load"

# --- laptop terminal 2 on a headless display.
sudo -n install -d -m 0755 -o "$laptop" "$work/fb"
as_laptop Xvfb "$display" -screen 0 1600x1200x24 -fbdir "$work/fb" -nolisten tcp > /dev/null 2>&1 &
for _ in $(seq 50); do [ -s "$work/fb/Xvfb_screen0" ] && break; sleep 0.1; done
[ -s "$work/fb/Xvfb_screen0" ] || fail 'Xvfb framebuffer missing'
viewer_status=0
as_laptop env DISPLAY="$display" timeout --kill-after=10 1500 python3 "$work/viewer.py" \
  --adb "$tools/adb" --scrcpy "$tools/scrcpy" --fb "$work/fb/Xvfb_screen0" --log "$work/fb/viewer.log" "$viewer" \
  > "$work/result.json" || viewer_status=$?
# The laptop account owns its log; the runner's stderr is not reopenable by it.
tr -d '\r' < "$work/fb/viewer.log" >&2 2>/dev/null || true
# A failed viewer leaves the device's UI dump and screenshot; keep them with the E2E evidence.
for evidence in share-ui.xml share-screen.png; do
  [ -s "$work/fb/$evidence" ] || continue
  install -d -m 0700 "$HOME/.subyard/e2e/android-share"
  install -m 0600 "$work/fb/$evidence" "$HOME/.subyard/e2e/android-share/$evidence"
done
oom_after="$(yard_root sh -c 'cat /sys/fs/cgroup/system.slice/subyard-android-slot-*[0-9].service/memory.events' | awk '$1 == "oom_kill" {s += $2} END {print s + 0}')"
[ "$oom_after" = "$oom_before" ] || fail "emulator slot OOM kills during sharing: $((oom_after - oom_before))"
[ "$viewer_status" = 0 ] || fail 'shared viewer showed no frame or fewer than 4 of 8 clicks reached the device'

# --- unshare ends the laptop command; the agent's lease keeps working.
yard_dev android-broker unshare --lease-file "$lease" >/dev/null
for _ in $(seq 60); do laptop_running || break; sleep 0.5; done
! laptop_running || fail 'the laptop SSH command outlived the share'
! ss -H -ltn "sport = :$adb_port" | grep >/dev/null . || fail 'the laptop still forwards after unshare'
[ -z "$(ls -A "$HOME/.cache/subyard-emu" 2>/dev/null)" ] || fail 'the owner kept share sockets after unshare'
yard_dev test ! -e "$lease.share" || fail 'the yard kept the share directory after unshare'
# The agent's lease environment as env arguments: the yard account cannot reopen root's stdin.
mapfile -t agent_environment < <(
  python3 -c 'import json,sys; [print(f"{k}={v}") for k, v in json.load(open(sys.argv[1]))["environment"].items()]' "$work/acquire.json")
yard_dev env "${agent_environment[@]}" sh -euc '[ "$(adb -s "$ANDROID_SERIAL" get-state)" = device ]' \
  || fail 'the agent lost its device after unshare'
printf 'android_share=PASS\n'
