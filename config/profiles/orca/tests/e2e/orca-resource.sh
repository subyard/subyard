#!/usr/bin/env bash
# Real-host acceptance for the minimal Orca resource. Disposable E2E VM only.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../../.." && pwd)"
# shellcheck source=dev/e2e/lib-incus-file.sh
. "$ROOT/dev/e2e/lib-incus-file.sh"
RUNTIME_ROOT="$ROOT"
if [ -e "$ROOT/.subyard-acceptance/candidate.json" ]; then
  # shellcheck source=tests/helpers/release-candidate.sh
  . "$ROOT/tests/helpers/release-candidate.sh"
  YARD_ENGINE_PATH="$(release_candidate_prepare "$ROOT")"
  RUNTIME_ROOT="$(dirname "$(dirname "$YARD_ENGINE_PATH")")"
else
  YARD_ENGINE_PATH="$ROOT/.build/yard"
  bash "$ROOT/dev/build-engine.sh" >/dev/null
fi
export YARD_ENGINE_PATH
# shellcheck source=config/profiles/orca/release.env
. "$RUNTIME_ROOT/config/profiles/orca/release.env"
# shellcheck source=tests/helpers/test-context.sh
. "$ROOT/tests/helpers/test-context.sh"

[ "${SUBYARD_E2E_ORCA_RESOURCE:-}" = 1 ] || {
  printf 'orca-resource: set SUBYARD_E2E_ORCA_RESOURCE=1 inside a disposable test host\n' >&2
  exit 2
}

project=subyard-orca-resource
instance=orca-resource-l1
network=orca-net
storage=orca-pool
host_port=17679
incus=(sudo incus --project "$project")
work="$(mktemp -d)"
fakebin="$work/bin"
artifact="$work/orca.deb"
mkdir -p "$fakebin"
login_pid=

stage() { printf 'orca-resource: %s\n' "$1" >&2; }
die() { printf 'orca-resource: %s\n' "$1" >&2; exit 1; }

cleanup() {
  if [ -n "$login_pid" ]; then kill "$login_pid" 2>/dev/null || true; wait "$login_pid" 2>/dev/null || true; fi
  "${incus[@]}" delete -f "$instance" >/dev/null 2>&1 || true
  "${incus[@]}" network delete "$network" >/dev/null 2>&1 || true
  sudo incus project delete "$project" >/dev/null 2>&1 || true
  sudo incus storage delete "$storage" >/dev/null 2>&1 || true
  rm -rf -- "$work"
}
trap cleanup EXIT

sudo incus project show "$project" >/dev/null 2>&1 && die "refusing to reuse project $project"

case "$(dpkg --print-architecture)" in
  amd64) url="$ORCA_DEB_AMD64_URL"; digest="$ORCA_DEB_AMD64_SHA256" ;;
  arm64) url="$ORCA_DEB_ARM64_URL"; digest="$ORCA_DEB_ARM64_SHA256" ;;
  *) die 'unsupported architecture' ;;
esac
cache="/var/tmp/subyard-orca-$ORCA_VERSION-$digest.deb"
if printf '%s  %s\n' "$digest" "$cache" | sha256sum -c --status 2>/dev/null; then
  cp "$cache" "$artifact"
else
  stage 'downloading the pinned deb'
  curl --proto '=https' --tlsv1.2 -fsSL \
    --retry 3 --retry-all-errors --connect-timeout 20 --max-time 1200 \
    "$url" -o "$artifact"
  printf '%s  %s\n' "$digest" "$artifact" | sha256sum -c -
  cp "$artifact" "$cache"
fi
stage 'preparing an independent stock Orca CLI client'
sudo apt-get update -qq
sudo bash -se < "$ROOT/config/profiles/orca/resources/orca/apt-source.bash"
sudo env DEBIAN_FRONTEND=noninteractive apt-get install -y -qq \
  "$artifact" file jq nftables python3-websocket xauth zlib1g-dev \
  libasound2t64 libgbm1 libgtk-3-0t64 libnss3 >/dev/null
client=/usr/bin/orca-ide
test -x "$client"

stage 'launching the nested yard'
image=images:debian/13/cloud
if [ "${SUBYARD_E2E_TYPE:-}" = system-container ]; then
  image=local:subyard-e2e-debian-13-minimal-container
  sudo incus image info "$image" --project default >/dev/null || die 'seeded image is unavailable'
fi
sudo incus storage show "$storage" >/dev/null 2>&1 &&
  die "refusing to reuse storage pool $storage"
sudo incus storage create "$storage" dir >/dev/null
sudo incus project create "$project" \
  -c features.images=false -c features.profiles=false >/dev/null
"${incus[@]}" network create "$network" \
  ipv4.address=auto ipv4.nat=true ipv4.firewall=false ipv6.address=none >/dev/null
"${incus[@]}" launch "$image" "$instance" \
  --network "$network" --storage "$storage" >/dev/null
for _ in $(seq 1 90); do
  "${incus[@]}" exec "$instance" -- true >/dev/null 2>&1 && break
  sleep 1
done
"${incus[@]}" exec "$instance" -- true >/dev/null 2>&1 || die 'nested yard did not start'
"${incus[@]}" exec "$instance" -- bash -se <<'YARD'
set -euo pipefail
id dev >/dev/null 2>&1 || useradd --create-home --shell /bin/bash dev
command -v git >/dev/null 2>&1 || {
  apt-get update -qq
  DEBIAN_FRONTEND=noninteractive apt-get install -y -qq git >/dev/null
}
for id in alpha-12345678 beta-12345678; do
  root="/srv/workspaces/$id"
  install -d -o dev -g dev "$root/src"
  printf '{"schema":1,"projectId":"%s","name":"%s","mode":"sync"}\n' \
    "$id" "$id" >"$root/.subyard-meta.json"
  chown dev:dev "$root/.subyard-meta.json"
  runuser -u dev -- git -C "$root/src" init -q
done
install -d -m 0755 /etc/subyard /usr/local/libexec/subyard/projects-changed.d
: > /etc/subyard/agent-project-hooks
printf 'subyard-orca-resource-fixture-v1\n' > /etc/subyard/.orca-resource-fixture
chmod 0644 /etc/subyard/.orca-resource-fixture
YARD
e2e_install_guest_file "$project" "$instance" "$RUNTIME_ROOT/config/projects-changed.sh" \
  /usr/local/libexec/subyard/projects-changed --mode 0755 -- sudo incus
if "${incus[@]}" exec "$instance" -- command -v tailscale >/dev/null 2>&1; then
  die 'Tailscale unexpectedly exists inside the yard'
fi

owner_ip="$(ip -4 -brief address show scope global |
  awk 'NR==1{sub(/\/.*/, "", $3); print $3}')"
[ -n "$owner_ip" ] || die 'owner has no global IPv4 address'
advertise="$owner_ip"

cat >"$fakebin/incus" <<'MOCK'
#!/usr/bin/env bash
exec sudo /usr/bin/incus "$@"
MOCK
cat >"$fakebin/tailscale" <<'MOCK'
#!/usr/bin/env bash
state_root="$(cd "$(dirname "$0")/.." && pwd)"
[ "${1:-} ${2:-}" = 'ip -4' ] && cat "$state_root/owner-ip"
MOCK
cat >"$fakebin/getent" <<'MOCK'
#!/usr/bin/env bash
state_root="$(cd "$(dirname "$0")/.." && pwd)"
owner_ip="$(cat "$state_root/owner-ip")"
advertise="$(cat "$state_root/advertise")"
if [ "${1:-} ${2:-}" = "ahostsv4 $advertise" ]; then
  printf '%s STREAM %s\n' "$owner_ip" "$advertise"
else
  exec /usr/bin/getent "$@"
fi
MOCK
cat >"$fakebin/curl" <<'MOCK'
#!/usr/bin/env bash
state_root="$(cd "$(dirname "$0")/.." && pwd)"
destination=
release=0
arguments=("$@")
for ((index=0; index < ${#arguments[@]}; index++)); do
  case "${arguments[$index]}" in
    -o|--output)
      index=$((index + 1))
      destination="${arguments[$index]}"
      ;;
    https://github.com/stablyai/orca/releases/*) release=1 ;;
  esac
done
if [ "$release" = 1 ]; then
  [ -n "$destination" ] || exit 2
  cp "$state_root/orca.deb" "$destination"
  exit 0
fi
exec /usr/bin/curl "$@"
MOCK
chmod 0755 "$fakebin/"*
printf '%s\n' "$owner_ip" >"$work/owner-ip"
printf '%s\n' "$advertise" >"$work/advertise"

setup_test_context "$work/context" "$project" "$instance"
export PATH="$fakebin:$PATH"
export ORCA_ADVERTISE_HOST="$advertise" ORCA_HOST_PORT="$host_port" ASSUME_YES=1

run_orca() {
  # This fixture builds its own minimal Incus instance. Exercise the physical
  # resource adapter; orca-bootstrap/orca-projects cover the complete native CLI.
  local assessment action
  assessment="$(SUBYARD_RESOURCE_MODE=prepare \
    "$RUNTIME_ROOT/config/profiles/orca/resources/orca/handler.sh" "$@")" || return
  action="$(jq -er '.action' <<<"$assessment")" || return
  SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION="$action" \
    SUBYARD_OPERATION_ID=orca-resource-acceptance \
    "$RUNTIME_ROOT/config/profiles/orca/resources/orca/handler.sh" "$@"
}

server_cli() {
  local -a recovery_env=()
  # Stock rollback starts an Electron worker. Nested test guests can lack a
  # usable Chromium sandbox, so use the same opt-in as the stock profile probe.
  if [ "${1:-} ${2:-} ${3:-}" = 'profile state rollback' ]; then
    recovery_env=(ORCA_ELECTRON_NO_SANDBOX=1)
  fi
  "${incus[@]}" exec "$instance" -- runuser -u dev -- env \
    "${recovery_env[@]}" \
    HOME=/home/dev \
    XDG_CONFIG_HOME=/srv/agents/orca/config \
    XDG_DATA_HOME=/srv/agents/orca/data \
    XDG_STATE_HOME=/srv/agents/orca/state \
    bash -c 'umask 077; exec /usr/bin/orca-ide "$@"' orca-profile-fixture "$@"
}

profile_isolation_json() {
  "${incus[@]}" exec "$instance" -- runuser -u dev -- python3 -I -B - "$1" "$2" "${3:-}" <<'PY'
import json
import os
from pathlib import Path
import re
import stat
import sys
def require(condition, message):
    if not condition:
        raise ValueError(message)

marker = Path("/etc/subyard/.orca-resource-fixture")
require(marker.resolve() == marker and stat.S_ISREG(marker.stat().st_mode), 'unsafe fixture marker')
require(marker.stat().st_uid == 0 and stat.S_IMODE(marker.stat().st_mode) == 0o644, 'unsafe fixture owner')
require(marker.read_text() == 'subyard-orca-resource-fixture-v1\n', 'unowned fixture')
root = Path("/srv/agents/orca/config/orca/profiles")
path = Path(sys.argv[1])
require(root.resolve() == root and path.resolve() == path, 'unsafe profile path')
require(path.name == 'orca-data.json' and path.parent.parent == root, 'unexpected profile export')
require(re.fullmatch('[A-Za-z0-9][A-Za-z0-9_-]{0,127}', path.parent.name), 'invalid profile id')
require(path.parent.is_dir() and path.parent.stat().st_uid == os.getuid(), 'unsafe profile owner')
if sys.argv[2] == "check":
    require(not path.exists() or (path.is_file() and path.stat().st_uid == os.getuid()), 'unsafe export owner')
    raise SystemExit(0)
require(path.is_file() and path.stat().st_uid == os.getuid(), 'unsafe export owner')
require(sys.argv[2] in ('true', 'false', 'read'), 'invalid isolation value')
require(stat.S_IMODE(path.stat().st_mode) == 0o600, "unsafe export mode")
data = json.loads(path.read_text())
require(isinstance(data, dict) and isinstance(data.get('settings'), dict), 'invalid profile settings')
require(type(data["settings"].get("codexTerminalServerIsolation")) is bool, 'invalid isolation Boolean')
require(sys.argv[3] in ('', 'true', 'false'), 'invalid expected isolation value')
if sys.argv[3]:
    require(data["settings"]["codexTerminalServerIsolation"] is (sys.argv[3] == "true"), 'isolation readback mismatch')
if sys.argv[2] != "read":
    data["settings"]["codexTerminalServerIsolation"] = sys.argv[2] == "true"
    path.chmod(0o600)
    path.write_text(json.dumps(data) + "\n")
PY
}

resource_step() {
  local label="$1" status
  shift
  if "$@" 2>/dev/null; then return 0; else status=$?; fi
  printf 'orca-resource: %s failed (exit=%s)\n' "$label" "$status" >&2
  return "$status"
}

set_server_isolation() {
  local isolation="$1" expected="${2:-}" data_file state
  # Stock settings RPC deliberately excludes this Desktop-owned preference.
  # Its offline recovery CLI validates and preserves the complete profile state.
  resource_step 'server isolation stop runtime' run_orca down >/dev/null || return
  state="$(resource_step 'server isolation read runtime state' "${incus[@]}" exec "$instance" -- \
    systemctl show --property=ActiveState --value subyard-orca.service)" || return
  resource_step 'server isolation verify runtime stopped' test "$state" = inactive || return
  resource_step 'server isolation list state exports' \
    server_cli profile state exports --json >"$work/isolation-exports.json"
  data_file="$(resource_step 'server isolation validate export listing' jq -er \
    'select(.ok == true) | .result.dataFile' "$work/isolation-exports.json")"
  resource_step 'server isolation validate export path' profile_isolation_json "$data_file" check >/dev/null
  resource_step 'server isolation export SQLite state' \
    server_cli profile state rollback --current-sqlite --json >"$work/isolation-export.json"
  resource_step 'server isolation verify SQLite export' jq -e --arg path "$data_file" \
    '.ok == true and .result.storage == "sqlite" and .result.dataFile == $path' \
    "$work/isolation-export.json" >/dev/null
  resource_step 'server isolation check or edit setting' \
    profile_isolation_json "$data_file" "$isolation" "$expected" >/dev/null
  if [ "$isolation" != read ]; then
    resource_step 'server isolation restore JSON state' \
      server_cli profile state rollback --current-json --json >"$work/isolation-import.json"
    resource_step 'server isolation verify JSON restore' jq -e --arg path "$data_file" \
      '.ok == true and .result.storage == "json" and .result.restoredPath == $path' \
      "$work/isolation-import.json" >/dev/null
  fi
  resource_step 'server isolation restart runtime' run_orca up >/dev/null
  first_pair="$(resource_step 'server isolation read runtime pairing' "${incus[@]}" exec "$instance" -- \
    jq -er '.pairing | select(.available == true and .scope == "runtime") | .url' \
    /srv/agents/orca/ready.json)"
  client_status "$first_pair" client-a
}


client_status() {
  local pairing="$1" profile="$2"
  local output="$work/$profile-status.json"
  resource_step 'paired status command' client_cli "$pairing" "$profile" status --json >"$output" || return
  resource_step 'paired status validation' jq -e '.ok == true and .result.runtime.reachable == true' "$output" >/dev/null
}

client_cli() {
  local pairing="$1" profile="$2"
  shift 2
  mkdir -p "$work/$profile/home" "$work/$profile/config" "$work/$profile/data" "$work/$profile/state"
  HOME="$work/$profile/home" \
    XDG_CONFIG_HOME="$work/$profile/config" \
    XDG_DATA_HOME="$work/$profile/data" \
    XDG_STATE_HOME="$work/$profile/state" \
    LIBGL_ALWAYS_SOFTWARE=1 \
    ORCA_PAIRING_CODE="$pairing" \
    timeout 30 "$client" "$@"
}

assert_paired_terminal_io() {
  local pairing="$1" profile="$2" repos create handle='' ready=0 send read_result close
  local isolation="${3:-1}"
  local error rc deadline echoed=0
  repos="$work/$profile-terminal-repos.json"
  create="$work/$profile-terminal-create.json"
  send="$work/$profile-terminal-send.json"
  read_result="$work/$profile-terminal-read.json"
  close="$work/$profile-terminal-close.json"

  terminal_diagnostic() {
    local stage="$1" exit_status="$2" output="$3" summary
    summary="$(jq -r '
      "ok=\(.ok == true)" +
      " terminal_running=\(.result.terminal.status? == "running")" +
      " terminal_exited=\(.result.terminal.status? == "exited")" +
      " send_accepted=\(.result.send.accepted? == true)" +
      " close_tab=\(.result.close.closeMode? == "tab")" +
      " pty_killed=\(.result.close.ptyKilled? == true)"
    ' "$output" 2>/dev/null)" || summary='structured_status=unavailable'
    printf 'orca-resource: paired terminal %s failed (exit=%s %s)\n' \
      "$stage" "$exit_status" "$summary" >&2
  }

  terminal_fail() {
    local stage="$1" exit_status="$2" output="$3"
    terminal_diagnostic "$stage" "$exit_status" "$output"
    if [ -n "$handle" ]; then
      client_cli "$pairing" "$profile" terminal close --terminal "$handle" --tab --json \
        >"$close" 2>"$work/$profile-terminal-cleanup.err" || true
    fi
    die "paired terminal $stage failed"
  }

  error="$work/$profile-terminal-repos.err"
  if client_cli "$pairing" "$profile" repo list --json >"$repos" 2>"$error"; then
    :
  else
    rc=$?
    terminal_fail 'repository selection' "$rc" "$repos"
  fi
  local repo_id repo_path selector
  repo_path=/srv/workspaces/alpha-12345678/src
  repo_id="$(jq -er --arg path "$repo_path" \
    '.result.repos | map(select(.path == $path)) | select(length == 1) | .[0].id' "$repos")" \
    || terminal_fail 'repository selection' 0 "$repos"
  selector="id:$repo_id::$repo_path"

  error="$work/$profile-terminal-create.err"
  if client_cli "$pairing" "$profile" terminal create --worktree "$selector" \
    --title subyard-terminal-e2e \
    --command "codex --dangerously-bypass-approvals-and-sandbox --model fixture '$profile'; printf '%s%s\\n' 'subyard-terminal-' 'ready'; IFS= read -r value; printf '%s%s%s\\n' 'subyard-terminal-' 'echo:' \"\$value\"" \
    --json >"$create" 2>"$error"; then
    :
  else
    rc=$?
    terminal_fail 'create' "$rc" "$create"
  fi
  handle="$(jq -er 'select(.ok == true) | .result.terminal.handle |
    select(type == "string" and length > 0)' "$create")" \
    || terminal_fail 'create result' 0 "$create"

  deadline=$((SECONDS + 15))
  while ((SECONDS < deadline)); do
    error="$work/$profile-terminal-read-ready.err"
    if client_cli "$pairing" "$profile" terminal read --terminal "$handle" --json \
      >"$read_result" 2>"$error" \
      && jq -e '.ok == true and
        (.result.terminal.tail | any(contains("subyard-terminal-ready")))' \
        "$read_result" >/dev/null; then
      ready=1
      break
    fi
    sleep 0.1
  done
  [ "$ready" -eq 1 ] || terminal_fail 'readiness poll' 0 "$read_result"
  "${incus[@]}" exec "$instance" -- python3 -c '
import json, sys
from pathlib import Path
actual = json.loads(Path("/tmp/subyard-codex-launch.json").read_text())
expected = (["--no-daemon"] if sys.argv[2] == "1" else []) + ["--model", "fixture", sys.argv[1]]
assert actual["args"] == expected, "paired Codex launch lost isolation or overrode the yard configuration: " + json.dumps(actual)
assert actual["isolate"] == (None if sys.argv[2] == "1" else "0"), "paired Codex did not follow server settings"
' "$profile" "$isolation" || terminal_fail 'Codex configuration arguments' 0 "$read_result"

  error="$work/$profile-terminal-send.err"
  if client_cli "$pairing" "$profile" terminal send --terminal "$handle" \
    --text subyard-terminal-input --enter --json >"$send" 2>"$error"; then
    :
  else
    rc=$?
    terminal_fail 'send' "$rc" "$send"
  fi
  jq -e '.ok == true and .result.send.accepted == true and .result.send.bytesWritten > 0' \
    "$send" >/dev/null || terminal_fail 'send result' 0 "$send"

  deadline=$((SECONDS + 15))
  while ((SECONDS < deadline)); do
    error="$work/$profile-terminal-read-echo.err"
    if client_cli "$pairing" "$profile" terminal read --terminal "$handle" --json \
      >"$read_result" 2>"$error" \
      && jq -e '.ok == true and
        (.result.terminal.tail | any(contains("subyard-terminal-echo:subyard-terminal-input")))' \
        "$read_result" >/dev/null; then
      echoed=1
      break
    fi
    sleep 0.1
  done
  [ "$echoed" -eq 1 ] || terminal_fail 'output poll' 0 "$read_result"

  error="$work/$profile-terminal-close.err"
  if client_cli "$pairing" "$profile" terminal close --terminal "$handle" --tab --json \
    >"$close" 2>"$error"; then
    :
  else
    rc=$?
    terminal_fail 'close' "$rc" "$close"
  fi
  jq -e '.ok == true and .result.close.closeMode == "tab"' "$close" >/dev/null \
    || terminal_fail 'close result' 0 "$close"
}

assert_paired_desktop_smoke() {
  local pairing="$1" desktop_file desktop_exec window_class gui_root probe pairing_file log
  local -a desktop_files=()
  mapfile -t desktop_files < <(dpkg-query -L orca-ide | \
    awk '/^\/usr\/share\/applications\/[^/]+\.desktop$/ {print}')
  [ "${#desktop_files[@]}" -eq 1 ] || die 'pinned Orca package did not install one desktop entry'
  desktop_file="${desktop_files[0]}"
  desktop_exec="$(python3 -B - "$desktop_file" <<'PY'
import shlex
import sys

values = []
in_desktop_entry = False
with open(sys.argv[1], encoding="utf-8") as source:
    for raw in source:
        if raw.startswith("["):
            in_desktop_entry = raw.strip() == "[Desktop Entry]"
        elif in_desktop_entry and raw.startswith("Exec="):
            values.append(shlex.split(raw.removeprefix("Exec=").strip()))
if len(values) != 1 or not values[0] or not values[0][0].startswith("/"):
    raise SystemExit(1)
print(values[0][0])
PY
)" || die 'pinned Orca desktop entry has no exact absolute executable'
  [ -x "$desktop_exec" ] || die 'pinned Orca desktop executable is unavailable'
  # The package names the class of its windows; desktops match the window to its entry by it.
  window_class="$(sed -n 's/^StartupWMClass=//p' "$desktop_file")"
  [[ "$window_class" =~ ^[A-Za-z0-9_-]+$ ]] || die 'pinned Orca desktop entry has no window class'
  command -v Xvfb >/dev/null 2>&1 || die 'pinned Orca package did not install Xvfb'
  command -v xdotool >/dev/null 2>&1 || die 'pinned Orca package did not install xdotool'

  gui_root="$work/desktop-smoke"
  install -d -m 0700 "$gui_root/home" "$gui_root/config" "$gui_root/data" "$gui_root/state"
  pairing_file="$gui_root/pairing"
  log="$gui_root/desktop.log"
  install -m 0600 /dev/null "$pairing_file"
  install -m 0600 /dev/null "$log"
  printf '%s\n' "$pairing" >"$pairing_file"
  probe="$gui_root/probe.sh"
  cat >"$probe" <<'PROBE'
#!/usr/bin/env bash
set -euo pipefail
desktop_exec=$1
log=$2
pairing_file=$3
driver=$4
window_class=$5

# Name the failed step, the windows on this display and the end of the desktop's own output.
# The profile is synthetic; lines with a capability and the noise of a missing D-Bus are dropped.
probe_fail() {
  local id
  printf 'orca-desktop: %s\n' "$1" >&2
  for id in $(xdotool search --onlyvisible --name '.+' 2>/dev/null); do
    printf 'orca-desktop: visible window: %s\n' "$(xdotool getwindowname "$id" 2>/dev/null)" >&2
  done
  ps -eo pid=,pgid=,stat=,args= | awk -v group="$app_pid" '$2 == group {print "orca-desktop: process: " substr($0, 1, 160)}' >&2
  grep -Eiv 'orca://|token|secret|password|/dbus/' "$log" | tail -n 25 | cut -c1-300 | sed 's/^/orca-desktop: output: /' >&2
  exit 1
}
group_live() {
  ps -eo pgid=,stat= | awk -v group="$app_pid" \
    '$1 == group && $2 !~ /^Z/ {found=1} END {exit found ? 0 : 1}'
}
stop_group() {
  kill -TERM -- "-$app_pid" 2>/dev/null || true
  for _ in $(seq 1 30); do
    group_live || { wait "$app_pid" 2>/dev/null || true; return 0; }
    sleep 0.1
  done
  kill -KILL -- "-$app_pid" 2>/dev/null || true
  wait "$app_pid" 2>/dev/null || true
  ! group_live
}

setsid "$desktop_exec" \
  --remote-debugging-address=127.0.0.1 --remote-debugging-port=0 >"$log" 2>&1 &
app_pid=$!
trap 'stop_group || true' EXIT INT TERM
visible=0
window=''
for _ in $(seq 1 300); do
  kill -0 "$app_pid" 2>/dev/null || probe_fail 'the desktop exited before it showed a window'
  window="$(xdotool search --onlyvisible --class "^$window_class\$" 2>/dev/null | sed -n '1p')" || true
  if [ -n "$window" ]; then
    visible=1
    break
  fi
  sleep 0.1
done
[ "$visible" -eq 1 ] || probe_fail "the desktop showed no window of class $window_class within 30 s"
python3 -B "$driver" --log "$log" --pairing-file "$pairing_file" \
  --expected-repo-label alpha-12345678 \
  --expected-repo-path /srv/workspaces/alpha-12345678/src \
  || probe_fail 'the desktop did not pair or did not show the remote project'
for _ in $(seq 1 300); do
  kill -0 "$app_pid" 2>/dev/null || break
  sleep 0.1
done
! kill -0 "$app_pid" 2>/dev/null || probe_fail 'the desktop still ran 30 s after its window was closed'
status=0
wait "$app_pid" || status=$?
[ "$status" -eq 0 ] || probe_fail "the desktop closed with status $status"
! group_live || probe_fail 'the desktop left processes behind after it closed'
trap - EXIT INT TERM
PROBE
  chmod 0700 "$probe"
  HOME="$gui_root/home" XDG_CONFIG_HOME="$gui_root/config" \
    XDG_DATA_HOME="$gui_root/data" XDG_STATE_HOME="$gui_root/state" \
    LIBGL_ALWAYS_SOFTWARE=1 NO_AT_BRIDGE=1 \
    timeout --signal=TERM --kill-after=5s 90 \
    xvfb-run -a -s '-screen 0 1280x800x24' \
    "$probe" "$desktop_exec" "$log" "$pairing_file" "$ROOT/config/profiles/orca/tests/e2e/orca-desktop.py" \
    "$window_class" \
    || die 'pinned Orca desktop did not pair, render the remote project, and close cleanly'
}

retarget_pairing() {
  local pairing="$1" endpoint="$2" code payload
  code="${pairing#orca://pair?code=}"
  case $((${#code} % 4)) in
    0) ;;
    2) code="${code}==" ;;
    3) code="${code}=" ;;
    *) die 'stock client pairing payload has invalid base64url length' ;;
  esac
  payload="$(printf '%s' "$code" | tr -- '_-' '/+' | base64 -d)"
  printf 'orca://pair?code='
  jq -c --arg endpoint "$endpoint" '.endpoint = $endpoint' <<<"$payload" |
    base64 -w 0 | tr -- '+/' '-_' | tr -d '='
  printf '\n'
}

assert_repos() {
  local payload="$work/repos.json"
  server_cli repo list --json >"$payload"
  jq -e '
    [.result.repos[].path] as $paths |
    ($paths | index("/srv/workspaces/alpha-12345678/src")) != null and
    ($paths | index("/srv/workspaces/beta-12345678/src")) != null
  ' "$payload" >/dev/null
}

assert_all_repos() {
  local payload="$work/all-repos.json"
  server_cli repo list --json >"$payload"
  jq -e '
    [.result.repos[].path] as $paths |
    ($paths | index("/srv/workspaces/alpha-12345678/src")) != null and
    ($paths | index("/srv/workspaces/beta-12345678/src")) != null and
    ($paths | index("/srv/workspaces/gamma-12345678/src")) != null
  ' "$payload" >/dev/null
}

assert_no_pairing_journal() {
  local logs
  logs="$("${incus[@]}" exec "$instance" -- \
    journalctl -u subyard-orca.service --no-pager)"
  case "$logs" in
    *orca://*|*'"url":"orca:'*|*deviceToken*|*publicKeyB64*)
      die 'service journal leaked a pairing capability'
      ;;
  esac
}

# Logind also lists the user manager's own session. It stays while lingering, and
# terminating it would stop the manager this check expects to survive.
login_sessions() {
  "${incus[@]}" exec "$instance" -- bash -se <<'YARD'
set -euo pipefail
for session in $(loginctl show-user dev --property=Sessions --value); do
  case "$(loginctl show-session "$session" --property=Class --value)" in
    manager*) ;;
    *) printf '%s\n' "$session" ;;
  esac
done
YARD
}

assert_daemon_lifetime() {
  stage 'holding a real dev SSH login and a native PTY across the last logout'
  # incus exec bypasses PAM/logind. Only this synthetic key opens a real login.
  ssh-keygen -q -t ed25519 -N '' -f "$work/login-key"
  "${incus[@]}" exec "$instance" -- bash -se <<'YARD'
set -euo pipefail
apt-get update -qq
DEBIAN_FRONTEND=noninteractive apt-get install -y -qq openssh-server libpam-systemd >/dev/null
install -d -o dev -g dev -m 0700 /home/dev/.ssh
install -o dev -g dev -m 0600 /dev/null /home/dev/.ssh/authorized_keys
# The fixture account needs an unlocked shadow entry for public-key SSH.
usermod -p '*' dev
systemctl start ssh
YARD
  e2e_install_guest_file "$project" "$instance" "$work/login-key.pub" \
    /home/dev/.ssh/authorized_keys --mode 0600 -- sudo incus
  "${incus[@]}" exec "$instance" -- chown dev:dev /home/dev/.ssh/authorized_keys
  local guest_ip handle selector deadline delay_usec wait_seconds
  guest_ip="$("${incus[@]}" exec "$instance" -- hostname -I | awk '{print $1}')"
  ssh -T -i "$work/login-key" -o IdentitiesOnly=yes -o BatchMode=yes \
    -o StrictHostKeyChecking=accept-new -o UserKnownHostsFile="$work/login-hosts" \
    -o ConnectTimeout=10 "dev@$guest_ip" 'printf "login-ready\n"; exec sleep 600' \
    >"$work/login.out" 2>"$work/login.err" &
  login_pid=$!
  deadline=$((SECONDS + 30))
  until grep -Fqx login-ready "$work/login.out"; do
    kill -0 "$login_pid" 2>/dev/null || die 'real dev SSH login failed'
    [ "$SECONDS" -lt "$deadline" ] || die 'real dev SSH login timed out'
    sleep 0.1
  done
  [ -n "$(login_sessions)" ] || die 'SSH did not establish a logind session'
  client_cli "$first_pair" client-a repo list --json >"$work/lifetime-repos.json"
  selector="$(jq -er '.result.repos[] | select(.path == "/srv/workspaces/alpha-12345678/src") | "id:" + .id + "::" + .path' "$work/lifetime-repos.json")"
  client_cli "$first_pair" client-a terminal create --worktree "$selector" --title lifetime-fixture \
    --command 'printf "%s\n" "$$" >/tmp/orca-lifetime-pty.pid; while IFS= read -r value; do printf "lifetime-echo:%s\n" "$value"; done' \
    --json >"$work/lifetime-terminal.json"
  handle="$(jq -er 'select(.ok == true) | .result.terminal.handle' "$work/lifetime-terminal.json")"
  e2e_install_guest_file "$project" "$instance" "$ROOT/config/profiles/orca/tests/e2e/orca-daemon-lifetime.py" \
    /tmp/orca-daemon-lifetime.py --mode 0755 -- sudo incus
  "${incus[@]}" exec "$instance" -- python3 -B /tmp/orca-daemon-lifetime.py capture
  assert_survival_status() {
    run_orca status >"$work/survival-status.out" || die 'Orca status failed'
    rg -Fq "$1" "$work/survival-status.out" || { cat "$work/survival-status.out" >&2; die "status lacks: $1"; }
  }
  assert_survival_status 'agents survive logout and restart'
  assert_survival_refused() {
    assert_survival_status "$1"
    if rg -Fq 'survive logout and restart' "$work/survival-status.out"; then
      cat "$work/survival-status.out" >&2
      die "status confirmed protection next to: $1"
    fi
  }
  # Real cgroup members prove detection inside the service, which this lane cannot reach naturally.
  assert_service_process_refused() {
    local match="$1" command="$2" process deadline
    "${incus[@]}" exec "$instance" -- bash -ec '
      echo $$ >"/sys/fs/cgroup$(systemctl show subyard-orca.service --property=ControlGroup --value)/cgroup.procs"
      eval "exec $1"' _ "$command" &
    process=$!
    deadline=$((SECONDS + 15))
    until "${incus[@]}" exec "$instance" -- pgrep -f "$match" >/dev/null; do
      [ "$SECONDS" -lt "$deadline" ] || die "service fixture did not start: $match"
      sleep 0.2
    done
    assert_survival_refused 'agents run inside the service'
    "${incus[@]}" exec "$instance" -- pkill -f "$match"
    wait "$process" || true
    assert_survival_status 'agents survive logout and restart'
  }
  assert_service_process_refused '^/srv/agents/orca/daemon-entry.js 300$' '-a /srv/agents/orca/daemon-entry.js sleep 300'
  assert_service_process_refused '^sleep 301$' "script -qfc 'sleep 301' /dev/null"
  delay_usec="$("${incus[@]}" exec "$instance" -- busctl get-property org.freedesktop.login1 \
    /org/freedesktop/login1 org.freedesktop.login1.Manager UserStopDelayUSec | awk '{print $2}')"
  [[ "$delay_usec" =~ ^[0-9]+$ ]] && [ "$delay_usec" -le 60000000 ] \
    || die 'fixture requires a finite UserStopDelaySec of at most 60 seconds'
  wait_seconds=$((delay_usec / 1000000 + 3))
  # End every login in this fixture account, without stopping its lingering manager.
  local session
  for session in $(login_sessions); do
    "${incus[@]}" exec "$instance" -- loginctl terminate-session "$session"
  done
  wait "$login_pid" 2>/dev/null || true
  login_pid=
  deadline=$((SECONDS + 30))
  while [ -n "$(login_sessions)" ]; do
    [ "$SECONDS" -lt "$deadline" ] || die 'dev login sessions did not close'
    sleep 1
  done
  sleep "$wait_seconds"
  [ -z "$(login_sessions)" ] || die 'a login session reappeared during the lifetime check'
  "${incus[@]}" exec "$instance" -- python3 -B /tmp/orca-daemon-lifetime.py check
  client_cli "$first_pair" client-a terminal send --terminal "$handle" --text after-logout --enter --json \
    >"$work/lifetime-send.json"
  jq -e '.ok and .result.send.accepted' "$work/lifetime-send.json" >/dev/null
  assert_lifetime_echo() {
    local text="$1" end=$((SECONDS + 15))
    while [ "$SECONDS" -lt "$end" ]; do
      client_cli "$first_pair" client-a terminal read --terminal "$handle" --json >"$work/lifetime-read.json"
      if jq -e --arg text "lifetime-echo:$text" '.ok and (.result.terminal.tail | any(contains($text)))' \
        "$work/lifetime-read.json" >/dev/null; then return; fi
      sleep 0.1
    done
    die 'native PTY did not echo after lifecycle transition'
  }
  assert_lifetime_echo after-logout
  stage "last logout survived with no sessions for ${wait_seconds}s (UserStopDelay=${delay_usec}us); checking restart"
  # The documented contract: restart leaves the daemon, so new terminals keep its environment.
  assert_new_terminal_env() {
    local expected="$1" env_handle end=$((SECONDS + 15))
    client_cli "$first_pair" client-a terminal create --worktree "$selector" --title "lifetime-env-$expected" \
      --command 'printf "lifetime-env:%s\n" "${SUBYARD_E2E_ENV_PROBE:-unset}"; exec sleep 300' \
      --json >"$work/lifetime-env.json"
    env_handle="$(jq -er 'select(.ok == true) | .result.terminal.handle' "$work/lifetime-env.json")"
    while [ "$SECONDS" -lt "$end" ]; do
      client_cli "$first_pair" client-a terminal read --terminal "$env_handle" --json >"$work/lifetime-env-read.json"
      if jq -e --arg text "lifetime-env:$expected" '.ok and (.result.terminal.tail | any(contains($text)))' \
        "$work/lifetime-env-read.json" >/dev/null; then return; fi
      sleep 0.1
    done
    die "new terminal environment was not $expected"
  }
  "${incus[@]}" exec "$instance" -- sh -ec '
    install -d -m 0755 /etc/systemd/system/subyard-orca.service.d
    printf "[Service]\nEnvironment=SUBYARD_E2E_ENV_PROBE=set\n" >/etc/systemd/system/subyard-orca.service.d/lifetime-probe.conf
    systemctl daemon-reload'
  run_orca restart
  "${incus[@]}" exec "$instance" -- python3 -B /tmp/orca-daemon-lifetime.py check
  assert_new_terminal_env unset
  client_cli "$first_pair" client-a terminal send --terminal "$handle" --text after-restart --enter --json \
    >"$work/lifetime-send.json"
  jq -e '.ok and .result.send.accepted' "$work/lifetime-send.json" >/dev/null
  assert_lifetime_echo after-restart
  run_orca down
  "${incus[@]}" exec "$instance" -- python3 -B /tmp/orca-daemon-lifetime.py stopped
  assert_survival_status 'agents will survive logout and restart'
  "${incus[@]}" exec "$instance" -- loginctl disable-linger dev
  assert_survival_refused 'lingering disabled'
  run_orca up
  # The running service may already have started its daemon in the scope.
  assert_survival_status 'survive logout and restart'
  SUBYARD_RESOURCE_MODE=verify "$RUNTIME_ROOT/config/profiles/orca/resources/orca/handler.sh" up \
    >"$work/lifetime-up.json"
  jq -e '.changed == false and all(.steps[]; .decision == "skip")' "$work/lifetime-up.json" >/dev/null \
    || die 'up did not converge after daemon scope shutdown'
  assert_new_terminal_env set
  "${incus[@]}" exec "$instance" -- sh -ec '
    rm -f /etc/systemd/system/subyard-orca.service.d/lifetime-probe.conf
    systemctl daemon-reload'
  stage 'rebooting the yard to check daemon placement without a login'
  "${incus[@]}" restart "$instance"
  deadline=$((SECONDS + 60))
  until "${incus[@]}" exec "$instance" -- systemctl is-active --quiet subyard-orca.service; do
    [ "$SECONDS" -lt "$deadline" ] || die 'Orca did not start after the yard reboot'
    sleep 1
  done
  # Guest /tmp does not survive the reboot.
  e2e_install_guest_file "$project" "$instance" "$ROOT/config/profiles/orca/tests/e2e/orca-daemon-lifetime.py" \
    /tmp/orca-daemon-lifetime.py --mode 0755 -- sudo incus
  "${incus[@]}" exec "$instance" -- python3 -B /tmp/orca-daemon-lifetime.py boot
  run_orca up
  stage 'last-login, restart, scope stop, boot placement, lingering retention and subsequent up verified'
}

stage 'installing and starting the production handler'
run_orca up
"${incus[@]}" exec "$instance" -- systemctl is-active --quiet subyard-orca.service
"${incus[@]}" exec "$instance" -- test -x /usr/bin/orca-ide
[ "$("${incus[@]}" exec "$instance" -- dpkg-query -W -f='${Version}' orca-ide)" = \
  "$ORCA_VERSION" ] || die 'nested yard did not install the pinned deb'
targets="$("${incus[@]}" exec "$instance" -- apt-get indextargets --no-release-info --format '$(URI)')"
[[ "$targets" != *downloads.orca.dev* ]] || die 'installing the pinned deb enabled the Orca APT repository'
stage 'probing pinned stock operations in a disposable profile'
e2e_install_guest_file "$project" "$instance" "$ROOT/config/profiles/orca/tests/e2e/orca-projects-helper.py" \
  /tmp/orca-projects-helper.py --mode 0755 -- sudo incus
"${incus[@]}" exec "$instance" -- runuser -u dev -- python3 -B \
  /tmp/orca-projects-helper.py stock-probe --version "$ORCA_VERSION" --resource-settings
"${incus[@]}" exec "$instance" -- nft list chain inet subyard_orca input |
  grep -F 'comment "subyard-orca-managed"' >/dev/null
[ "$("${incus[@]}" exec "$instance" -- stat -c %a /srv/agents/orca/ready.json)" = 600 ] \
  || die 'pairing readiness file is not mode 0600'
"${incus[@]}" exec "$instance" -- jq -e '
  .pairing.available == true and .pairing.scope == "runtime"
' /srv/agents/orca/ready.json >/dev/null \
  || die 'ordinary startup did not publish a Desktop pairing scope'
assert_no_pairing_journal
assert_repos

stage 'checking fresh Codex and Claude defaults and repairing existing YOLO preferences'
"${incus[@]}" exec "$instance" -- runuser -u dev -- python3 -B - <<'PY'
import sys
sys.path.insert(0, "/usr/local/libexec/subyard/orca-registration")
from transport import RuntimeRPC
rpc = RuntimeRPC("/srv/agents/orca/config/orca/orca-runtime.json")
arguments = rpc.call("settings.get")["settings"]["agentDefaultArgs"]
assert arguments["codex"] == "", "fresh Orca still overrides the yard Codex config"
assert arguments["claude"] == "", "fresh Orca still overrides the yard Claude approvals"
rpc.call("settings.update", {"agentDefaultArgs": {
    **arguments, "codex": "--dangerously-bypass-approvals-and-sandbox",
    "claude": "--dangerously-skip-permissions", "opencode": "--verbose"
}})
PY
run_orca up
"${incus[@]}" exec "$instance" -- runuser -u dev -- python3 -B - <<'PY'
import sys
sys.path.insert(0, "/usr/local/libexec/subyard/orca-registration")
from transport import RuntimeRPC
rpc = RuntimeRPC("/srv/agents/orca/config/orca/orca-runtime.json")
arguments = rpc.call("settings.get")["settings"]["agentDefaultArgs"]
assert arguments["codex"] == "", "existing Orca YOLO preference was not repaired"
assert arguments["claude"] == "", "existing Orca Claude YOLO preference was not repaired"
assert arguments["opencode"] == "--verbose", "repair changed another agent's preference"
# This argv recorder is not Codex's app-server. Isolate the launch contract from
# Orca's separate status-hook trust handshake, which requires that real server.
rpc.call("settings.update", {"agentStatusHooksEnabled": False})
PY
# Record the actual argv delivered by the stock paired terminal without model credentials.
# The recorder takes the developer's command path, which the launcher and terminal both run.
"${incus[@]}" exec "$instance" -- runuser -u dev -- env HOME=/home/dev bash -se <<'YARD'
[ ! -e "$HOME/.local/bin/codex" ] || { printf 'unexpected Codex fixture collision\n' >&2; exit 1; }
mkdir -p "$HOME/.local/bin"
cat >"$HOME/.local/bin/codex" <<'CLI'
#!/usr/bin/python3
import json
import os
import sys
from pathlib import Path
if sys.argv[1:] == ["--help"]:
    print("Usage: codex [OPTIONS] [PROMPT]\n  --no-daemon  Run in-process")
    raise SystemExit(0)
assert os.environ["HOME"] == "/home/dev", "Codex did not inherit the yard home"
assert os.environ.get("CODEX_HOME", "/home/dev/.codex") == "/home/dev/.codex", "Codex config home was overridden"
Path("/tmp/subyard-codex-launch.json").write_text(json.dumps({
    "args": sys.argv[1:], "isolate": os.environ.get("ORCA_CODEX_ISOLATE")
}))
CLI
chmod 0755 "$HOME/.local/bin/codex"
YARD
"${incus[@]}" exec "$instance" -- runuser -u dev -- python3 -B - <<'PY'
import json
from pathlib import Path
import secrets
import sys
import time
sys.path.insert(0, "/usr/local/libexec/subyard/orca-registration")
from transport import RuntimeRPC
rpc = RuntimeRPC("/srv/agents/orca/config/orca/orca-runtime.json", timeout=30)
created = rpc.call("terminal.createAgentSession", {
    "clientOperationId": f"{int(time.time() * 1000):013d}-{secrets.token_hex(16)}",
    "worktree": "path:/srv/workspaces/alpha-12345678/src",
    "agent": "codex",
    "agentArgs": "--dangerously-bypass-approvals-and-sandbox",
})
record = Path("/tmp/subyard-codex-launch.json")
deadline = time.monotonic() + 15
while not record.exists() and time.monotonic() < deadline:
    time.sleep(0.1)
assert record.exists(), "Orca agent launcher did not execute native Codex"
launch = json.loads(record.read_text())
# Orca adds its Codex paste-detection setting to server-built launches; nothing else may change.
assert launch == {"args": ["--no-daemon", "-c", "disable_paste_burst=true"], "isolate": None}, \
    "Orca agent launcher lost isolation or overrode the yard Codex config: " + json.dumps(launch)
rpc.call("terminal.close", {"terminal": created["terminal"]["handle"]})
PY

stage 'pairing two independent clients and reconnecting the first'
first_pair="$("${incus[@]}" exec "$instance" -- \
  jq -er '.pairing | select(.available == true) | .url' /srv/agents/orca/ready.json)"
client_status "$first_pair" client-a
stage 'exercising terminal input and output through the paired stock client'
assert_paired_terminal_io "$first_pair" client-a
assert_daemon_lifetime
stage 'checking server isolation opt-out and preservation through repeated up'
set_server_isolation false
run_orca up
assert_paired_terminal_io "$first_pair" client-a 0
# Read the stock-owned value after repeated up before restoring isolation.
set_server_isolation true false
assert_paired_terminal_io "$first_pair" client-a
set_server_isolation read true
"${incus[@]}" exec "$instance" -- bash -se <<'YARD'
id=gamma-12345678
root="/srv/workspaces/$id"
install -d -o dev -g dev "$root/src"
printf '{"schema":1,"projectId":"%s","name":"%s","mode":"sync"}\n' \
  "$id" "$id" >"$root/.subyard-meta.json"
chown dev:dev "$root/.subyard-meta.json"
runuser -u dev -- git -C "$root/src" init -q
YARD
second_pair="$(run_orca pair | tail -n1)"
settings_state="$("${incus[@]}" exec "$instance" -- runuser -u dev -- \
  python3 -B /usr/local/libexec/subyard/orca-registration/settings.py --check || true)"
[[ "$settings_state" == 'launch=ready '* ]] || die 'Codex defaults did not survive an Orca restart'
[ "$first_pair" != "$second_pair" ] || die 'pair restart reused the old offer'
"${incus[@]}" exec "$instance" -- jq -e '
  .pairing.available == true and .pairing.scope == "runtime"
' /srv/agents/orca/ready.json >/dev/null \
  || die 'ordinary pair did not preserve the Desktop pairing scope'
client_status "$second_pair" client-b
client_status "$first_pair" client-a
assert_all_repos
ENVIRONMENT_PROFILES=orca run_orca status >"$work/status.out"
grep -Fq 'Orca profile selected for yard init' "$work/status.out" \
  || die 'status did not confirm the selected Orca profile'
grep -Fq 'automatic project hook ready' "$work/status.out" \
  || die 'status did not confirm automatic project hook readiness'
grep -Fq 'checkouts registered: 3/3' "$work/status.out" \
  || die 'status did not report canonical project registration counts'
restart_output="$(run_orca restart)"
case "$restart_output" in
  *orca://*) die 'restart returned a pairing capability' ;;
esac
client_status "$first_pair" client-a
client_status "$second_pair" client-b
assert_all_repos

stage 'checking bounded and explicit-follow journal access'
run_orca logs >"$work/logs.out"
[ "$(wc -l <"$work/logs.out")" -le 18000 ] \
  || die 'bounded logs returned more than 18000 lines'
case "$(cat "$work/logs.out")" in
  *orca://*|*deviceToken*|*publicKeyB64*) die 'bounded logs returned a pairing capability' ;;
esac
set +e
timeout --signal=TERM --kill-after=2s 3s \
  env SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=logs \
  SUBYARD_OPERATION_ID=orca-resource-acceptance \
  "$RUNTIME_ROOT/config/profiles/orca/resources/orca/handler.sh" logs --follow >"$work/logs-follow.out" 2>&1
follow_status=$?
set -e
[ "$follow_status" -eq 124 ] || die "logs --follow exited with status $follow_status before timeout"
case "$(cat "$work/logs-follow.out")" in
  *orca://*|*deviceToken*|*publicKeyB64*) die 'followed logs returned a pairing capability' ;;
esac

stage 'adding a project through stock repo sync'
"${incus[@]}" exec "$instance" -- bash -se <<'YARD'
id=delta-12345678
root="/srv/workspaces/$id"
install -d -o dev -g dev "$root/src"
printf '{"schema":1,"projectId":"%s","name":"%s","mode":"sync"}\n' \
  "$id" "$id" >"$root/.subyard-meta.json"
chown dev:dev "$root/.subyard-meta.json"
runuser -u dev -- git -C "$root/src" init -q
YARD
run_orca sync >/dev/null
server_cli repo list --json |
  jq -e '.result.repos | any(.path == "/srv/workspaces/delta-12345678/src")' >/dev/null

stage 'verifying exact owner route and SSH-loopback mode'
[ "$("${incus[@]}" config device get "$instance" orca-server listen)" = \
  "tcp:$owner_ip:$host_port" ] || die 'Tailscale route is not exact-address'
run_orca down
export ORCA_ADVERTISE_HOST=127.0.0.1
run_orca up
[ "$("${incus[@]}" config device get "$instance" orca-server listen)" = \
  "tcp:127.0.0.1:$host_port" ] || die 'SSH route is not owner loopback'
"${incus[@]}" exec "$instance" -- jq -e \
  --arg endpoint "ws://127.0.0.1:$host_port" \
  '.type == "orca_server_ready" and
   .schemaVersion == 1 and
   .advertisedEndpoint == $endpoint and
   .pairing.available == true and
   (.pairing.url | type == "string" and startswith("orca://pair?"))' \
  /srv/agents/orca/ready.json >/dev/null
retargeted_first_pair="$(retarget_pairing "$first_pair" "ws://127.0.0.1:$host_port")"
client_status "$retargeted_first_pair" client-a
assert_all_repos
assert_no_pairing_journal

stage 'pairing and closing the pinned desktop under Xvfb'
desktop_pair="$(run_orca pair | tail -n1)"
case "$desktop_pair" in
  orca://pair\?code=*) ;;
  *) die 'Orca pair did not return a private stock pairing link for the desktop' ;;
esac
assert_paired_desktop_smoke "$desktop_pair"

run_orca down
# `query` refuses the --project option of the shared command.
if ! "${incus[@]:0:2}" query "/1.0/instances/$instance?project=$project" |
  jq -e '.devices | has("orca-server") | not' >/dev/null; then
  die 'owned proxy survived down'
fi
"${incus[@]}" exec "$instance" -- test -d /srv/agents/orca/state
if "${incus[@]}" exec "$instance" -- nft list table inet subyard_orca >/dev/null 2>&1; then
  die 'owned ingress table survived down'
fi

printf 'ok: stock Orca preserved grants/repos, exchanged terminal I/O, repeated exact routes, and paired its desktop\n'
