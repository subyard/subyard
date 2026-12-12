#!/usr/bin/env bash
# Fresh `yard orca up` bootstrap against real Incus and stock Orca. Disposable E2E VM only.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../../.." && pwd)"
# shellcheck source=config/profiles/orca/tests/e2e/orca-lane-output.bash
. "$ROOT/config/profiles/orca/tests/e2e/orca-lane-output.bash"
# shellcheck source=dev/e2e/lib-incus-file.sh
. "$ROOT/dev/e2e/lib-incus-file.sh"
# shellcheck source=dev/e2e/lib-power-upgrade-contracts.sh
. "$ROOT/dev/e2e/lib-power-upgrade-contracts.sh"
# shellcheck source=config/profiles/orca/release.env
. "$ROOT/config/profiles/orca/release.env"

STATE=''
PROJECT=''
INSTANCE=''
COLLISION_PID=''
KEEP_FAILED_UPGRADE=0
ORIGINAL_HOME="$HOME"
YARD_BIN="$ROOT/.build/yard"
EXISTING_YARD="${SUBYARD_E2E_ORCA_EXISTING_YARD:-0}"
CODEX_CONFIG="${SUBYARD_E2E_ORCA_CODEX_CONFIG:-0}"
CODEX_PERMISSIONS="${SUBYARD_E2E_ORCA_CODEX_PERMISSIONS:-0}"
MANAGED_AGENTS="${SUBYARD_E2E_ORCA_MANAGED_AGENTS:-0}"
CLAUDE_ADOPTION="${SUBYARD_E2E_ORCA_CLAUDE_ADOPTION:-$MANAGED_AGENTS}"
CLAUDE_RECOVERY_ONLY="${SUBYARD_E2E_ORCA_CLAUDE_RECOVERY_ONLY:-0}"
CODEX_APPROVALS_ONLY="${SUBYARD_E2E_ORCA_CODEX_APPROVALS_ONLY:-0}"
SSH_AGENT="${SUBYARD_E2E_ORCA_SSH_AGENT:-0}"
KEEP_FAILED="${SUBYARD_E2E_ORCA_KEEP_FAILED:-0}"
RESUME_STATE="${SUBYARD_E2E_ORCA_RESUME:-}"
FIXTURE_READY=0
INSTALLED_RELEASE=''
UPGRADE_FROM="${SUBYARD_E2E_ORCA_UPGRADE_FROM:-}"
UPGRADE_INSTALLER_SHA256="${SUBYARD_E2E_ORCA_UPGRADE_INSTALLER_SHA256:-}"
UPGRADE_TARGET="${SUBYARD_E2E_ORCA_UPGRADE_TARGET:-}"
HANDLER_ACCEPTANCE="${SUBYARD_E2E_ORCA_HANDLER_ACCEPTANCE:-}"
STUCK_RECOVERY="${SUBYARD_E2E_ORCA_STUCK_RECOVERY:-0}"
if [ "$STUCK_RECOVERY" = 1 ] && [ -z "$UPGRADE_FROM" ]; then
  IFS=$'\t' read -r UPGRADE_FROM UPGRADE_INSTALLER_SHA256 _ _ < <(
    published_anchor
  )
fi
# Handler acceptance rolls back to its predecessor, so it defaults to the newest published release:
# the anchor is below the declared rollback boundaries, and the newest one pins the previous Orca.
if [ -n "$HANDLER_ACCEPTANCE" ] && [ -z "$UPGRADE_FROM" ]; then
  IFS=$'\t' read -r UPGRADE_FROM UPGRADE_INSTALLER_SHA256 _ _ < <(
    sort -t $'\t' -k1,1V "$ROOT/dev/e2e/published-upgrade-baselines.tsv" | tail -n 1
  )
fi


stage() { printf 'orca-bootstrap-e2e: %s\n' "$*" >&2; }
die() { printf 'orca-bootstrap-e2e: %s\n' "$*" >&2; exit 1; }

[ "${SUBYARD_E2E_ORCA_BOOTSTRAP:-}" = 1 ] \
  || die 'set SUBYARD_E2E_ORCA_BOOTSTRAP=1 inside a disposable test host'
[ "${SUBYARD_E2E_VM:-}" = 1 ] || die 'run on VM1 through dev/agent-e2e.sh'
case "$EXISTING_YARD" in
  0|1) ;;
  *) die 'SUBYARD_E2E_ORCA_EXISTING_YARD must be 0 or 1' ;;
esac
case "$CODEX_CONFIG" in
  0) ;;
  1) EXISTING_YARD=1 ;;
  *) die 'SUBYARD_E2E_ORCA_CODEX_CONFIG must be 0 or 1' ;;
esac
case "$MANAGED_AGENTS" in
  0) ;;
  # Shares the installed Codex and Claude yard prepared for Codex permissions.
  1)
    [ "$CODEX_PERMISSIONS" = 0 ] || die 'managed agents acceptance is separate from Codex permissions'
    CODEX_PERMISSIONS=1
    ;;
  *) die 'SUBYARD_E2E_ORCA_MANAGED_AGENTS must be 0 or 1' ;;
esac
case "$CODEX_PERMISSIONS" in
  0) ;;
  1)
    [ "$EXISTING_YARD" = 0 ] && [ "$CODEX_CONFIG" = 0 ] && [ -z "$UPGRADE_FROM" ] \
      || die 'Codex permissions acceptance is separate from config and upgrade modes'
    ;;
  *) die 'SUBYARD_E2E_ORCA_CODEX_PERMISSIONS must be 0 or 1' ;;
esac
case "$CODEX_APPROVALS_ONLY" in
  0) ;;
  1) [ "$CODEX_PERMISSIONS" = 1 ] || die 'approval-only coverage requires Codex permissions mode' ;;
  *) die 'SUBYARD_E2E_ORCA_CODEX_APPROVALS_ONLY must be 0 or 1' ;;
esac
case "$SSH_AGENT" in
  0) ;;
  1)
    [ "$EXISTING_YARD" = 0 ] && [ "$CODEX_PERMISSIONS" = 0 ] && [ -z "$UPGRADE_FROM" ] \
      || die 'SSH agent acceptance is separate from config and upgrade modes'
    ;;
  *) die 'SUBYARD_E2E_ORCA_SSH_AGENT must be 0 or 1' ;;
esac
case "$KEEP_FAILED" in 0|1) ;; *) die 'SUBYARD_E2E_ORCA_KEEP_FAILED must be 0 or 1' ;; esac
if [ "$KEEP_FAILED" = 1 ] || [ -n "$RESUME_STATE" ]; then
  [ "$SSH_AGENT" = 1 ] || die 'retaining or resuming a fixture is supported only in SSH agent mode'
fi
if [ -n "$UPGRADE_FROM" ]; then
  [ "$CODEX_CONFIG" = 0 ] || die 'Codex config and predecessor upgrade modes are separate checks'
  [[ "$UPGRADE_FROM" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || die 'upgrade source must be an exact published version'
  [[ "$UPGRADE_INSTALLER_SHA256" =~ ^[0-9a-f]{64}$ ]] || die 'the published installer SHA-256 is required'
  EXISTING_YARD=1
fi
if [ -n "$UPGRADE_TARGET" ]; then
  [ -n "$UPGRADE_FROM" ] || die 'an exact upgrade target requires a published predecessor'
  [[ "$UPGRADE_TARGET" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] \
    || die 'upgrade target must be an exact published version'
fi
case "$STUCK_RECOVERY" in
  0) ;;
  1)
    [ -z "$HANDLER_ACCEPTANCE" ] && [ -n "$UPGRADE_TARGET" ] \
      || die 'stuck recovery needs the published stuck target and no handler acceptance'
    ;;
  *) die 'SUBYARD_E2E_ORCA_STUCK_RECOVERY must be 0 or 1' ;;
esac
case "$HANDLER_ACCEPTANCE" in
  ''|direct) ;;
  *) die 'SUBYARD_E2E_ORCA_HANDLER_ACCEPTANCE must be direct' ;;
esac
[ -z "$HANDLER_ACCEPTANCE" ] || [ -n "$UPGRADE_FROM" ] \
  || die 'Orca handler acceptance requires a published predecessor'
# Rollback to a release at or below a declared refusing boundary (core:yard-stores through
# 0.35.0) is refused.
[ -z "$HANDLER_ACCEPTANCE" ] || printf '%s\n' 0.36.0 "$UPGRADE_FROM" | sort -V -C \
  || die 'Orca handler acceptance rolls back and needs a predecessor of 0.36.0 or later'
for command in git go incus jq python3 rg script sg sudo timeout; do
  command -v "$command" >/dev/null 2>&1 || die "$command is required"
done
sudo -n true || die 'passwordless sudo is required on the disposable VM'
platform_marker="$ORIGINAL_HOME/.cache/subyard-e2e-platform/.subyard-e2e-platform-marker"

incus() {
  if [ -S /var/lib/incus/unix.socket ] && [ ! -w /var/lib/incus/unix.socket ]; then
    sudo -n /usr/bin/incus "$@"
  else
    /usr/bin/incus "$@"
  fi
}
reexec_with_incus_group() {
  local command
  # Exported lane inputs survive sg; normalize them again before claiming STATE.
  printf -v command 'exec bash %q' "$ROOT/config/profiles/orca/tests/e2e/orca-bootstrap.sh"
  exec sg incus-admin -c "$command"
}

ensure_owner_incus() {
  local platform_root="$ORIGINAL_HOME/.cache/subyard-e2e-platform/incus"
  if ! id -nG | tr ' ' '\n' | grep -Fx >/dev/null incus-admin \
    && id -nG "$(id -un)" | tr ' ' '\n' | grep -Fx >/dev/null incus-admin; then
    reexec_with_incus_group
  fi
  if ! /usr/bin/incus query '/1.0/instances?project=default' >/dev/null 2>&1 \
    || ! /usr/bin/incus storage show default --project default >/dev/null 2>&1 \
    || ! /usr/bin/incus network show incusbr0 --project default >/dev/null 2>&1; then
    (
      # Prepare only the host platform; the Orca yard remains uninitialized.
      # shellcheck source=tests/helpers/test-context.sh
      . "$ROOT/tests/helpers/test-context.sh"
      setup_test_context "$platform_root/bootstrap"
      export SUBYARD_USER SUBYARD_OPERATOR_HOME="$ORIGINAL_HOME"
      SUBYARD_USER="$(id -un)"
      export SUBYARD_CONFIG_DIR="$ROOT/config"
      export SUBYARD_CONFIG_HOME="$platform_root/config" SUBYARD_HOME="$platform_root/data"
      export STORAGE_PATH="$platform_root/incus/storage"
      export HOST_BASE="$platform_root/host-data" RESTRICTED_DISK_PATHS="$platform_root/host-data"
      set -a
      # shellcheck source=config/host.env
      . "$ROOT/config/host.env"
      set +a
      prepare_test_incus_dispatcher "$ROOT" || exit
      bash "$ROOT/scripts/01-install-incus.sh" --yes
    )
  fi
  if ! id -nG | tr ' ' '\n' | grep -Fx >/dev/null incus-admin \
    && id -nG "$(id -un)" | tr ' ' '\n' | grep -Fx >/dev/null incus-admin; then
    reexec_with_incus_group
  fi
  # Public migration uses the native session, not the sudo-backed incus wrapper.
  /usr/bin/incus query '/1.0/instances?project=default' >/dev/null \
    || die 'owner Incus API is unavailable in the actual execution session'
  /usr/bin/incus storage show default --project default >/dev/null \
    || die 'owner default storage is unavailable after platform preparation'
  /usr/bin/incus network show incusbr0 --project default >/dev/null \
    || die 'owner default bridge is unavailable after platform preparation'
  stage 'owner native Incus prerequisites are ready before public bootstrap'
}
yard() {
  if ! id -nG | tr ' ' '\n' | grep -Fx >/dev/null incus-admin \
    && id -nG "$(id -un)" | tr ' ' '\n' | grep -Fx >/dev/null incus-admin; then
    local command
    printf -v command '%q ' "$YARD_BIN" "$@"
    timeout --signal=TERM --kill-after=5s 900 sg incus-admin -c "exec $command"
  else
    timeout --signal=TERM --kill-after=5s 900 "$YARD_BIN" "$@"
  fi
}
guest_root() { incus --project "$PROJECT" exec "$INSTANCE" -- "$@"; }
guest_dev() {
  incus --project "$PROJECT" exec "$INSTANCE" --user 1000 --group 1000 \
    --env HOME=/home/dev -- "$@"
}

print_bootstrap_service_diagnostics() {
  local unit="$STATE/bootstrap-unit.out" journal="$STATE/bootstrap-journal.out"
  install -m 0600 /dev/null "$unit"
  install -m 0600 /dev/null "$journal"
  guest_root timeout --signal=TERM --kill-after=2s 10 systemctl show subyard-orca.service \
    -p ActiveState -p SubState -p Result -p ExecMainStatus >"$unit" 2>/dev/null || true
  guest_root timeout --signal=TERM --kill-after=2s 10 journalctl \
    -u subyard-orca.service --no-pager -n 40 -o cat >"$journal" 2>/dev/null || true
  python3 - "$unit" "$STATE/bootstrap-terminal.out" "$journal" <<'PY_BOOTSTRAP_DIAGNOSTICS'
import pathlib
import re
import sys

for label, name in zip(("bootstrap-unit", "bootstrap-terminal", "bootstrap-journal"), sys.argv[1:]):
    try:
        with pathlib.Path(name).open("rb") as source:
            size = source.seek(0, 2)
            source.seek(max(0, size - 8192))
            data = source.read(8192)
        if size > 8192:
            data = data.partition(b"\n")[2]
    except OSError:
        data = b""
    text = data.decode(errors="replace").replace("\r", "\n")
    text = re.sub(r"\x1b\[[0-?]*[ -/]*[@-~]", "", text)
    # Follow the upgrade diagnostic's conservative capability redaction, also
    # stripping every URL and the stock Orca capability field names.
    text = re.sub(r"(?i)[a-z][a-z0-9+.-]*://\S+", "<redacted>", text)
    text = re.sub(r"(?im)^.*(?:authorization|bearer|pairing|token|secret|password|publicKeyB64|capability).*$", "<redacted>", text)
    text = re.sub(r"[A-Za-z0-9_+/=-]{64,}", "<redacted>", text)
    lines = text.splitlines()
    if label == "bootstrap-terminal":
        lines = [line for line in lines if re.search(r"(?i)orca|service|start|ready|active|fail|error|exit", line)]
    for line in lines[-20:]:
        print(f"{label}: {line[:512]}", file=sys.stderr)
    if not lines:
        print(f"{label}: diagnostics unavailable", file=sys.stderr)
PY_BOOTSTRAP_DIAGNOSTICS
}

orca_rpc() {
  guest_dev /usr/bin/python3 -B /tmp/orca-projects-helper.py rpc "$@"
}

stock_orca_probe() {
  stage 'probing pinned stock operations in a disposable profile'
  # Predecessor fixtures keep their old server. Probe the pinned independent
  # client already required by this fixture, without changing that server.
  install_stock_orca_client
  python3 -B "$ROOT/config/profiles/orca/tests/e2e/orca-projects-helper.py" stock-probe \
    --version "$ORCA_VERSION" \
    --registration "$ROOT/config/profiles/orca/resources/orca/registration" \
    --library "$ROOT/scripts/lib/checkout-discovery"
}

# Installed registration sources of a runtime root: Orca modules plus the shared
# checkout discovery library, which older releases kept among the Orca modules.
registration_sources_of() {
  local path
  for path in "$1"/config/profiles/orca/resources/orca/registration/*.py \
    "$1"/scripts/lib/checkout-discovery/discovery.py "$1"/scripts/lib/checkout-discovery/inventory.py; do
    [ ! -f "$path" ] || printf '%s\t%s\n' "${path##*/}" "$path"
  done | LC_ALL=C sort | cut -f 2
}

# Reads the catalog first: a failed or invalid read fails the fixture, so a negative use
# (`orca_catalog_has PATH && die ...`) can never pass on a missing catalog.
orca_catalog_has() {
  local path="$1" catalog
  catalog="$(orca_rpc repo.list)" || die 'Orca repository catalog read failed'
  jq -e '.repos | type == "array"' <<<"$catalog" >/dev/null || die 'Orca repository catalog is invalid'
  jq -e --arg path "$path" \
    '.repos | any(.path == $path and ((.executionHostId // "local") == "local") and (.connectionId // null) == null)' \
    <<<"$catalog" >/dev/null
}

orca_repo_id() {
  local path="$1"
  orca_rpc repo.list | jq -er --arg path "$path" \
    '[.repos[] | select(.path == $path and ((.executionHostId // "local") == "local") and (.connectionId // null) == null)] | select(length == 1) | .[0].id'
}

orca_registration_hash() {
  local files=() path
  if [ "$#" -gt 0 ]; then
    while IFS= read -r path; do
      files+=("/usr/local/libexec/subyard/orca-registration/${path##*/}")
    done < <(registration_sources_of "$1")
  fi
  guest_root sh -c '
    set -eu
    [ "$#" -gt 0 ] || set -- /usr/local/libexec/subyard/orca-registration/*.py
    for path do
      digest="$(sha256sum "$path" | cut -d " " -f 1)"
      printf "%s  %s\n" "$digest" "${path##*/}"
    done | sha256sum | cut -d " " -f 1
  ' sh "${files[@]}"
}

orca_hook_hash() {
  guest_root sha256sum /usr/local/libexec/subyard/projects-changed.d/orca | cut -d ' ' -f 1
}

release_orca_helper_hash() {
  local release_root="$1" path digest
  {
    while IFS= read -r path; do
      digest="$(sha256sum "$path" | cut -d ' ' -f 1)"
      printf '%s  %s\n' "$digest" "${path##*/}"
    done < <(registration_sources_of "$release_root")
  } | sha256sum | cut -d ' ' -f 1
}

seed_handler_cache() {
  guest_dev python3 - /srv/workspaces/handler-upgrade/src/.build/cache <<'YARD'
import os, sys
os.makedirs(sys.argv[1], exist_ok=True)
fd = os.open(sys.argv[1], os.O_RDONLY | os.O_DIRECTORY)
try:
    for index in range(3):
        os.close(os.open(str(index), os.O_WRONLY | os.O_CREAT, 0o600, dir_fd=fd))
finally:
    os.close(fd)
YARD
}

# Bounded facts for a lost saved checkout: its catalog records, its tab and the Orca service.
keep_session_diagnostics() {
  local path="$1" tab="$2"
  guest_root systemctl show -p ActiveState -p MainPID subyard-orca.service >&2 || :
  orca_rpc repo.list | jq -c --arg path "$path" '[.repos[] | select(.path == $path)
    | {id, kind, executionHostId, connectionId}]' >&2 || printf 'repo.list failed\n' >&2
  orca_rpc session.tabs.listAll | jq -c --arg id "$tab" \
    '{tab: (.snapshots | any(.tabs | any(.id == $id)))}' >&2 || printf 'session.tabs.listAll failed\n' >&2
  guest_root journalctl -u subyard-orca.service -u subyard-orca-discovery.service --no-pager -n 40 -o cat \
    | grep -Ei 'handler-upgrade|keep-session|prun|remov|error' | grep -Fv 'orca://' | tail -n 20 >&2 || :
}

# Releases with periodic discovery register new nested checkouts through it, not through sync.
predecessor_discovers() {
  guest_root systemctl cat subyard-orca-discovery.service >/dev/null 2>&1
}

await_predecessor_repo() {
  local path="$1" attempt
  for attempt in $(seq 1 120); do
    orca_repo_id "$path" >/dev/null 2>&1 && return 0
    predecessor_discovers || return 1
    [ "$attempt" != 1 ] || guest_root systemctl start --no-block subyard-orca-discovery.service
    sleep 2
  done
  return 1
}

worktree_tab_ids() {
  local snapshots
  snapshots="$(orca_rpc session.tabs.listAll)" || return 1
  jq -e '.snapshots | type == "array"' <<<"$snapshots" >/dev/null || return 1
  jq -r --arg worktree "$1" '.snapshots[] | select(.worktree == $worktree) | .tabs[] | .id' <<<"$snapshots"
}

# Create a saved Codex chat in one exact worktree and print its tab ID. Stock Orca saves no
# terminal output without a GUI client, so a chat is the saved user session a cleanup retains.
seed_saved_chat_tab() {
  local worktree="$1" before after tab
  before="$(worktree_tab_ids "$worktree")" || return 1
  guest_dev python3 -B - "id:$worktree" <<'YARD' >/dev/null || return 1
import hashlib, json, sys, time, uuid
sys.path.insert(0, "/usr/local/libexec/subyard/orca-registration")
from transport import RuntimeRPC
rpc = RuntimeRPC("/srv/agents/orca/config/orca/orca-runtime.json", timeout=30)
session = str(uuid.uuid4())
fields = {"worktree": sys.argv[1], "agent": "codex"}
payload = {"method": "agentSession.create", "sessionId": session, "fields": fields}
digest = hashlib.sha256(json.dumps(payload, sort_keys=True, separators=(",", ":")).encode()).hexdigest()
# Stock Orca's durable ledger requires a timestamp and 32 hex entropy digits.
envelope = {"sessionId": session, "clientOperationId": str(time.time_ns() // 1_000_000) + "-" + uuid.uuid4().hex,
            "expectedRuntimeFence": None, "payloadFingerprint": digest}
assert rpc.call("agentSession.create", {**fields, "envelope": envelope}).get("ok") is True
YARD
  for _ in $(seq 1 30); do
    after="$(worktree_tab_ids "$worktree")" || return 1
    tab="$(comm -13 <(sort <<<"$before") <(sort <<<"$after") | sed -n '1p')"
    if [ -n "$tab" ] && orca_rpc session.tabs.listAll | jq -e --arg id "$tab" \
        '.snapshots | any(.tabs[] | .id == $id and .type == "agent-session" and (.sessionId | type) == "string")' \
        >/dev/null; then
      printf '%s\n' "$tab"
      return 0
    fi
    sleep 1
  done
  return 1
}

run_candidate_handler_acceptance() {
  local mode="$1" target_version="$release_version"
  local upgrade_source gone gone_before keep_session keep_id keep_tab_id
  local legacy_helper target_root target_helper target_hook rolled_back_version
  local rollback_root rollback_helper rollback_helpers restored_helper restored_hook
  local primary_project="$PROJECT" primary_instance="$INSTANCE" primary_pid
  local secondary_helper_after secondary_hook_after
  local secondary_active secondary_enabled secondary_ssh_port secondary_orca_port

  stage "seeding missing-checkout records for $mode candidate handler acceptance"
  e2e_install_guest_file "$PROJECT" "$INSTANCE" "$ROOT/config/profiles/orca/tests/e2e/orca-projects-helper.py" \
    /tmp/orca-projects-helper.py --mode 0755
  upgrade_source="$STATE/host/handler-upgrade-source"
  mkdir -p "$upgrade_source"
  printf 'handler upgrade fixture\n' >"$upgrade_source/README"
  yard sync "$upgrade_source" --name handler-upgrade --yes >/dev/null
  gone=/srv/workspaces/handler-upgrade/src/gone
  keep_session=/srv/workspaces/handler-upgrade/src/keep-session
  guest_dev git init -q "$gone"
  guest_dev git init -q "$keep_session"
  yard orca sync --yes >/dev/null
  await_predecessor_repo "$gone" || die 'gone checkout was not registered by the predecessor'
  await_predecessor_repo "$keep_session" || die 'keep-session checkout was not registered'
  keep_id="$(orca_repo_id "$keep_session")" || die 'keep-session checkout was not registered'
  # A user session: an empty terminal tab of a deleted checkout is a stale layout that the
  # first cleanup after a yard restart may drop; a saved chat is retained.
  keep_tab_id="$(seed_saved_chat_tab "$keep_id::$keep_session")" \
    || die 'saved chat tab was not created'
  # Leave registered missing paths for the candidate to reconcile. A predecessor with
  # periodic discovery may already prune the empty one; the anchor must not.
  guest_dev rm -rf -- "$gone" "$keep_session"
  if orca_catalog_has "$gone"; then
    gone_before=retained
  elif predecessor_discovers; then
    gone_before=pruned-by-predecessor
  else
    die 'predecessor unexpectedly pruned the gone checkout'
  fi

  stage 'installing Orca in a named yard and stopping only its service'
  secondary_ssh_port="$(free_port)"
  while [ "$secondary_ssh_port" = "$(setting_value SSH_PORT)" ]; do
    secondary_ssh_port="$(free_port)"
  done
  secondary_orca_port="$(free_port)"
  while [ "$secondary_orca_port" = "$secondary_ssh_port" ] \
    || [ "$secondary_orca_port" = "$(setting_value ORCA_HOST_PORT)" ]; do
    secondary_orca_port="$(free_port)"
  done
  install -d -m 0700 "$SUBYARD_CONFIG_HOME/yards/secondary"
  cat >"$SUBYARD_CONFIG_HOME/yards/secondary/config.env" <<EOF_SECONDARY_HANDLER
INCUS_PROJECT=$PROJECT-secondary
YARD_INSTANCE_NAME=$INSTANCE-secondary
SSH_PORT=$secondary_ssh_port
ORCA_HOST_PORT=$secondary_orca_port
ENVIRONMENT_PROFILES=orca
CODING_TOOL_INTEGRATIONS=claude
ORCA_ADVERTISE_HOST=127.0.0.1
EOF_SECONDARY_HANDLER
  chmod 0600 "$SUBYARD_CONFIG_HOME/yards/secondary/config.env"
  yard -Y secondary init --yes >/dev/null
  yard -Y secondary start --yes >/dev/null
  yard -Y secondary orca up --yes >/dev/null
  yard -Y secondary orca down --yes >/dev/null
  PROJECT="$primary_project-secondary"
  INSTANCE="$primary_instance-secondary"
  secondary_active="$(guest_root systemctl is-active subyard-orca.service 2>/dev/null || true)"
  PROJECT="$primary_project"
  INSTANCE="$primary_instance"
  [ "$secondary_active" = inactive ] || die 'named-yard Orca did not become inactive after down'

  legacy_helper="$(orca_registration_hash)"
  primary_pid="$(guest_root systemctl show -p MainPID --value subyard-orca.service)"

  stage 'seeding a representative cache before candidate activation'
  seed_handler_cache
  stage "updating the $mode predecessor to candidate $target_version"
  YARD_RELEASE_BASE_URL="file://$STATE/release" \
    yard update --version "$target_version" --yes >"$STATE/handler-candidate-update.out" \
      2>"$STATE/handler-candidate-update.err" || {
        KEEP_FAILED_UPGRADE=1
        report_config_failure "$STATE/handler-candidate-update.err"
        die 'candidate handler update failed'
      }
  [ "$(yard version)" = "yard $target_version" ] || die 'candidate release is not active'
  target_root="$SUBYARD_HOME/runtime/$(readlink "$SUBYARD_HOME/runtime/current")"
  target_helper="$(release_orca_helper_hash "$target_root")"
  [ "$(orca_registration_hash)" = "$target_helper" ] \
    || die 'candidate update did not install the target registration helpers'
  target_hook="$(orca_hook_hash)"
  guest_root systemctl is-enabled --quiet subyard-orca-discovery.timer \
    || die 'candidate activation did not enable periodic discovery'
  guest_root systemctl is-active --quiet subyard-orca-discovery.timer \
    || die 'candidate activation did not schedule periodic discovery'
  [ "$(guest_root systemctl show -p MainPID --value subyard-orca.service)" = "$primary_pid" ] \
    || die 'candidate helper refresh restarted active Orca'
  PROJECT="$primary_project-secondary"
  INSTANCE="$primary_instance-secondary"
  secondary_helper_after="$(orca_registration_hash)"
  secondary_hook_after="$(orca_hook_hash)"
  secondary_active="$(guest_root systemctl is-active subyard-orca.service 2>/dev/null || true)"
  secondary_enabled="$(guest_root systemctl is-enabled subyard-orca.service 2>/dev/null || true)"
  PROJECT="$primary_project"
  INSTANCE="$primary_instance"
  [ "$secondary_helper_after" = "$target_helper" ] \
    && [ "$secondary_hook_after" = "$target_hook" ] \
    || die 'candidate update did not refresh the named-yard helper contract'
  [ "$secondary_active" = inactive ] || die 'candidate update changed stopped named-yard Orca state'
  [ "$secondary_enabled" = disabled ] || die 'candidate update changed disabled named-yard Orca state'
  yard orca sync --yes >"$STATE/handler-candidate-sync.out" 2>"$STATE/handler-candidate-sync.err"
  orca_catalog_has "$gone" && die 'candidate helper retained the empty missing checkout'
  [ "$(orca_repo_id "$keep_session")" = "$keep_id" ] \
    || die 'candidate helper changed the keep-session repository identity'
  orca_rpc session.tabs.listAll | jq -e --arg id "$keep_tab_id" \
    '.snapshots | any(.tabs | any(.id == $id))' >/dev/null \
    || die 'candidate helper lost the saved session tab'
  assert_orca_runtime_json_preserved
  client_status "$pairing" upgrade-client

  stage 'checking rollback helper state and explicit Orca restoration'
  yard update --rollback --yes >/dev/null || die 'rollback failed'
  rolled_back_version="$(yard --version)"
  rollback_root="$SUBYARD_HOME/runtime/$(readlink "$SUBYARD_HOME/runtime/current")"
  rollback_helper="$(release_orca_helper_hash "$rollback_root")"
  # An anchor updater retains the candidate helpers; a newer predecessor may refresh its own.
  if [ "$(orca_registration_hash)" = "$target_helper" ] && [ "$(orca_hook_hash)" = "$target_hook" ]; then
    rollback_helpers=candidate
  elif [ "$(orca_registration_hash "$rollback_root")" = "$rollback_helper" ]; then
    rollback_helpers=predecessor
  else
    die 'rollback left neither the candidate nor the predecessor helper contract'
  fi
  printf 'orca-handler-rollback-evidence: from=%s rollback=%s rollback-helpers=%s\n' \
    "$UPGRADE_FROM" "$rolled_back_version" "$rollback_helpers"
  yard orca sync --yes >/dev/null
  [ "$(orca_repo_id "$keep_session")" = "$keep_id" ] \
    || die 'rollback with the candidate helper lost the saved checkout'
  assert_orca_runtime_json_preserved
  client_status "$pairing" upgrade-client
  # Keep the explicit published-owner repair separate from the cache assay.
  guest_dev rm -rf -- /srv/workspaces/handler-upgrade/src/.build/cache
  yard orca up --yes >/dev/null
  restored_helper="$(orca_registration_hash)"
  restored_hook="$(orca_hook_hash)"
  # Published old installers overwrite their files without deleting new modules.
  [ "$(orca_registration_hash "$rollback_root")" = "$rollback_helper" ] \
    || die 'anchor Orca up did not restore its helper contract'

  assert_package_rollback

  stage 'checking stopped-yard deferred repair with simultaneous candidate config drift'
  seed_handler_cache
  yard stop --yes >/dev/null
  YARD_RELEASE_BASE_URL="file://$STATE/release" \
    yard update --version "$target_version" --yes >/dev/null || die 'stopped-yard forward update failed'
  [ "$(incus --project "$PROJECT" list "$INSTANCE" --format csv -c s)" = STOPPED ] \
    || die 'candidate update started the stopped yard'
  yard start --yes >/dev/null
  [ "$(orca_registration_hash)" = "$restored_helper" ] \
    && [ "$(orca_hook_hash)" = "$restored_hook" ] \
    || die 'stopped-yard update repaired guest helpers before the first init'
  yard init --yes >/dev/null || die 'first init did not repair the stopped-yard helper'
  [ "$(orca_registration_hash)" = "$target_helper" ] \
    && [ "$(orca_hook_hash)" = "$target_hook" ] \
    || die 'first init after start did not converge the target helper contract'
  e2e_install_guest_file "$PROJECT" "$INSTANCE" "$ROOT/config/profiles/orca/tests/e2e/orca-projects-helper.py" \
    /tmp/orca-projects-helper.py --mode 0755
  # The restarted yard's Orca may still be starting; wait for its catalog before comparing.
  for _ in $(seq 1 60); do
    orca_rpc repo.list >/dev/null 2>&1 && break
    sleep 2
  done
  [ "$(orca_repo_id "$keep_session")" = "$keep_id" ] \
    || { keep_session_diagnostics "$keep_session" "$keep_tab_id"
         die 'stopped-yard repair changed the keep-session repository identity'; }
  assert_orca_runtime_json_preserved
  client_status "$pairing" upgrade-client
  printf 'orca-handler-candidate-evidence: mode=%s from=%s rollback=%s rollback-helpers=%s target=%s legacy-helper=%s target-helper=%s keep-session=retained gone-before=%s gone=pruned stopped-repair=converged\n' \
    "$mode" "$UPGRADE_FROM" "$rolled_back_version" "$rollback_helpers" "$target_version" "$legacy_helper" "$target_helper" "$gone_before"
}

orca_package_version() {
  guest_root dpkg-query -W -f='${Version}' orca-ide
}

# From the restored predecessor, update to the candidate, whose orca up moves the package
# forward; a later Subyard rollback keeps it. The predecessor's own helpers, which yard init
# installs, run against the newer package; its status names the mismatch and its orca up never
# breaks the running service. The yard is left on the predecessor with the newer package.
assert_package_rollback() {
  local predecessor_package candidate_pid rollback_version rollback_root rollback_helper
  local predecessor_pid up_status=0 claude_before claude_changes
  stage 'checking Subyard rollback after the candidate installed its pinned Orca package'
  predecessor_package="$(orca_package_version)" || die 'predecessor Orca package version is unreadable'
  claude_before="$(guest_root jq -cS . /home/dev/.claude/settings.json)" \
    || die 'Claude settings are unreadable before the candidate package'
  YARD_RELEASE_BASE_URL="file://$STATE/release" \
    yard update --version "$release_version" --yes >"$STATE/package-candidate-update.out" 2>&1 \
    || { tail -n 40 "$STATE/package-candidate-update.out" >&2; die 'update to the candidate before its package failed'; }
  [ "$(yard version)" = "yard $release_version" ] || die 'candidate release is not active before its package'
  yard orca up --yes >"$STATE/package-candidate-up.out" 2>&1 \
    || { tail -n 40 "$STATE/package-candidate-up.out" >&2; die 'candidate Orca up failed'; }
  [ "$(orca_package_version)" = "$ORCA_VERSION" ] || die 'candidate Orca up did not install the pinned package'
  if [ "$predecessor_package" = "$ORCA_VERSION" ]; then
    printf 'orca-package-rollback-evidence: package=%s unchanged; rollback package checks not applicable\n' "$ORCA_VERSION"
    return 0
  fi
  assert_orca_readiness
  client_status "$pairing" upgrade-client
  # The new package may replace only its own Claude hooks and status line; the other
  # preserved projections keep their baselines.
  claude_changes="$(guest_root jq -c --argjson before "$claude_before" '
    def commands: [.[]?[]?.hooks[]?.command] | unique;
    . as $after
    | {keys: ([($after | keys_unsorted[]), ($before | keys_unsorted[])] | unique
         | map(select($after[.] != $before[.]))),
       hooks: ((($after.hooks | commands) - ($before.hooks | commands))
         + (($before.hooks | commands) - ($after.hooks | commands))),
       statusLine: (if $after.statusLine == $before.statusLine then null else $after.statusLine end)}
    ' /home/dev/.claude/settings.json)" \
    || die 'Claude settings are unreadable after the candidate package'
  jq -e 'all(.hooks[]; test("orca"; "i"))
    and (.statusLine == null or (.statusLine | tostring | test("orca"; "i")))' <<<"$claude_changes" >/dev/null \
    || die "the candidate Orca package changed non-Orca Claude settings: $(cut -c1-2000 <<<"$claude_changes")"
  printf 'orca-package-claude-settings: keys=%s statusLine=%s hooks=%s\n' \
    "$(jq -c .keys <<<"$claude_changes")" "$(jq -c .statusLine <<<"$claude_changes" | cut -c1-300)" \
    "$(jq -c '.hooks | length' <<<"$claude_changes")"
  CLAUDE_HOOKS_COUNT="$(guest_root jq -er '.hooks | length | select(. > 0)' /home/dev/.claude/settings.json)" \
    || die 'the candidate Orca package left no Claude hooks'
  CLAUDE_HOOKS_HASH="$(guest_json_projection_hash '.hooks' /home/dev/.claude/settings.json)" \
    || die 'Claude hooks could not be fingerprinted after the candidate package'
  CLAUDE_STATUS_HASH="$(guest_json_projection_hash '.statusLine | select(. != null)' /home/dev/.claude/settings.json)" \
    || die 'the candidate Orca package left no Claude status line'
  candidate_pid="$(guest_root systemctl show -p MainPID --value subyard-orca.service)"
  yard update --rollback --yes >"$STATE/package-rollback.out" 2>&1 \
    || { tail -n 40 "$STATE/package-rollback.out" >&2; die 'rollback after the candidate package failed'; }
  rollback_version="$(yard --version)"
  [ "$rollback_version" != "yard $release_version" ] || die 'rollback did not activate the predecessor'
  [ "$(orca_package_version)" = "$ORCA_VERSION" ] || die 'Subyard rollback changed the Orca package'
  # The recovery path for a rolled-back yard: init installs the predecessor's own helpers.
  yard init --yes >"$STATE/package-rollback-init.out" 2>&1 \
    || { tail -n 40 "$STATE/package-rollback-init.out" >&2; die 'predecessor init failed against the newer Orca package'; }
  rollback_root="$SUBYARD_HOME/runtime/$(readlink "$SUBYARD_HOME/runtime/current")"
  rollback_helper="$(release_orca_helper_hash "$rollback_root")"
  # Published old installers overwrite their files without deleting new modules.
  [ "$(orca_registration_hash "$rollback_root")" = "$rollback_helper" ] \
    || die 'predecessor init did not install its own helper contract'
  [ "$(orca_package_version)" = "$ORCA_VERSION" ] || die 'predecessor init changed the Orca package'
  guest_root systemctl is-active --quiet subyard-orca.service || die 'Orca stopped after the rollback'
  assert_orca_readiness
  yard orca status >"$STATE/package-rollback-status.out" 2>&1 || :
  grep -Fq 'pinned release missing or corrupt' "$STATE/package-rollback-status.out" \
    || { cat "$STATE/package-rollback-status.out" >&2; die 'predecessor status did not name the newer Orca package'; }
  yard orca sync --yes >"$STATE/package-rollback-sync.out" 2>&1 \
    || { tail -n 40 "$STATE/package-rollback-sync.out" >&2; die 'predecessor helpers failed to sync against the newer Orca package'; }
  # Called from the handler acceptance, whose keep_id names the retained checkout.
  [ "$(orca_repo_id /srv/workspaces/handler-upgrade/src/keep-session)" = "$keep_id" ] \
    || { keep_session_diagnostics /srv/workspaces/handler-upgrade/src/keep-session "$keep_tab_id"
         die 'predecessor helpers lost the saved checkout against the newer Orca package'; }
  client_status "$pairing" upgrade-client
  predecessor_pid="$(guest_root systemctl show -p MainPID --value subyard-orca.service)"
  yard orca up --yes >"$STATE/package-rollback-up.out" 2>&1 || up_status=$?
  [ "$up_status" != 0 ] || die 'predecessor Orca up converged although it cannot downgrade the package'
  [ "$(orca_package_version)" = "$ORCA_VERSION" ] || die 'predecessor Orca up downgraded the Orca package'
  [ "$(guest_root systemctl show -p MainPID --value subyard-orca.service)" = "$predecessor_pid" ] \
    || { tail -n 40 "$STATE/package-rollback-up.out" >&2; die 'predecessor Orca up changed the running Orca service'; }
  guest_root systemctl is-active --quiet subyard-orca.service || die 'predecessor Orca up stopped the newer Orca'
  assert_orca_readiness
  client_status "$pairing" upgrade-client
  printf 'orca-package-rollback-evidence: from-package=%s package=%s rollback=%s predecessor-helper=%s candidate-pid=%s predecessor-pid=%s predecessor-up-status=%s\n' \
    "$predecessor_package" "$ORCA_VERSION" "$rollback_version" "$rollback_helper" "$candidate_pid" "$predecessor_pid" "$up_status"
}

# An installed main unit that differs from the rendered one (for example from an
# older release) is release drift: status warns, migrate discloses the restart in its
# plan, and the approved migration rewrites the unit and restarts the service.
assert_main_unit_migration() {
  local unit=/etc/systemd/system/subyard-orca.service report="$STATE/orca-unit-migrate"
  local consequence='Orca service restarts to apply its updated unit; Orca clients reconnect; agents or terminals running inside the service end'
  local rendered before after
  stage 'applying an outdated Orca main unit through yard migrate'
  rendered="$(guest_root cat "$unit")" || die 'Orca main unit is unreadable'
  before="$(guest_root systemctl show subyard-orca.service -p MainPID --value)"
  guest_root sh -c 'printf "%s\n" "Environment=SUBYARD_E2E_OUTDATED_UNIT=1" >> "$1" && systemctl daemon-reload' _ "$unit" \
    || die 'could not seed the outdated Orca main unit'
  yard orca status >"$report-status.out" 2>"$report-status.err" || :
  grep -Fq 'service runs an outdated unit' "$report-status.out" "$report-status.err" \
    || die 'Orca status did not warn about the outdated main unit'
  yard migrate --check >"$report-check.out" 2>&1 || :
  grep -Fq "$consequence" "$report-check.out" \
    || { sed -n '1,60p' "$report-check.out" >&2; die 'migrate plan did not disclose the Orca restart'; }
  yard migrate --yes >"$report-apply.out" 2>&1 \
    || { tail -n 40 "$report-apply.out" >&2; die 'approved migration did not apply the Orca main unit'; }
  [ "$(guest_root cat "$unit")" = "$rendered" ] || die 'migration left the outdated Orca main unit'
  guest_root systemctl is-active --quiet subyard-orca.service || die 'Orca did not run after the unit migration'
  after="$(guest_root systemctl show subyard-orca.service -p MainPID --value)"
  [ "$after" != "$before" ] || die 'migration applied the Orca unit without restarting the service'
  yard migrate --check --json >"$report.json" || die 'release was not ready after the Orca unit migration'
  jq -e '.outcome.status == "ready" and .outcome.reachedGoal == true' "$report.json" >/dev/null \
    || die 'release was not ready after the Orca unit migration'
  assert_orca_readiness
  stage 'outdated Orca main unit applied through yard migrate with a disclosed restart'
}

focused_release_ready() {
  local phase="$1" report="$STATE/focused-migrate-$1.json" status=0 state
  stage "assessing focused release activation: $phase"
  yard migrate --check --json >"$report" || status=$?
  state="$(jq -er '.outcome.status' "$report")" || return 1
  case "$state" in
    ready) [ "$status" = 0 ] || return 1 ;;
    migration-required)
      jq -e '.outcome.code == "transition-required"' "$report" >/dev/null || return 1
      stage "authorizing newly assessed focused activation repair: $phase"
      yard migrate --yes || return 1
      yard migrate --check --json >"$report" || return 1
      ;;
    *)
      jq -r '.outcome | "focused activation blocked: \(.status) / \(.code); next: \(.retry)"' "$report" >&2
      return 1
      ;;
  esac
  jq -e '.outcome.status == "ready" and .outcome.reachedGoal == true' "$report" >/dev/null \
    || return 1
  stage "focused native release activation ready: $phase"
}

cleanup() {
  local rc=$? cleanup_failed=0 original_rc
  original_rc="$rc"
  trap - EXIT INT TERM
  set +e
  if declare -F e2e_seed_close >/dev/null; then e2e_seed_close || { rc=3; cleanup_failed=1; }; fi
  [ "$FIXTURE_READY" = 1 ] || exit "$rc"
  if [ "$original_rc" -ne 0 ] && [ -n "$INSTANCE" ]; then
    show_orca_runtime_logs "$STATE" guest_root
  fi
  if [ "$SSH_AGENT" = 1 ]; then
    if declare -F ssh_agent_cleanup >/dev/null; then
      ssh_agent_cleanup || { rc=3; cleanup_failed=1; }
    else
      yard ssh-agent lock >/dev/null 2>&1 || { rc=3; cleanup_failed=1; }
      if [ -f "$SUBYARD_CONFIG_HOME/yards/secondary/config.env" ]; then
        yard -Y secondary ssh-agent lock >/dev/null 2>&1 || { rc=3; cleanup_failed=1; }
      fi
    fi
  fi
  if [ -n "$COLLISION_PID" ] && kill -0 "$COLLISION_PID" 2>/dev/null; then
    kill -TERM "$COLLISION_PID" 2>/dev/null || true
    wait "$COLLISION_PID" 2>/dev/null || true
  fi
  if [ "$KEEP_FAILED_UPGRADE" = 1 ]; then
    stage "retained marked failed upgrade fixture: $STATE"
    exit "$rc"
  fi
  if [ "$rc" -ne 0 ] && [ "$KEEP_FAILED" = 1 ] && [ "$cleanup_failed" = 0 ]; then
    stage "retained marked SSH fixture after revoking grants: $STATE"
    stage 'resume with SUBYARD_E2E_ORCA_RESUME set to that exact path; successful runs clean up normally'
    exit "$rc"
  fi
  if [ "$CODEX_PERMISSIONS" = 1 ] && incus info "$INSTANCE" --project "$PROJECT" >/dev/null 2>&1; then
    if ! focused_release_ready cleanup; then
      stage "focused activation repair failed during cleanup (original fixture exit $original_rc)"
      rc=3; cleanup_failed=1
    fi
  fi
  if [ -f "${SUBYARD_CONFIG_HOME:-}/yards/secondary/config.env" ]; then
    yard -Y secondary teardown --yes >/dev/null 2>&1 || { rc=3; cleanup_failed=1; }
  fi
  if [ -f "${SUBYARD_CONFIG_HOME:-}/yards/default/config.env" ]; then
    if ! yard teardown --yes >"$STATE/teardown.out" 2>"$STATE/teardown.err"; then
      stage "default-yard teardown failed (original fixture exit $original_rc)"
      tail -n 8 "$STATE/teardown.err" >&2
      rc=3; cleanup_failed=1
    fi
  fi
  if ! incus list --all-projects --format=json | jq -e --arg project "$PROJECT" \
    'all(.[]; .project != $project and .project != ($project + "-secondary"))' >/dev/null; then
    stage 'fixture instances remain or their removal could not be verified'
    rc=3; cleanup_failed=1
  fi
  if [ "$cleanup_failed" = 0 ] && [ -n "$STATE" ] && [[ "$STATE" = /var/tmp/subyard-orca-bootstrap.* ]] \
    && [ -f "$STATE/.marker" ] \
    && [ "$(<"$STATE/.marker")" = subyard-orca-bootstrap-e2e-v1 ]; then
    sudo -n find "$STATE" -depth -delete || rc=3
  fi
  exit "$rc"
}
trap cleanup EXIT INT TERM

free_port() {
  python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1]); s.close()'
}

setting_value() {
  yard config show "$1" | awk -F': ' '$1 == "effective" {print $2}'
}

release_ready() {
  local phase="$1" output error
  output="$STATE/release-$phase.json"
  error="$STATE/release-$phase.err"
  yard update --check --offline --version "$release_version" >"$output" 2>"$error" || return 1
  jq -s -e --arg target "$INSTALLED_RELEASE" '
    map(select(type == "object") | (.inspection // .)) |
    map(select(has("outcome") and has("assessment"))) as $reports |
    ($reports | length) == 1 and
    $reports[0].outcome.status == "ready" and
    $reports[0].outcome.reachedGoal == true and
    $reports[0].outcome.active == $target and
    $reports[0].outcome.target == $target and
    $reports[0].assessment.changed == false and
    (($reports[0].blockers // []) | length) == 0
  ' "$output" >/dev/null
}

print_release_state() {
  local phase="$1" output
  output="$STATE/release-$phase.json"
  if [ -f "$output" ]; then
    jq -s -r '
      map(select(type == "object") | (.inspection // .)) |
      map(select(has("outcome") and has("assessment"))) as $reports |
      if ($reports | length) == 1 then
        $reports[0] |
        "release-readiness: status=\(.outcome.status // "unavailable") " +
        "code=\(.outcome.code // "unavailable") " +
        "active=\(.outcome.active // "unavailable") " +
        "target=\(.outcome.target // "unavailable") " +
        "changed=\(if (.assessment | has("changed")) then .assessment.changed else "unavailable" end) " +
        "blockers=\((.blockers // []) | length)"
      else
        "release-readiness: reports=\($reports | length)"
      end
    ' "$output" >&2 || true
  fi
}

compare_json_managed_projection() {
  local source="$1" destination="$2" label="$3" diagnostics="${4:-0}"
  guest_root python3 -c '
import json
import re
import sys

safe = re.compile(r"^[A-Za-z0-9_.-]{1,64}$")
reported = 0
mismatch = False

def name(path):
    return ".".join(part if safe.fullmatch(part) else "<field>" for part in path) or "<root>"

def report(kind, path):
    global reported
    if reported < 64:
        print(f"materialized-json-{kind}:{name(path)}")
    reported += 1

def compare(expected, actual, path=()):
    global mismatch
    if isinstance(expected, dict):
        if not isinstance(actual, dict):
            report("managed-mismatch", path)
            mismatch = True
            return
        for key, value in expected.items():
            if key not in actual:
                report("managed-missing", path + (key,))
                mismatch = True
            else:
                compare(value, actual[key], path + (key,))
        if sys.argv[2] == "1":
            for key in actual.keys() - expected.keys():
                report("runtime-field", path + (key,))
    elif expected != actual:
        report("managed-mismatch", path)
        mismatch = True

try:
    expected = json.load(sys.stdin)
    with open(sys.argv[1], encoding="utf-8") as handle:
        actual = json.load(handle)
    compare(expected, actual)
except (OSError, UnicodeError, json.JSONDecodeError):
    print("materialized-json-state:unavailable-or-invalid")
    mismatch = True
sys.exit(1 if mismatch else 0)
' "$destination" "$diagnostics" <"$source" | sed "s|^|$label:|" >&2
}

assert_materialized_json() {
  local claude_source="${1:-$ROOT/config/agents/claude/settings.json}"
  local pi_source="${2:-$ROOT/config/agents/pi/settings.json}"
  local asset source destination
  for asset in claude/settings.json pi/settings.json; do
    case "$asset" in
      claude/*) source="$claude_source"; destination=/home/dev/.claude/settings.json ;;
      pi/*) source="$pi_source"; destination=/home/dev/.pi/agent/settings.json ;;
    esac
    compare_json_managed_projection "$source" "$destination" "$asset" \
      || return 1
  done
}

assert_orca_readiness() {
  local scope="${1:-}"
  [ "$(guest_root stat -c %a /srv/agents/orca/ready.json)" = 600 ] \
    || die 'Orca readiness file is not mode 0600'
  guest_root jq -e --arg endpoint "ws://127.0.0.1:$ORCA_PORT" --arg scope "$scope" '
    .type == "orca_server_ready" and
    .schemaVersion == 1 and
    .advertisedEndpoint == $endpoint and
    .pairing.available == true and
    ($scope == "" or .pairing.scope == $scope) and
    (.pairing.url | type == "string" and startswith("orca://pair?"))
  ' /srv/agents/orca/ready.json >/dev/null \
    || die 'Orca readiness contract was unavailable'
}

assert_pairing_file() {
  local path="$1" scope="$2"
  [ "$(stat -c %a "$path")" = 600 ] || die 'pairing output file is not mode 0600'
  python3 - "$path" "$scope" "ws://127.0.0.1:$ORCA_PORT" <<'PY' \
    || die 'pairing link did not contain the expected private contract'
import base64
import json
import sys
from pathlib import Path

try:
    raw = Path(sys.argv[1]).read_text(encoding="utf-8").splitlines()
    if not raw or not raw[-1].startswith("orca://pair?code="):
        raise ValueError
    code = raw[-1].removeprefix("orca://pair?code=")
    if not code or len(code) % 4 == 1:
        raise ValueError
    payload = json.loads(base64.urlsafe_b64decode(code + "=" * (-len(code) % 4)))
    valid = (
        payload.get("v") == 2
        and payload.get("endpoint") == sys.argv[3]
        and isinstance(payload.get("deviceToken"), str) and payload["deviceToken"]
        and isinstance(payload.get("publicKeyB64"), str) and payload["publicKeyB64"]
        and payload.get("scope") == sys.argv[2]
    )
except Exception:
    valid = False
raise SystemExit(0 if valid else 1)
PY
}

assert_fresh_pairing_files() {
  python3 - "$1" "$2" <<'PY' || die 'mobile pairing reused the old offer'
import sys
from pathlib import Path

try:
    first = Path(sys.argv[1]).read_text(encoding="utf-8").splitlines()[-1]
    second = Path(sys.argv[2]).read_text(encoding="utf-8").splitlines()[-1]
except (OSError, UnicodeError, IndexError):
    raise SystemExit(1)
raise SystemExit(0 if first != second else 1)
PY
}

assert_no_pairing_capability_logs() {
  local status="$STATE/orca-status.out" journal="$STATE/orca-journal.out"
  yard orca status >"$status" 2>"$STATE/orca-status.err"
  if rg -q 'orca://|deviceToken|publicKeyB64' "$status" "$STATE/orca-status.err"; then
    die 'Orca status leaked a pairing capability'
  fi
  install -m 0600 /dev/null "$journal"
  guest_root journalctl -u subyard-orca.service --no-pager >"$journal"
  if rg -q 'orca://|deviceToken|publicKeyB64' "$journal"; then
    die 'Orca service journal leaked a pairing capability'
  fi
}

guest_json_projection_hash() {
  local filter="$1" path="$2"
  guest_root sh -c '
    set -eu
    canonical="$(jq -cS "$1" "$2" 2>/dev/null)"
    printf "%s" "$canonical" | sha256sum | cut -d " " -f 1
  ' sh "$filter" "$path"
}

capture_orca_runtime_json() {
  guest_root runuser -u dev -- python3 -c '
import json
import os
import tempfile

def update_claude(value):
    value.setdefault("env", {}).update({"SUBYARD_E2E_RUNTIME_ADDITION": "claude-runtime"})
    # Orca skips hook installation when the Claude CLI is absent. This fixture
    # tests config preservation, so seed harmless user hooks in that case.
    if not value.get("hooks"):
        value["hooks"] = {"SessionStart": [{"hooks": [{"type": "command", "command": "true"}]}]}
    if value.get("statusLine") is None:
        value["statusLine"] = {"type": "command", "command": "printf subyard-e2e"}

updates = {
    "/home/dev/.claude/settings.json": update_claude,
    "/home/dev/.pi/agent/settings.json": lambda value: value.setdefault(
        "runtimeAdditions", {}
    ).update({"subyardE2E": {"enabled": True, "generation": 1}}),
}
for path, update in updates.items():
    with open(path, encoding="utf-8") as source:
        value = json.load(source)
    update(value)
    descriptor, temporary = tempfile.mkstemp(prefix=".subyard-e2e.", dir=os.path.dirname(path))
    try:
        with os.fdopen(descriptor, "w", encoding="utf-8") as output:
            json.dump(value, output, sort_keys=True, separators=(",", ":"))
            output.write("\n")
            output.flush()
            os.fsync(output.fileno())
        os.chmod(temporary, 0o644)
        os.replace(temporary, path)
        temporary = None
    finally:
        if temporary is not None:
            os.unlink(temporary)
' >/dev/null || die 'synthetic runtime JSON additions could not be prepared'

  guest_root jq -e '
    (.hooks | type == "object" and length > 0) and
    (.statusLine != null)
  ' /home/dev/.claude/settings.json >/dev/null \
    || die 'Claude hook preservation fixture is unavailable'
  CLAUDE_HOOKS_COUNT="$(guest_root jq -er '.hooks | length | select(. > 0)' \
    /home/dev/.claude/settings.json 2>/dev/null)" \
    || die 'Claude hook preservation fixture is empty'
  CLAUDE_HOOKS_HASH="$(guest_json_projection_hash '.hooks' \
    /home/dev/.claude/settings.json)" \
    || die 'Claude hooks could not be fingerprinted'
  CLAUDE_STATUS_HASH="$(guest_json_projection_hash '.statusLine | select(. != null)' \
    /home/dev/.claude/settings.json)" \
    || die 'Claude status-line preservation fixture is unavailable'

  CLAUDE_RUNTIME_HASH="$(guest_json_projection_hash \
    '{env: {SUBYARD_E2E_RUNTIME_ADDITION: .env.SUBYARD_E2E_RUNTIME_ADDITION}}' \
    /home/dev/.claude/settings.json)" \
    || die 'Claude runtime addition could not be fingerprinted'
  PI_RUNTIME_HASH="$(guest_json_projection_hash '.runtimeAdditions.subyardE2E' \
    /home/dev/.pi/agent/settings.json)" \
    || die 'Pi runtime addition could not be fingerprinted'
}

assert_orca_runtime_json_preserved() {
  guest_root jq -e '
    .env.SUBYARD_E2E_RUNTIME_ADDITION == "claude-runtime" and
    (.hooks | length) > 0 and .statusLine != null
  ' /home/dev/.claude/settings.json >/dev/null \
    || die 'Claude runtime additions did not survive configuration materialization'
  guest_root jq -e '
    .runtimeAdditions.subyardE2E == {"enabled": true, "generation": 1}
  ' /home/dev/.pi/agent/settings.json >/dev/null \
    || die 'Pi runtime additions did not survive configuration materialization'
  [ "$(guest_root jq -er '.hooks | length' /home/dev/.claude/settings.json)" = \
    "$CLAUDE_HOOKS_COUNT" ] || die 'Claude hook count changed during configuration materialization'
  [ "$(guest_json_projection_hash '.hooks' /home/dev/.claude/settings.json)" = \
    "$CLAUDE_HOOKS_HASH" ] || die 'Claude hooks changed during configuration materialization'
  [ "$(guest_json_projection_hash '.statusLine' /home/dev/.claude/settings.json)" = \
    "$CLAUDE_STATUS_HASH" ] || die 'Claude status line changed during configuration materialization'
  [ "$(guest_json_projection_hash \
    '{env: {SUBYARD_E2E_RUNTIME_ADDITION: .env.SUBYARD_E2E_RUNTIME_ADDITION}}' \
    /home/dev/.claude/settings.json)" = "$CLAUDE_RUNTIME_HASH" ] \
    || die 'Claude synthetic runtime field changed during configuration materialization'
  [ "$(guest_json_projection_hash '.runtimeAdditions.subyardE2E' \
    /home/dev/.pi/agent/settings.json)" = "$PI_RUNTIME_HASH" ] \
    || die 'Pi synthetic runtime field changed during configuration materialization'
}

report_config_failure() {
  python3 - "$1" <<'PY_REPORT'
import json
import pathlib
import re
import sys

text = pathlib.Path(sys.argv[1]).read_text(errors="replace")[:65536]
for line in text.splitlines():
    try:
        value = json.loads(line)
    except ValueError:
        continue
    if isinstance(value, dict) and "status" in value and "code" in value:
        safe = lambda field: field if isinstance(field, str) and re.fullmatch(r"[a-z-]{1,64}", field) else "unavailable"
        print("config-release-gate: status=" + safe(value["status"]) + " code=" + safe(value["code"]), file=sys.stderr)
        break
else:
    categories = {
        "invalid desired JSON": "invalid-desired-json",
        "invalid JSON materialization observation": "invalid-json-observation",
        "JSON configuration observation failed": "json-observation-failed",
        "JSON configuration apply failed": "json-apply-failed",
        "yard scope requires selecting a non-default yard": "unsupported-default-file-scope",
        "stale": "stale-plan",
    }
    category = next((category for message, category in categories.items() if message in text), "unclassified")
    print("config-error: " + category, file=sys.stderr)
PY_REPORT
}

assert_config_drift() {
  local phase="$1"
  local output="$STATE/config-status-$phase.out" error="$STATE/config-status-$phase.err"
  if yard config status >"$output" 2>"$error"; then
    die "config status did not detect $phase drift"
  fi
  if ! grep -Fq 'agent config drift' "$error"; then
    report_config_failure "$error"
    die "config status did not classify $phase drift"
  fi
}

apply_imported_claude_template() {
  local phase="$1" source="$2"
  yard config import AGENT_claude_CONFIG "$source" --scope host --yes \
    >"$STATE/config-import-$phase.out" 2>"$STATE/config-import-$phase.err" \
    || { report_config_failure "$STATE/config-import-$phase.err"; die "public config import failed for $phase"; }
  assert_config_drift "$phase"
  yard config apply --yes >"$STATE/config-apply-$phase.out" 2>"$STATE/config-apply-$phase.err" \
    || { report_config_failure "$STATE/config-apply-$phase.err"; die "public config apply failed for $phase"; }
  yard config status >"$STATE/config-converged-$phase.out" \
    2>"$STATE/config-converged-$phase.err" \
    || die "config status did not converge after $phase apply"
}

print_materialized_json_diagnostics() {
  local asset destination
  for asset in claude/settings.json pi/settings.json; do
    case "$asset" in
      claude/*) destination=/home/dev/.claude/settings.json ;;
      pi/*) destination=/home/dev/.pi/agent/settings.json ;;
    esac
    compare_json_managed_projection "$ROOT/config/agents/$asset" "$destination" "$asset" 1 \
      || true
  done
}

client_status() {
	local pairing="$1" profile="$2" output
	output="$STATE/$profile-status.json"
  install -d -m 0700 \
    "$STATE/$profile/home" "$STATE/$profile/config" "$STATE/$profile/data" "$STATE/$profile/state"
  HOME="$STATE/$profile/home" \
    XDG_CONFIG_HOME="$STATE/$profile/config" \
    XDG_DATA_HOME="$STATE/$profile/data" \
    XDG_STATE_HOME="$STATE/$profile/state" \
    LIBGL_ALWAYS_SOFTWARE=1 \
    timeout 30 /usr/bin/orca-ide --pairing-code "$pairing" status --json \
    >"$output" 2>"$STATE/$profile-status.err" \
    || die 'stock Orca client could not use the private pairing link'
  jq -e '.ok == true and .result.runtime.reachable == true' "$output" >/dev/null \
    || die 'stock Orca client did not reach the bootstrapped runtime'
}

install_stock_orca_client() {
  local url digest artifact cache
  if [ -x /usr/bin/orca-ide ] && [ "$(dpkg-query -W -f='${Version}' orca-ide 2>/dev/null)" = "$ORCA_VERSION" ]; then
    return
  fi
  stage 'installing a stock Orca client without exposing its pairing capability'
  case "$(dpkg --print-architecture)" in
    amd64) url="$ORCA_DEB_AMD64_URL"; digest="$ORCA_DEB_AMD64_SHA256" ;;
    arm64) url="$ORCA_DEB_ARM64_URL"; digest="$ORCA_DEB_ARM64_SHA256" ;;
    *) die 'unsupported architecture' ;;
  esac
  artifact="$STATE/orca.deb"
  cache="/var/tmp/subyard-orca-$ORCA_VERSION-$digest.deb"
  if printf '%s  %s\n' "$digest" "$cache" | sha256sum -c --status 2>/dev/null; then
    cp "$cache" "$artifact"
  else
    curl --proto '=https' --tlsv1.2 -fsSL \
      --retry 3 --retry-all-errors --connect-timeout 20 --max-time 1200 \
      "$url" -o "$artifact"
    printf '%s  %s\n' "$digest" "$artifact" | sha256sum -c - >/dev/null
    cp "$artifact" "$cache"
  fi
  sudo -n apt-get update -qq
  sudo -n env DEBIAN_FRONTEND=noninteractive apt-get install -y -qq \
    "$artifact" file jq nftables zlib1g-dev \
    libasound2t64 libgbm1 libgtk-3-0t64 libnss3 >/dev/null
  test -x /usr/bin/orca-ide || die 'stock Orca client is unavailable'
}

prepare_cached_orca_guest() {
  # Focused config/SSH acceptance exercises the real installed runtime and public
  # service reconciliation. Reusing a verified package is not fresh-download evidence.
  local digest cache guest_artifact
  [ "$SSH_AGENT" = 1 ] || [ "$CODEX_CONFIG" = 1 ] || [ "$CODEX_PERMISSIONS" = 1 ] || return 0
  install_stock_orca_client
  case "$(guest_root dpkg --print-architecture)" in
    amd64) digest="$ORCA_DEB_AMD64_SHA256" ;;
    arm64) digest="$ORCA_DEB_ARM64_SHA256" ;;
    *) die 'unsupported guest architecture' ;;
  esac
  cache="/var/tmp/subyard-orca-$ORCA_VERSION-$digest.deb"
  if ! printf '%s  %s\n' "$digest" "$cache" | sha256sum -c --status 2>/dev/null; then
    stage 'no verified Orca package cache; public Orca up will download its pinned release'
    return 0
  fi
  stage 'reusing the checksum-verified stock Orca package for focused runtime acceptance'
  [ -f "$STATE/.marker" ] && [ "$(<"$STATE/.marker")" = subyard-orca-bootstrap-e2e-v1 ] \
    && [[ "$INSTANCE" = yard-orca-bootstrap-* ]] || die 'guest package target is not fixture-owned'
  guest_artifact="/tmp/subyard-orca-bootstrap-$token.deb"
  e2e_install_guest_file "$PROJECT" "$INSTANCE" "$cache" "$guest_artifact" --mode 0644
  printf '%s  %s\n' "$digest" "$guest_artifact" | guest_root sha256sum -c --status \
    || die 'copied Orca package failed guest checksum verification'
  guest_root timeout 900 env DEBIAN_FRONTEND=noninteractive apt-get install -y -qq \
    "$guest_artifact" >/dev/null || die 'cached Orca package could not be installed in the fixture'
  guest_root rm -f -- "$guest_artifact"
  [ "$(guest_root dpkg-query -W -f='${Version}' orca-ide)" = "$ORCA_VERSION" ] \
    || die 'cached Orca package installed an unexpected version'
}

if [ -n "$RESUME_STATE" ]; then
  # Validate before claiming cleanup ownership: a rejected path must never become
  # a teardown target. Do not source configuration from the retained directory.
  [[ "$RESUME_STATE" =~ ^/var/tmp/subyard-orca-bootstrap\.[A-Za-z0-9]{6,}$ ]] \
    || die 'resume path is not a canonical fixture directory'
  [ "$(readlink -f -- "$RESUME_STATE")" = "$RESUME_STATE" ] \
    || die 'resume path contains a symlink'
  for relative in '' /home /config /config/yards /config/yards/default /data /host; do
    directory="$RESUME_STATE$relative"
    [ -d "$directory" ] && [ ! -L "$directory" ] \
      && [ "$(stat -c %u "$directory")" = "$EUID" ] \
      && [ "$((0$(stat -c %a "$directory") & 022))" -eq 0 ] \
      || die 'resume directory ownership or permissions are unsafe'
  done
  for relative in .marker config/config.env config/yards/default/config.env; do
    file="$RESUME_STATE/$relative"
    [ -f "$file" ] && [ ! -L "$file" ] \
      && [ "$(stat -c %u "$file")" = "$EUID" ] \
      && [ "$((0$(stat -c %a "$file") & 022))" -eq 0 ] \
      || die 'resume marker or configuration is unsafe'
  done
  [ "$(<"$RESUME_STATE/.marker")" = subyard-orca-bootstrap-e2e-v1 ] \
    || die 'resume marker does not match this fixture'
  if [ -e "$RESUME_STATE/config/yards/secondary" ] || [ -L "$RESUME_STATE/config/yards/secondary" ]; then
    directory="$RESUME_STATE/config/yards/secondary"
    file="$directory/config.env"
    [ -d "$directory" ] && [ ! -L "$directory" ] && [ -f "$file" ] && [ ! -L "$file" ] \
      && [ "$(stat -c %u "$directory")" = "$EUID" ] && [ "$(stat -c %u "$file")" = "$EUID" ] \
      && [ "$((0$(stat -c %a "$directory") & 022))" -eq 0 ] \
      && [ "$((0$(stat -c %a "$file") & 022))" -eq 0 ] \
      || die 'resume secondary-yard configuration is unsafe'
  fi
fi
# shellcheck source=tests/helpers/incus-seed-remote.bash
. "$ROOT/tests/helpers/incus-seed-remote.bash"
ensure_owner_incus
if [ -n "$RESUME_STATE" ]; then
  STATE="$RESUME_STATE"
else
  STATE="$(mktemp -d /var/tmp/subyard-orca-bootstrap.XXXXXX)"
  printf '%s\n' subyard-orca-bootstrap-e2e-v1 > "$STATE/.marker"
  chmod 0600 "$STATE/.marker"
fi
token="$(printf '%s' "${STATE##*.}" | tr '[:upper:]' '[:lower:]')"
PROJECT="subyard-orca-bootstrap-$token"
INSTANCE="yard-orca-bootstrap-$token"

if [ -e "$ROOT/.subyard-acceptance/candidate.json" ]; then
  # shellcheck source=tests/helpers/release-candidate.sh
  . "$ROOT/tests/helpers/release-candidate.sh"
  YARD_BIN="$(release_candidate_prepare "$ROOT")"
else
  bash "$ROOT/dev/build-engine.sh" >/dev/null
fi
# Keep the disposable VM's prepared toolchain caches when isolating the operator home.
GOMODCACHE="$(go env GOMODCACHE)"
GOCACHE="$(go env GOCACHE)"
export GOMODCACHE GOCACHE
if [ -z "$RESUME_STATE" ]; then
  install -d -m 0700 "$STATE/home" "$STATE/config" "$STATE/data" "$STATE/host"
fi
export HOME="$STATE/home"
export SUBYARD_OPERATOR_HOME="$HOME"
export SUBYARD_CONFIG_HOME="$STATE/config"
export SUBYARD_HOME="$STATE/data"
export STORAGE_PATH="$ORIGINAL_HOME/.cache/subyard-e2e-platform/incus/incus/storage"
export SUBYARD_NO_AUDIT=1
export SUBYARD_KEYS_SYSTEMD_SKIP_ENABLE=1
export MIN_DISK_GIB=1
if [ "${SUBYARD_E2E_TYPE:-}" = system-container ]; then
  e2e_seed_open "$STATE" subyard-e2e-debian-13-minimal-container /usr/bin/incus || die 'cannot serve the seeded image'
fi
if [ "$CODEX_PERMISSIONS" = 1 ]; then
  # Immutable VM bases carry packages but reset the daemon and operator socket
  # access. Activation needs the native API before it can observe an absent yard.
  stage 'reconciling the native Incus foundation before candidate installation'
  (
    # shellcheck source=tests/helpers/test-context.sh
    . "$ROOT/tests/helpers/test-context.sh"
    setup_test_context "$STATE/incus-foundation"
    export SUBYARD_USER=dev SUBYARD_OPERATOR_HOME="$ORIGINAL_HOME" SUBYARD_CONFIG_DIR="$ROOT/config"
    export SUBYARD_DISPATCHER_PATH="$YARD_BIN"
    set -a
    # shellcheck source=config/host.env
    . "$ROOT/config/host.env"
    set +a
    export STORAGE_PATH="$ORIGINAL_HOME/.cache/subyard-e2e-platform/incus/incus/storage"
    bash "$ROOT/scripts/01-install-incus.sh" --yes --zabbly
  )
  timeout 10 /usr/bin/incus query /1.0 >/dev/null
  timeout 10 /usr/bin/incus storage show default --project default >/dev/null
  timeout 10 /usr/bin/incus network show incusbr0 --project default >/dev/null
  yard config status >/dev/null
  stage 'focused native operator API and absent-yard config readiness passed'
  # Install before registering an uninitialized yard: activation can inspect only
  # existing selected yards. This also commits the publication reader boundary
  # before init installs its publication-capable power unit.
  stage 'installing the focused candidate before registering its disposable yard'
  # shellcheck source=config/profiles/orca/tests/e2e/orca-release-prepare.sh
  . "$ROOT/config/profiles/orca/tests/e2e/orca-release-prepare.sh"
  orca_prepare_bootstrap_release
  YARD_RELEASE_BASE_URL="file://$STATE/release" YARD_RELEASE_VERSION="$release_version" \
    YARD_BIN_DIR="$HOME/.local/bin" SHELL=/bin/bash \
    "$STATE/release/subyard-install.sh" --yes >/dev/null
  YARD_BIN="$HOME/.local/bin/yard"
  [ "$(yard version)" = "yard $release_version" ] || die 'focused candidate release is not active'
  jq -e '.domains["power-metadata"].epoch >= 3' \
    "$SUBYARD_CONFIG_HOME/release-transition/v2/ledger.json" >/dev/null \
    || die 'focused candidate release did not commit the publication reader boundary'
  stage 'focused native installer and publication reader prerequisite passed'
fi
if [ "$SSH_AGENT" = 1 ] && [ -z "$RESUME_STATE" ]; then
  # ensure_owner_incus established the native session before claiming STATE.
  # Install before registering the yard so init has the committed reader epoch.
  printf 'STORAGE_PATH=%s\n' "$STORAGE_PATH" > "$SUBYARD_CONFIG_HOME/config.env"
  chmod 0600 "$SUBYARD_CONFIG_HOME/config.env"
  export YARD_RUNTIME_ROOT="$STATE/runtime"
  unset YARD_ENGINE_PATH
  # shellcheck source=tests/helpers/release-candidate.sh
  . "$ROOT/tests/helpers/release-candidate.sh"
  YARD_BIN="$(release_candidate_install "$ROOT" "$STATE")"
elif [ "$SSH_AGENT" = 1 ]; then
  export YARD_RUNTIME_ROOT="$STATE/runtime"
  unset YARD_ENGINE_PATH
  YARD_BIN="$STATE/bin/yard"
  [ -x "$YARD_BIN" ] || die 'retained fixture runtime is unavailable'
fi
coding_integrations=''
yard_profiles=subyard-dev
[ "$SSH_AGENT" = 0 ] || yard_profiles=orca
if [ "$CODEX_PERMISSIONS" = 1 ]; then
  coding_integrations='codex'
  if [ "$CODEX_APPROVALS_ONLY" != 1 ] && [ "$CLAUDE_ADOPTION" != 1 ]; then coding_integrations+=' claude'; fi
  yard_profiles=orca
fi
if [ "$EXISTING_YARD" = 1 ]; then
  coding_integrations='claude pi'
  if [ "$CODEX_CONFIG" = 1 ]; then coding_integrations+=' codex'; fi
  yard_profiles='subyard-dev orca'
fi
if [ -z "$RESUME_STATE" ]; then
  install -d -m 0700 "$SUBYARD_CONFIG_HOME/yards/default"
  SSH_PORT="$(free_port)"
  cat > "$SUBYARD_CONFIG_HOME/config.env" <<EOF
SSH_PORT=$SSH_PORT
STORAGE_PATH=$STORAGE_PATH
INCUS_PROJECT=$PROJECT
YARD_INSTANCE_NAME=$INSTANCE
CODING_TOOL_INTEGRATIONS="$coding_integrations"
ORCA_ADVERTISE_HOST=127.0.0.1
HOST_BASE=$STATE/host
RESTRICTED_DISK_PATHS=$STATE/host
FORWARD_SSH_AGENT=0
EOF
  if [ "${SUBYARD_E2E_TYPE:-}" = system-container ]; then
    printf 'BASE_IMAGE=%s\nBASE_IMAGE_FALLBACK=%s\n' "${seed_image:?loopback image unavailable}" "${seed_image:?loopback image unavailable}" \
      >> "$SUBYARD_CONFIG_HOME/config.env"
  fi
  printf 'ENVIRONMENT_PROFILES=%q\n' "$yard_profiles" \
    > "$SUBYARD_CONFIG_HOME/yards/default/config.env"
  chmod 0600 "$SUBYARD_CONFIG_HOME/config.env" \
    "$SUBYARD_CONFIG_HOME/yards/default/config.env"
  if [ "$CODEX_PERMISSIONS" = 1 ]; then
    printf 'CODING_TOOL_GIT_APPROVAL=prompt\n' >> "$SUBYARD_CONFIG_HOME/config.env"
  fi
else
  [ "$(setting_value INCUS_PROJECT)" = "$PROJECT" ] \
    && [ "$(setting_value YARD_INSTANCE_NAME)" = "$INSTANCE" ] \
    && [ "$(setting_value HOST_BASE)" = "$STATE/host" ] \
    && [ "$(setting_value CODING_TOOL_INTEGRATIONS)" = '<unset>' ] \
    && [ "$(setting_value ENVIRONMENT_PROFILES)" = orca ] \
    || die 'resume configuration does not describe this SSH fixture'
  SSH_PORT="$(setting_value SSH_PORT)"
  [[ "$SSH_PORT" =~ ^[0-9]+$ ]] || die 'resume SSH port is invalid'
  if [ -f "$SUBYARD_CONFIG_HOME/yards/secondary/config.env" ]; then
    [ "$(yard -Y secondary config show INCUS_PROJECT | awk -F': ' '$1 == "effective" {print $2}')" = "$PROJECT-secondary" ] \
      && [ "$(yard -Y secondary config show YARD_INSTANCE_NAME | awk -F': ' '$1 == "effective" {print $2}')" = "$INSTANCE-secondary" ] \
      || die 'resume secondary configuration targets another fixture'
  fi
  stage "resuming marked SSH fixture: $STATE"
fi
FIXTURE_READY=1

if [ "$CODEX_CONFIG" = 1 ]; then
  # This acceptance owns CONFIG/RULES semantics, not Codex installation or execution.
  # Use an ordinary fixture hook so a CLI download cannot hide that regression.
  printf '#!/bin/sh\nexit 0\n' > "$STATE/codex-config-provision.sh"
  chmod 0600 "$STATE/codex-config-provision.sh"
  {
    printf 'AGENT_codex_PROVISION=%q\n' "$STATE/codex-config-provision.sh"
    printf 'AGENT_codex_COMMAND=true\nAGENT_codex_CHECK=true\n'
  } >> "$SUBYARD_CONFIG_HOME/config.env"
fi

if [ "$SSH_AGENT" = 1 ]; then
  install_stock_orca_client
  stage 'initializing the candidate and stock Orca for focused SSH agent acceptance'
  yard init --yes
  prepare_cached_orca_guest
  focused_release_ready after-cache || die 'focused activation did not become ready after cached Orca installation'
  yard orca up --yes
  focused_release_ready after-up || die 'focused activation did not become ready after Orca startup'
  stock_orca_probe
  ORCA_PORT="$(setting_value ORCA_HOST_PORT)"
  assert_orca_readiness
  install_stock_orca_client
  pairing="$(yard orca pair --yes | tail -n1)"
  case "$pairing" in orca://pair\?code=*) ;; *) die 'Orca did not return a private pairing link' ;; esac
  client_status "$pairing" ssh-agent-client
  # shellcheck source=config/profiles/orca/tests/e2e/ssh-agent.sh
  . "$ROOT/config/profiles/orca/tests/e2e/ssh-agent.sh"
  exit 0
fi

if [ "$CODEX_PERMISSIONS" = 1 ]; then
  stage 'initializing the candidate and stock Orca for focused Codex permissions acceptance'
  yard init --yes
  stage 'focused configured native yard init prerequisite passed'
  install_stock_orca_client
  prepare_cached_orca_guest
  focused_release_ready after-cache || die 'focused activation did not become ready after cached Orca installation'
  yard orca up --yes
  focused_release_ready after-up || die 'focused activation did not become ready after Orca startup'
  stock_orca_probe
  ORCA_PORT="$(setting_value ORCA_HOST_PORT)"
  assert_orca_readiness
  pairing="$(yard orca pair --yes | tail -n1)"
  case "$pairing" in orca://pair\?code=*) ;; *) die 'Orca did not return a private pairing link' ;; esac
  client_status "$pairing" codex-permissions-client
  if [ "$MANAGED_AGENTS" = 1 ]; then
    if [ "$CLAUDE_ADOPTION" = 1 ]; then
      # shellcheck source=config/profiles/orca/tests/e2e/claude-adoption.sh
      . "$ROOT/config/profiles/orca/tests/e2e/claude-adoption.sh"
    fi
    # shellcheck source=config/profiles/orca/tests/e2e/managed-agents.sh
    . "$ROOT/config/profiles/orca/tests/e2e/managed-agents.sh"
    exit 0
  fi
  # shellcheck source=config/profiles/orca/tests/e2e/codex-yard.sh
  . "$ROOT/config/profiles/orca/tests/e2e/codex-yard.sh"
  exit 0
fi

stage 'installing a packaged candidate through the public release installer'
# shellcheck source=config/profiles/orca/tests/e2e/orca-release-prepare.sh
. "$ROOT/config/profiles/orca/tests/e2e/orca-release-prepare.sh"
orca_prepare_bootstrap_release
if [ -n "$UPGRADE_FROM" ]; then
  stage "installing published Subyard $UPGRADE_FROM and starting Orca before the upgrade"
  published_installer="$STATE/published-install.sh"
  curl --proto '=https' --tlsv1.2 -fsSL --retry 3 --connect-timeout 20 --max-time 120 \
    "https://github.com/subyard/subyard/releases/download/v$UPGRADE_FROM/subyard-install.sh" \
    -o "$published_installer"
  printf '%s  %s\n' "$UPGRADE_INSTALLER_SHA256" "$published_installer" | sha256sum -c - >/dev/null
  YARD_RELEASE_VERSION="$UPGRADE_FROM" YARD_BIN_DIR="$HOME/.local/bin" SHELL=/bin/bash \
    bash "$published_installer" --version "$UPGRADE_FROM" --yes >"$STATE/published-install.out" 2>&1 \
    || die 'published release installation failed'
  YARD_BIN="$HOME/.local/bin/yard"
  [ "$(yard --version)" = "yard $UPGRADE_FROM" ] || die 'published release is not active'
  published_target="$(readlink "$SUBYARD_HOME/runtime/current")"
  yard init --yes >"$STATE/published-init.out" 2>"$STATE/published-init.err" \
    || die 'published yard initialization failed'
  yard update --offline --version "$UPGRADE_FROM" --yes \
    >"$STATE/published-transition.out" 2>"$STATE/published-transition.err" \
    || die 'published release transition did not complete before the upgrade fixture'
  yard orca up --yes >"$STATE/published-orca-up.out" 2>"$STATE/published-orca-up.err" \
    || die 'published Orca startup failed'
  stock_orca_probe
  ORCA_PORT="$(setting_value ORCA_HOST_PORT)"
  assert_orca_readiness
  capture_orca_runtime_json
  pairing="$(yard orca pair --yes | tail -n1)"
  case "$pairing" in orca://pair\?code=*) ;; *) die 'published Orca did not return a pairing link' ;; esac
  install_stock_orca_client
  client_status "$pairing" upgrade-client

  if [ "$STUCK_RECOVERY" = 1 ]; then
    # shellcheck source=config/profiles/orca/tests/e2e/orca-stuck-recovery.bash
    . "$ROOT/config/profiles/orca/tests/e2e/orca-stuck-recovery.bash"
    run_stuck_recovery
    printf 'ok: stuck %s recovered through the newer candidate with exact removed-project cleanup\n' "$UPGRADE_TARGET"
    exit 0
  fi
  if [ -n "$UPGRADE_TARGET" ]; then
    stage 'seeding missing-checkout records before the exact published upgrade'
    e2e_install_guest_file "$PROJECT" "$INSTANCE" "$ROOT/config/profiles/orca/tests/e2e/orca-projects-helper.py" \
      /tmp/orca-projects-helper.py --mode 0755
    upgrade_source="$STATE/host/handler-upgrade-source"
    mkdir -p "$upgrade_source"
    printf 'handler upgrade fixture\n' >"$upgrade_source/README"
    yard sync "$upgrade_source" --name handler-upgrade --yes >/dev/null
    gone=/srv/workspaces/handler-upgrade/src/gone
    keep_session=/srv/workspaces/handler-upgrade/src/keep-session
    guest_dev git init -q "$gone"
    guest_dev git init -q "$keep_session"
    yard orca sync --yes >/dev/null
    orca_repo_id "$gone" >/dev/null || die 'gone checkout was not registered by the predecessor'
    keep_id="$(orca_repo_id "$keep_session")" || die 'keep-session checkout was not registered by the predecessor'
    keep_tab="$(orca_rpc session.tabs.createTerminal \
      "$(jq -cn --arg selector "id:$keep_id::$keep_session" \
        '{worktree:$selector,activate:false,clientMutationId:"orca-handler-upgrade-keep"}')")"
    keep_tab_id="$(jq -er '.tab.id' <<<"$keep_tab")" \
      || die 'saved keep-session tab was not created'
    helper_before="$(orca_registration_hash)" || die 'predecessor helper could not be fingerprinted'
    hook_before="$(orca_hook_hash)" || die 'predecessor hook could not be fingerprinted'
    service_before="$(guest_root systemctl is-active subyard-orca.service)"
    endpoint_before="$(setting_value ORCA_HOST_PORT)"
    guest_dev rm -rf -- "$gone" "$keep_session"
    yard orca sync --yes >/dev/null
    orca_catalog_has "$gone" || die 'predecessor unexpectedly pruned the missing gone checkout'
    orca_catalog_has "$keep_session" || die 'predecessor lost the saved-session checkout'

    stage "updating published Subyard $UPGRADE_FROM to published $UPGRADE_TARGET without Orca repair"
    YARD_RELEASE_BASE_URL="https://github.com/subyard/subyard/releases/download/v$UPGRADE_TARGET" \
      yard update --version "$UPGRADE_TARGET" --yes >"$STATE/upgrade.out" 2>"$STATE/upgrade.err" \
      || die 'exact published release upgrade failed'
    [ "$(yard --version)" = "yard $UPGRADE_TARGET" ] || die 'exact target release is not active'
    target_root="$SUBYARD_HOME/runtime/$(readlink "$SUBYARD_HOME/runtime/current")"
    helper_target="$(release_orca_helper_hash "$target_root")" \
      || die 'target release helper could not be fingerprinted'
    helper_after_update="$(orca_registration_hash)" || die 'post-update helper could not be fingerprinted'
    hook_after_update="$(orca_hook_hash)" || die 'post-update hook could not be fingerprinted'
    [ "$helper_after_update" = "$helper_before" ] \
      || die 'legacy update unexpectedly changed the installed Orca helper'
    [ "$hook_after_update" = "$hook_before" ] \
      || die 'legacy update unexpectedly changed the installed Orca hook'
    [ "$helper_after_update" != "$helper_target" ] \
      || die 'legacy update did not reproduce stale installed Orca helpers'
    yard orca sync --yes >/dev/null
    orca_catalog_has "$gone" || die 'stale helper unexpectedly pruned the gone checkout'
    orca_catalog_has "$keep_session" || die 'stale helper lost the saved-session checkout'

    yard init --yes >/dev/null
    [ "$(orca_registration_hash)" = "$helper_before" ] \
      || die 'legacy init unexpectedly repaired the installed Orca helper'
    [ "$(orca_hook_hash)" = "$hook_before" ] \
      || die 'legacy init unexpectedly repaired the installed Orca hook'
    yard orca sync --yes >/dev/null
    orca_catalog_has "$gone" || die 'legacy init changed stale-helper cleanup behavior'

    stage 'repairing through target Orca up and checking RPC cleanup guards'
    yard orca up --yes >/dev/null
    [ "$(orca_registration_hash)" = "$helper_target" ] \
      || die 'target Orca up did not install the target helper contract'
    [ "$(orca_hook_hash)" = "$hook_before" ] \
      || die 'published target installed an unexpected generated hook'
    [ "$(guest_root systemctl is-active subyard-orca.service)" = "$service_before" ] \
      || die 'upgrade scenario changed the Orca service state'
    [ "$(setting_value ORCA_HOST_PORT)" = "$endpoint_before" ] \
      || die 'upgrade scenario changed the Orca endpoint'
    yard orca sync --yes >"$STATE/repaired-sync.out" 2>"$STATE/repaired-sync.err"
    orca_catalog_has "$gone" && die 'target helper retained the empty missing checkout'
    [ "$(orca_repo_id "$keep_session")" = "$keep_id" ] \
      || die 'target helper changed the keep-session repository identity'
    orca_rpc session.tabs.listAll | jq -e --arg id "$keep_tab_id" \
      '.snapshots | any(.tabs | any(.id == $id))' >/dev/null \
      || die 'target helper lost the saved session tab'
    printf 'orca-handler-upgrade-evidence: from=%s target=%s helper-before=%s helper-after-update=%s target-helper=%s hook-before=%s hook-after-update=%s gone-before=retained gone-after=pruned keep-session=retained\n' \
      "$UPGRADE_FROM" "$UPGRADE_TARGET" "$helper_before" "$helper_after_update" "$helper_target" \
      "$hook_before" "$hook_after_update"
    printf 'ok: published Orca helper delivery defect reproduced and repair behavior verified\n'
    exit 0
  fi

  if [ -n "$HANDLER_ACCEPTANCE" ]; then
    run_candidate_handler_acceptance "$HANDLER_ACCEPTANCE"
    printf 'ok: candidate Orca helper upgrade, rollback, and deferred repair acceptance passed\n'
    exit 0
  fi

  stage 'preparing another local yard for changed candidate defaults'
  install -d -m 0700 "$SUBYARD_CONFIG_HOME/yards/secondary"
  cat > "$SUBYARD_CONFIG_HOME/yards/secondary/config.env" <<EOF
INCUS_PROJECT=$PROJECT-secondary
YARD_INSTANCE_NAME=$INSTANCE-secondary
SSH_PORT=$(free_port)
ENVIRONMENT_PROFILES=""
CODING_TOOL_INTEGRATIONS=claude
EOF
  chmod 0600 "$SUBYARD_CONFIG_HOME/yards/secondary/config.env"
  yard -Y secondary init --yes >"$STATE/secondary-init.out" 2>"$STATE/secondary-init.err" \
    || die 'secondary yard initialization failed'
  yard -Y secondary start --yes >"$STATE/secondary-start.out" 2>"$STATE/secondary-start.err" \
    || die 'secondary yard did not start before the upgrade'
  yard config status --all-local >"$STATE/before-upgrade-config.out" 2>"$STATE/before-upgrade-config.err" \
    || die 'published release configs are not converged before the upgrade'
  rg -Fxq 'yard secondary materialized-config: converged' "$STATE/before-upgrade-config.out" \
    || die 'secondary yard must be running and converged before the upgrade'

  stage "updating published Subyard $UPGRADE_FROM through the public update command"
  guest_root test ! -e /var/lib/systemd/linger/dev || die 'predecessor already enabled lingering'
  upgrade_orca_pid="$(guest_root systemctl show -p MainPID --value subyard-orca.service)"
  YARD_RELEASE_BASE_URL="file://$STATE/release" yard update --version "$release_version" --yes \
    >"$STATE/upgrade.out" 2>"$STATE/upgrade.err" \
    || {
      KEEP_FAILED_UPGRADE=1
      report_config_failure "$STATE/upgrade.out"
      report_config_failure "$STATE/upgrade.err"
      python3 - "$STATE/upgrade.err" <<'PY_UPGRADE_ERROR'
import pathlib
import re
import sys

# This fixture uses public desired configs and synthetic identities. Bound the
# diagnostic and remove capabilities before the marked temporary state is cleaned.
text = pathlib.Path(sys.argv[1]).read_text(errors="replace")[-8192:]
text = re.sub(r"\x1b\[[0-?]*[ -/]*[@-~]", "", text)
text = re.sub(r"orca://\S+", "<redacted>", text)
text = re.sub(r"(?im)^.*(?:authorization|bearer|pairing|token|secret|password).*$", "<redacted>", text)
text = re.sub(r"[A-Za-z0-9_+/=-]{64,}", "<redacted>", text)
for line in text.splitlines()[-20:]:
    print("upgrade-error: " + line, file=sys.stderr)
PY_UPGRADE_ERROR
      die 'published release upgrade failed'
    }
  [ "$(yard version)" = "yard $release_version" ] || die 'upgrade did not activate the candidate'
  installed_target="$(readlink "$SUBYARD_HOME/runtime/current")"
  [ "$installed_target" != "$published_target" ] || die 'upgrade retained the predecessor'
  INSTALLED_RELEASE="${installed_target#releases/}"
  [ "$(readlink "$SUBYARD_HOME/runtime/previous")" = "$published_target" ] \
    || die 'upgrade did not retain the published predecessor'
  release_ready upgraded || { print_release_state upgraded; die 'upgraded release is not ready'; }
  [ "$(guest_root loginctl show-user dev --property=Linger --value)" = yes ] \
    || die 'upgrade did not enable lingering on the running yard'
  [ "$(guest_root systemctl show -p MainPID --value subyard-orca.service)" = "$upgrade_orca_pid" ] \
    || die 'enabling lingering during the upgrade restarted Orca'
  yard config status --all-local >"$STATE/upgrade-config.out" 2>"$STATE/upgrade-config.err" \
    || die 'upgrade left materialized config drift in a local yard'
  rg -Fxq 'yard secondary materialized-config: converged' "$STATE/upgrade-config.out" \
    || die 'secondary yard must remain running and converged after the upgrade'
  yard orca restart --yes >"$STATE/upgrade-restart.out" 2>"$STATE/upgrade-restart.err" \
    || die 'Orca restart was blocked after the upgrade'
  upgrade_orca_pid="$(guest_root systemctl show -p MainPID --value subyard-orca.service)"
  yard orca up --yes >"$STATE/upgrade-up.out" 2>"$STATE/upgrade-up.err" \
    || die 'Orca up failed to apply the upgraded service ordering'
  guest_root grep -Eqx 'After=.* user@[0-9]+\.service' /etc/systemd/system/subyard-orca.service \
    || die 'up did not apply the user manager ordering'
  [ "$(guest_root systemctl show -p MainPID --value subyard-orca.service)" != "$upgrade_orca_pid" ] \
    || die 'up did not restart Orca to apply the service ordering'
  yard orca status >"$STATE/upgrade-status.out" 2>"$STATE/upgrade-status.err" \
    || die 'upgraded Orca status failed'
  [ "$(setting_value ORCA_HOST_PORT)" = "$ORCA_PORT" ] || die 'upgrade changed the Orca endpoint'
  assert_materialized_json "$STATE/source/config/agents/claude/settings.json" \
    "$STATE/source/config/agents/pi/settings.json" || die 'upgrade did not converge managed JSON fields'
  assert_orca_runtime_json_preserved
  assert_orca_readiness
  client_status "$pairing" upgrade-client
  printf 'ok: published %s upgraded to the candidate; Orca remained ready with its saved grant and runtime JSON\n' "$UPGRADE_FROM"
  exit 0
fi

YARD_RELEASE_BASE_URL="file://$STATE/release" YARD_RELEASE_VERSION="$release_version" \
  YARD_BIN_DIR="$HOME/.local/bin" SHELL=/bin/bash \
  "$STATE/release/subyard-install.sh" --yes >/dev/null
YARD_BIN="$HOME/.local/bin/yard"
[ "$(yard version)" = "yard $release_version" ] || die 'packaged candidate is not active'
installed_target="$(readlink "$SUBYARD_HOME/runtime/current")"
case "$installed_target" in
  releases/*) ;;
  *) die 'packaged candidate current link is not a canonical release target' ;;
esac
INSTALLED_RELEASE="${installed_target#releases/}"
[ -n "$INSTALLED_RELEASE" ] && [ -d "$SUBYARD_HOME/runtime/releases/$INSTALLED_RELEASE" ] \
  || die 'packaged candidate release directory is unavailable'
stage 'checking the installed release before Orca bootstrap'
yard update --check --offline --version "$release_version"

if [ "$EXISTING_YARD" = 1 ]; then
  stage 'initializing an existing yard with Orca and materialized agent configs selected'
  yard init --yes
  # Seed the optional package cache before observing and completing activation.
  [ "$CODEX_CONFIG" = 0 ] || prepare_cached_orca_guest
  stage 'completing and verifying the public release transition before Orca startup'
  yard update --offline --version "$release_version" --yes \
    >"$STATE/release-before-up.out" 2>"$STATE/release-before-up.err" \
    || die 'public release update did not complete before Orca startup'
  if ! release_ready before-up; then
    print_release_state before-up
    die 'release was not ready before Orca startup'
  fi
  assert_materialized_json \
    || die 'existing yard agent configuration was not materialized before Orca startup'
fi

stage 'holding the preferred owner port to exercise automatic collision selection'
python3 -m http.server 6768 --bind 127.0.0.1 \
  >"$STATE/collision.out" 2>"$STATE/collision.err" &
COLLISION_PID=$!
for _ in $(seq 1 30); do
  kill -0 "$COLLISION_PID" 2>/dev/null || {
    sed -n '1,40p' "$STATE/collision.err" >&2
    die 'preferred-port collision listener exited'
  }
  python3 -c 'import socket; s=socket.create_connection(("127.0.0.1", 6768), 0.2); s.close()' \
    >/dev/null 2>&1 && break
  sleep 0.1
done
python3 -c 'import socket; s=socket.create_connection(("127.0.0.1", 6768), 0.2); s.close()' \
  >/dev/null 2>&1 || die 'preferred-port collision listener did not become ready'

if [ "$EXISTING_YARD" = 1 ]; then
  stage 'starting Orca interactively in an initialized release-ready yard'
else
  stage 'bootstrapping an uninitialized yard interactively with one confirmation'
fi
export SUBYARD_TTY_TEST_ENGINE="$YARD_BIN"
# A real controlling terminal catches background-handler stops that --yes and
# redirected stdin hide. Enter accepts the normal top-level default-yes prompt.
if ! env -u ASSUME_YES timeout --signal=TERM --kill-after=5s 1800 \
  python3 - >"$STATE/bootstrap-terminal.out" 2>&1 <<'PY_ORCA_PROMPT'
import os
import pty
import shlex
import subprocess
import sys

seen = b""
sent = False

def read_output(fd):
    global seen, sent
    data = os.read(fd, 4096)
    seen = (seen + data)[-8192:]
    if not sent and b"Proceed? [Y/n]" in seen:
        os.write(fd, b"\n")
        sent = True
    return data

command = [os.environ["SUBYARD_TTY_TEST_ENGINE"], "orca", "up"]
if "incus-admin" not in subprocess.check_output(["id", "-nG"], text=True).split():
    user = subprocess.check_output(["id", "-un"], text=True).strip()
    if "incus-admin" in subprocess.check_output(["id", "-nG", user], text=True).split():
        command = ["sg", "incus-admin", "-c", shlex.join(["exec", *command])]
status = pty.spawn(command,
                   master_read=read_output, stdin_read=lambda fd: b"")
sys.exit(os.waitstatus_to_exitcode(status))
PY_ORCA_PROMPT
then
  print_bootstrap_service_diagnostics
  die 'interactive Orca bootstrap failed'
fi
[ "$(grep -Fc 'Proceed? [Y/n]' "$STATE/bootstrap-terminal.out")" = 1 ] \
  || die 'interactive Orca bootstrap did not use exactly one default-yes confirmation'
stage 'checking Orca service immediately after interactive bootstrap'
guest_root systemctl is-active --quiet subyard-orca.service \
  || { print_bootstrap_service_diagnostics; die 'Orca did not start through the production bootstrap path'; }
status_reached=0
# Init refreshes its own process groups; the parent fixture shell remains stale.
status_command='exec "$SUBYARD_TTY_TEST_ENGINE" orca status'
if ! id -nG | tr ' ' '\n' | grep -Fx >/dev/null incus-admin \
  && id -nG "$(id -un)" | tr ' ' '\n' | grep -Fx >/dev/null incus-admin; then
  printf -v status_command 'exec sg incus-admin -c %q' "$status_command"
fi
timeout --signal=TERM --kill-after=5s 60 \
  script --quiet --return --command "$status_command" /dev/null \
  >"$STATE/status-terminal.out" 2>&1 \
  && grep -Fq 'Orca profile selected for yard init' "$STATE/status-terminal.out" \
  && status_reached=1
stage 'checking release convergence after Orca bootstrap'
if [ "$EXISTING_YARD" = 1 ]; then
  if ! release_ready after-up; then
    print_release_state after-up
    print_materialized_json_diagnostics
    if [ "$status_reached" != 1 ]; then
      sed -n '1,40p' "$STATE/status-terminal.out" >&2
    fi
    die 'release was not ready after Orca startup'
  fi
  assert_materialized_json || die 'Orca startup changed a Subyard-managed JSON field'
else
  yard update --check --offline --version "$release_version"
fi
[ "$status_reached" = 1 ] \
  || { sed -n '1,40p' "$STATE/status-terminal.out" >&2; die 'interactive status did not reach the Orca resource'; }
status_output="$(yard -Y default status)"
grep -Eq '^[[:space:]]+profiles[[:space:]]+subyard-dev orca$' <<<"$status_output" \
  || die 'detailed status did not render the selected Orca composition'
profiles="$(setting_value ENVIRONMENT_PROFILES)"
[ "$profiles" = 'subyard-dev orca' ] \
  || die "Orca bootstrap did not preserve the selected profiles: $profiles"
[ "$(setting_value ORCA_ADVERTISE_HOST)" = 127.0.0.1 ] \
  || die 'fresh Orca bootstrap did not retain the explicit loopback endpoint'
ORCA_PORT="$(setting_value ORCA_HOST_PORT)"
case "$ORCA_PORT" in
  ''|*[!0-9]*) die 'fresh Orca bootstrap did not select a numeric endpoint port' ;;
esac
[ "$ORCA_PORT" != 6768 ] || die 'automatic endpoint selection reused the occupied preferred port'
guest_root systemctl is-active --quiet subyard-orca.service \
  || { print_bootstrap_service_diagnostics; die 'Orca did not start through the production bootstrap path'; }
stock_orca_probe
guest_root test -x /usr/local/libexec/subyard/projects-changed \
  || die 'Orca bootstrap did not run the existing init reconciler'
[ "$(incus --project "$PROJECT" config device get "$INSTANCE" orca-server listen)" = \
  "tcp:127.0.0.1:$ORCA_PORT" ] || die 'Orca bootstrap published the wrong owner endpoint'
assert_orca_readiness
[ "${SUBYARD_E2E_ORCA_EXISTING_YARD:-0}" != 1 ] || assert_main_unit_migration
if [ "$CODEX_CONFIG" = 1 ]; then
  stage 'checking Codex TOML runtime additions through public apply and Orca restart'
  install_stock_orca_client
  pairing="$(yard orca pair --yes | tail -n1)"
  case "$pairing" in orca://pair\?code=*) ;; *) die 'Orca pair returned no private link' ;; esac
  client_status "$pairing" paired-client
  # Seed representative runtime additions explicitly: plain serve readiness does
  # not exercise every desktop integration that can add hooks/projects/tui.
  guest_root python3 -c '
import pathlib, sys, tomllib
writer = {}
exec(sys.stdin.read(), writer)
path = pathlib.Path("/home/dev/.codex/config.toml")
value = tomllib.loads(path.read_text())
for table in ("hooks", "projects", "tui"):
    value.setdefault(table, {})["subyard_e2e"] = {"preserved": True}
path.write_text(writer["dumps"](value))
' < "$ROOT/internal/adapters/configmaterial/tomli_w.py"
  yard config status >/dev/null || die 'runtime-only Codex fields caused config drift'
  release_ready codex-runtime-additions || die 'runtime-only Codex fields blocked release readiness'
  guest_root python3 -c '
import pathlib, sys, tomllib
writer = {}
exec(sys.stdin.read(), writer)
path = pathlib.Path("/home/dev/.codex/config.toml")
value = tomllib.loads(path.read_text())
value["approval_policy"] = "never"
path.write_text(writer["dumps"](value))
' < "$ROOT/internal/adapters/configmaterial/tomli_w.py"
  assert_config_drift codex-managed-policy
  yard config apply --yes >"$STATE/codex-apply.out" 2>"$STATE/codex-apply.err" \
    || die 'public config apply could not repair managed Codex drift'
  yard orca restart --yes >/dev/null || die 'Codex config blocked Orca restart'
  assert_orca_readiness
  client_status "$pairing" paired-client
  yard migrate --check --json >"$STATE/codex-migrate.json"
  jq -e '.outcome.status == "ready" and .outcome.reachedGoal == true' \
    "$STATE/codex-migrate.json" >/dev/null || die 'release drift returned after restart/reconnect'
  guest_root python3 -c '
import pathlib, tomllib
value = tomllib.loads(pathlib.Path("/home/dev/.codex/config.toml").read_text())
assert value["approval_policy"] == "on-request"
assert all(value[table]["subyard_e2e"] == {"preserved": True} for table in ("hooks", "projects", "tui"))
' || die 'Codex runtime fields or managed policy were not preserved'
  printf 'ok: Codex runtime fields preserved; managed drift repaired; Orca restart and saved-client readiness passed\n'
  exit 0
fi
if [ "$EXISTING_YARD" = 1 ]; then
  stage 'preserving runtime JSON additions through public config import and apply'
  capture_orca_runtime_json
  desired_one="$STATE/claude-desired-one"
  jq '
    .autoMemoryDirectory = "~/.claude-memory-e2e" |
    .permissions.defaultMode = "acceptEdits" |
    .env = {"SUBYARD_E2E_MANAGED_SETTING": "first"}
  ' "$ROOT/config/agents/claude/settings.json" >"$desired_one"
  chmod 0600 "$desired_one"
  apply_imported_claude_template first "$desired_one"
  assert_materialized_json "$desired_one" "$ROOT/config/agents/pi/settings.json" \
    || die 'first imported desired JSON fields were not materialized'
  guest_root jq -e '
    .autoMemoryDirectory == "~/.claude-memory-e2e" and
    .permissions.defaultMode == "acceptEdits" and
    .env.SUBYARD_E2E_MANAGED_SETTING == "first"
  ' /home/dev/.claude/settings.json >/dev/null \
    || die 'first imported managed settings were not honored'
  assert_orca_runtime_json_preserved
  assert_orca_readiness

  stage 'retiring one managed JSON field while retaining its runtime sibling'
  desired_two="$STATE/claude-desired-two"
  jq 'del(.env.SUBYARD_E2E_MANAGED_SETTING)' "$desired_one" >"$desired_two"
  chmod 0600 "$desired_two"
  apply_imported_claude_template retired "$desired_two"
  assert_materialized_json "$desired_two" "$ROOT/config/agents/pi/settings.json" \
    || die 'second imported desired JSON fields were not materialized'
  guest_root jq -e '
    (.env | type == "object") and
    (.env | has("SUBYARD_E2E_MANAGED_SETTING") | not) and
    .env.SUBYARD_E2E_RUNTIME_ADDITION == "claude-runtime"
  ' /home/dev/.claude/settings.json >/dev/null \
    || die 'retired managed field or its nested runtime sibling was handled incorrectly'
  assert_orca_runtime_json_preserved
  assert_orca_readiness
fi
if [ ! -f "$platform_marker" ]; then
  incus info >/dev/null
  incus storage show default --project default >/dev/null
  incus network show incusbr0 --project default >/dev/null
  install -d -m 0700 "${platform_marker%/*}"
  printf '%s\n' subyard-e2e-platform-v1 > "$platform_marker"
  chmod 0600 "$platform_marker"
fi
[ "$(<"$platform_marker")" = subyard-e2e-platform-v1 ] \
  || die 'unexpected shared E2E platform marker'

kill -TERM "$COLLISION_PID"
wait "$COLLISION_PID" 2>/dev/null || true
COLLISION_PID=''

install_stock_orca_client

pairing="$(yard orca pair --yes | tail -n1)"
case "$pairing" in
  orca://pair\?code=*) ;;
  *) die 'Orca pair did not return a private stock pairing link' ;;
esac
client_status "$pairing" paired-client

stage 'connecting mobile-scoped clients through stock CLI and restoring Desktop pairing'
mobile_pair_one="$STATE/mobile-pair-one.out"
mobile_pair_two="$STATE/mobile-pair-two.out"
desktop_pair_after_mobile="$STATE/desktop-pair-after-mobile.out"
for pairing_output in "$mobile_pair_one" "$mobile_pair_two" "$desktop_pair_after_mobile" \
  "$STATE/mobile-pair-one.err" "$STATE/mobile-pair-two.err" "$STATE/desktop-pair-after-mobile.err"; do
  install -m 0600 /dev/null "$pairing_output"
done
yard orca pair --mobile --yes >"$mobile_pair_one" 2>"$STATE/mobile-pair-one.err"
assert_orca_readiness mobile
assert_pairing_file "$mobile_pair_one" mobile
guest_root test ! -e /srv/agents/orca/ready.json.mobile-request \
  || die 'Orca consumed mobile pairing request was not cleared'
client_status "$pairing" paired-client
# Authenticate the first mobile grant: stock Orca reuses an unconsumed offer.
client_status "$(tail -n1 "$mobile_pair_one")" mobile-client-one
yard orca pair --mobile --yes >"$mobile_pair_two" 2>"$STATE/mobile-pair-two.err"
assert_orca_readiness mobile
assert_pairing_file "$mobile_pair_two" mobile
assert_fresh_pairing_files "$mobile_pair_one" "$mobile_pair_two"
client_status "$(tail -n1 "$mobile_pair_two")" mobile-client-two
client_status "$(tail -n1 "$mobile_pair_one")" mobile-client-one
yard orca restart --yes >/dev/null
assert_orca_readiness runtime
guest_root test ! -e /srv/agents/orca/ready.json.mobile-request \
  || die 'ordinary restart retained a mobile pairing request'
client_status "$pairing" paired-client
yard orca pair --yes >"$desktop_pair_after_mobile" 2>"$STATE/desktop-pair-after-mobile.err"
assert_orca_readiness runtime
assert_pairing_file "$desktop_pair_after_mobile" runtime
desktop_pair_after_mobile="$(tail -n1 "$desktop_pair_after_mobile")"
client_status "$desktop_pair_after_mobile" desktop-after-mobile-client
client_status "$(tail -n1 "$mobile_pair_one")" mobile-client-one
assert_no_pairing_capability_logs
if [ "$EXISTING_YARD" = 1 ]; then
  stage 'syncing a tracked fallback while preserving local settings, runtime state and the grant'
  sync_host_id="$(<"$SUBYARD_CONFIG_HOME/host-id")"
  case "$sync_host_id" in
    ''|*[!A-Za-z0-9._-]*) die 'config sync host identity is unavailable' ;;
  esac
  sync_source="$STATE/config-sync-source"
  sync_claude="$sync_source/hosts/$sync_host_id/overrides/agents/claude/settings.json"
  install -d -m 0700 "${sync_claude%/*}"
  desired_sync="$STATE/claude-desired-sync"
  jq '.autoMemoryDirectory = "~/.claude-memory-e2e-sync"' "$desired_two" >"$desired_sync"
  chmod 0600 "$desired_sync"
  cp "$desired_sync" "$sync_claude"
  chmod 0600 "$sync_claude"
  printf '{"schemaVersion":1}\n' >"$sync_source/subyard-config.json"
  chmod 0600 "$sync_source/subyard-config.json"
  git -C "$sync_source" init --quiet
  git -C "$sync_source" add --all
  git -C "$sync_source" -c user.name='Subyard Test' -c user.email=test@invalid \
    commit --quiet -m 'Update managed agent configuration'
  yard config sync "$sync_source" --adopt --apply --yes \
    >"$STATE/config-sync-apply.out" 2>"$STATE/config-sync-apply.err" \
    || { report_config_failure "$STATE/config-sync-apply.err"; die 'public config sync --apply did not complete'; }
  yard config sync "$sync_source" --check \
    >"$STATE/config-sync-check.out" 2>"$STATE/config-sync-check.err" \
    || { report_config_failure "$STATE/config-sync-check.err"; die 'public config sync did not converge'; }
  yard config status >"$STATE/config-sync-status.out" 2>"$STATE/config-sync-status.err" \
    || die 'config sync --apply did not converge materialized settings'
  assert_materialized_json "$desired_two" "$ROOT/config/agents/pi/settings.json" \
    || die 'config sync --apply replaced the local managed JSON fields'
  assert_orca_runtime_json_preserved
  assert_orca_readiness
  client_status "$pairing" paired-client

  stage 'removing only the fixture local file override to apply the cached Git fallback'
  local_claude="$SUBYARD_CONFIG_HOME/overrides/host/agents/claude/settings.json"
  [[ "$STATE" =~ ^/var/tmp/subyard-orca-bootstrap\.[A-Za-z0-9]{6,}$ ]] \
    && [ "$(readlink -f -- "$STATE")" = "$STATE" ] \
    && [ "$(stat -c %u "$STATE")" = "$EUID" ] \
    && [ -f "$STATE/.marker" ] && [ ! -L "$STATE/.marker" ] \
    && [ "$(<"$STATE/.marker")" = subyard-orca-bootstrap-e2e-v1 ] \
    && [ "$SUBYARD_CONFIG_HOME" = "$STATE/config" ] \
    && [ -f "$local_claude" ] && [ ! -L "$local_claude" ] \
    && [ "$(readlink -f -- "$local_claude")" = "$local_claude" ] \
    && [ "$(stat -c %u "$local_claude")" = "$EUID" ] \
    || die 'local Claude override is not a canonical fixture-owned file'
  [ "$(setting_value AGENT_claude_CONFIG)" = "$local_claude" ] \
    && cmp -s "$desired_two" "$local_claude" \
    || die 'config sync changed the selected local Claude override'
  # File settings have no unset command; this exact fixture-owned file reveals Git fallback.
  rm -- "$local_claude"
  cached_claude="$SUBYARD_CONFIG_HOME/.sync/settings/overrides/host/agents/claude/settings.json"
  [ "$(setting_value AGENT_claude_CONFIG)" = "$cached_claude" ] \
    && cmp -s "$desired_sync" "$cached_claude" \
    || die 'removing the local Claude override did not reveal the cached Git template'
  assert_config_drift git-fallback
  yard config apply --yes >"$STATE/config-apply-git-fallback.out" 2>"$STATE/config-apply-git-fallback.err" \
    || { report_config_failure "$STATE/config-apply-git-fallback.err"; die 'public config apply did not materialize Git fallback'; }
  yard config status >"$STATE/config-git-fallback-status.out" 2>"$STATE/config-git-fallback-status.err" \
    || die 'config status did not converge after Git fallback apply'
  assert_materialized_json "$desired_sync" "$ROOT/config/agents/pi/settings.json" \
    || die 'config apply did not materialize the cached Git JSON fields'
  guest_root jq -e '
    .autoMemoryDirectory == "~/.claude-memory-e2e-sync" and
    (.env | has("SUBYARD_E2E_MANAGED_SETTING") | not)
  ' /home/dev/.claude/settings.json >/dev/null \
    || die 'config apply did not honor the cached Git managed settings'
  assert_orca_runtime_json_preserved
  assert_orca_readiness
  client_status "$pairing" paired-client

  stage 'updating the installed candidate while preserving JSON additions and the saved grant'
  yard update --offline --version "$release_version" --yes \
    >"$STATE/release-after-json.out" 2>"$STATE/release-after-json.err" \
    || die 'public release update failed after runtime JSON additions'
  if ! release_ready after-json; then
    print_release_state after-json
    die 'release was not ready after the runtime JSON preservation update'
  fi
  assert_materialized_json "$desired_sync" "$ROOT/config/agents/pi/settings.json" \
    || die 'release update changed an imported managed JSON field'
  assert_orca_runtime_json_preserved
  assert_orca_readiness
  client_status "$pairing" paired-client
fi

stage 'preserving the selected endpoint and grant across restart and down/up'
yard orca restart --yes >/dev/null
assert_orca_readiness
if [ "$EXISTING_YARD" = 1 ] && ! release_ready after-restart; then
  print_release_state after-restart
  die 'release was not ready after Orca restart'
fi
client_status "$pairing" paired-client
yard orca down --yes >/dev/null
yard orca up --yes >/dev/null
[ "$(setting_value ORCA_HOST_PORT)" = "$ORCA_PORT" ] \
  || die 'down/up changed the saved endpoint port'
[ "$(setting_value ORCA_ADVERTISE_HOST)" = 127.0.0.1 ] \
  || die 'down/up changed the explicit loopback endpoint'
[ "$(setting_value ENVIRONMENT_PROFILES)" = 'subyard-dev orca' ] \
  || die 'down/up lost the selected Orca profile'
[ "$(incus --project "$PROJECT" config device get "$INSTANCE" orca-server listen)" = \
  "tcp:127.0.0.1:$ORCA_PORT" ] || die 'down/up changed the published owner endpoint'
assert_orca_readiness
if [ "$EXISTING_YARD" = 1 ]; then
  assert_materialized_json "$desired_sync" "$ROOT/config/agents/pi/settings.json" \
    || die 'restart/down-up changed an imported managed JSON field'
  assert_orca_runtime_json_preserved
  if ! release_ready after-down-up; then
    print_release_state after-down-up
    die 'release was not ready after Orca down/up'
  fi
fi
client_status "$pairing" paired-client

printf 'ok: fresh Orca bootstrap reconciled the yard and preserved its endpoint and grant\n'
