#!/usr/bin/env bash
# Physical Herdr lifecycle on one installed container yard. Disposable E2E VM only.
set -Eeuo pipefail
umask 022
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../../.." && pwd -P)"
# shellcheck source=dev/e2e/lib-incus-file.sh
. "$root/dev/e2e/lib-incus-file.sh"
fixture="$root/config/profiles/herdr/tests/e2e"
run_id="${SUBYARD_E2E_RUN_ID:-}"
stage() { printf 'herdr-lifecycle: %s\n' "$*"; }
fail() { stage "$*" >&2; exit 1; }
[[ "$run_id" =~ ^[a-f0-9]+$ ]] && [ "${SUBYARD_E2E_VM:-}" = 1 ] && [ "$(id -un)" = dev ] ||
  fail 'run on VM1 through dev/agent-e2e.sh'
for command in curl dpkg git incus ip jq python3 sg ssh ssh-keygen ssh-keyscan sudo tar timeout; do
  command -v "$command" >/dev/null || fail "required VM tool is missing: $command"
done
sudo -n true || fail 'passwordless sudo is required on the disposable VM'
in_session_group() { id -nG | tr ' ' '\n' | grep -Fx incus-admin >/dev/null; }
in_account_group() { id -nG "$(id -un)" | tr ' ' '\n' | grep -Fx incus-admin >/dev/null; }
if ! in_session_group && in_account_group; then
  printf -v reexec 'exec bash %q' "$fixture/lifecycle.sh"
  exec sg incus-admin -c "$reexec"
fi
platform="$HOME/.cache/subyard-e2e-platform"
[ "$(cat "$platform/.subyard-e2e-platform-marker" 2>/dev/null)" = subyard-e2e-platform-v1 ] ||
  fail 'the shared E2E platform marker is missing or invalid'

state="$(mktemp -d /var/tmp/subyard-herdr-e2e.XXXXXX)"
name="herdr-e2e-${run_id:0:8}"
project="subyard-$name"
instance="yard-$name"
address=100.64.12.20
trap 'stage "failed at line $LINENO (exit $?)" >&2' ERR
on_exit() {
  local rc=$? log login
  trap - EXIT
  if [ -n "${host_keys:-}" ] && [ -f "$state/host-authorized-keys" ]; then
    cat "$state/host-authorized-keys" > "$host_keys" || rc=1
  fi
  if [ "$rc" != 0 ]; then
    for log in "$state"/*.log; do
      [ -s "$log" ] || continue
      stage "${log##*/}:" >&2
      tail -n 40 "$log" >&2
    done
    if [ -n "${project_ready:-}" ]; then
      stage 'guest Herdr diagnostics:' >&2
      # The rename stage keeps the UID; the login may already be new.
      login=$(incus --project "$project" exec "$instance" -- id -nu "${developer_uid:-dev}") || login=dev
      incus --project "$project" exec "$instance" -- runuser -u "$login" -- sh -c '
        cd "$HOME/.local/state/herdr-core/default" 2>/dev/null && tail -n 40 core.log holder.log
        XDG_RUNTIME_DIR=/run/user/$(id -u) systemctl --user list-units --all --no-pager "hc-*"' >&2 || true
      # Proxied clients share loopback; an sshd per-source penalty on it refuses them all.
      stage 'guest sshd penalties:' >&2
      incus --project "$project" exec "$instance" -- sh -c '
        /usr/sbin/sshd -T | grep -i "^persourcepenalt"
        journalctl -u ssh -n 400 --no-pager | grep -iE "penalt|drop connection" | tail -n 20' >&2 || true
    fi
  fi
  stage "evidence: $state" >&2
  exit "$rc"
}
trap on_exit EXIT

incus() {
  if [ -S /var/lib/incus/unix.socket ] && [ ! -w /var/lib/incus/unix.socket ]; then
    sudo -n /usr/bin/incus "$@"
  else
    /usr/bin/incus "$@"
  fi
}
export SUBYARD_OPERATOR_HOME="$HOME" SUBYARD_CONFIG_HOME="$state/config" SUBYARD_HOME="$state/data"
export SUBYARD_NO_AUDIT=1 SUBYARD_KEYS_SYSTEMD_SKIP_ENABLE=1 MIN_DISK_GIB=1
export STORAGE_PATH="$platform/incus/incus/storage"
install -d -m 0700 "$state/config/yards/$name" "$state/data" "$state/host"

# shellcheck source=tests/helpers/release-candidate.sh
. "$root/tests/helpers/release-candidate.sh"
if [ -e "$root/.subyard-acceptance/candidate.json" ]; then
  dispatcher="$(release_candidate_prepare "$root")"
else
  bash "$root/dev/build-engine.sh" >/dev/null
  dispatcher="$root/.build/yard"
fi

stage 'prepare the owner Incus foundation'
(
  # shellcheck source=tests/helpers/test-context.sh
  . "$root/tests/helpers/test-context.sh"
  setup_test_context "$state/incus-foundation"
  export SUBYARD_USER=dev SUBYARD_CONFIG_DIR="$root/config" SUBYARD_DISPATCHER_PATH="$dispatcher"
  set -a
  # shellcheck source=config/host.env
  . "$root/config/host.env"
  set +a
  bash "$root/scripts/01-install-incus.sh" --yes --zabbly
) > "$state/incus.log" 2>&1
timeout 10 /usr/bin/incus storage show default --project default >/dev/null 2>&1 ||
  timeout 10 sudo -n /usr/bin/incus storage show default --project default >/dev/null
incus project show "$project" >/dev/null 2>&1 && fail 'fixture project already exists'
printf 'STORAGE_PATH=%s\n' "$STORAGE_PATH" > "$state/config/config.env"
chmod 0600 "$state/config/config.env"

# The address, proxy, sshd and Core RPC are real; only discovery of the owner address is synthetic.
ip -o -4 addr show | awk '{print $4}' | grep -Fx "$address/32" >/dev/null && fail 'fixture address already exists'
[ ! -e /usr/local/bin/tailscale ] && [ ! -L /usr/local/bin/tailscale ] && ! command -v tailscale >/dev/null ||
  fail 'the synthetic tailnet needs a VM without tailscale'
sudo -n ip address add "$address/32" dev lo
read -r ssh_port port < <(python3 - "$address" <<'PY'
import socket
import sys

with socket.socket() as ssh, socket.socket() as herdr:
    ssh.bind(("127.0.0.1", 0))
    herdr.bind((sys.argv[1], 0))
    print(ssh.getsockname()[1], herdr.getsockname()[1])
PY
)

stage 'install the candidate and initialize a container yard'
export YARD_RUNTIME_ROOT="$state/runtime"
unset YARD_ENGINE_PATH
yard_bin="$(release_candidate_install "$root" "$state")"
export YARD_RELEASE_CACHE="$state/releases" PATH="$state/bin:$PATH"
cat > "$state/config/yards/$name/config.env" <<EOF
SSH_PORT=$ssh_port
YARD_KIND=container
LIMITS_MEMORY=1GiB
LIMITS_CPU=2
HOST_BASE=$state/host
RESTRICTED_DISK_PATHS=$state/host
CODING_TOOL_INTEGRATIONS=
ENVIRONMENT_PROFILES=herdr
FORWARD_SSH_AGENT=0
EOF
chmod 0600 "$state/config/yards/$name/config.env"
yard() {
  local command
  # Init can add the account to incus-admin after this session started.
  if ! in_session_group && in_account_group; then
    printf -v command '%q ' timeout --foreground 900 "$yard_bin" -Y "$name" "$@"
    sg incus-admin -c "exec $command"
  else
    timeout --foreground 900 "$yard_bin" -Y "$name" "$@"
  fi
}
guest() { incus --project "$project" exec "$instance" -- "$@"; }
guest_dev() { guest runuser -u dev -- "$@"; }
yard init --yes > "$state/init.log" 2>&1
yard start --yes > "$state/start.log" 2>&1
project_ready=1

stage 'verify up and connect without Tailscale'
yard herdr up --yes > "$state/up-unpublished.log" 2>&1
yard herdr is-up
yard herdr status > "$state/status-unpublished.log"
grep -Fq 'Endpoint: none (optional)' "$state/status-unpublished.log"
grep -Fq 'SSH endpoint: not published' "$state/status-unpublished.log"
unpublished() {
  ! incus --project "$project" config device get "$instance" herdr-ssh listen >/dev/null 2>&1 &&
    guest test ! -e /etc/ssh/sshd_config.d/00-subyard-herdr.conf
}
unpublished || fail 'up published Herdr without Tailscale'
# The VM account stands in for the computer with Herdr Desktop: hc is the yard's release.
[ ! -e "$HOME/.local/bin/hc" ] || fail 'the VM account already has Herdr'
if yard herdr connect --check > "$state/connect-no-hc.log" 2>&1; then fail 'connect ran without Herdr'; fi
grep -Fq 'computer with Herdr Desktop' "$state/connect-no-hc.log"
mkdir -p "$HOME/.local/bin"
guest cat /home/dev/.local/bin/herdr-core > "$HOME/.local/bin/herdr-core"
chmod 0755 "$HOME/.local/bin/herdr-core"
ln -s herdr-core "$HOME/.local/bin/hc"
hc() { "$HOME/.local/bin/hc" "$@"; }
# Prints the Core ID of the only machine once it is connected.
machine_id() {
  local attempt
  for ((attempt=0; attempt<30; attempt++)); do
    if hc machine ls --json | jq -er 'select(.machines | length == 1) | .machines[0] | select(.state == "connected") | .id'; then
      return 0
    fi
    sleep 1
  done
  return 1
}
yard herdr connect --yes > "$state/connect.log" 2>&1
grep -Fq "$name: added Herdr machine" "$state/connect.log" ||
  fail 'connect did not add the yard'
connected=$(machine_id) || fail 'the added machine did not connect'
[ "$connected" = "$(guest_dev /usr/local/libexec/subyard/herdr-profile observe | jq -r .Core.ID)" ] ||
  fail 'the added machine is not the yard Core'
yard herdr connect --check > "$state/connect-repeat.log" 2>&1
grep -Fq "$name: unchanged: already Herdr machine" "$state/connect-repeat.log" ||
  fail 'connect --check does not see the machine that connect added'
unpublished || fail 'connect changed the yard ingress'

stage 'verify up publishes once Tailscale is there: kick, key-only SSH and ClientAlive convergence'
cat > "$state/tailscale" <<EOF
#!/bin/sh
case "\$*" in
  'ip -4') printf '%s\n' $address ;;
  'status --json') printf '{"BackendState":"Running","Self":{"TailscaleIPs":["%s"]}}\n' $address ;;
  *) exit 2 ;;
esac
EOF
# Tailscale that is there but does not work is a failure, not an absent endpoint.
printf '#!/bin/sh\nexit 1\n' > "$state/tailscale-broken"
sudo -n install -o root -g root -m 0755 "$state/tailscale-broken" /usr/local/bin/tailscale
if yard herdr up --yes > "$state/up-broken-tailnet.log" 2>&1; then fail 'up skipped a broken Tailscale'; fi
grep -Fq 'cannot discover owner Tailscale address' "$state/up-broken-tailnet.log"
sudo -n install -o root -g root -m 0755 "$state/tailscale" /usr/local/bin/tailscale
# Until up selects an endpoint, Herdr stays unpublished by intent in every view.
yard status --refresh > "$state/status-tailscale.log"
grep -Eq '^ +herdr +herdr +up ' "$state/status-tailscale.log" || fail 'yard status shows the unpublished Herdr as down'
! grep -Eq '^ +herdr +[a-z0-9-]+ +drift ' "$state/status-tailscale.log" || fail 'yard status shows the unpublished Herdr as drifted'
yard herdr is-up
yard herdr status > "$state/herdr-status-tailscale.log"
grep -Fq 'SSH endpoint: not published' "$state/herdr-status-tailscale.log"
printf 'HERDR_ADVERTISE_HOST=%s\nHERDR_HOST_PORT=%s\n' "$address" "$port" >> "$state/config/yards/$name/config.env"
# A new owner address also moves the web preview, which init repairs before other commands run.
yard init --yes > "$state/tailnet-init.log" 2>&1
yard herdr up --yes > "$state/up.log" 2>&1
client() { python3 -I "$fixture/client.py" "$1" "$state" "$address" "$port" "${@:2}"; }
groups_file=/home/dev/.config/herdr-grouped-spaces/groups.json
# Usage: await_groups '["PROJECT", ...]'
# The registered projects by name in file order (a new group goes last).
await_groups() {
  local attempt
  for ((attempt=0; attempt<30; attempt++)); do
    if guest_dev cat "$groups_file" > "$state/groups.json" 2>/dev/null &&
      guest_dev python3 -c 'import glob, json
print(json.dumps({json.load(open(path))["name"]: path[:-len("/.subyard-meta.json")]
                  for path in glob.glob("/srv/workspaces/*/.subyard-meta.json")}))' > "$state/projects.json" &&
      client groups "$1" > "$state/groups-check.log" 2>&1; then
      return 0
    fi
    sleep 2
  done
  cat "$state/groups-check.log" "$state/groups.json" >&2 || true
  fail "project groups did not converge: $1"
}
await_groups '[]'
[ "$(guest stat -c '%a %U' "$groups_file")" = '600 dev' ] || fail 'the groups file mode or owner is not exact'
for project_name in live pristine; do
  mkdir "$state/host/$project_name"
  git -C "$state/host/$project_name" init -q
  printf 'fixture\n' > "$state/host/$project_name/README"
  git -C "$state/host/$project_name" add README
  git -C "$state/host/$project_name" -c user.name=Fixture -c user.email=fixture@example.test \
    commit -qm 'Fixture project'
  yard sync "$state/host/$project_name" --name "$project_name" --yes > "$state/sync-$project_name.log" 2>&1
done
# Each project hook adds the project's group.
await_groups '["live", "pristine"]'
# Both forms plan, apply and verify the project spaces with Core running.
yard herdr sync --yes > "$state/sync-spaces.log" 2>&1
yard herdr sync --restore --yes > "$state/sync-restore.log" 2>&1
grep -Fq '[apply] native.registration: ' "$state/sync-spaces.log" && grep -Fq '[apply] native.registration: ' "$state/sync-restore.log" ||
  fail 'herdr sync did not run its exact plan'
await_groups '["live", "pristine"]'
verify_ready() {
  local status attempt
  for ((attempt=0; attempt<30; attempt++)); do
    if yard herdr is-up >/dev/null 2>&1; then break; fi
    sleep 1
  done
  yard herdr is-up
  status="$(yard herdr status)"
  grep -Fxq 'Clean startup marker: yes' <<< "$status"
  grep -Fxq "SSH endpoint: ${developer:-dev}@$address:$port" <<< "$status"
  [ "$(guest loginctl show-user "${developer:-dev}" -p Linger --value)" = yes ]
  guest systemctl is-enabled --quiet subyard-herdr-core.service
  # The oneshot kick finished; Core outlives it in the user manager.
  [ "$(guest systemctl show subyard-herdr-core.service -p ActiveState --value)" = inactive ]
  [ "$(guest systemctl show subyard-herdr-core.service -p Result --value)" = success ]
}
verify_policy() {
  local config
  config="$(guest /usr/sbin/sshd -T -C user=dev,addr=127.0.0.1,host=localhost,laddr=127.0.0.1,lport=22)"
  grep -Fxq 'passwordauthentication no' <<< "$config"
  grep -Fxq 'kbdinteractiveauthentication no' <<< "$config"
  # sshd 9.8 and later exempt the shared proxy source from per-source penalties.
  if grep -q '^persourcepenalties ' <<< "$config"; then
    grep -Fxq 'persourcepenaltyexemptlist 127.0.0.1,::1' <<< "$config"
  fi
}
client_alive() { guest sh -eu -s -- check < "$root/scripts/ssh-client-alive.sh"; }
verify_ready
verify_policy
client_alive
yard herdr connect > "$state/connect-published.log" 2>&1
[ "$(machine_id)" = "$connected" ] || fail 'publishing the endpoint changed the connected machine'
if yard herdr down --yes > "$state/down-connected.log" 2>&1; then fail 'down ignored a connected client'; fi
grep -Fq 'connected Herdr client can start Core again' "$state/down-connected.log"
# The named fix works, and the rest runs without a machine that starts Core again.
hc machine rm "$(hc machine ls --json | jq -r '.machines[0].name')" > "$state/disconnect.log"
hc server stop >> "$state/disconnect.log"
yard herdr down --yes > "$state/down-disconnected.log" 2>&1
yard herdr up --yes > "$state/up-disconnected.log" 2>&1
verify_ready
# Detailed status shows a stopped enabled Core as drift with its repair.
status_started=$(date +%s%N)
yard status > "$state/status-ready.log"
printf 'status-timing: detailed yard status with Herdr readiness took %sms\n' "$(( ($(date +%s%N) - status_started) / 1000000 ))"
! grep -Eq '^ +herdr +[a-z0-9-]+ +drift ' "$state/status-ready.log" || fail 'converged Herdr reported drift'
guest_dev /usr/local/libexec/subyard/herdr-profile stop
# The stop bypasses yard, so the recorded readiness stays current until a recheck.
yard status --refresh > "$state/status-stopped.log"
grep -Eq '^ +herdr +core-stopped +drift \(Herdr Core is enabled but stopped; run: .*herdr up\)$' "$state/status-stopped.log" ||
  fail 'detailed status did not show the stopped Core as drift'
yard herdr up --yes > "$state/up-stopped.log" 2>&1
verify_ready
yard init --yes > "$state/reinit.log" 2>&1
client_alive
verify_ready

host_key="$(guest cat /etc/ssh/ssh_host_ed25519_key.pub)"
printf '[%s]:%s %s\n' "$address" "$port" "$host_key" > "$state/known-hosts"
printf 'dev:herdr-fixture-password\n' | guest chpasswd
printf '#!/bin/sh\nprintf "herdr-fixture-password\\n"\n' > "$state/askpass"
chmod 0700 "$state/askpass"
ssh_options=(-F /dev/null -T -p "$port" -o ConnectTimeout=5 -o StrictHostKeyChecking=yes
  -o "UserKnownHostsFile=$state/known-hosts" -o IdentitiesOnly=yes)
if SSH_ASKPASS_REQUIRE=force SSH_ASKPASS="$state/askpass" ssh "${ssh_options[@]}" \
  -o PreferredAuthentications=password -o PubkeyAuthentication=no -o NumberOfPasswordPrompts=1 \
  "dev@$address" true </dev/null > "$state/password.log" 2>&1; then
  fail 'password authenticated through the Herdr proxy'
fi
grep -Fq 'Permission denied (publickey)' "$state/password.log"

for client in a b; do
  ssh-keygen -q -t ed25519 -N '' -f "$state/$client"
done
key_login() { ssh "${ssh_options[@]}" -o BatchMode=yes -i "$state/$1" "dev@$address" true </dev/null; }
reject_key() {
  if key_login "$1" > "$state/rejected.log" 2>&1; then fail "unexpected login for client $1"; fi
  grep -Fq 'Permission denied (publickey)' "$state/rejected.log"
}

stage 'verify client pairing and the A/B/A raw RPC reconnect'
reject_key a
for client in a b; do
  yard herdr pair --key "$(cat "$state/$client.pub")" --name "$client" --yes > "$state/pair-$client.log" 2>&1
done
# Client B connects with what pairing printed and trusts the host key only after comparing it.
pairing() { sed -nE "s/^$1: (.*)$/\1/p" "$state/pair-b.log"; }
b_host="$(pairing Host)" b_port="$(pairing Port)" b_user="$(pairing User)"
ssh-keyscan -T 5 -t ed25519 -p "$b_port" "$b_host" > "$state/b-known-hosts" 2>/dev/null
[ "$(ssh-keygen -E sha256 -lf "$state/b-known-hosts" | awk '{print $2}')" = "$(pairing 'Ed25519 host key')" ] ||
  fail 'the paired host key fingerprint does not match the endpoint'
jq -cn --arg host "$b_host" --arg port "$b_port" --arg user "$b_user" --arg known "$state/b-known-hosts" \
  '{host:$host,port:$port,user:$user,known_hosts:$known}' > "$state/b-endpoint.json"
client reconnect
fingerprint="$(ssh-keygen -E sha256 -lf "$state/b.pub" | awk '{print $2}')"
yard herdr pair --revoke "$fingerprint" --yes > "$state/revoke.log" 2>&1
reject_key b

stage 'verify the app list and an SSH session prepared over Yard RPC reach Core with a key from access add'
python3 - > "$state/rpc-request" <<'PY'
import json, sys
for method, params in (("rpc.negotiate", None), ("resource.list", {}), ("session.prepare", {"kind": "ssh"})):
    call = {"version": 1, "type": "request", "id": method, "method": method} | ({} if params is None else {"params": params})
    payload = json.dumps(call).encode()
    sys.stdout.buffer.write(len(payload).to_bytes(4, "big") + payload)
PY
yard rpc --stdio < "$state/rpc-request" > "$state/rpc-response"
rpc_result() {
  python3 -c 'import json, sys
data = sys.stdin.buffer.read()
while data:
    size = 4 + int.from_bytes(data[:4], "big")
    print(json.dumps(json.loads(data[4:size])))
    data = data[size:]' < "$state/rpc-response" | jq -e "select(.id == \"$1\") | .result | $2"
}
rpc_result resource.list '.resources[] | select(.name == "herdr") | .state == "up" and .client.kind == "ssh-machine" and (.plannable | index("sync") != null)' >/dev/null
rpc_result session.prepare .ssh > "$state/ssh-session.json"
jq -r '"[\(.address)]:\(.port) \(.hostKey)"' "$state/ssh-session.json" > "$state/session-known-hosts"
ssh-keygen -q -t ed25519 -N '' -f "$state/session"
yard access add --key "$(cat "$state/session.pub")" --label herdr-e2e --yes > "$state/access-add.log" 2>&1
SSH_AUTH_SOCK='' ssh -F /dev/null -T -i "$state/session" -p "$(jq -r .port "$state/ssh-session.json")" -o BatchMode=yes -o IdentitiesOnly=yes \
  -o ConnectTimeout=20 -o StrictHostKeyChecking=yes -o "UserKnownHostsFile=$state/session-known-hosts" -o GlobalKnownHostsFile=/dev/null \
  "$(jq -r '"\(.devUser)@\(.address)"' "$state/ssh-session.json")" /usr/local/libexec/subyard/herdr-profile observe </dev/null |
  jq -e --arg id "$connected" '.Core.ID == $id' >/dev/null || fail 'the prepared SSH session does not reach the yard Core'
yard access revoke "$(ssh-keygen -lf "$state/session.pub" | awk '{print $2}')" --yes > "$state/access-revoke.log" 2>&1

stage 'verify pairing from the host account authorized_keys'
# The VM account stands in for the owner host account; on_exit restores its file.
[ -d "$HOME/.ssh" ] || mkdir -m 0700 "$HOME/.ssh"
[ -e "$HOME/.ssh/authorized_keys" ] || install -m 0600 /dev/null "$HOME/.ssh/authorized_keys"
cp -p "$HOME/.ssh/authorized_keys" "$state/host-authorized-keys"
host_keys="$HOME/.ssh/authorized_keys"
guest runuser -u dev -- sh -c 'cat -- "$HOME/.ssh/authorized_keys"' > "$state/guest-authorized-keys"
ssh-keygen -q -t ed25519 -N '' -C host-c -f "$state/c"
ssh-keygen -q -t ed25519 -N '' -C host-d -f "$state/d"
ssh-keygen -q -t rsa -b 3072 -N '' -C laptop-rsa -f "$state/e"
{ cat "$state/a.pub" "$state/c.pub" "$state/e.pub"; printf 'restrict %s' "$(cat "$state/d.pub")"; printf '\n'; } >> "$host_keys"
guest runuser -u dev -- sh -c 'cat >> "$HOME/.ssh/authorized_keys"' < "$state/e.pub"
key_fp() { ssh-keygen -E sha256 -lf "$state/$1.pub" | awk '{print $2}'; }
yard herdr pair --from-host > "$state/from-host.log" 2>&1
for expected in "$(key_fp a)  a  granted" "$(key_fp c)  host-c  new" "$(key_fp e)  laptop-rsa  unmanaged" \
  "$(key_fp d)  host-d  skipped:options"; do
  grep -Fxq "$expected" "$state/from-host.log" || fail "host key preview is missing: $expected"
done
if yard herdr pair --from-host "$(key_fp e)" "$(key_fp d)" --yes > "$state/from-host-refused.log" 2>&1; then
  fail 'an unmanaged or restricted host key was paired'
fi
grep -Fq 'already authorized in the yard outside Herdr' "$state/from-host-refused.log"
grep -Fq 'has authorization options' "$state/from-host-refused.log"
reject_key c
yard herdr pair --from-host "$(key_fp c)" --yes > "$state/from-host-pair.log" 2>&1
grep -Fxq "Paired $(key_fp c)  host-c" "$state/from-host-pair.log"
key_login c
yard herdr pair --revoke "$(key_fp c)" --yes > "$state/from-host-revoke.log" 2>&1
reject_key c
guest runuser -u dev -- sh -c 'cat > "$HOME/.ssh/authorized_keys"' < "$state/guest-authorized-keys"

stage 'verify nested checkout and sibling worktree spaces follow their folders'
guest systemctl is-active --quiet subyard-herdr-discovery.timer
status="$(yard herdr status)"
if ! grep -Eq "^hc machine add dev@$address:$port( --name [a-z0-9][a-z0-9._-]*)?\$" <<< "$status"; then
  printf '%s\n' "$status" >&2
  fail 'herdr status printed no hc machine add line'
fi
# A printed label also names the SSH config block.
label="$(sed -nE "s/^hc machine add .* --name (.*)\$/\1/p" <<< "$status")"
[ -z "$label" ] || grep -Fxq "Host $label" <<< "$status"
workspace="$(guest_dev python3 -c 'import glob, json
print(*[path[:-len("/.subyard-meta.json")] for path in glob.glob("/srv/workspaces/*/.subyard-meta.json")
        if json.load(open(path))["name"] == "pristine"])')"
[ -d "$state/host/pristine" ] && [[ "$workspace" == /srv/workspaces/* ]]
guest_dev git -C "$workspace/src" init -q private
guest_dev git -C "$workspace/src" worktree add -q "$workspace/wt-fixture"
await_spaces() {
  local attempt
  for ((attempt=0; attempt<60; attempt++)); do
    client spaces > "$state/spaces" && "$@" && return 0
    sleep 2
  done
  cat "$state/spaces" >&2
  fail "spaces did not converge: $*"
}
has_space() { grep -Fxq "$1 $2" "$state/spaces"; }
# The nested clone appears through the periodic scan, the sibling worktree through the hook it runs.
await_spaces has_space pristine/private "$workspace/src/private"
await_spaces has_space pristine/wt-fixture "$workspace/wt-fixture"
guest_dev git -C "$workspace/src" worktree remove "$workspace/wt-fixture"
lacks_worktree() { ! grep -q '^pristine/wt-fixture ' "$state/spaces" && has_space pristine/private "$workspace/src/private"; }
await_spaces lacks_worktree

stage 'verify up and update hand an older Core over to the pin with a live terminal'
terminal_pid="$(cat "$state/terminal-pid")"
core_pid() { yard herdr status | sed -nE 's/^Core: .*\(PID ([0-9]+), .*/\1/p'; }
core_version() { yard herdr status | sed -nE 's/^Core: ([0-9.]+) \(PID .*/\1/p'; }
before="$(core_pid)"
[ -n "$before" ]
# The previous published release, pinned only for this lane.
older=0.1.20
case "$(uname -m)" in
  x86_64) older_sha=ac6b86890c451a37584620aaa438b71bc0d0bd430a2e7c1d7e095f052c414e74 ;;
  aarch64) older_sha=5f3037379d15cc76cfc72d2fd1a4262ea1c5b24df278bf7cfd8adcff7b914862 ;;
  *) fail 'no older Herdr Core release for this architecture' ;;
esac
curl -fsS --proto '=https' --max-time 120 -o "$state/older.tar.gz" \
  "https://releases.herdr.dev/core/$older/herdr-core-linux-$(uname -m).tar.gz"
printf '%s  %s\n' "$older_sha" "$state/older.tar.gz" | sha256sum -c --status
install -d -m 0700 "$state/older"
tar -xzf "$state/older.tar.gz" -C "$state/older" herdr-core
downgrade() {
  # protected_regular forbids reopening another user's file in sticky /tmp.
  guest rm -f /tmp/herdr-core-older
  e2e_install_guest_file "$project" "$instance" "$state/older/herdr-core" /tmp/herdr-core-older \
    --uid 1000 --gid 1000 --mode 0755
  guest_dev /usr/local/libexec/subyard/herdr-login update --from /tmp/herdr-core-older --force \
    > "$state/downgrade.log" 2>&1
  [ "$(core_version)" = "$older" ] || fail "Core did not hand over to $older"
  client live
}
pin="$(. "$root/config/profiles/herdr/release.env"; printf '%s' "$HERDR_VERSION")"
# Usage: verify_handover PREVIOUS_PID pinned|selected
verify_handover() {
  local previous="$1" expected="$pin" pid installed
  pid="$(core_pid)"
  if [ "$2" = selected ]; then
    # Unforced update selects upstream latest, which may be newer than the pin.
    installed="$(guest_dev /home/dev/.local/bin/herdr-core --version | sed -nE 's/^hc ([0-9.]+)$/\1/p')"
    dpkg --compare-versions "$installed" ge "$pin" || fail "update selected $installed below the pin"
    expected="$installed"
  fi
  [ "$(core_version)" = "$expected" ] || fail "Core does not run the selected release $expected"
  [ -n "$pid" ] && [ "$pid" != "$previous" ] || fail 'Core did not hand over'
  client live
  guest_dev kill -0 "$terminal_pid"
  # Exactly one Core binary remains: no staging copies, hc points at it and Core runs it.
  [ "$(guest find /home/dev/.local/bin -maxdepth 1 -name '*herdr*')" = /home/dev/.local/bin/herdr-core ]
  [ "$(guest readlink /home/dev/.local/bin/hc)" = herdr-core ]
  [ "$(guest readlink "/proc/$pid/exe")" = /home/dev/.local/bin/herdr-core ]
}
guest_dev cp /home/dev/.local/bin/herdr-core /tmp/herdr-core-pin
downgrade
current="$(core_pid)"
yard herdr up --yes > "$state/up-repair.log" 2>&1
verify_handover "$current" pinned
downgrade
current="$(core_pid)"
yard herdr update --yes > "$state/update-older.log" 2>&1
verify_handover "$current" selected
# The disk already holds the pin but Core still runs the older binary: update must hand over.
downgrade
guest_dev install -m 0755 /tmp/herdr-core-pin /home/dev/.local/bin/herdr-core
current="$(core_pid)"
yard herdr update --force --yes > "$state/update-lagging.log" 2>&1
verify_handover "$current" pinned

stage 'verify no-op updates and restart with a live terminal'
yard herdr update --yes > "$state/update.log" 2>&1
client live
current="$(core_pid)"
yard herdr update --yes > "$state/update-again.log" 2>&1
[ -n "$current" ] && [ "$(core_pid)" = "$current" ] || fail 'a repeated update restarted Core'
client live
yard herdr update --force --yes > "$state/update-force.log" 2>&1
client live
current="$(core_pid)"
yard herdr restart --yes > "$state/restart.log" 2>&1
[ -n "$current" ] && [ "$(core_pid)" != "$current" ] || fail 'restart kept the Core PID'
verify_ready
client live
guest_dev kill -0 "$terminal_pid"
stage "terminal PID $terminal_pid survived the handovers (initial Core PID $before)"
yard herdr logs > "$state/core-journal.log" 2>&1
# The kick records Core's startup status: human text on a terminal, JSON otherwise.
grep -Eq "running, pid $before|\"pid\":${before}[,}]" "$state/core-journal.log" ||
  fail 'logs lack the Core startup status'

stage 'verify project removal and pending layout'
yard remove pristine --yes > "$state/remove-pristine.log" 2>&1
yard remove live --yes > "$state/remove-live.log" 2>&1
client removed
status="$(yard herdr status)"
grep -Fq 'space contains user layout' <<< "$status"
# A kept space of a removed project leaves no group.
await_groups '[]'
status="$(yard herdr status)"
grep -Fxq 'Project groups: 0 from Subyard, 0 other in ~/.config/herdr-grouped-spaces/groups.json' <<< "$status"

stage 'verify stop/start restores the proxy and starts Core from the kick'
yard stop --yes > "$state/stop.log" 2>&1
yard start --yes > "$state/restart-yard.log" 2>&1
verify_ready
client start
terminal_pid="$(cat "$state/terminal-pid")"
guest_dev kill -0 "$terminal_pid"

stage 'verify down with a live terminal and that yard update leaves Core stopped'
verify_down() {
  local status
  if incus --project "$project" config device get "$instance" herdr-ssh listen >/dev/null 2>&1; then
    fail 'Herdr proxy device is still published'
  fi
  guest test ! -e /etc/ssh/sshd_config.d/00-subyard-herdr.conf
  if guest systemctl is-enabled --quiet subyard-herdr-core.service; then fail 'kick is still enabled'; fi
  status="$(yard herdr status)"
  grep -Fxq 'Core: stopped' <<< "$status"
  if yard herdr is-up >/dev/null 2>&1; then fail 'is-up reports a downed Herdr'; fi
}
yard herdr down --yes > "$state/down.log" 2>&1
verify_down
# Down keeps the groups file for the next Core.
guest test -f "$groups_file" || fail 'down removed the groups file'
if guest_dev kill -0 "$terminal_pid" 2>/dev/null; then fail 'terminal survived down'; fi
# Make the installed runtime stale so the release update really reinstalls its assets.
# An older candidate leaves a different valid digest and different assets.
stale="$(printf 'older candidate\n' | sha256sum | cut -d ' ' -f1)"
printf '%s\n' "$stale" | guest sh -c 'cat > /usr/local/libexec/subyard/herdr-profile.sha256
  printf "# older candidate\n" >> /usr/local/libexec/subyard/herdr-login'
version="$("$yard_bin" version | awk '{print $2}')"
yard update --version "$version" --offline --yes > "$state/yard-update.log" 2>&1
guest cmp -s - /usr/local/libexec/subyard/herdr-login < "$root/config/profiles/herdr/resources/herdr/login.sh" ||
  fail 'yard update did not reinstall the Herdr assets'
[ "$(guest cat /usr/local/libexec/subyard/herdr-profile.sha256)" != "$stale" ] ||
  fail 'yard update did not refresh the Herdr runtime digest'
verify_down
yard herdr up --yes > "$state/up-again.log" 2>&1
verify_ready
verify_policy
client_alive
key_login a

stage 'rename the developer login with idle Herdr Core and discovery running'
developer_uid="$(guest id -u dev)"
guest_dev /usr/local/libexec/subyard/herdr-profile observe | jq -e '.Live == 0' >/dev/null
yard config set DEV_USER herdrnext --scope yard --yes > "$state/identity-config.log" 2>&1
yard init --yes > "$state/identity-rename.log" 2>&1
[ "$(guest id -u herdrnext)" = "$developer_uid" ] || fail 'developer UID changed'
[ "$(guest loginctl show-user herdrnext -p Linger --value)" = yes ] || fail 'linger did not move'
guest test ! -e /var/lib/systemd/linger/dev
# The rename stops Herdr; the runtime refresh after it starts Core for the new login.
developer=herdrnext verify_ready
for unit in subyard-herdr-core.service subyard-herdr-discovery.service; do
  [ "$(guest systemctl show "$unit" -p User --value)" = herdrnext ] || fail "$unit retains the old login"
done
guest systemctl is-active --quiet subyard-herdr-discovery.timer
ssh "${ssh_options[@]}" -o BatchMode=yes -i "$state/a" "herdrnext@$address" true </dev/null

stage 'deselect Herdr: init takes it down and a client cannot start it again'
yard config set ENVIRONMENT_PROFILES '' --scope yard --yes > "$state/deselect-config.log" 2>&1
# Profile commands need the selection, so check the guest and route directly.
verify_deselected() {
  if incus --project "$project" config device get "$instance" herdr-ssh listen >/dev/null 2>&1; then
    fail 'Herdr proxy device is still published after deselection'
  fi
  guest test ! -e /etc/ssh/sshd_config.d/00-subyard-herdr.conf
  for unit in subyard-herdr-core.service subyard-herdr-discovery.timer; do
    if guest systemctl is-enabled --quiet "$unit"; then fail "$unit is enabled after deselection"; fi
  done
  [ "$(guest runuser -u herdrnext -- /usr/local/libexec/subyard/herdr-profile observe)" = null ] ||
    fail 'Core runs after deselection'
}
yard init --yes > "$state/deselect.log" 2>&1
verify_deselected
if yard herdr connect > "$state/connect-deselected.log" 2>&1; then fail 'connect ran with the profile disabled'; fi
grep -Fq 'the herdr profile is disabled in this yard' "$state/connect-deselected.log"
if ssh "${ssh_options[@]}" -o BatchMode=yes -o ConnectTimeout=5 -i "$state/a" "herdrnext@$address" true </dev/null; then
  fail 'a client still reaches the yard through the Herdr route'
fi
yard init --yes > "$state/deselect-repeat.log" 2>&1
verify_deselected
stage 'PASS profile:herdr/lifecycle'
