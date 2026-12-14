#!/usr/bin/env bash
# Disposable VM2 client proof for the profile-owned XRay endpoint.
# The native application exports each client as an Xray-core JSON; it is never printed here.
set -euo pipefail

CONFIG_DIR=/var/tmp/subyard-amnezia-client
# Pinned Xray-core client; the stock app's server speaks the same VLESS XHTTP Reality.
XRAY_VERSION=26.10.31
XRAY_SHA256=e4bd9119f50ae7c41658b1abd0679ae06f98bd864a2907ff33f2f2cf7081b214
XRAY_DIR="$CONFIG_DIR/xray-core"

die() { printf 'amnezia-xray-client: %s\n' "$*" >&2; exit 1; }
usage() {
  printf 'Usage: %s probe|denied --client one|two --owner-ip IPV4 --owner-port PORT --https-ip IPV4 [--https-cert PATH --private-ip IPV4]\n' "$0"
}
[ "${SUBYARD_E2E_VM:-}" = 2 ] && [ -r /run/subyard-e2e-lease.json ] \
  || die 'run only on allocated VM2'
[ "$(id -u)" = 0 ] || die 'run as root inside allocated VM2'

mode="${1:-}"
[ "$#" = 0 ] || shift
client='' owner_ip='' owner_port='' https_ip='' https_cert='' private_ip=''
while [ "$#" -gt 0 ]; do
  case "$1" in
    --client) [ "$#" -ge 2 ] || die '--client needs one or two'; client="$2"; shift 2 ;;
    --owner-ip) [ "$#" -ge 2 ] || die '--owner-ip needs a value'; owner_ip="$2"; shift 2 ;;
    --owner-port) [ "$#" -ge 2 ] || die '--owner-port needs a value'; owner_port="$2"; shift 2 ;;
    --https-ip) [ "$#" -ge 2 ] || die '--https-ip needs a value'; https_ip="$2"; shift 2 ;;
    --https-cert) [ "$#" -ge 2 ] || die '--https-cert needs a path'; https_cert="$2"; shift 2 ;;
    --private-ip) [ "$#" -ge 2 ] || die '--private-ip needs a value'; private_ip="$2"; shift 2 ;;
    *) usage; die 'unknown argument' ;;
  esac
done
case "$mode" in probe|denied) ;; *) usage; exit 2 ;; esac
case "$client" in one|two) ;; *) die 'client must be one or two' ;; esac
python3 - "$owner_ip" "$https_ip" ${private_ip:+"$private_ip"} <<'PYADDR' || die 'probe address must be IPv4'
import ipaddress, sys
for value in sys.argv[1:]:
    ipaddress.IPv4Address(value)
PYADDR
[[ "$owner_port" =~ ^[0-9]{1,5}$ ]] && [ "$owner_port" -ge 1 ] && [ "$owner_port" -le 65535 ] \
  || die 'owner XRay port is invalid'
if [ "$mode" = probe ]; then
  [ -f "$https_cert" ] && [ ! -L "$https_cert" ] && [ -n "$private_ip" ] \
    || die 'probe requires the owned HTTPS certificate and a private address'
fi
CONFIG="$CONFIG_DIR/xray-$client.json"
[ ! -L "$CONFIG_DIR" ] && [ "$(stat -c '%u:%a:%F' "$CONFIG_DIR")" = '0:700:directory' ] \
  || die 'client directory must be root-owned mode 0700'
[ ! -L "$CONFIG" ] && [ "$(stat -c '%u:%a:%F' "$CONFIG")" = '0:600:regular file' ] \
  || die 'client configuration must be root-owned mode 0600'

if [ ! -x "$XRAY_DIR/xray" ]; then
  archive="$CONFIG_DIR/xray-core-$XRAY_VERSION.zip"
  command -v unzip >/dev/null 2>&1 || {
    export DEBIAN_FRONTEND=noninteractive
    apt-get install -y -qq unzip >/dev/null
  }
  curl -fsSL --retry 3 -o "$archive" \
    "https://github.com/XTLS/Xray-core/releases/download/v$XRAY_VERSION/Xray-linux-64.zip" \
    || die 'could not download the pinned Xray-core client'
  printf '%s  %s\n' "$XRAY_SHA256" "$archive" | sha256sum -c --quiet - \
    || die 'Xray-core client archive digest mismatch'
  install -d -o 0 -g 0 -m 0700 "$XRAY_DIR"
  unzip -q -o "$archive" xray -d "$XRAY_DIR"
fi

# The export's SOCKS inbound is the client's only local entry; refuse a public listener.
socks_port="$(python3 - "$CONFIG" <<'PYSOCKS'
import json, sys
config = json.load(open(sys.argv[1]))
inbounds = [item for item in config['inbounds'] if item.get('protocol') == 'socks']
assert len(inbounds) == 1 and inbounds[0].get('listen') == '127.0.0.1'
print(int(inbounds[0]['port']))
PYSOCKS
)" || die 'client configuration has no single loopback SOCKS inbound'

reachable() { timeout 5 bash -c 'exec 3<>/dev/tcp/"$1"/"$2"' _ "$owner_ip" "$owner_port" 2>/dev/null; }
# Fixed per-client scratch names in the private directory: each run overwrites its own.
log="$CONFIG_DIR/xray-$client.log"
download="$CONFIG_DIR/xray-$client.download"
"$XRAY_DIR/xray" run -c "$CONFIG" >"$log" 2>&1 &
pid=$!
stop() { kill "$pid" 2>/dev/null || true; wait "$pid" 2>/dev/null || true; }
trap stop EXIT
for _ in $(seq 1 20); do
  timeout 1 bash -c 'exec 3<>/dev/tcp/127.0.0.1/"$1"' _ "$socks_port" 2>/dev/null && break
  kill -0 "$pid" 2>/dev/null || die 'Xray-core client exited'
  sleep 0.5
done
fetch() {
  curl -4 --noproxy '' --socks5-hostname "127.0.0.1:$socks_port" -fsS --max-time "$1" \
    --cacert "$https_cert" --output "$2" --write-out '%{time_total} %{speed_download}' \
    "https://$https_ip:18081/download"
}

if [ "$mode" = denied ]; then
  # Reachable port: the server refuses this identity. Closed port: the profile dropped it.
  if reachable; then port_state=open; else port_state=closed; fi
  if curl -4 --noproxy '' --socks5-hostname "127.0.0.1:$socks_port" -ksS --max-time 15 \
      --output /dev/null "https://$https_ip:18081/download" >/dev/null 2>&1; then
    die "XRay client $client still reaches the network"
  fi
  printf 'ok: XRay client %s denied port=%s\n' "$client" "$port_state"
  exit 0
fi

reachable || die 'owner XRay port is not reachable from VM2'
metrics=''
for attempt in 1 2 3; do
  if metrics="$(fetch 45 "$download")"; then
    break
  fi
  [ "$attempt" -lt 3 ] || { grep -c '\[Error\]' "$log" >&2 || true; die 'HTTPS download through XRay failed'; }
  sleep 3
done
bytes="$(wc -c <"$download")"
[ "$bytes" -eq 1048576 ] || die 'HTTPS download through XRay was not exactly 1 MiB'
read -r seconds rate <<<"$metrics"
grep -q 'accepted tcp:' "$log" || die 'Xray-core client did not carry the request'

# The VM network boundary, as for AmneziaWG: owner management SSH, a private address
# and the VM-local Docker bridge gateway SSH, plus cloud metadata. Xray's SOCKS inbound
# accepts CONNECT before dialing, so only a server answer proves reachability.
answers() {
  python3 - "$socks_port" "$1" "$2" "$3" <<'PYSOCKS'
import socket, struct, sys
port, host, target, payload = int(sys.argv[1]), sys.argv[2], int(sys.argv[3]), sys.argv[4].encode()
connection = socket.create_connection(('127.0.0.1', port), timeout=8)
try:
    connection.sendall(b'\x05\x01\x00')
    assert connection.recv(2) == b'\x05\x00'
    connection.sendall(b'\x05\x01\x00\x01' + socket.inet_aton(host) + struct.pack('!H', target))
    reply = connection.recv(10)
    if len(reply) < 2 or reply[1] != 0:
        sys.exit(1)
    if payload:
        connection.sendall(payload)
    sys.exit(0 if connection.recv(1) else 1)
except OSError:
    sys.exit(1)
finally:
    connection.close()
PYSOCKS
}
direct() { timeout 5 bash -c 'exec 3<>/dev/tcp/"$1"/22 && head -c 4 <&3' _ "$1" 2>/dev/null | grep '^SSH-' >/dev/null; }
# A denial is evidence only for targets that answer VM2 directly. The VM-local bridge
# gateway and metadata have no VM2 control, so they are reported as no-answer.
direct "$owner_ip" || die 'VM2 cannot reach owner management SSH directly'
direct "$private_ip" || die 'VM2 cannot reach the private probe SSH directly'
for target in "$owner_ip:22:owner management" "$private_ip:22:private address" \
    '172.29.172.1:22:VM-local bridge gateway' '169.254.169.254:80:metadata'; do
  IFS=: read -r address target_port label <<<"$target"
  payload=''
  [ "$target_port" = 80 ] && payload=$'GET / HTTP/1.0\r\n\r\n'
  if answers "$address" "$target_port" "$payload"; then
    die "$label was reachable through XRay"
  fi
done
printf 'ok: XRay client %s https_bytes=%s https_seconds=%s https_bytes_per_second=%s management=denied private=denied bridge=no-answer metadata=no-answer\n' \
  "$client" "$bytes" "$seconds" "$rate"
