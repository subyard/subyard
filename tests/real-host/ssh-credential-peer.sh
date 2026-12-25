#!/usr/bin/env bash
# Opt-in credential sync contract through a real ephemeral loopback OpenSSH server.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
SSHD="${SUBYARD_REAL_SSHD:-/usr/sbin/sshd}"
TOOLS_DIR="${SUBYARD_REAL_KEYS_TOOLS_DIR:-}"
[ -x "$SSHD" ] || { printf 'ssh-credential-peer: sshd is unavailable: %s\n' "$SSHD" >&2; exit 2; }
case "$TOOLS_DIR" in /*) ;; *) printf 'ssh-credential-peer: set SUBYARD_REAL_KEYS_TOOLS_DIR\n' >&2; exit 2 ;; esac
for tool in age age-keygen sops; do
  [ -x "$TOOLS_DIR/bin/$tool" ] || { printf 'ssh-credential-peer: missing %s\n' "$tool" >&2; exit 2; }
done
for tool in ssh ssh-keygen ssh-keyscan jq git openssl; do
  command -v "$tool" >/dev/null 2>&1 || { printf 'ssh-credential-peer: %s is required\n' "$tool" >&2; exit 2; }
done
command -v go >/dev/null 2>&1 || { printf 'ssh-credential-peer: Go is required\n' >&2; exit 2; }
"$ROOT/dev/build-engine.sh" >/dev/null

TMP="$(mktemp -d)"
sshd_pid=''
cleanup() {
  if [ -n "$sshd_pid" ] && kill -0 "$sshd_pid" 2>/dev/null; then
    kill -TERM "$sshd_pid" 2>/dev/null || true
    wait "$sshd_pid" 2>/dev/null || true
  fi
  rm -rf "$TMP"
}
trap cleanup EXIT
fail() { printf 'ssh-credential-peer: %s\n' "$*" >&2; exit 1; }
# shellcheck source=tests/helpers/loopback-sshd.sh
. "$ROOT/tests/helpers/loopback-sshd.sh"
# shellcheck source=tests/helpers/test-context.sh
. "$ROOT/tests/helpers/test-context.sh"
setup_test_repository "$TMP" "$ROOT"

local_root="$TMP/local"
remote_root="$TMP/remote"
local_keys="$local_root/keys"
remote_keys="$remote_root/keys"
install -d -m 0700 \
  "$local_root/home" "$local_root/config" "$local_root/config/yards" \
  "$remote_root/home" "$remote_root/config"

bootstrap_keys() { # context-root keys-root
  HOME="$1/home" SUBYARD_OPERATOR_HOME="$1/home" SUBYARD_CONFIG_HOME="$1/config" \
    SUBYARD_HOME="$1/data" HOST_BASE="$1/host-data" RESTRICTED_DISK_PATHS="$1/host-data" \
    SUBYARD_KEYS_ROOT="$2" SUBYARD_KEYS_TOOLS_DIR="$TOOLS_DIR" \
    YARD_ENGINE_PATH="$ROOT/.build/yard" "$TMP/runtime/bin/yard" _keys-init
}
bootstrap_keys "$local_root" "$local_keys" >/dev/null
bootstrap_keys "$remote_root" "$remote_keys" >/dev/null

ssh-keygen -q -t ed25519 -N '' -f "$TMP/host-key"
ssh-keygen -q -t ed25519 -N '' -f "$TMP/client-key"
user="$(id -un)"
port=$((42000 + RANDOM % 10000))
mkdir -p "$TMP/remote-bin" "$TMP/client-bin"
ln -s "$ROOT/.build/yard" "$TMP/remote-bin/yard"
cat > "$TMP/remote-bin/bash" <<'SH'
#!/bin/sh
if [ "${1:-}" = -lc ]; then shift; exec /bin/bash -c "${1:-}"; fi
exec /bin/bash "$@"
SH
chmod 0755 "$TMP/remote-bin/bash"
cat > "$TMP/remote-command" <<EOF
#!/usr/bin/env bash
set -euo pipefail
export HOME=$remote_root/home
export SUBYARD_OPERATOR_HOME=$remote_root/home
export SUBYARD_CONFIG_HOME=$remote_root/config
export SUBYARD_HOME=$remote_root/data
export HOST_BASE=$remote_root/host-data
export RESTRICTED_DISK_PATHS=$remote_root/host-data
export SUBYARD_KEYS_ROOT=$remote_keys
export SUBYARD_KEYS_TOOLS_DIR=$TOOLS_DIR
export SUBYARD_KEYS_CONSUMER_ROOT=$remote_root/consumer
export SUBYARD_REPOSITORY_ROOT=$TMP/runtime
export SUBYARD_NO_AUDIT=1
export PATH=$TMP/remote-bin:/usr/bin:/bin
exec /bin/bash -c "\${SSH_ORIGINAL_COMMAND:?missing SSH command}"
EOF
chmod 0755 "$TMP/remote-command"
public_key="$(cat "$TMP/client-key.pub")"
printf 'restrict,command="%s" %s\n' "$TMP/remote-command" "$public_key" > "$TMP/authorized_keys"
chmod 0600 "$TMP/authorized_keys"
cat > "$TMP/sshd_config" <<EOF
Port $port
ListenAddress 127.0.0.1
HostKey $TMP/host-key
PidFile $TMP/sshd.pid
AuthorizedKeysFile $TMP/authorized_keys
StrictModes no
PasswordAuthentication no
KbdInteractiveAuthentication no
ChallengeResponseAuthentication no
UsePAM no
PermitRootLogin no
AllowUsers $user
LogLevel VERBOSE
EOF
"$SSHD" -t -f "$TMP/sshd_config"
start_loopback_sshd "$TMP" "$SSHD" "$port" \
  || fail 'ephemeral sshd did not become ready'

cat > "$TMP/ssh_config" <<EOF
Host peer-two
  HostName 127.0.0.1
  User $user
  Port $port
  IdentityFile $TMP/client-key
  IdentitiesOnly yes
  UserKnownHostsFile $TMP/known_hosts
  StrictHostKeyChecking yes
  LogLevel ERROR
EOF
cat > "$TMP/client-bin/ssh" <<EOF
#!/bin/sh
exec /usr/bin/ssh -F $TMP/ssh_config "\$@"
EOF
chmod 0755 "$TMP/client-bin/ssh"
cat > "$local_root/config/yards/remote-two.env" <<'EOF'
ACCESS_KIND=remote
OWNER_ENDPOINT=peer-two
SSH_PORT=3222
EOF

export HOME="$local_root/home"
export SUBYARD_OPERATOR_HOME="$local_root/home"
export SUBYARD_CONFIG_HOME="$local_root/config"
export SUBYARD_HOME="$local_root/data"
export HOST_BASE="$local_root/host-data"
export RESTRICTED_DISK_PATHS="$local_root/host-data"
export SUBYARD_KEYS_ROOT="$local_keys"
export SUBYARD_KEYS_TOOLS_DIR="$TOOLS_DIR"
export SUBYARD_KEYS_CONSUMER_ROOT="$local_root/consumer"
export SUBYARD_REPOSITORY_ROOT="$TMP/runtime"
export SUBYARD_NO_AUDIT=1
export PATH="$TMP/client-bin:$PATH"

"$ROOT/.build/yard" keys trust @remote-two --yes >/dev/null
jq -e '.transport=="ssh" and .dest=="peer-two" and .trusted==true' \
  "$local_keys/peers/remote-two.json" >/dev/null || fail 'controller did not retain the real SSH route'
jq -e '.transport=="inbound" and .trusted==true' "$remote_keys/peers/default.json" >/dev/null \
  || fail 'remote owner did not retain reciprocal inbound trust'

expected="$TMP/expected"
openssl genrsa -out "$expected" 2048 >/dev/null 2>&1
chmod 0600 "$expected"
"$ROOT/.build/yard" keys import "$expected" --label real-ssh --zone ssh-fixture --consumer synthetic-consumer \
  --yes >/dev/null
credential="$("$ROOT/.build/yard" keys list | awk -F '\t' '$8=="real-ssh" {print $1}')"
[ -n "$credential" ] || fail 'synthetic SSH credential was not created'
"$ROOT/.build/yard" keys sync @remote-two --now --yes >/dev/null
ssh peer-two -- bash -lc "$(printf '%q' 'yard keys materialize ssh-fixture --yes')" >/dev/null
cmp -s "$expected" "$remote_root/consumer/fixture/ssh-fixture.env" \
  || fail 'real SSH peer did not decrypt the synchronized credential'
if grep -R -E -q -- 'BEGIN (RSA )?PRIVATE KEY' "$local_keys" "$remote_keys"; then
  fail 'synthetic plaintext reached an SSH-synchronized ledger'
fi
[ "$(stat -c %a "$remote_root/consumer/fixture/ssh-fixture.env")" = 600 ] \
  || fail 'credential materialization has unsafe permissions'
openssl genrsa -out "$expected" 2048 >/dev/null 2>&1
"$ROOT/.build/yard" keys rotate "$credential" --file "$expected" --yes >/dev/null
"$ROOT/.build/yard" keys sync @remote-two --now --yes >/dev/null
cmp -s "$expected" "$remote_root/consumer/fixture/ssh-fixture.env" \
  || fail 'SSH peer did not automatically materialize the rotated credential'
"$ROOT/.build/yard" keys revoke "$credential" --yes >/dev/null
"$ROOT/.build/yard" keys sync @remote-two --now --yes >/dev/null
ssh peer-two -- bash -lc "$(printf '%q' 'yard keys materialize ssh-fixture --yes')" >/dev/null
[ ! -e "$remote_root/consumer/fixture/ssh-fixture.env" ] \
  || fail 'revoked SSH credential remained materialized'

# The same host, connected with yard host add, is trusted by its HostID. Its
# pin alone decides: known_hosts is first empty, then names another server key.
yard="$ROOT/.build/yard"
"$yard" keys untrust @remote-two --yes >/dev/null
printf 'Peer.Two\n' > "$remote_root/config/host-id"
: > "$TMP/known_hosts"
"$yard" host add peer-two --yes >/dev/null
credential_status() { # credential.status result of this host as JSON
  python3 -c '
import json, struct, subprocess, sys
frames = b""
for name, method in (("negotiate", "rpc.negotiate"), ("status", "credential.status")):
    body = json.dumps({"version": 1, "type": "request", "id": name, "method": method}).encode()
    frames += struct.pack(">I", len(body)) + body
output = subprocess.run([sys.argv[1], "rpc", "--stdio"], input=frames, stdout=subprocess.PIPE, check=True).stdout
while output:
    size = struct.unpack(">I", output[:4])[0]
    frame, output = json.loads(output[4:4 + size]), output[4 + size:]
    if frame["id"] == "status" and frame["type"] == "response":
        print(json.dumps(frame["result"]))
' "$yard"
}
"$yard" keys trust @Peer.Two --yes >/dev/null
[ ! -s "$TMP/known_hosts" ] || fail 'trust by HostID changed the ambient known_hosts'
jq -e '.transport=="ssh" and .dest=="peer-two"' "$local_keys/peers/peer-two.json" >/dev/null \
  || fail 'trust by HostID did not enroll the connected host'
credential_status | jq -e '.self.signingFingerprint as $own | .peers[] | select(.hostId=="Peer.Two") |
  .role=="active" and .lastSuccess>0 and (.failed | not) and (.signingFingerprint | startswith("SHA256:")) and
  .signingFingerprint!=$own' >/dev/null || fail 'credential.status does not identify the connected host'
"$yard" keys import "$expected" --label pinned-ssh --zone pinned-fixture --consumer synthetic-consumer \
  --yes >/dev/null
"$yard" keys sync @peer-two --now --yes >/dev/null
SSH_ORIGINAL_COMMAND='yard keys materialize pinned-fixture --yes' "$TMP/remote-command" >/dev/null
cmp -s "$expected" "$remote_root/consumer/fixture/pinned-fixture.env" \
  || fail 'the host trusted by HostID did not receive the credential'

kill -TERM "$sshd_pid"
wait "$sshd_pid" 2>/dev/null || true
ssh-keygen -q -t ed25519 -N '' -f "$TMP/other-key"
mv -f "$TMP/other-key" "$TMP/host-key"
mv -f "$TMP/other-key.pub" "$TMP/host-key.pub"
start_loopback_sshd "$TMP" "$SSHD" "$port" || fail 'sshd did not restart with another host key'
sed -i "s/^  Port .*/  Port $port/" "$TMP/ssh_config"
sed -i "s/^127\.0\.0\.1 /[127.0.0.1]:$port /" "$TMP/known_hosts"
ssh peer-two -- true || fail 'the ambient known_hosts does not accept the other host key'
if "$yard" keys sync @peer-two --now --yes >"$TMP/changed.out" 2>&1; then
  fail 'sync accepted a server key that is not the pinned one'
fi
credential_status | jq -e '.peers[] | select(.name=="peer-two") | .failed and .errorClass=="other"' >/dev/null \
  || fail 'credential.status does not classify the changed host key'
grep -Fq 'is not the pinned one' "$TMP/changed.out" || fail 'the changed host key was not named'
if "$yard" keys trust @Peer.Two --yes >"$TMP/changed.out" 2>&1; then
  fail 'trust accepted a server key that is not the pinned one'
fi
grep -Fq 'yard host repair Peer.Two' "$TMP/changed.out" || fail 'trust did not name the host repair'
"$yard" host repair Peer.Two --yes >/dev/null
"$yard" keys sync @peer-two --now --yes >/dev/null
"$yard" keys untrust @peer-two --yes >/dev/null
[ ! -e "$local_keys/peers/peer-two.json" ] && [ -z "$(ls -A "$local_keys/routes")" ] \
  || fail 'untrust kept the route of the host'

printf 'ok: real OpenSSH credential import, trust, sync, rotation and revoke contract\n'
printf 'ok: connected host trusted by HostID over its pinned SSH key only\n'
