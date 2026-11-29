#!/usr/bin/env bash
# Acquire one bounded two-VM lease and run the real-OpenSSH HostID lifecycle fixture.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)"
# shellcheck source=dev/agent-e2e.sh
. "$ROOT/dev/agent-e2e.sh"

usage() {
  printf 'Usage: dev/e2e/entity-naming-acceptance.sh --slot N\n'
}
parse_arguments() {
  local slot_seen=0
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --slot)
        [ "$#" -ge 2 ] || die '--slot needs a number from 1 to 999'
        [ "$slot_seen" = 0 ] || die '--slot may be specified only once'
        set_requested_slot "$2" --slot
        slot_seen=1
        shift 2
        ;;
      -h|--help) usage; exit 0 ;;
      *) die "unknown argument '$1'" ;;
    esac
  done
  [ -n "$LEASE_REQUESTED_SLOT" ] || die '--slot N is required'
}
parse_arguments "$@"

enter_lane_run_temp "$@"
LOCAL_TEMP="$(mktemp -d "${TMPDIR:-/tmp}/subyard-agent-e2e.XXXXXX")"
LEASE_PURPOSE=entity-naming-lifecycle
cleanup_acceptance() {
  local rc=$? cleanup_failed=0
  trap - EXIT INT TERM
  set +e
  local vm
  for vm in 1 2; do
    [ -z "${GUEST_DIRS[$vm]:-}" ] || cleanup_guest "$vm" >/dev/null 2>&1 || cleanup_failed=1
  done
  if [ -n "${LEASE_KEEPER_PID:-}" ]; then
    kill "$LEASE_KEEPER_PID" >/dev/null 2>&1 || true
    wait "$LEASE_KEEPER_PID" >/dev/null 2>&1 || true
  fi
  release_lease >/dev/null 2>&1 || cleanup_failed=1
  case "$LOCAL_TEMP" in /tmp/subyard-agent-e2e.*|"${TMPDIR:-/tmp}"/subyard-agent-e2e.*)
    find "$LOCAL_TEMP" -depth -delete >/dev/null 2>&1 || cleanup_failed=1 ;;
  esac
  release_run_temp || cleanup_failed=1
  [ "$cleanup_failed" = 0 ] || rc=3
  exit "$rc"
}
trap cleanup_acceptance EXIT INT TERM

acquire_lease
start_lease_keeper
bundle="$LOCAL_TEMP/worktree.tar.gz"
build_bundle "$ROOT" "$bundle"
bundle_hash="$(sha256sum "$bundle" | awk '{print $1}')"
printf 'evidence: source_bundle_sha256=%s\n' "$bundle_hash"
for vm in 1 2; do
  prepare_guest "$vm" "$bundle" "$bundle_hash"
  guest "$vm" chown -R dev:dev "${GUEST_DIRS[$vm]}"
  # The immutable base installs Incus without enrolling the fixture operator.
  guest "$vm" /usr/sbin/runuser -u dev -- env HOME=/home/dev USER=dev LOGNAME=dev \
    timeout --foreground --kill-after=10s 180s bash -s -- "${GUEST_DIRS[$vm]}" <<'EOS'
set -euo pipefail
root="$1"
. "$root/src/tests/helpers/test-context.sh"
setup_test_context "$root/incus-bootstrap"
export SUBYARD_USER=dev SUBYARD_OPERATOR_HOME=/home/dev
prepare_test_incus_dispatcher "$root/src" || exit
bash "$root/src/scripts/01-install-incus.sh" --yes --zabbly
EOS
  guest "$vm" /usr/sbin/runuser -u dev -- env HOME=/home/dev \
    timeout --foreground 30s incus info >/dev/null
  printf 'evidence: VM%s dev Incus API preflight passed\n' "$vm"
done
guest_root="${GUEST_DIRS[1]}"

guest 1 dd "of=$guest_root/peer-key" status=none < "$GUEST_IDENTITY"
guest 1 dd "of=$guest_root/peer-known-hosts" status=none < "$GUEST_KNOWN_HOSTS"
peer_config="$LOCAL_TEMP/peer-config"
cat > "$peer_config" <<EOF
Host peer-admin
    HostName ${VM_IP[2]}
    Port 22
    User root
    IdentityFile $guest_root/peer-key
    IdentitiesOnly yes
    BatchMode yes
    StrictHostKeyChecking yes
    HostKeyAlias e2e-vm-2
    UserKnownHostsFile $guest_root/peer-known-hosts
    GlobalKnownHostsFile /dev/null
EOF
chmod 0600 "$peer_config"
guest 1 dd "of=$guest_root/peer-config" status=none < "$peer_config"
guest 1 chown dev:dev \
  "$guest_root/peer-key" "$guest_root/peer-known-hosts" "$guest_root/peer-config"
guest 1 chmod 0600 \
  "$guest_root/peer-key" "$guest_root/peer-known-hosts" "$guest_root/peer-config"

lifecycle=(bash)
[ -z "${SUBYARD_ENTITY_TRACE:-}" ] || lifecycle+=(-x)
lifecycle+=("$guest_root/src/dev/e2e/entity-naming-lifecycle.sh")
guest 1 /usr/sbin/runuser -u dev -- \
  env HOME=/home/dev USER=dev LOGNAME=dev \
  SUBYARD_E2E_RUN_ID="$LEASE_RUN" SUBYARD_E2E_VM=1 \
  SUBYARD_ENTITY_PEER_CONFIG="$guest_root/peer-config" \
  SUBYARD_ENTITY_PEER_ALIAS=peer-admin SUBYARD_ENTITY_PEER_IP="${VM_IP[2]}" \
  "${lifecycle[@]}"
