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
