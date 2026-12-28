#!/usr/bin/env bash
# Exercise the owner and client on one disposable two-VM lease and one source bundle.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../../.." && pwd -P)"
# shellcheck source=dev/agent-e2e.sh
. "$ROOT/dev/agent-e2e.sh"
VM_COUNT_REQUESTED=2
VM_COUNT=2

# The original arguments, for enter_lane_run_temp.
LANE_ARGS=("$@")
lane=full
usage() { printf 'Usage: config/profiles/amnezia/tests/e2e/acceptance.sh --slot N [--cpu N] [--lane full|setup|share|xray|resources|maintenance|reboot|recovery|startup|disabled|reconnect|published|published-hop]\n'; }
while [ "$#" -gt 0 ]; do
  case "$1" in
    --slot)
      [ "$#" -ge 2 ] && [ -z "$LEASE_REQUESTED_SLOT" ] || die '--slot N is required once'
      set_requested_slot "$2" --slot
      shift 2
      ;;
    --cpu) allocation_option "$@"; shift 2 ;;
    --lane)
      [ "$#" -ge 2 ] || die '--lane requires full, setup, share, xray, resources, maintenance, reboot, recovery, startup, disabled, reconnect, published or published-hop'
      case "$2" in full|setup|share|xray|resources|maintenance|reboot|recovery|startup|disabled|reconnect|published|published-hop) lane="$2" ;; *) die '--lane requires full, setup, share, xray, resources, maintenance, reboot, recovery, startup, disabled, reconnect, published or published-hop' ;; esac
      shift 2
      ;;
    -h|--help) usage; exit 0 ;;
    *) die "unknown argument '$1'" ;;
  esac
done
[ -n "$LEASE_REQUESTED_SLOT" ] || die '--slot N is required'
# Stock AmneziaVPN 5.1.0.6 needs at least 3 client CPUs; CI and manual runs request the same 4.
CPU_REQUESTED="${CPU_REQUESTED:-4}"

enter_lane_run_temp "${LANE_ARGS[@]}"
LOCAL_TEMP="$(mktemp -d "${TMPDIR:-/tmp}/subyard-agent-e2e.XXXXXX")"
LEASE_PURPOSE=amnezia-acceptance
# The enclosing runner keeps its fixed work deadline and 300-second TERM grace.
# Capture (110+2, 5+2, 20+2, 5+2 and 5+2 seconds) and cleanup (under 95 seconds) fit inside that grace.
install -d -m 0700 "$ROOT/.build/test-runs"
OUTPUT="$(mktemp -d "$ROOT/.build/test-runs/amnezia.XXXXXX")"
chmod 0700 "$OUTPUT"
exec {output_lock}<"$OUTPUT"
flock -x "$output_lock"
python3 "$ROOT/dev/test-run-temp.py" retain "$ROOT/.build/test-runs" amnezia.
diagnose_failure() {
  local original="$1" command rc=0 started=$SECONDS
  local -a codes
  [ "$original" -ne 0 ] && [ -n "${GUEST_DIRS[1]:-}" ] || return 0
  install -m 0600 /dev/null "$OUTPUT/failure.tar"
  install -m 0600 /dev/null "$OUTPUT/capture-transport.log"
  install -m 0600 /dev/null "$OUTPUT/capture-result"
  # Send the probe inline so capture can run even if initial staging failed.
  command="$(quote_ssh_command python3 - collect)" || return 2
  (
    ulimit -f 128
    timeout --signal=TERM --kill-after=2 110 ssh -F "$CLIENT_CONFIG" -T e2e-vm-1 -- "$command" \
      <"$ROOT/config/profiles/amnezia/tests/e2e/failure-capture.py" 2>"$OUTPUT/capture-transport.log"
  ) | { head -c 3145728 && cat >/dev/null; } >"$OUTPUT/failure.tar"
  codes=("${PIPESTATUS[@]}")
  printf 'transport_exit_code=%s\narchive_pipe_exit_code=%s\nduration_seconds=%s\narchive_bytes=%s\n' \
    "${codes[0]}" "${codes[1]}" "$((SECONDS - started))" "$(stat -c %s "$OUTPUT/failure.tar")" >"$OUTPUT/capture-result"
  [ "${codes[0]}" = 0 ] && [ "${codes[1]}" = 0 ] || rc=1
  timeout --signal=TERM --kill-after=2 5 python3 \
    "$ROOT/config/profiles/amnezia/tests/e2e/failure-capture.py" validate "$OUTPUT/failure.tar" || rc=1
  capture_native_failure
  publish_capture_summary "$rc"
  return "$rc"
}
# The private archive stays local; hosted runners vanish, so the check log carries the
# capture outcome, its transport errors and the masked public summary of the archive.
publish_capture_summary() {
  local rc="$1"
  install -m 0600 /dev/null "$OUTPUT/capture-summary"
  if [ "$rc" != 0 ] || ! timeout --signal=TERM --kill-after=2 5 python3 \
    "$ROOT/config/profiles/amnezia/tests/e2e/failure-capture.py" summary "$OUTPUT/failure.tar" \
    >"$OUTPUT/capture-summary" 2>/dev/null; then
    printf 'amnezia_capture_summary unavailable\n' >>"$OUTPUT/capture-summary"
  fi
  sed 's/^/amnezia_capture_result /' "$OUTPUT/capture-result"
  tail -c 4096 "$OUTPUT/capture-transport.log" \
    | timeout --signal=TERM --kill-after=2 5 python3 "$ROOT/config/profiles/amnezia/tests/e2e/failure-capture.py" mask \
    | sed 's/^/amnezia_capture_transport /'
  cat "$OUTPUT/capture-summary"
}
# GUI failure evidence is optional: its absence never changes the capture result.
capture_native_failure() {
  local command
  local -a codes
  [ -n "${GUEST_DIRS[2]:-}" ] || return 0
  install -m 0600 /dev/null "$OUTPUT/native-failure.tar"
  command="$(quote_ssh_command sh -c 'cd /var/tmp/subyard-amnezia-native-app/failure 2>/dev/null || exit 0; exec tar -cf - -- *')" || return 0
  timeout --signal=TERM --kill-after=2 20 ssh -F "$CLIENT_CONFIG" -T e2e-vm-2 -- "$command" \
    </dev/null 2>/dev/null | { head -c 3145728 && cat >/dev/null; } >"$OUTPUT/native-failure.tar"
  codes=("${PIPESTATUS[@]}")
  printf 'native_failure_transport_exit_code=%s\nnative_failure_archive_bytes=%s\n' \
    "${codes[0]}" "$(stat -c %s "$OUTPUT/native-failure.tar")" >>"$OUTPUT/capture-result"
}
CONTROL_SERVER_CREATED=0
HTTPS_SERVER_CREATED=0
# Retired 6to4 relay address on VM2. VM1 routes it through the VPN yard's ordinary egress path.
HTTPS_PROBE_IP=192.88.99.1
# Public TLS 1.3 and HTTP/2 site that the XRay server presents as its Reality destination.
XRAY_SITE=www.example.com
CONTROL_SERVER_CLEANUP='
rc=0
step() {
  label=$1; shift
  code=0
  "$@" || code=$?
  if [ "$code" -ne 0 ]; then
    printf "amnezia_control_cleanup step=%s exit_code=%s\n" "$label" "$code" >&2
    [ "$rc" -ne 0 ] || rc=$code
  fi
}
step disable systemctl disable --now subyard-amnezia-control.service
step unlink unlink /etc/systemd/system/subyard-amnezia-control.service
step reload systemctl daemon-reload
step guest-directory find "$1" -depth -delete
exit "$rc"
'
cleanup_acceptance_resources() {
  local cleanup_rc=0 vm command rc
  if [ -n "$LEASE_KEEPER_PID" ]; then
    kill "$LEASE_KEEPER_PID" >/dev/null 2>&1
    timeout --foreground --signal=KILL 2 tail --pid="$LEASE_KEEPER_PID" -f /dev/null >/dev/null 2>&1
    kill -KILL "$LEASE_KEEPER_PID" >/dev/null 2>&1
  fi
  for vm in "${!GUEST_DIRS[@]}"; do
    rc=0
    command="$(quote_ssh_command sudo -n find "${GUEST_DIRS[$vm]}" -depth -delete)"
    if { [ "$vm" = 1 ] && [ "$CONTROL_SERVER_CREATED" = 1 ]; } \
      || { [ "$vm" = 2 ] && [ "$HTTPS_SERVER_CREATED" = 1 ]; }; then
      command="$(quote_ssh_command sudo -n sh -ceu "$CONTROL_SERVER_CLEANUP" sh "${GUEST_DIRS[$vm]}")"
    fi
    case "${GUEST_DIRS[$vm]}" in
      /var/tmp/subyard-worktree.*)
        timeout --foreground --signal=TERM --kill-after=2 8 ssh -F "$CLIENT_CONFIG" -T "e2e-vm-$vm" -- "$command" \
          </dev/null >/dev/null 2>&1 || rc=$? ;;
      *) rc=1 ;;
    esac
    # Release acceptance counts the lease only after each staged VM's cleanup succeeded.
    lane_record "$LEASE_SLOT" cleaned "vm=$vm" "exit_code=$rc"
    [ "$rc" = 0 ] || cleanup_rc=3
  done
  # The original facade retains release authentication and response handling.
  # shellcheck disable=SC2317
  ssh() { timeout --foreground --signal=TERM --kill-after=2 65 ssh "$@"; }
  release_lease || cleanup_rc=3
  unset -f ssh
  find "$LOCAL_TEMP" -depth -delete >/dev/null 2>&1 || cleanup_rc=3
  return "$cleanup_rc"
}
cleanup_acceptance() {
  local original=$? capture_rc=0 cleanup_rc=0 cleanup_pid started=$SECONDS
  trap - EXIT
  # A second signal (including the enclosing work deadline) must leave the
  # bounded capture/cleanup grace intact. Their native KILL limits still apply.
  trap '' INT TERM
  set +e
  diagnose_failure "$original" || capture_rc=$?
  # One owned process group gives the entire cleanup a hard 95-second ceiling.
  # Native cleanup timeouts stay in this group so the ceiling also fences children.
  set -m
  cleanup_acceptance_resources &
  cleanup_pid=$!
  set +m
  if timeout --signal=KILL 95 tail --pid="$cleanup_pid" -f /dev/null >/dev/null 2>&1; then
    wait "$cleanup_pid" 2>/dev/null || cleanup_rc=3
  else
    kill -KILL -- "-$cleanup_pid" >/dev/null 2>&1
    wait "$cleanup_pid" 2>/dev/null
    cleanup_rc=3
  fi
  release_run_temp || cleanup_rc=3
  install -m 0600 /dev/null "$OUTPUT/result"
  printf 'original_exit_code=%s\ncapture_exit_code=%s\ncleanup_exit_code=%s\n' \
    "$original" "$capture_rc" "$cleanup_rc" >"$OUTPUT/result"
  printf 'AMNEZIA_RESULT original_exit_code=%s capture_exit_code=%s cleanup_exit_code=%s duration_seconds=%s evidence=%s\n' \
    "$original" "$capture_rc" "$cleanup_rc" "$((SECONDS - started))" "$OUTPUT"
  [ "$original" -eq 0 ] || exit "$original"
  [ "$capture_rc" -eq 0 ] || exit 1
  exit "$cleanup_rc"
}
trap cleanup_acceptance EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
acquire_lease
start_lease_keeper

bundle="$LOCAL_TEMP/worktree.tar.gz"
build_bundle "$ROOT" "$bundle"
bundle_hash="$(sha256sum "$bundle" | awk '{print $1}')"
printf 'amnezia_source_bundle_sha256=%s base_fingerprint=%s lane=%s\n' "$bundle_hash" "$BASE_FINGERPRINT" "$lane"
prepare_guest 1 "$bundle" "$bundle_hash"
prepare_guest 2 "$bundle" "$bundle_hash"

prepare_control_listener() {
  # The persistent unit returns after the owner-host reboots exercised by this lane.
  guest 1 sudo -n bash -ceu '
    unit=/etc/systemd/system/subyard-amnezia-control.service
    if [ -e "$unit" ] || [ -L "$unit" ]; then
      printf "amnezia-control: refusing an existing listener unit: %s\n" "$unit" >&2
      exit 1
    fi
    cat > "$unit" <<EOF
[Unit]
StartLimitIntervalSec=0
After=network-online.target
Wants=network-online.target
[Service]
Type=notify
Restart=on-failure
RestartSec=1
RuntimeDirectory=subyard-amnezia-control
RuntimeDirectoryMode=0700
ExecStartPre=/bin/sh -ec "/usr/sbin/ip -4 route add $3/32 via $4 proto static && touch /run/subyard-amnezia-control/network-created"
ExecStart=/usr/bin/python3 $1 serve $2
ExecStopPost=/bin/sh -ec "if test -f /run/subyard-amnezia-control/network-created; then /usr/sbin/ip -4 route del $3/32 via $4 proto static; fi"
[Install]
WantedBy=multi-user.target
EOF
    chmod 0644 "$unit"
  ' sh "${GUEST_DIRS[1]}/src/config/profiles/amnezia/tests/e2e/control-probe.py" "${VM_IP[1]}" \
    "$HTTPS_PROBE_IP" "${VM_IP[2]}" </dev/null || return
  CONTROL_SERVER_CREATED=1
  guest 1 sudo -n sh -ceu 'systemctl daemon-reload; systemctl enable --now subyard-amnezia-control.service' </dev/null
}
prepare_control_listener

prepare_https_listener() {
  guest 2 bash -ceu '
    unit=/etc/systemd/system/subyard-amnezia-control.service
    if [ -e "$unit" ] || [ -L "$unit" ]; then
      printf "amnezia-control: refusing an existing listener unit: %s\n" "$unit" >&2
      exit 1
    fi
    umask 077
    openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj /CN=subyard-amnezia-fixture \
      -addext "subjectAltName=IP:$2" -keyout "$3/https-key.pem" -out "$3/https-cert.pem" 2>/dev/null
    cat > "$unit" <<EOF
[Unit]
After=network-online.target
Wants=network-online.target
[Service]
Type=notify
RuntimeDirectory=subyard-amnezia-control
RuntimeDirectoryMode=0700
ExecStartPre=/bin/sh -ec "/usr/sbin/ip -4 address add $2/32 dev lo label lo:amnezia && touch /run/subyard-amnezia-control/network-created"
ExecStart=/usr/bin/python3 $1 serve $2 $3/https-cert.pem $3/https-key.pem
ExecStopPost=/bin/sh -ec "if test -f /run/subyard-amnezia-control/network-created; then /usr/sbin/ip -4 address flush dev lo to $2/32 label lo:amnezia; fi"
[Install]
WantedBy=multi-user.target
EOF
    chmod 0644 "$unit"
  ' sh "${GUEST_DIRS[2]}/src/config/profiles/amnezia/tests/e2e/control-probe.py" \
    "$HTTPS_PROBE_IP" "${GUEST_DIRS[2]}" </dev/null || return
  HTTPS_SERVER_CREATED=1
  guest 2 sh -ceu 'systemctl daemon-reload; systemctl enable --now subyard-amnezia-control.service' </dev/null
}

owner_phase() {
  local phase="$1" directory="${GUEST_DIRS[1]}" command
  shift
  printf 'amnezia_acceptance_stage=owner-%s\n' "$phase"
  write_guest_command 1 "$directory" bash config/profiles/amnezia/tests/e2e/owner.sh "$phase" "$@" \
    | guest 1 dd "of=$directory/run.sh" status=none
  guest 1 chmod 0700 "$directory/run.sh" </dev/null
  if [ "$phase" = recovery-state-mount ]; then
    # Bound the native controller transport, including an unresponsive SSH session.
    command="$(quote_ssh_command timeout --signal=TERM --kill-after=5 1800 "$directory/run.sh")"
    timeout --signal=TERM --kill-after=5 1810 ssh -F "$CLIENT_CONFIG" -T e2e-vm-1 -- "$command" </dev/null
  else
    guest 1 "$directory/run.sh" </dev/null
  fi
  printf 'amnezia_acceptance_stage=owner-%s result=pass\n' "$phase"
}

client_probe() {
  printf 'amnezia_acceptance_stage=client-probe\n'
  guest 2 env SUBYARD_E2E_VM=2 bash "${GUEST_DIRS[2]}/src/config/profiles/amnezia/tests/e2e/client.sh" \
    probe --client "${1:-two}" --owner-ip "${VM_IP[1]}" --owner-port 22 --private-ip "${VM_IP[2]}" \
    --https-ip "$HTTPS_PROBE_IP" --https-cert "${GUEST_DIRS[2]}/https-cert.pem" </dev/null
}

client_denied() {
  printf 'amnezia_acceptance_stage=client-denied\n'
  guest 2 env SUBYARD_E2E_VM=2 bash "${GUEST_DIRS[2]}/src/config/profiles/amnezia/tests/e2e/client.sh" \
    denied --client "${1:-two}" </dev/null
}

client_reboot_traffic() {
  printf 'amnezia_acceptance_stage=client-reboot-traffic\n'
  guest 2 env SUBYARD_E2E_VM=2 bash "${GUEST_DIRS[2]}/src/config/profiles/amnezia/tests/e2e/client.sh" \
    reboot-traffic </dev/null
}

native_app() {
  printf 'amnezia_acceptance_stage=native-app-%s\n' "$1"
  guest 2 env SUBYARD_E2E_VM=2 bash "${GUEST_DIRS[2]}/src/config/profiles/amnezia/tests/e2e/native-app.sh" "$@" </dev/null
}

# Direct SSH through the advertised port: the app's own administration path, without its GUI.
native_admin() {
  printf 'amnezia_acceptance_stage=native-%s\n' "$1"
  guest 2 env SUBYARD_E2E_VM=2 bash "${GUEST_DIRS[2]}/src/config/profiles/amnezia/tests/e2e/client.sh" \
    "$1" --owner-ip "${VM_IP[1]}" --owner-port 2226 </dev/null
}

xray_client() {
  printf 'amnezia_acceptance_stage=xray-client-%s-%s\n' "$1" "$2"
  guest 2 env SUBYARD_E2E_VM=2 bash "${GUEST_DIRS[2]}/src/config/profiles/amnezia/tests/e2e/xray-client.sh" \
    "$1" --client "$2" --owner-ip "${VM_IP[1]}" --owner-port 443 \
    --https-ip "$HTTPS_PROBE_IP" --https-cert "${GUEST_DIRS[2]}/https-cert.pem" --private-ip "${VM_IP[2]}" </dev/null
}

# XRay beside AmneziaWG: explicit up, stock-app install and settings, two native
# exports, revocation, a yard restart and an explicit down.
xray_scenario() {
  owner_phase xray-up
  native_app xray-install --port 443
  native_app xray-configure --site "$XRAY_SITE"
  native_app xray-share --name xray-one --output-file /var/tmp/subyard-amnezia-client/xray-one.json
  native_app xray-share --name xray-two --output-file /var/tmp/subyard-amnezia-client/xray-two.json
  owner_phase xray-enabled
  xray_client probe one
  xray_client probe two
  native_app revoke --name xray-one --protocol XRay
  xray_client denied one
  xray_client probe two
  owner_phase xray-restart
  xray_client probe two
  owner_phase xray-down
  xray_client denied two
}

prepare_native_server() {
  printf 'amnezia_acceptance_stage=protected-admin-transfer\n'
  guest 2 bash -ceu '
    directory=/var/tmp/subyard-amnezia-client
    [ ! -e "$directory" ] && [ ! -L "$directory" ]
    install -d -o 0 -g 0 -m 0700 "$directory"
    export DEBIAN_FRONTEND=noninteractive
    apt-get update -qq
    apt-get install -y -qq docker.io curl openssh-client >/dev/null
    systemctl start docker
  ' </dev/null
  guest 1 incus exec yard-vpn-e2e --project subyard-vpn-e2e -- \
    cat /srv/amnezia/admin.key </dev/null \
    | guest 2 bash -ceu '
        destination=/var/tmp/subyard-amnezia-client/admin.key
        install -D -o 0 -g 0 -m 0600 /dev/stdin "$destination"
        test -s "$destination"
      '
  native_app install
  native_app setup --host "${VM_IP[1]}" --ssh-port 2226 --user amnezia \
    --key-file /var/tmp/subyard-amnezia-client/admin.key --udp-port 51820
}

prepare_native_exports() {
  prepare_native_server
  native_app share --name acceptance-one --output-file /var/tmp/subyard-amnezia-client/client-one.conf
  native_app share --name acceptance-two --output-file /var/tmp/subyard-amnezia-client/client-two.conf
  guest 2 python3 - <<'PYCLIENTS'
from pathlib import Path
root = Path('/var/tmp/subyard-amnezia-client')
def identity(name):
    values = dict((key.strip(), value.strip()) for key, value in
                  (line.split('=', 1) for line in (root / ('client-' + name + '.conf')).read_text().splitlines() if '=' in line))
    return tuple(values[key].strip() for key in ('PrivateKey', 'Address'))
one, two = identity('one'), identity('two')
assert all(left != right for left, right in zip(one, two)), 'native clients do not have independent identities'
print('ok: two native clients have independent keys and addresses')
PYCLIENTS
}

prepare_native_clients() {
  prepare_native_exports
  prepare_https_listener
  # Transfer the exact native image by a temporary tag: image IDs depend on the
  # source daemon's image store and need not resolve in the destination daemon.
  guest 1 incus exec yard-vpn-e2e --project subyard-vpn-e2e -- sh -ceu '
    reference=subyard-amnezia-e2e/native:source
    if docker image inspect "$reference" >/dev/null 2>&1; then
      printf "native image transfer reference already exists\n" >&2
      exit 1
    fi
    image="$(docker inspect --format "{{.Image}}" amnezia-awg2)"
    docker image tag "$image" "$reference"
    cleanup_reference() { docker image rm "$reference" >/dev/null; }
    trap cleanup_reference EXIT
    [ "$(docker image inspect --format "{{.Id}}" "$reference")" = "$image" ]
    docker image save "$reference"
  ' </dev/null | guest 2 docker image load >/dev/null
  guest 2 bash -ceu '
    docker image inspect --format "{{.Id}}" subyard-amnezia-e2e/native:source \
      | install -D -o 0 -g 0 -m 0600 /dev/stdin /var/tmp/subyard-amnezia-client/image
  ' </dev/null
  guest 1 incus exec yard-vpn-e2e --project subyard-vpn-e2e -- \
    docker exec amnezia-awg2 ip -4 -j address show dev awg0 </dev/null \
    | guest 2 python3 -c 'import json,os,sys; path="/var/tmp/subyard-amnezia-client/tunnel-ip"; fd=os.open(path,os.O_WRONLY|os.O_CREAT|os.O_EXCL,0o600); os.fchmod(fd,0o600); os.write(fd,(json.load(sys.stdin)[0]["addr_info"][0]["local"]+"\n").encode()); os.close(fd)'
  client_probe one
  client_probe two
  native_app revoke --name acceptance-one
  client_denied one
  client_probe two
  owner_phase native-baseline
  native_admin admin-baseline
}

reboot_owner() {
  local before after state command rc started slow=0 down=0 verified_boot=''
  printf 'amnezia_acceptance_stage=owner-host-reboot\n'
  before="$(guest 1 cat /proc/sys/kernel/random/boot_id </dev/null)" || {
    rc=$?
    owner_boot_evidence || true
    return "$rc"
  }
  # A running operation can hold up the shutdown of Incus.
  guest 1 incus operation list --all-projects </dev/null || true
  timeout --foreground 20 ssh -F "$CLIENT_CONFIG" -T \
    -o ConnectTimeout=3 -o ConnectionAttempts=1 \
    e2e-vm-1 -- sudo -n systemctl reboot </dev/null >/dev/null 2>&1 || true
  for _ in $(seq 1 60); do
    if ! timeout --foreground 5 ssh -F "$CLIENT_CONFIG" -T \
      -o ConnectTimeout=2 -o ConnectionAttempts=1 e2e-vm-1 -- true \
      </dev/null >/dev/null 2>&1; then down=1; break; fi
    sleep 1
  done
  if [ "$down" = 0 ]; then
    owner_boot_evidence || true
    die 'owner host did not go down for reboot'
  fi
  # SSH can answer before systemd has finished booting. Keep the candidate already
  # staged on persistent /var/tmp and only poll read-only boot state here.
  command="$(quote_ssh_command sh -c 'printf "BootID="; cat /proc/sys/kernel/random/boot_id && exec systemctl is-system-running')"
  # Wait longer than the 600-second stop limit of incus-startup.service: only a VM that
  # comes back can show what held up its shutdown.
  started="$SECONDS"
  while [ "$((SECONDS - started))" -lt 720 ]; do
    rc=0
    state="$(timeout --foreground 6 ssh -F "$CLIENT_CONFIG" -T \
      -o ConnectTimeout=3 -o ConnectionAttempts=1 e2e-vm-1 -- \
      "$command" </dev/null 2>/dev/null)" || rc=$?
    after="${state%%$'\n'*}"
    if [[ "$after" = BootID=?* ]] && [ "${after#BootID=}" != "$before" ]; then
      # Start the reconciliation deadline at the first sight of the new boot.
      # A queued unit can keep systemd in "starting" past that deadline.
      if [ "$after" != "$verified_boot" ]; then
        [ "$((SECONDS - started))" -le 210 ] || slow=1
        (verify_boot_result "${after#BootID=}") || { rc=$?; owner_boot_evidence || true; return "$rc"; }
        verified_boot="$after"
        started="$SECONDS"
      fi
      case "${state#*$'\n'}:$rc" in
        running:0|degraded:1)
          [ "$slow" = 1 ] || return 0
          owner_boot_evidence || true
          die 'owner host needed more than 210 seconds to restart' ;;
      esac
    fi
    sleep 1
  done
  owner_boot_evidence || true
  die 'owner host did not return with a new boot ID and ready systemd'
}

# Print bounded owner boot evidence after a failed reboot check. Send the probe inline
# and mask IPv4 addresses.
owner_boot_evidence() {
  local command attempt
  command="$(quote_ssh_command sudo -n bash -c '
    journalctl --list-boots --no-pager | tail -n 3
    cut -d" " -f1 /proc/uptime
    free -m
    journalctl -b -1 -o short-monotonic --no-pager | tail -n 120
    journalctl -b -k -o short-monotonic --no-pager \
      | grep -iE "out of memory|oom|killed process|link is (down|up)|carrier|reset" | tail -n 30
    journalctl -b -o short-monotonic --no-pager -u ssh.service -u ssh.socket \
      -u subyard-power-reconcile.service -u systemd-networkd.service -u networking.service \
      -u incus.service -u incus.socket -u cloud-init.service -u cloud-final.service | tail -n 150
    systemctl list-jobs --no-pager | sed -n "1,30p"
  ')" || return 0
  printf 'amnezia_acceptance_stage=owner-boot-evidence\n' >&2
  for attempt in 1 2 3; do
    timeout --foreground --signal=KILL 30 ssh -F "$CLIENT_CONFIG" -T \
      -o ConnectTimeout=5 -o ConnectionAttempts=1 e2e-vm-1 -- "$command" </dev/null 2>&1 \
      | sed -E 's/[0-9]{1,3}(\.[0-9]{1,3}){3}/IPV4/g; s/^/amnezia_owner_boot: /' | { head -c 65536 && cat >/dev/null; } >&2 && return 0
    printf 'amnezia_owner_boot_evidence_attempt=%s failed\n' "$attempt" >&2
    sleep 5
  done
}

verify_boot_result() {
  local boot="${1:?expected boot ID is required}"
  local state started rc command uptime _ now remaining active sub result status
  local policy_deadline=0 local_deadline=0
  # Match P0's 900-second fixture observation policy, anchored to the first
  # current-boot service start. The native 120-second attempt can retry exit 75.
  IFS=' ' read -r uptime _ < /proc/uptime || return 2
  # SSH can return while the unit is still queued behind network-online/Incus.
  # Match P0's separate, fixed 30-second wait for its first current-boot start.
  local_deadline=$((${uptime%%.*} + 30))
  command="$(quote_ssh_command sh -ceu '
    printf "BootID="
    cat /proc/sys/kernel/random/boot_id
    systemctl show subyard-power-reconcile.service \
      --property=LoadState --property=ActiveState --property=SubState \
      --property=Result --property=ExecMainStatus \
      --property=ExecMainStartTimestampMonotonic
    printf "BootUptimeSeconds="
    cut -d. -f1 /proc/uptime
  ')" || return 2
  printf 'amnezia_acceptance_stage=verify-boot-result\n'
  while :; do
    rc=0
    IFS=' ' read -r uptime _ < /proc/uptime || return 2
    now="${uptime%%.*}"
    remaining=$((local_deadline - now))
    [ "$remaining" -gt 0 ] || die 'boot power reconciliation observation deadline expired'
    [ "$remaining" -le 10 ] || remaining=10
    # Let ssh's 3-second ConnectTimeout fire first; the next pass reports the deadline.
    [ "$remaining" -ge 4 ] || remaining=4
    state="$(timeout --foreground --signal=KILL "$remaining" ssh -F "$CLIENT_CONFIG" -T \
      -o ConnectTimeout=3 -o ConnectionAttempts=1 -o ServerAliveInterval=2 -o ServerAliveCountMax=2 \
      e2e-vm-1 -- "$command" </dev/null)" || rc=$?
    if [ "$rc" -ne 0 ]; then
      printf 'amnezia_acceptance_boot_state_read_exit=%s\n' "$rc" >&2
      # SSH's own failure (255) during early boot is transient; the deadline bounds it.
      [ "$rc" -eq 255 ] || return "$rc"
      sleep 1
      continue
    fi
    # A retried read must still observe the boot the caller verified.
    [ "$(sed -n 's/^BootID=//p' <<<"$state")" = "$boot" ] \
      || die 'owner host rebooted again during boot power reconciliation observation'
    started="$(sed -n 's/^ExecMainStartTimestampMonotonic=//p' <<<"$state")"
    uptime="$(sed -n 's/^BootUptimeSeconds=//p' <<<"$state")"
    if [ "$policy_deadline" -eq 0 ] && [ "$started" = 0 ] \
      && [[ "$uptime" =~ ^(0|[1-9][0-9]{0,11})$ ]] \
      && [ "$(sed -n 's/^LoadState=//p' <<<"$state")" = loaded ] \
      && [ "$(sed -n 's/^ActiveState=//p' <<<"$state")" = inactive ] \
      && [ "$(sed -n 's/^SubState=//p' <<<"$state")" = dead ] \
      && [ "$(sed -n 's/^Result=//p' <<<"$state")" = success ] \
      && [ "$(sed -n 's/^ExecMainStatus=//p' <<<"$state")" = 0 ]; then
      IFS=' ' read -r uptime _ < /proc/uptime || return 2
      [ "${uptime%%.*}" -lt "$local_deadline" ] \
        || die 'boot power reconciliation did not start before its observation deadline'
      sleep 1
      continue
    fi
    grep -Fxq 'LoadState=loaded' <<<"$state" \
      && [[ "$started" =~ ^[1-9][0-9]{0,17}$ ]] && [[ "$uptime" =~ ^(0|[1-9][0-9]{0,11})$ ]] \
      && [ "$((started / 1000000))" -le "$uptime" ] \
      || die 'boot power reconciliation current-boot state is unavailable or invalid'
    if [ "$policy_deadline" -eq 0 ]; then
      policy_deadline=$(((started + 999999) / 1000000 + 900))
      remaining=$((policy_deadline - uptime))
      [ "$remaining" -ge 0 ] || remaining=0
      # This never resets when exit 75 schedules another native attempt.
      IFS=' ' read -r uptime _ < /proc/uptime || return 2
      local_deadline=$((${uptime%%.*} + remaining))
      uptime="$(sed -n 's/^BootUptimeSeconds=//p' <<<"$state")"
    fi
    if grep -Fxq 'LoadState=loaded' <<<"$state" \
      && grep -Fxq 'ActiveState=inactive' <<<"$state" \
      && grep -Fxq 'SubState=dead' <<<"$state" \
      && grep -Fxq 'Result=success' <<<"$state" \
      && grep -Fxq 'ExecMainStatus=0' <<<"$state" \
      && [[ "$started" =~ ^[1-9][0-9]*$ ]]; then
      printf '%s\n' "$state"
      return 0
    fi
    if [ "$uptime" -ge "$policy_deadline" ]; then
      printf '%s\n' "$state"
      die 'boot power reconciliation did not succeed in the current boot'
    fi
    active="$(sed -n 's/^ActiveState=//p' <<<"$state")"
    sub="$(sed -n 's/^SubState=//p' <<<"$state")"
    result="$(sed -n 's/^Result=//p' <<<"$state")"
    status="$(sed -n 's/^ExecMainStatus=//p' <<<"$state")"
    case "$active/$sub/$result/$status" in
      activating/start/success/0 | active/running/success/0 | activating/auto-restart/success/75 | activating/auto-restart/exit-code/75) ;;
      *) printf '%s\n' "$state"; die 'boot power reconciliation has no pending retry or terminal success' ;;
    esac
    sleep 1
  done
}

# A VPN yard of 0.38.0 with two native clients updates to the candidate, directly or through
# 0.39.0, and keeps its route, port, server keys and clients without an operator step.
if [ "$lane" = published ] || [ "$lane" = published-hop ]; then
  owner_phase published-init 0.38.0
  prepare_native_clients
  [ "$lane" = published ] || owner_phase published-update 0.39.0
  owner_phase published-update
  native_admin admin-check
  client_probe
  client_denied one
  for client in one two; do
    guest 2 env SUBYARD_E2E_VM=2 bash "${GUEST_DIRS[2]}/src/config/profiles/amnezia/tests/e2e/client.sh" cleanup --client "$client" </dev/null
  done
  native_app close
  printf 'amnezia_acceptance=result-pass source_bundle_sha256=%s lane=%s\n' "$bundle_hash" "$lane"
  exit 0
fi
# A fresh dev session receives product platform enrollment for the remaining commands.
owner_phase bootstrap
if [ "$lane" = disabled ] || [ "$lane" = reconnect ]; then
  owner_phase init-isolated
else
  owner_phase init
fi
if [ "$lane" = setup ]; then
  prepare_native_server
  native_app close
  printf 'amnezia_acceptance=result-pass source_bundle_sha256=%s lane=%s\n' "$bundle_hash" "$lane"
  exit 0
fi
if [ "$lane" = share ]; then
  prepare_native_exports
  native_app discover --name acceptance-two
  native_app close
  printf 'amnezia_acceptance=result-pass source_bundle_sha256=%s lane=%s\n' "$bundle_hash" "$lane"
  exit 0
fi
if [ "$lane" = xray ]; then
  prepare_native_server
  prepare_https_listener
  xray_scenario
  native_app close
  printf 'amnezia_acceptance=result-pass source_bundle_sha256=%s lane=%s\n' "$bundle_hash" "$lane"
  exit 0
fi
prepare_native_clients
if [ "$lane" = full ]; then
  xray_scenario
  client_probe
fi
if [ "$lane" = maintenance ]; then
  # Stock server maintenance: the host firewall script's raw-table rule beside the
  # profile policy, then the app's package update across Docker and containerd upgrades.
  owner_phase host-firewall
  native_admin admin-check
  client_probe
  client_denied one
  owner_phase host-firewall-clear
  owner_phase packages-stale
  client_probe
  native_app update-packages
  owner_phase packages-current
  native_admin admin-check
  client_probe
  client_denied one
  native_app discover --name acceptance-two
  for client in one two; do
    guest 2 env SUBYARD_E2E_VM=2 bash "${GUEST_DIRS[2]}/src/config/profiles/amnezia/tests/e2e/client.sh" cleanup --client "$client" </dev/null
  done
  native_app close
  printf 'amnezia_acceptance=result-pass source_bundle_sha256=%s lane=%s\n' "$bundle_hash" "$lane"
  exit 0
fi
if [ "$lane" = resources ] || [ "$lane" = full ]; then
  owner_phase resources
  client_probe
  owner_phase priority-neutral
  owner_phase priority-start 100
  client_probe
  owner_phase priority-finish 100
  owner_phase priority-high
  owner_phase priority-start 1000
  client_probe
  owner_phase priority-finish 1000
  owner_phase priority-guard
  client_probe
fi
if [ "$lane" = resources ]; then
  printf 'amnezia_acceptance_stage=free-page-reporting-before-reboot\n'
  guest 1 env SUBYARD_E2E_VM=1 bash "${GUEST_DIRS[1]}/src/dev/e2e/vm-page-reporting.sh" \
    subyard-vpn-e2e yard-vpn-e2e </dev/null
  owner_phase restart-enabled
  client_probe
  client_reboot_traffic
  reboot_owner
  owner_phase verify-enabled
  native_admin admin-check
  client_probe
  printf 'amnezia_acceptance_stage=free-page-reporting-after-reboot\n'
  guest 1 env SUBYARD_E2E_VM=1 bash "${GUEST_DIRS[1]}/src/dev/e2e/vm-page-reporting.sh" \
    subyard-vpn-e2e yard-vpn-e2e </dev/null
  for client in one two; do
    guest 2 env SUBYARD_E2E_VM=2 bash "${GUEST_DIRS[2]}/src/config/profiles/amnezia/tests/e2e/client.sh" cleanup --client "$client" </dev/null
  done
  native_app close
  printf 'amnezia_acceptance=result-pass source_bundle_sha256=%s lane=%s\n' "$bundle_hash" "$lane"
  exit 0
fi
owner_phase admin-down
client_probe
owner_phase admin-up
native_admin admin-check
if [ "$lane" = full ]; then
  owner_phase deselect
  client_denied
  owner_phase reselect
  client_probe
fi
owner_phase isolation
client_probe
if [ "$lane" = recovery ] || [ "$lane" = full ]; then
  owner_phase recovery-state-mount
  client_probe
  owner_phase recovery-agent-loss
  native_admin admin-check
  client_probe
fi
if [ "$lane" = recovery ]; then
  native_app discover --name acceptance-two
  for client in one two; do
    guest 2 env SUBYARD_E2E_VM=2 bash "${GUEST_DIRS[2]}/src/config/profiles/amnezia/tests/e2e/client.sh" cleanup --client "$client" </dev/null
  done
  native_app close
  printf 'amnezia_acceptance=result-pass source_bundle_sha256=%s lane=%s\n' "$bundle_hash" "$lane"
  exit 0
fi
if [ "$lane" = full ]; then
  printf 'amnezia_acceptance_stage=free-page-reporting-before-reboot\n'
  guest 1 env SUBYARD_E2E_VM=1 bash "${GUEST_DIRS[1]}/src/dev/e2e/vm-page-reporting.sh" \
    subyard-vpn-e2e yard-vpn-e2e </dev/null
  owner_phase repeat
  client_probe
  owner_phase work-load
  client_probe
  owner_phase work-stop
  client_probe
fi
if [ "$lane" != disabled ] && [ "$lane" != reconnect ]; then
  if [ "$lane" = startup ]; then
    owner_phase repeat
  fi
  owner_phase restart-enabled
  client_probe
  client_reboot_traffic
  reboot_owner
  owner_phase verify-enabled
  native_admin admin-check
  client_probe
  if [ "$lane" != startup ]; then
    printf 'amnezia_acceptance_stage=free-page-reporting\n'
    guest 1 env SUBYARD_E2E_VM=1 bash "${GUEST_DIRS[1]}/src/dev/e2e/vm-page-reporting.sh" \
      subyard-vpn-e2e yard-vpn-e2e </dev/null
    owner_phase isolation-off
    client_probe
    client_reboot_traffic
    reboot_owner
    owner_phase verify-enabled
    native_admin admin-check
    client_probe
  fi
fi
owner_phase down
client_denied
if [ "$lane" != reconnect ]; then
  owner_phase restart-disabled
fi
client_reboot_traffic
reboot_owner
owner_phase verify-disabled
client_denied
if [ "$lane" = reconnect ] || [ "$lane" = full ]; then
  # Prove that packets sent while disabled created the stale pre-NAT flow.
  # Print only its presence, never connection tuples.
  guest 1 bash -ceu '
    endpoint="$1"
    entries="$(conntrack -L -f ipv4 -p udp --orig-dst "$endpoint" \
      --orig-port-dst 51820 --reply-src "$endpoint" 2>/dev/null)"
    [ -n "$entries" ] || { printf "expected stale untranslated UDP flow\n" >&2; exit 1; }
    printf "ok: stale untranslated UDP flow present before explicit up\n"
  ' -- "${VM_IP[1]}" </dev/null
fi
owner_phase up
native_admin admin-check
# The one stock-app reconnection: the original saved entry after an app restart.
native_app discover --name acceptance-two
client_probe
for client in one two; do
  guest 2 env SUBYARD_E2E_VM=2 bash "${GUEST_DIRS[2]}/src/config/profiles/amnezia/tests/e2e/client.sh" cleanup --client "$client" </dev/null
done
native_app close
printf 'amnezia_acceptance=result-pass source_bundle_sha256=%s lane=%s\n' "$bundle_hash" "$lane"
