#!/usr/bin/env bash
# Android web share lane: yard init publishes the yard's browser viewer route through the owner's
# Tailscale HTTPS (a recording stand-in for the tailscale CLI here), an agent shares its explicit
# lease with `android-broker share --control`, and a headless Chromium-based browser in this
# leased VM, the owner, opens the printed link on the route's owner loopback origin. tailscaled's
# own HTTPS proxy is not exercised.
set -euo pipefail
fail() { printf 'android-share-web: %s\n' "$*" >&2; exit 1; }
[ "$#" -eq 4 ] || fail 'usage: YARD_BIN=PATH YARD_NAME=NAME script ROOT STATE PROJECT INSTANCE'
root="$1" state="$2" project="$3" instance="$4"
[ "$(cat "$state/.marker" 2>/dev/null)" = subyard-android-pool-runtime-v1 ] || fail 'state is not the Android fixture'
[ "${SUBYARD_E2E_VM:-}" = 1 ] && [ -r /run/subyard-e2e-lease.json ] || fail 'requires the allocated Android E2E VM'
here="$root/config/profiles/android/tests/e2e"
# shellcheck source=config/profiles/android/tests/e2e/android-candidate.sh
. "$here/android-candidate.sh"
yard() { android_candidate_command "$YARD_BIN" -Y "$YARD_NAME" "$@"; }
incus_binary=(/usr/bin/incus)
if [ -S /var/lib/incus/unix.socket ] && [ ! -w /var/lib/incus/unix.socket ]; then incus_binary=(sudo -n /usr/bin/incus); fi
yard_root() { "${incus_binary[@]}" --project "$project" exec "$instance" -- "$@"; }
yard_dev() {
  "${incus_binary[@]}" --project "$project" exec "$instance" --user 1000 --group 1000 --env HOME=/home/dev -- \
    env PATH=/srv/cache/android-sdk/.subyard/bin:/srv/cache/android-sdk/platform-tools:/usr/bin:/bin "$@"
}
work="$(mktemp -d -p /var/tmp subyard-share-web.XXXXXX)"
kind="${ANDROID_SHARE_YARD_KIND:-container}"
# The owner side of the route: a loopback proxy device, or for a VM yard the yard's owner socket
# unit that runs ssh -W through the yard SSH alias per connection.
route_listener() {
  if [ "$kind" = vm ]; then
    sudo -n systemctl is-active --quiet "subyard-emu-web-$YARD_NAME.socket"
  else
    "${incus_binary[@]}" --project "$project" config device get "$instance" subyard-emu-web listen 2>/dev/null |
      grep -Fx "tcp:127.0.0.1:$port" >/dev/null
  fi
}
lease=/home/dev/share-web-lease.json
domain=owner.lane-tailnet.ts.net
pids=()
cleanup() {
  local status=$?
  set +e
  for pid in "${pids[@]}"; do kill "$pid" 2>/dev/null; done
  yard_dev android-broker unshare --lease-file "$lease" >/dev/null 2>&1
  yard_dev android-broker release --lease-file "$lease" >/dev/null 2>&1
  [ -s "$work/result.json" ] && printf 'android-share-web result: %s\n' "$(cat "$work/result.json")"
  exit "$status"
}
trap cleanup EXIT
phase() {
  local name="$1" started=$SECONDS result=0
  shift
  printf 'E2E_PHASE phase=fixture/share-web-%s state=start duration_seconds=0 exit_code=0\n' "$name"
  "$@" || result=$?
  printf 'E2E_PHASE phase=fixture/share-web-%s state=end duration_seconds=%s exit_code=%s\n' \
    "$name" "$((SECONDS - started))" "$result"
  return "$result"
}

# --- without Tailscale the route is unavailable and share says why.
command -v tailscale >/dev/null && fail 'the lane expects an owner without the tailscale CLI'
phase init-offline yard init --yes
yard_root cat /etc/subyard/emu-web.json | grep -F 'no Tailscale' >/dev/null \
  || fail "init did not record the unavailable route: $(yard_root cat /etc/subyard/emu-web.json 2>&1)"

# --- a recording stand-in for the owner's tailscale CLI, then init publishes the route.
sudo -n install -m 0755 /dev/stdin /usr/local/bin/tailscale <<EOF
#!/usr/bin/env python3
import json, os, sys
state = '/var/lib/subyard-lane-tailscale.json'
config = json.load(open(state)) if os.path.exists(state) else {}
args = sys.argv[1:]
if os.getuid() == 0:  # Only root may record; status reads run as the operator.
    with open('/var/lib/subyard-lane-tailscale.log', 'a') as log:
        log.write(json.dumps(dict(uid=0, args=args)) + '\n')
if args == ['status', '--json']:
    backend = 'NeedsLogin' if os.path.exists('/var/lib/subyard-lane-tailscale.logged-out') else 'Running'
    print(json.dumps(dict(BackendState=backend, Self=dict(DNSName='$domain.'), CertDomains=['$domain'])))
elif args == ['serve', 'status', '--json']:
    print(json.dumps(config))
elif args[:1] == ['serve'] and os.getuid() == 0:
    port = next(a.split('=', 1)[1] for a in args if a.startswith('--https='))
    web = config.setdefault('Web', {})
    if args[-1] == 'off':
        web.pop('$domain:' + port, None)
    else:
        web['$domain:' + port] = dict(Handlers={'/': dict(Proxy=args[-1])})
    json.dump(config, open(state, 'w'))
else:
    sys.exit('unsupported tailscale call: ' + ' '.join(args))
EOF
phase init yard init --yes
route="$(yard_root sh -euc 'f=/etc/subyard/emu-web.json; [ "$(stat -c %a:%u:%g "$f")" = 644:0:0 ]; cat "$f"')" \
  || fail 'init did not publish a root-owned 0644 /etc/subyard/emu-web.json'
port="$(printf '%s' "$route" | python3 -c "import json,sys; u=json.load(sys.stdin)['url']; assert u.startswith('https://$domain:'), u; print(u.rsplit(':', 1)[1].rstrip('/'))")" \
  || fail "unexpected route $route"
grep -F "\"--https=$port\"" /var/lib/subyard-lane-tailscale.log | grep -F '"uid": 0' >/dev/null \
  || fail 'tailscale serve was not configured as root'
route_listener || fail "the owner loopback viewer route of the $kind yard is missing"
yard init --yes > "$work/reinit.log" 2>&1 || { cat "$work/reinit.log" >&2; fail 'repeated init failed'; }
[ "$(grep -c '"serve", "--bg"' /var/lib/subyard-lane-tailscale.log)" = 1 ] || fail 'repeated init reconfigured tailscale serve'

# --- browser dependencies. The viewer runs here, in the leased VM. Debian ships a native chromium
# package. Ubuntu's chromium is a snap that refuses this lane's user ("cannot run snap
# applications"), so Ubuntu installs Google Chrome from Google's signed apt repository.
apt_install() {
  sudo -n env DEBIAN_FRONTEND=noninteractive timeout 600 \
    apt-get -o Acquire::Retries=3 install -y -qq "$@" >/dev/null
}
# Primary key of "Google Inc. (Linux Packages Signing Authority)"; the repository signs with its subkeys.
google_signing_key=EB4C1BFD4F042F6DDDCCEC917721F63BD38B4796
install_google_chrome() {
  local key="$work/google-signing-key.asc" keyring="$work/google-chrome.gpg" primary
  [ "$(dpkg --print-architecture)" = amd64 ] \
    || fail "Google Chrome has no Linux package for $(dpkg --print-architecture)"
  apt_install ca-certificates curl gnupg || fail 'could not install the Google key verification tools'
  curl -fsSL --proto '=https' --retry 3 https://dl.google.com/linux/linux_signing_key.pub -o "$key" \
    || fail 'could not download the Google Linux package signing key'
  mkdir -m 0700 "$work/gnupg"
  primary="$(GNUPGHOME="$work/gnupg" gpg --batch --show-keys --with-colons "$key" \
    | awk -F: '$1 == "pub" {pub++; want = 1; next} want && $1 == "fpr" {print $10; want = 0} END {if (pub != 1) exit 1}')" \
    || fail 'the downloaded Google signing key is not exactly one OpenPGP key'
  [ "$primary" = "$google_signing_key" ] \
    || fail "the downloaded Google signing key is ${primary:-unreadable}, expected $google_signing_key"
  GNUPGHOME="$work/gnupg" gpg --batch --dearmor < "$key" > "$keyring" \
    || fail 'could not convert the Google signing key'
  sudo -n install -D -m 0644 "$keyring" /etc/apt/keyrings/subyard-lane-google-chrome.gpg
  printf 'deb [arch=amd64 signed-by=/etc/apt/keyrings/subyard-lane-google-chrome.gpg] https://dl.google.com/linux/chrome/deb/ stable main\n' \
    | sudo -n tee /etc/apt/sources.list.d/subyard-lane-google-chrome.list >/dev/null
  sudo -n env DEBIAN_FRONTEND=noninteractive timeout 300 apt-get -o Acquire::Retries=3 update -qq \
    || fail 'could not read the signed Google Chrome repository'
  apt_install google-chrome-stable || fail 'could not install google-chrome-stable'
}
phase packages-update sudo -n env DEBIAN_FRONTEND=noninteractive timeout 300 apt-get -o Acquire::Retries=3 update -qq
phase packages-install apt_install python3-websocket
# shellcheck source=/dev/null
distribution="$(. /etc/os-release && printf '%s' "$ID")"
case "$distribution" in
  ubuntu) command -v google-chrome >/dev/null || phase google-chrome install_google_chrome
    chromium="$(command -v google-chrome)" ;;
  debian) command -v chromium >/dev/null || phase chromium apt_install chromium
    chromium="$(command -v chromium)" ;;
  *) fail "no supported headless browser source for $distribution" ;;
esac
case "$(readlink -f "$chromium")" in /snap/*) fail "$chromium is a snap, which this lane's user cannot run" ;; esac

# --- agent: explicit lease, renewed while working, then shared in a browser.
started=$SECONDS
# The broker client ends without a parent process in the yard, and `incus exec` gives it none.
yard_request() { yard_dev python3 -c 'import subprocess,sys; sys.exit(subprocess.call(sys.argv[1:]))' android-broker "$@"; }
yard_request acquire --device phone --api 36 --purpose android-share-web --lease-file "$lease" > "$work/acquire.json"
printf 'android-share-web: lease acquired in %ss\n' "$((SECONDS - started))"
(while sleep 240; do yard_dev android-broker renew --lease-file "$lease" >/dev/null 2>&1 || true; done) &
pids+=("$!")
oom_before="$(yard_root sh -c 'cat /sys/fs/cgroup/system.slice/subyard-android-slot-*[0-9].service/memory.events' | awk '$1 == "oom_kill" {s += $2} END {print s + 0}')"
yard_dev android-broker share --control --lease-file "$lease" > "$work/share.txt"
yard_dev android-broker share --control --lease-file "$lease" | cmp -s - "$work/share.txt" || fail 'repeated share printed another link'
link="$(grep -o "https://$domain:$port/#[A-Za-z0-9_-]*" "$work/share.txt")" || { cat "$work/share.txt" >&2; fail 'share did not print the link'; }
sed "s/#.*/#<secret>/" "$work/share.txt"
# The operator's browser reaches the route through tailscaled; the lane uses its owner loopback origin.
local_link="http://127.0.0.1:$port/#${link#*#}"
mapfile -t agent_environment < <(
  python3 -c 'import json,sys; [print(f"{k}={v}") for k, v in json.load(open(sys.argv[1]))["environment"].items()]' "$work/acquire.json")
cat > "$work/adb" <<EOF
#!/usr/bin/env bash
exec ${incus_binary[*]} --project $project exec $instance --user 1000 --group 1000 --env HOME=/home/dev -- \
  env PATH=/srv/cache/android-sdk/platform-tools:/usr/bin:/bin ${agent_environment[*]} adb "\$@"
EOF
chmod 0755 "$work/adb"
"$work/adb" wait-for-device shell 'while [ "$(getprop sys.boot_completed)" != 1 ]; do sleep 1; done' \
  || fail 'the shared device did not boot'
for _ in $(seq 42); do
  load="$("$work/adb" shell cat /proc/loadavg | cut -d' ' -f1)" || load=9
  case "$load" in [0-1].*|2.[0-4]*) break ;; esac
  sleep 10
done
printf 'android-share-web: guest_load1=%s\n' "$load"

viewer_input=()
[ "$kind" != vm ] || viewer_input=(--slow-input)
viewer_status=0
timeout --kill-after=10 1500 python3 "$here/android-share-web-viewer.py" --chromium "$chromium" --adb "$work/adb" \
  "${viewer_input[@]}" "$local_link" > "$work/result.json" || viewer_status=$?
oom_after="$(yard_root sh -c 'cat /sys/fs/cgroup/system.slice/subyard-android-slot-*[0-9].service/memory.events' | awk '$1 == "oom_kill" {s += $2} END {print s + 0}')"
[ "$oom_after" = "$oom_before" ] || fail "emulator slot OOM kills during sharing: $((oom_after - oom_before))"
[ "$viewer_status" = 0 ] || fail 'the browser showed no frame or input did not reach the device'

# --- unshare ends the link; the agent's lease keeps working.
yard_dev android-broker unshare --lease-file "$lease" >/dev/null
for _ in $(seq 40); do curl -fsS -o /dev/null "http://127.0.0.1:$port/" 2>/dev/null || break; sleep 0.25; done
! curl -fsS -o /dev/null "http://127.0.0.1:$port/" 2>/dev/null || fail 'the viewer still answers after unshare'
yard_dev test ! -e "$lease.share" || fail 'the yard kept the share directory after unshare'
yard_dev env "${agent_environment[@]}" sh -euc '[ "$(adb -s "$ANDROID_SERIAL" get-state)" = device ]' \
  || fail 'the agent lost its device after unshare'

# --- a pool resize while the lease is held: provisioning waits, nothing new starts, the lease keeps
# working, and a waiting request gets a slot of the resized pool. The slow VM yard adds no coverage.
pool_status() { android_candidate_command timeout 60 "$YARD_BIN" -Y "$YARD_NAME" emu status | jq -e "$@" >/dev/null; }
resize_while_leased() {
  local provision client status=0
  yard config set EMULATOR_POOL_SIZE 3 --scope yard --local --yes
  yard provision --yes > "$work/provision.log" 2>&1 &
  provision=$!
  pids+=("$provision")
  for _ in $(seq 300); do
    grep -F 'android provision: waiting for 001(held)' "$work/provision.log" >/dev/null && break
    kill -0 "$provision" 2>/dev/null || break
    sleep 1
  done
  grep -F 'android provision: waiting for 001(held)' "$work/provision.log" >/dev/null \
    || { cat "$work/provision.log" >&2; fail 'provisioning did not report the lease it waits for'; }
  pool_status '.maintenance and (.slots | length == 2)' || fail 'the pool does not report maintenance'
  yard_request run --purpose android-resize-refused -- true 2> "$work/refused.log" || status=$?
  [ "$status" = 3 ] && grep -F 'yard provision' "$work/refused.log" >/dev/null \
    || { cat "$work/refused.log" >&2; fail "a request during maintenance exited $status, expected busy"; }
  yard_request run --wait 1800 --purpose android-resize-waiting -- \
    sh -euc '[ "$(adb -s "$ANDROID_SERIAL" get-state)" = device ]' > "$work/waiting.log" 2>&1 &
  client=$!
  pids+=("$client")
  sleep 15
  kill -0 "$client" 2>/dev/null || { cat "$work/waiting.log" >&2; fail 'the waiting request ended during maintenance'; }
  kill -0 "$provision" 2>/dev/null || fail 'provisioning ended while the lease was held'
  yard_dev android-broker renew --lease-file "$lease" >/dev/null || fail 'the lease was not renewed during maintenance'
  yard_dev env "${agent_environment[@]}" sh -euc '[ "$(adb -s "$ANDROID_SERIAL" get-state)" = device ]' \
    || fail 'the lease lost its device during maintenance'
  yard_dev android-broker release --lease-file "$lease" >/dev/null
  wait "$provision" || { cat "$work/provision.log" >&2; fail 'provisioning failed after the lease ended'; }
  pool_status '(.maintenance | not) and (.slots | length == 3)' || fail 'the pool was not resized or stayed closed'
  wait "$client" || { cat "$work/waiting.log" >&2; fail 'the waiting request got no working device after provisioning'; }
  printf 'android resize_while_leased=PASS\n'
}
[ "$kind" = vm ] || phase resize-while-leased resize_while_leased

# --- a logged-out Tailscale: init withdraws the serve entry and the device.
sudo -n touch /var/lib/subyard-lane-tailscale.logged-out
phase reinit-offline yard init --yes
python3 -c 'import json, sys; sys.exit(1 if json.load(open(sys.argv[1])).get("Web") else 0)' \
  /var/lib/subyard-lane-tailscale.json || fail 'init kept the serve entry of an unavailable route'
yard_root grep -F 'not running or not logged in' /etc/subyard/emu-web.json >/dev/null || fail 'init kept a stale route'
! route_listener || fail 'init kept the owner viewer route of an unavailable link'

# --- publish again: the lane's teardown then confirms the instance with the route's device and
# must withdraw the owner serve entry without changing the confirmed instance.
sudo -n rm -f /var/lib/subyard-lane-tailscale.logged-out
phase republish yard init --yes
route_listener || fail 'init did not publish the route again'
printf 'android_share_web=PASS\n'
