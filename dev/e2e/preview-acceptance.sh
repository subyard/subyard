#!/usr/bin/env bash
# One disposable pair owns the local/controller and remote-owner preview paths.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)"
# shellcheck source=dev/agent-e2e.sh
. "$ROOT/dev/agent-e2e.sh"

usage() { printf 'Usage: dev/e2e/preview-acceptance.sh --slot N [--codex-export] [--remote-only] [--tailnet] [--canonical] [--kind container|vm]\n'; }
# The original arguments, for enter_lane_run_temp.
LANE_ARGS=("$@")
slot_seen=0
remote_only=0
tailnet=0
canonical=0
codex_export=0
kind=container
kind_seen=0
while [ "$#" -gt 0 ]; do
  case "$1" in
    --slot)
      [ "$#" -ge 2 ] || die '--slot needs a number from 1 to 999'
      [ "$slot_seen" = 0 ] || die '--slot may be specified only once'
      set_requested_slot "$2" --slot
      slot_seen=1
      shift 2 ;;
    --kind)
      [ "$#" -ge 2 ] || die '--kind needs container or vm'
      [ "$kind_seen" = 0 ] || die '--kind may be specified only once'
      case "$2" in container|vm) kind="$2" ;; *) die '--kind needs container or vm' ;; esac
      kind_seen=1
      shift 2 ;;
    --remote-only) remote_only=1; shift ;;
    --tailnet) tailnet=1; shift ;;
    --canonical) canonical=1; shift ;;
    --codex-export) [ "$codex_export" = 0 ] || die '--codex-export may be specified only once'; codex_export=1; shift ;;
    -h|--help) usage; exit 0 ;;
    *) die 'unknown argument' ;;
  esac
done
[ -n "$LEASE_REQUESTED_SLOT" ] || die '--slot N is required'
if [ "$codex_export" = 1 ]; then
  [ "$remote_only:$tailnet:$canonical" = 0:0:0 ] || die '--codex-export cannot be combined with preview-only flags'
fi
enter_lane_run_temp "${LANE_ARGS[@]}"
# Keep evidence outside the temporary directories removed by the exit trap.
install -d -m 0700 "$ROOT/.build/test-runs"
CLEANUP_LOG_DIR="$(mktemp -d "$ROOT/.build/test-runs/preview.XXXXXX")"
chmod 0700 "$CLEANUP_LOG_DIR"
exec {output_lock}<"$CLEANUP_LOG_DIR"
flock -x "$output_lock"
python3 "$ROOT/dev/test-run-temp.py" retain "$ROOT/.build/test-runs" preview.
LOCAL_TEMP="$(mktemp -d "${TMPDIR:-/tmp}/subyard-agent-e2e.XXXXXX")"
# Used by the sourced lease helpers.
# shellcheck disable=SC2034
LEASE_PURPOSE=preview-lifecycle
[ "$codex_export" = 0 ] || LEASE_PURPOSE=codex-export

payload() {
  local vm="$1" phase="$2"; shift 2
  guest "$vm" /usr/sbin/runuser -u dev -- \
    env HOME=/home/dev USER=dev LOGNAME=dev \
    SUBYARD_E2E_RUN_ID="$LEASE_RUN" SUBYARD_E2E_VM="$vm" \
    SUBYARD_E2E_TYPE=subyard-pair "$@" \
    SUBYARD_PREVIEW_TAILNET="$tailnet" \
    SUBYARD_PREVIEW_KIND="$kind" \
    SUBYARD_PREVIEW_CANONICAL="$canonical" \
    SUBYARD_PREVIEW_CODEX_EXPORT="$codex_export" \
    bash -c 'cd "$1"; shift; exec bash "$@"' subyard \
    "${GUEST_DIRS[$vm]}/src" "${GUEST_DIRS[$vm]}/src/dev/e2e/preview-lifecycle.sh" "$phase"
}
cleanup_step() {
  local step="$1" log="$CLEANUP_LOG_DIR/$1.log" rc=0 log_fd
  shift
  if { exec {log_fd}>"$log"; }; then
    "$@" >&"$log_fd" 2>&1 || rc=$?
    exec {log_fd}>&-
  else
    # A log write failure must not prevent the cleanup command from running.
    printf 'preview-acceptance: cannot log %s to %s\n' "$step" "$log" >&2
    "$@" || rc=$?
    [ "$rc" -ne 0 ] || return 1
  fi
  if [ "$rc" -ne 0 ]; then
    printf 'preview-acceptance: %s failed (exit %s), log %s\n' "$step" "$rc" "$log" >&2
    [ ! -f "$log" ] || tail -n 15 -- "$log" >&2
  fi
  return "$rc"
}
stop_lease_keeper() {
  kill "$LEASE_KEEPER_PID" || true
  wait "$LEASE_KEEPER_PID" || true
}
cleanup_acceptance() {
  local rc=$? cleanup_failed=0 vm
  trap - EXIT INT TERM
  set +e
  if [ -n "${GUEST_DIRS[2]:-}" ]; then
    cleanup_step owner-cleanup payload 2 owner-cleanup || cleanup_failed=1
  fi
  for vm in "${!GUEST_DIRS[@]}"; do
    cleanup_step "cleanup-guest-$vm" cleanup_guest "$vm" || cleanup_failed=1
  done
  if [ -n "${LEASE_KEEPER_PID:-}" ]; then
    cleanup_step lease-keeper stop_lease_keeper || cleanup_failed=1
  fi
  cleanup_step release-lease release_lease || cleanup_failed=1
  case "$LOCAL_TEMP" in /tmp/subyard-agent-e2e.*|"${TMPDIR:-/tmp}"/subyard-agent-e2e.*)
    cleanup_step local-cleanup find "$LOCAL_TEMP" -depth -delete || cleanup_failed=1 ;;
  esac
  cleanup_step release-run-temp release_run_temp || cleanup_failed=1
  if [ "$cleanup_failed" != 0 ]; then
    printf 'preview-acceptance: cleanup failed (workload exit %s)\n' "$rc" >&2
    rc=3
  fi
  exit "$rc"
}
trap cleanup_acceptance EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
printf 'preview-acceptance: cleanup logs in %s\n' "$CLEANUP_LOG_DIR"

acquire_lease
start_lease_keeper
bundle="$LOCAL_TEMP/worktree.tar.gz"
build_bundle "$ROOT" "$bundle"
bundle_hash="$(sha256sum "$bundle" | awk '{print $1}')"
for vm in 1 2; do
  prepare_guest "$vm" "$bundle" "$bundle_hash"
  guest "$vm" chown -R dev:dev "${GUEST_DIRS[$vm]}"
done
guest_root="${GUEST_DIRS[1]}"
guest 1 dd "of=$guest_root/peer-key" status=none < "$GUEST_IDENTITY"
guest 1 dd "of=$guest_root/peer-known-hosts" status=none < "$GUEST_KNOWN_HOSTS"
cat > "$LOCAL_TEMP/peer-config" <<EOF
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
    ConnectTimeout 5
    LogLevel ERROR
EOF
chmod 0600 "$LOCAL_TEMP/peer-config"
guest 1 dd "of=$guest_root/peer-config" status=none < "$LOCAL_TEMP/peer-config"
guest 1 chown dev:dev "$guest_root/peer-key" "$guest_root/peer-known-hosts" "$guest_root/peer-config"
guest 1 chmod 0600 "$guest_root/peer-key" "$guest_root/peer-known-hosts" "$guest_root/peer-config"

printf '%s acceptance: source SHA-256 %s\n' "$LEASE_PURPOSE" "$bundle_hash"
payload 2 owner-setup SUBYARD_PREVIEW_PEER_IP="${VM_IP[1]}"
payload 1 controller \
  SUBYARD_PREVIEW_REMOTE_ONLY="$remote_only" \
  SUBYARD_PREVIEW_PEER_CONFIG="$guest_root/peer-config" \
  SUBYARD_PREVIEW_PEER_IP="${VM_IP[2]}"
if [ "$codex_export" = 1 ]; then
  printf 'ok: local default/named and remote alias/canonical Codex export over existing L1 SSH routes verified\n'
  exit 0
fi
if [ "$tailnet" = 1 ]; then
  printf 'ok: synthetic owner Tailnet route, fallback and peer HTTP verified\n'
fi
if [ "$remote_only" = 1 ]; then
  printf 'ok: remote ProxyJump preview lifecycle verified\n'
else
  printf 'ok: local, named and remote ProxyJump preview lifecycle verified\n'
fi
