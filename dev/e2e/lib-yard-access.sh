# shellcheck shell=bash
# Sourced by a lane that already runs a yard with SSH access.

# yard_access_roundtrip PORT KNOWN_HOSTS SOURCE STATE YARD_COMMAND...
# Lets a new key in, enters the yard with it through the owner's relay and takes
# the access back. SOURCE is the address the yard's sshd must see.
yard_access_roundtrip() {
  local port="$1" known_hosts="$2" source="$3" key="$4/access-client" fingerprint seen
  shift 4
  ssh-keygen -q -t ed25519 -N '' -C access-e2e -f "$key"
  fingerprint="$(ssh-keygen -lf "$key.pub" | awk '{print $2}')"
  yard_access_enter() {
    SSH_AUTH_SOCK='' ssh -F /dev/null -o BatchMode=yes -o IdentitiesOnly=yes -o ConnectTimeout=20 \
      -o StrictHostKeyChecking=yes -o UserKnownHostsFile="$known_hosts" -o GlobalKnownHostsFile=/dev/null \
      -i "$key" -p "$port" dev@127.0.0.1 -- "$@"
  }
  ! yard_access_enter true 2>/dev/null || { echo 'access: an unknown key entered the yard' >&2; return 1; }
  "$@" access add --key "$(cat "$key.pub")" --label access-e2e --yes || return
  "$@" access list --json | jq -e --arg key "$fingerprint" --arg source "$source" '
    (.source | split(",") | index($source)) != null and
    ([.computers[] | select(.fingerprint == $key)] | length == 1 and .[0].status == "active" and .[0].label == "access-e2e")
  ' >/dev/null || { echo 'access: the added key is not listed as active' >&2; return 1; }
  # shellcheck disable=SC2016 # The yard expands its own SSH_CONNECTION.
  seen="$(yard_access_enter 'echo "${SSH_CONNECTION%% *}"')" || { echo 'access: the added key cannot enter the yard' >&2; return 1; }
  [ "$seen" = "$source" ] || { printf 'access: the yard sees source %s, not %s\n' "$seen" "$source" >&2; return 1; }
  "$@" access revoke "$fingerprint" --yes || return
  ! yard_access_enter true 2>/dev/null || { echo 'access: a revoked key still enters the yard' >&2; return 1; }
  "$@" access list --json | jq -e '.computers == []' >/dev/null || { echo 'access: a revoked key is still listed' >&2; return 1; }
  rm -f -- "$key" "$key.pub"
  printf 'ok: access add, connect from %s and revoke\n' "$source"
}

# yard_access_from_yard PORT YARD_COMMAND...
# Lets the running, isolated default yard into a second one that it creates with
# the SSH port, repeats, repairs and takes back the access, and removes the yard.
yard_access_from_yard() (
  port="$1"
  shift
  unset SSH_PORT
  fail() { printf 'access from a yard: %s\n' "$*" >&2; exit 1; }
  agents() { sudo -n incus exec yard --project subyard -- "$@"; }
  service() { sudo -n incus exec yard-service --project subyard-service -- "$@"; }
  enter() { agents runuser -u dev -- ssh -n -o BatchMode=yes -o ConnectTimeout=10 "$alias" -- "$@"; }
  listed() { "$@" -Y service access list --json | jq -r '[.yards[] | .yard + " " + .status] | join(",")'; }
  create() {
    "$@" -Y service init --yes || fail 'the second yard was not created'
    "$@" -Y service start || fail 'the second yard does not start'
  }
  definition="$HOME/.config/subyard/yards/service"
  install -d -m 0700 "$definition"
  printf 'CODING_TOOL_INTEGRATIONS=\nENVIRONMENT_PROFILES=\nSSH_PORT=%s\n' "$port" >"$definition/config.env"
  chmod 0600 "$definition/config.env"
  create "$@"

  output="$("$@" -Y service access add --from-yard default --yes)" || fail 'the grant failed'
  printf '%s\n' "$output"
  alias="$(sed -n 's/^.* run: ssh //p' <<<"$output")"
  [ -n "$alias" ] || fail 'the result names no alias'
  [ "$(enter id -un)" = dev ] || fail 'the alias does not enter the yard'
  ! agents runuser -u dev -- ssh -n -o BatchMode=yes -o ExitOnForwardFailure=yes -R 24999:127.0.0.1:22 "$alias" true 2>/dev/null \
    || fail 'the grant opens a port of the source yard'
  source_address="$(agents ip -4 -o addr show dev eth0 | awk '{split($4, part, "/"); print part[1]; exit}')"
  [ -n "$source_address" ] || fail 'the source yard has no address'
  # shellcheck disable=SC2016 # The yard expands the address.
  ! service timeout 5 bash -c 'exec 3<>"/dev/tcp/$1/22"' _ "$source_address" 2>/dev/null \
    || fail 'the second yard reaches the source yard'
  [ "$(listed "$@")" = 'default active' ] || fail 'the grant is not listed as active'

  service touch /run/access-e2e-not-restarted
  "$@" -Y service access add --from-yard default </dev/null || fail 'the repeated grant failed or asked'
  service test -e /run/access-e2e-not-restarted || fail 'the repeated grant restarted the yard'

  "$@" -Y service teardown --yes || fail 'a yard with a grant cannot be removed'
  create "$@"
  ! enter true 2>/dev/null || fail 'the recreated yard is entered without a new grant'
  "$@" -Y service access add --from-yard default --yes || fail 'the grant was not repaired'
  enter true || fail 'the repaired alias does not enter the yard'

  "$@" -Y service access revoke --from-yard default --yes || fail 'the access was not taken back'
  ! enter true 2>/dev/null || fail 'the source yard still enters'
  [ -z "$(listed "$@")" ] || fail 'the revoked grant is still listed'
  ! agents sh -c 'ls /etc/ssh/ssh_config.d/*subyard-yards* || ls /etc/ssh/subyard-yards* || ls /home/dev/.ssh/subyard-*' 2>/dev/null \
    || fail 'the revoke left files in the source yard'
  ! sudo -n incus project show subyard-service | grep -F access_pair || fail 'the revoke left its mark'
  "$@" -Y service teardown --yes || fail 'the second yard was not removed'
  rm -f -- "$definition/config.env"
  printf 'ok: access from a yard, one direction, repeat, recreation and revoke\n'
)
