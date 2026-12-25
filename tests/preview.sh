#!/usr/bin/env bash
# Actual HTTP and process contract for the foreground preview helper.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=tests/helpers/test-lib.sh
. "$ROOT/tests/helpers/test-lib.sh"
# The Incus fixture reads its input to the end, and an inherited socket never ends.
exec </dev/null
python3 "$ROOT/tests/preview.py"

TMP="$(mktemp -d "${TMPDIR:-/tmp}/subyard-preview.XXXXXX")"
trap 'rm -rf -- "$TMP"' EXIT
# shellcheck source=tests/helpers/test-context.sh
. "$ROOT/tests/helpers/test-context.sh"
setup_test_context "$TMP"
export HOME="$TMP/home" ASSUME_YES=1
# Test the shipped default instead of the fixture context's override.
unset FORWARD_SSH_AGENT
# shellcheck source=config/subyard.env
. "$ROOT/config/subyard.env"
export FORWARD_SSH_AGENT
mkdir -p "$HOME/.ssh" "$TMP/bin"
printf 'personal public key\n' > "$HOME/.ssh/id_ed25519.pub"
export SUBYARD_SSH_PUBKEY='unexpected override' SSH_AUTH_SOCK="$TMP/agent.sock"
export TEST_SSH_PROOF="$TMP/ssh-proof"
cat > "$TMP/bin/incus" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
case "$1" in
  info) ;;
  list) printf '%s,RUNNING\n' "$2" ;;
  query) printf '{"devices":{"ssh":{}}}\n' ;;
  config)
    case "$3" in
      get)
        case "$6" in
          type) printf 'proxy\n' ;;
          listen) printf 'tcp:127.0.0.1:%s\n' "$SSH_PORT" ;;
          connect) printf 'tcp:127.0.0.1:22\n' ;;
        esac ;;
      *) exit 90 ;;
    esac ;;
  exec)
    for arg in "$@"; do
      case "$arg" in PUBKEY=*) printf '%s\n' "${arg#PUBKEY=}" > "$TEST_SSH_PROOF.pubkey" ;; esac
    done
    if [[ "$*" == *RESTRICT_TO_PROXY=* ]]; then
      environment=()
      while [ "$1" != -- ]; do [ "$1" != --env ] || environment+=("$2"); shift; done
      shift
      exec env "${environment[@]}" PATH="$TEST_GUEST/bin:$PATH" "$@"
    fi
    if [[ "$*" == *ssh_host_ed25519_key.pub* ]]; then
      printf 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA\n'
    else
      cat >/dev/null
    fi ;;
  *) exit 90 ;;
esac
MOCK
cat > "$TMP/bin/ssh" <<'MOCK'
#!/bin/bash
printf '%s\n' "${SSH_AUTH_SOCK:-}" > "$TEST_SSH_PROOF.socket"
/usr/bin/ssh -G "$@" > "$TEST_SSH_PROOF"
MOCK
cat > "$TMP/bin/mv" <<'MOCK'
#!/bin/bash
source_path="${@: -2:1}"
destination="${@: -1}"
case "$destination" in
  "$HOME"/.ssh/subyard*.config)
    if [ "$source_path" != "$destination" ] && [ "${source_path%/*}" = "${destination%/*}" ]; then
      printf '%s\n' "$destination" >> "$TEST_SSH_PROOF.published"
    fi ;;
esac
exec /usr/bin/mv "$@"
MOCK
chmod 0755 "$TMP/bin/incus" "$TMP/bin/ssh" "$TMP/bin/mv"
# The key authorization runs for real, in a guest home of this test.
export TEST_GUEST="$TMP/guest"
mkdir -p "$TEST_GUEST/bin" "$TEST_GUEST/.ssh"
printf '#!/bin/sh\necho "dev:x:1:1::%s:"\n' "$TEST_GUEST" > "$TEST_GUEST/bin/getent"
printf '#!/bin/sh\n' | tee "$TEST_GUEST/bin/install" > "$TEST_GUEST/bin/chown"
chmod 0755 "$TEST_GUEST/bin/getent" "$TEST_GUEST/bin/install" "$TEST_GUEST/bin/chown"
export PATH="$TMP/bin:$PATH"
for name in default demo demo-code; do
  export YARD_NAME="$name"
  if [ "$name" = default ]; then
    export SSH_HOST=yard
    snippet="$HOME/.ssh/subyard.config"
  else
    export SSH_HOST="yard-$name"
    snippet="$HOME/.ssh/subyard-$name.config"
  fi
  printf 'previous line without newline' > "$TEST_GUEST/.ssh/authorized_keys"
  bash "$ROOT/scripts/07-ssh-access.sh" > "$TMP/access.out" 2>&1 \
    || { cat "$TMP/access.out" >&2; fail "$name SSH setup"; }
  grep -Fxq "$(cat "$TEST_SSH_PROOF.pubkey")" "$TEST_GUEST/.ssh/authorized_keys" \
    || fail 'the authorized key was glued to the previous line'
  identity="$SUBYARD_HOME/ssh/id_ed25519"
  [ "$(cat "$TEST_SSH_PROOF.pubkey")" = "$(awk 'NR == 1 {print $1, $2}' "$identity.pub")" ] \
    || fail 'guest did not receive the canonical public key'
  [ -f "$TEST_SSH_PROOF.socket" ] && [ -z "$(cat "$TEST_SSH_PROOF.socket")" ] \
    || fail 'login proof can use the operator agent'
  for setting in 'batchmode yes' 'identitiesonly yes' "identityfile $identity"; do
    grep -Fxq "$setting" "$TEST_SSH_PROOF" || fail "login proof lacks $setting"
  done
  grep -Fxq "$snippet" "$TEST_SSH_PROOF.published" || fail 'snippet was not published by same-directory rename'
  # A later operator default makes a missing opt-out observable in ssh -G.
  printf 'Include "%s"\nHost *\n    ForwardAgent yes\n' "$snippet" > "$TMP/client-config"
  normal="$(/usr/bin/ssh -G -F "$TMP/client-config" "$SSH_HOST" 2>/dev/null)"
  ! grep -q '^localforward ' <<< "$normal" || fail 'ordinary alias forwards preview'
  ! grep -q '\.code' "$snippet" || fail 'SSH snippet retains a code alias'
  grep -qx 'identitiesonly yes' <<< "$normal" || fail 'ordinary alias lost dedicated transport identity'
  grep -qx 'forwardagent no' <<< "$normal" || fail 'ordinary alias forwards the agent by default'
  grep -qx 'stricthostkeychecking true' <<< "$normal" || fail 'ordinary alias lost strict host-key checking'
  before="$(sha256sum "$snippet")"
  bash "$ROOT/scripts/07-ssh-access.sh" > "$TMP/access.out" 2>&1 \
    || { cat "$TMP/access.out" >&2; fail "$name repeated SSH setup"; }
  [ "$(sha256sum "$snippet")" = "$before" ] || fail 'repeated SSH setup changed snippet'
  if [ "$name" = default ]; then
    mapfile -t default_plan < <(sed -n 's/^  • //p' "$TMP/access.out")
    FORWARD_SSH_AGENT=1 bash "$ROOT/scripts/07-ssh-access.sh" > "$TMP/access.out" 2>&1 \
      || fail 'opt-in SSH setup failed'
    forwarded="$(/usr/bin/ssh -G -F "$snippet" "$SSH_HOST" 2>/dev/null)"
    grep -qx 'forwardagent yes' <<< "$forwarded" || fail 'opt-in did not enable agent forwarding'
    mapfile -t opt_in_plan < <(sed -n 's/^  • //p' "$TMP/access.out")
    (( ${#opt_in_plan[@]} == ${#default_plan[@]} + 1 )) \
      || fail 'opt-in forwarding must add one plan item'
    i=0
    for item in "${opt_in_plan[@]}"; do
      if [ "$item" = "${default_plan[i]-}" ]; then i=$((i + 1)); fi
    done
    [ "$i" -eq "${#default_plan[@]}" ] || fail 'opt-in forwarding changed the default plan'
  fi
done
printf 'ok: local and named SSH options without preview forwarding and repeat setup\n'
