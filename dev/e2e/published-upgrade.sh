#!/usr/bin/env bash
# One exact published release -> frozen candidate on an allocated VM: install, init, start, update.
set -Eeuo pipefail
umask 022

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=dev/e2e/lib-incus-file.sh
. "$ROOT/dev/e2e/lib-incus-file.sh"
RUN_ID="${SUBYARD_E2E_RUN_ID:-}"
[[ "$RUN_ID" =~ ^[0-9a-f]{8}$ ]] \
  || { printf 'published-upgrade: run through dev/agent-e2e.sh\n' >&2; exit 2; }
TOKEN=$((16#$RUN_ID))
VERSION="${1:-}"
# shellcheck source=dev/e2e/lib-power-upgrade-contracts.sh
. "$ROOT/dev/e2e/lib-power-upgrade-contracts.sh"
# shellcheck source=dev/e2e/lib-p0-incus-image.sh
. "$ROOT/dev/e2e/lib-p0-incus-image.sh"
IFS=$'\t' read -r ANCHOR_VERSION _ _ _ < <(published_anchor)
IFS=$'\t' read -r HOP_VERSION _ _ _ < <(published_hop)
[ "$VERSION" != anchor ] || VERSION="$ANCHOR_VERSION"
[ "$VERSION" != hop ] || VERSION="$HOP_VERSION"
PUBLISHED_MODE=direct
case "${2:-}" in refusal) PUBLISHED_MODE="$2" ;; esac
published_agent_selection() {
  local selection="${1:-none}" agent
  case "$selection" in
    none) return 0 ;;
    all) printf '%s\n' 'claude codex opencode pi'; return 0 ;;
  esac
  for agent in $selection; do
    case "$agent" in
      claude|codex|opencode|pi) ;;
      *) printf 'published-upgrade: unknown agent %q\n' "$agent" >&2; return 2 ;;
    esac
  done
  printf '%s\n' "$selection"
}
[ "$#" -le 3 ] || { printf 'usage: published-upgrade.sh VERSION [AGENTS|all|none|refusal] [ROLLBACK_SCENARIO]\n' >&2; exit 2; }
# An owning profile's scenario runs on the candidate before the rollback and leaves the
# rollback admissible; the rollback, Ready and the update after it stay this lane's checks.
ROLLBACK_SCENARIO="${3:-}"
if [ -n "$ROLLBACK_SCENARIO" ]; then
  [ "$PUBLISHED_MODE" = direct ] && [[ "$ROLLBACK_SCENARIO" =~ ^config/profiles/[a-z0-9-]+/tests/e2e/[a-z0-9-]+\.sh$ ]] \
    && [ -f "$ROOT/$ROLLBACK_SCENARIO" ] && [ ! -L "$ROOT/$ROLLBACK_SCENARIO" ] \
    || { printf 'published-upgrade: invalid rollback scenario %q\n' "$ROLLBACK_SCENARIO" >&2; exit 2; }
fi
if [ "$PUBLISHED_MODE" = direct ]; then
  PUBLISHED_AGENTS="$(published_agent_selection "${2:-none}")" || exit 2
else
  PUBLISHED_AGENTS=''
fi

configure_published_agents() {
  [ -n "$PUBLISHED_AGENTS" ] || return 0
  # Replace the fixture's legacy alias, avoiding conflicting canonical/alias
  # values. Every pinned release supports the canonical selection setting.
  operator_env sed -i "s/^AGENTS=none$/CODING_TOOL_INTEGRATIONS='$PUBLISHED_AGENTS'/" \
    "$OPERATOR_HOME/.config/subyard/config.env"
  operator_env grep -Fxq "CODING_TOOL_INTEGRATIONS='$PUBLISHED_AGENTS'" \
    "$OPERATOR_HOME/.config/subyard/config.env" || die 'published agent selection was not configured'
}

# Published init renders the config for its active approval prompts: a release whose
# approval_sources has a "git sudo" entry ships complete variants and prints one source;
# a later release prints the base and then each active overlay, which init merges.
# The fixture leaves Git approval and sudo at the published defaults.
published_agent_config_source() { # runtime agent source: prints the sources published init renders
  operator_env python3 - "$1/config/agents/$2/integration.json" "$3" \
    "$OPERATOR_HOME/.config/subyard/config.env" <<'PY'
import json, pathlib, shlex, sys
integration, source, settings = sys.argv[1:]
integration, settings = pathlib.Path(integration), pathlib.Path(settings)
values = {}
for line in settings.read_text().splitlines():
    name, separator, value = line.partition("=")
    if separator and name in ("CODING_TOOL_GIT_APPROVAL", "DEV_SUDO"):
        values[name] = "".join(shlex.split(value))
gates = " ".join(gate for gate, active in (
    ("git", values.get("CODING_TOOL_GIT_APPROVAL", "") not in ("", "off")),
    ("sudo", values.get("DEV_SUDO", "") in ("", "prompt"))) if active)
sources = [source]
if integration.exists():
    for artifact in json.loads(integration.read_text()).get("artifacts", []):
        if artifact.get("kind") == "config" and artifact.get("source") == source:
            approval = artifact.get("approval_sources", {})
            if "git sudo" in approval:
                sources = [approval.get(gates, source)]
            else:
                sources += [approval[gate] for gate in gates.split() if approval.get(gate)]
print(" ".join(sources))
PY
}

assert_published_agent_configs() {
  local agent source destination expected observed digest_program merged_digest_program runtime sources
  runtime="$OPERATOR_HOME/.subyard/runtime/$OLD_RELEASE_TARGET"
  # Compare real published init's JSON/TOML rendering with its own shipped
  # defaults; raw configs and rules retain their exact bytes. No guest contents
  # are printed, and no guest files are seeded by this fixture.
  digest_program='import hashlib,json,pathlib,sys,tomllib
p=pathlib.Path(sys.argv[1]); raw=p.read_bytes()
if p.suffix in (".json", ".toml"):
    value=tomllib.loads(raw.decode()) if p.suffix==".toml" else json.loads(raw)
    raw=json.dumps(value,sort_keys=True,separators=(",",":"),ensure_ascii=False).encode()
print(hashlib.sha256(raw).hexdigest())'
  # Overlays merge into the base like published init: nested objects merge, other values
  # replace. The composed file is plain JSON, so compare its canonical form.
  merged_digest_program='import hashlib,json,pathlib,sys
def merge(base, overlay):
    for key, value in overlay.items():
        if isinstance(base.get(key), dict) and isinstance(value, dict):
            merge(base[key], value)
        else:
            base[key] = value
value=json.loads(pathlib.Path(sys.argv[1]).read_bytes())
for path in sys.argv[2:]:
    merge(value, json.loads(pathlib.Path(path).read_bytes()))
print(hashlib.sha256(json.dumps(value,sort_keys=True,separators=(",",":"),ensure_ascii=False).encode()).hexdigest())'
  for agent in $PUBLISHED_AGENTS; do
    case "$agent" in
      claude) source=settings.json; destination=.claude/settings.json ;;
      codex) source=config.toml; destination=.codex/config.toml ;;
      opencode) source=opencode.jsonc; destination=.config/opencode/opencode.jsonc ;;
      pi) source=settings.json; destination=.pi/agent/settings.json ;;
    esac
    source="$(published_agent_config_source "$runtime" "$agent" "$source")" \
      || die "cannot read published $agent integration"
    if [ "${source#* }" = "$source" ]; then
      expected="$(operator_env python3 -c "$digest_program" "$runtime/config/agents/$agent/$source")" \
        || die "cannot read published $agent defaults"
      observed="$(guest python3 -c "$digest_program" "/home/dev/$destination")" \
        || die "published init did not materialize $agent"
    else
      read -r -a sources <<<"$source"
      expected="$(operator_env python3 -c "$merged_digest_program" \
        "${sources[@]/#/$runtime/config/agents/$agent/}")" \
        || die "cannot read published $agent defaults"
      observed="$(guest python3 -c "$merged_digest_program" "/home/dev/$destination")" \
        || die "published init did not materialize $agent"
    fi
    [ "$observed" = "$expected" ] || die "published init changed the shipped $agent defaults"
    if [ "$agent" = codex ]; then
      expected="$(operator_env sha256sum "$runtime/config/agents/codex/rules/repo.rules" | awk '{print $1}')"
      observed="$(guest sha256sum /home/dev/.codex/rules/repo.rules | awk '{print $1}')"
      [ "$observed" = "$expected" ] || die 'published init changed the shipped Codex rules'
    fi
    ok "published init materialized $agent"
  done
}
[ -f "$ROOT/.subyard-acceptance/candidate.json" ] \
  || { printf 'published-upgrade: a frozen candidate bundle is required\n' >&2; exit 2; }
PINS="$(awk -F '\t' -v version="$VERSION" '$1 == version' "$ROOT/dev/e2e/published-upgrade-baselines.tsv")"
[ -n "$PINS" ] || { printf 'published-upgrade: unpinned baseline %q\n' "$VERSION" >&2; exit 2; }
platform=fixture-platform
if [[ "$PUBLISHED_AGENTS" =~ (^|[[:space:]])(claude|codex)($|[[:space:]]) ]]; then
  platform=fixture-platform-apparmor
fi
bash "$ROOT/dev/e2e/p0-guest.sh" "$platform" "$(date +%s)"

# Reuse its marked operator/project lifecycle, host-runtime snapshot and guarded cleanup.
set -- run "$TOKEN"
# shellcheck source=dev/e2e/power-reconciler-upgrade.sh
. "$ROOT/dev/e2e/power-reconciler-upgrade.sh"

# A check keyed to a release inside a published_classes group of release-vm-checks.json needs that
# release to get its own lane.
IFS=$'\t' read -r OLD_VERSION OLD_INSTALLER_SHA256 OLD_BUNDLE_SHA256 EXPECTATION <<<"$PINS"
if [ "$PUBLISHED_MODE" = direct ]; then
  [[ "$EXPECTATION" = direct || "$EXPECTATION" = anchor || "$EXPECTATION" = hop ]] || die 'a refusal baseline cannot run a direct upgrade'
else
  [ "$EXPECTATION" = refusal ] || die 'refusal mode requires a refusal baseline'
fi
INSTALLER="$STATE_ROOT/subyard-install-v$OLD_VERSION.sh"
GUEST_MARKER=/var/tmp/subyard-published-upgrade-data
HOST_RULES_OVERRIDE="$OPERATOR_HOME/.config/subyard/overrides/host/agents/codex/rules/repo.rules"
HOST_RULES_DIGEST=''
CODEX_LANE=0
if [[ " $PUBLISHED_AGENTS " = *" codex "* ]]; then CODEX_LANE=1; fi
HOP_LANE=0
if [ "$EXPECTATION" = hop ]; then HOP_LANE=1; fi
# Two isolated yards of the published release, one renamed with the candidate; the rollback target
# reads the renamed registration. A run with a rollback scenario repeats the baseline of a catalog
# lane without isolated yards, so it also checks that its update leaves isolation off. Its
# baseline must be older than 0.39.0, whose first init enables isolation on a new host.
ISOLATED_YARD_CHECKS=1
if [ -n "$ROLLBACK_SCENARIO" ] || [ "$PUBLISHED_MODE" = refusal ]; then ISOLATED_YARD_CHECKS=0; fi
IFS=. read -r old_major old_minor _ <<<"$OLD_VERSION"
BASELINE_037_OR_NEWER=0
if [ "$old_major" -gt 0 ] || [ "$old_minor" -ge 37 ]; then BASELINE_037_OR_NEWER=1; fi
# 0.36.x predates selection-based test-VM pool access.
POOL_UPGRADE_CHECKS=0
if [ "$ISOLATED_YARD_CHECKS" = 1 ] && [ "$BASELINE_037_OR_NEWER" = 0 ]; then POOL_UPGRADE_CHECKS=1; fi
# Leftovers of the removed OpenLIT profile; an owning profile's scenario runs without them.
OPENLIT_CHECKS=0
if [ "$EXPECTATION" = anchor ] && [ -z "$ROLLBACK_SCENARIO" ]; then OPENLIT_CHECKS=1; fi
# The removed OpenClaw profile, selected in a baseline that ships it. The hop lane checks the
# default profile selection instead, which a saved list replaces.
OPENCLAW_CHECKS=0
if [ "$HOP_LANE" = 0 ] && [ -z "$ROLLBACK_SCENARIO" ]; then OPENCLAW_CHECKS=1; fi
SETTINGS="$OPERATOR_HOME/.config/subyard"
CACHED_IMAGE="${P0_REAL_INCUS_CONTAINER_CACHE_ALIAS:-subyard-e2e-debian-13-container}"

die() {
  printf 'published-upgrade: %s: %s\n' "$OLD_VERSION" "$*" >&2
  local log
  for log in "$STATE_ROOT"/*.log; do
    [ ! -f "$log" ] || tail -n 40 "$log" >&2 || true
  done
  printf 'published-upgrade: %s: %s\n' "$OLD_VERSION" "$*" >&2
  exit 2
}
info() { printf '  [ .. ] %s\n' "$*"; }
ok() { printf '  [ ok ] %s: %s\n' "$OLD_VERSION" "$*"; }
# Name the failing step and show its captured logs instead of exiting silently.
trap 'die "line $LINENO failed (exit $?)"' ERR

guest() { incus exec "$INSTANCE" --project "$PROJECT" -- "$@"; }
instance_uuid() { incus config get "$INSTANCE" volatile.uuid --project "$PROJECT"; }

assert_ready() {
  local epochs guest_marker registry
  registry="$OPERATOR_HOME/.subyard/runtime/$CANDIDATE_RELEASE_TARGET/config/release-transition.json"
  [ "$(operator_yard --version)" = "yard $CANDIDATE_VERSION" ] || die 'expected release is not active'
  epochs="$(operator_env jq -c .currentEpochs "$registry")"
  # shellcheck disable=SC2016 # jq binds $epochs itself.
  # The checkpoint is the authority; ledger.json stays a pinned legacy projection.
  operator_env jq -e --argjson epochs "$epochs" \
    '.schemaVersion == 1 and (.domains | with_entries(.value |= .epoch)) == $epochs' \
    "$V2_STATE_ROOT/history-checkpoint.json" >/dev/null \
    || die "migration checkpoint did not reach the candidate epochs $epochs"
  operator_env jq -e '.checkpoint == "complete"' "$V2_JOURNAL" >/dev/null \
    || die 'transition journal is not complete'
  operator_yard migrate --check --json >"$STATE_ROOT/migrate-check.log" 2>&1 \
    && jq -e '.outcome.status == "ready" and .outcome.reachedGoal == true' "$STATE_ROOT/migrate-check.log" >/dev/null \
    || die 'candidate does not report Ready after update'
  operator_yard check --host >"$STATE_ROOT/check.log" 2>&1 || die 'yard check --host failed after update'
  [ "$(instance_uuid)" = "$UUID_BEFORE" ] || die 'update replaced the yard instance'
  guest_marker="$(guest cat "$GUEST_MARKER" </dev/null)" || die 'update lost guest data'
  [ "$guest_marker" = "$MARKER" ] || die "update changed guest data: '$guest_marker'"
}

protected_settings_digest() {
  operator_env python3 - "$OPERATOR_HOME/.config/subyard" <<'PY'
import hashlib, pathlib, sys
root = pathlib.Path(sys.argv[1]); result = hashlib.sha256()
for path in sorted(root.rglob('*')):
    result.update(str(path.relative_to(root)).encode() + b'\0')
    result.update(str(path.lstat().st_mode).encode() + b'\0')
    if path.is_symlink(): result.update(str(path.readlink()).encode())
    elif path.is_file(): result.update(path.read_bytes())
print(result.hexdigest())
PY
}

assert_source_refusal() {
  local settings before_links arguments status
  settings="$(protected_settings_digest)"
  before_links="$(operator_env readlink "$OPERATOR_HOME/.subyard/runtime/current")"
  for arguments in update check; do
    status=0
    if [ "$arguments" = check ]; then set -- --check; else set --; fi
    operator_env env YARD_RELEASE_BASE_URL="file://$RELEASE_ROOT" YARD_RELEASE_VERSION="$CANDIDATE_VERSION" \
      "$OPERATOR_HOME/.local/bin/yard" update "$@" >"$STATE_ROOT/refusal-$arguments.log" 2>"$STATE_ROOT/refusal-$arguments.stderr" || status=$?
    if [ "$status" = 0 ]; then
      [ "$arguments" = check ] && jq -e '.outcome.reachedGoal == false and
        (.outcome.status | type == "string" and . != "ready" and . != "")' "$STATE_ROOT/refusal-$arguments.log" >/dev/null \
        || die "$arguments did not report refusal (exit=$status)"
    fi
    grep -Fq "yard update --version $HOP_VERSION" "$STATE_ROOT/refusal-$arguments.stderr" \
      || die "$arguments lost the hop command (exit=$status)"
    [ "$(protected_settings_digest)" = "$settings" ] \
      && [ "$(operator_env readlink "$OPERATOR_HOME/.subyard/runtime/current")" = "$before_links" ] \
      && [ "$(instance_uuid)" = "$UUID_BEFORE" ] \
      && [ "$(incus list --project "$PROJECT" --format csv -c s)" = RUNNING ] \
      && [ "$(guest cat "$GUEST_MARKER")" = "$MARKER" ] \
      || die 'refusal changed settings, runtime, instance, power or data'
  done
}

# An installation that reached the hop can retain schema-1 Git ownership from its first release.
# Derive valid source identities and digests with its own sync, then explicitly
# reopen that retained format; no unsupported release is installed.
prepare_retained_git_settings() {
  [ "$HOP_LANE" = 1 ] || return 0
  RETAINED_SETTINGS_SOURCE="$(operator_env mktemp -d /tmp/subyard-published-settings.XXXXXX)"
  operator_env bash -se -- "$RETAINED_SETTINGS_SOURCE" <<'SH'
cd "$1"
install -d -m 0700 shared
printf '{"schemaVersion":1}\n' > subyard-config.json
printf "GIT_USER_NAME='Published Sync Author'\n" > shared/config.env
chmod 0600 subyard-config.json shared/config.env
git init -q
git add subyard-config.json shared
git -c user.name=Fixture -c user.email=fixture@example.invalid -c core.hooksPath=/dev/null commit -qm 'Configure retained published settings'
SH
  operator_yard config sync "$RETAINED_SETTINGS_SOURCE" --yes
  operator_yard init --yes
  operator_env python3 - "$OPERATOR_HOME/.config/subyard" <<'PY_SETTINGS'
import hashlib, json, pathlib
import sys
root = pathlib.Path(sys.argv[1])
manifest = root / '.sync/manifest.json'
value = json.loads(manifest.read_text())
assert value['schemaVersion'] == 2 and value['generation'] == 1
assert len(value['files']) == 1
file = value['files'][0]
assert file['path'] == '.sync/settings/overrides/shared/config.env'
cached = root / file['path']
assert hashlib.sha256(cached.read_bytes()).hexdigest() == file['digest']
assert cached.stat().st_mode & 0o777 == file['mode'] == 0o600
for directory in (root / 'overrides', root / 'overrides/shared'):
    directory.mkdir(mode=0o700, exist_ok=True)
    directory.chmod(0o700)
retained = root / 'overrides/shared/config.env'
assert not retained.exists() and not retained.is_symlink()
cached.rename(retained)
file['path'] = 'overrides/shared/config.env'
value['schemaVersion'] = 1
manifest.write_text(json.dumps(value) + '\n')
manifest.chmod(0o600)
PY_SETTINGS
  RETAINED_SETTINGS_DIGEST="$(operator_env sha256sum "$OPERATOR_HOME/.config/subyard/.sync/manifest.json" \
    "$OPERATOR_HOME/.config/subyard/overrides/shared/config.env")"
  RETAINED_SETTINGS_POWER="$(incus config get "$INSTANCE" user.subyard.desired_power --project "$PROJECT")"
  ok 'supported hop retains explicitly synthetic schema-1 Git settings'
}

migrate_retained_git_settings() {
  [ "$HOP_LANE" = 1 ] || return 0
  [ "$(operator_env sha256sum "$OPERATOR_HOME/.config/subyard/.sync/manifest.json" \
    "$OPERATOR_HOME/.config/subyard/overrides/shared/config.env")" = "$RETAINED_SETTINGS_DIGEST" ] \
    || die 'candidate update changed retained schema-1 Git settings before sync'
  operator_yard config sync "$RETAINED_SETTINGS_SOURCE" --yes
  operator_env jq -e '.schemaVersion == 2 and .generation == 2 and (.files | length) == 1 and
    .files[0].path == ".sync/settings/overrides/shared/config.env"' \
    "$OPERATOR_HOME/.config/subyard/.sync/manifest.json" >/dev/null
  operator_env cmp "$RETAINED_SETTINGS_SOURCE/shared/config.env" \
    "$OPERATOR_HOME/.config/subyard/.sync/settings/overrides/shared/config.env"
  operator_env test ! -e "$OPERATOR_HOME/.config/subyard/overrides/shared/config.env"
  operator_env test ! -L "$OPERATOR_HOME/.config/subyard/overrides/shared/config.env"
  [ "$(incus config get "$INSTANCE" user.subyard.desired_power --project "$PROJECT")" = "$RETAINED_SETTINGS_POWER" ] \
    || die 'settings migration changed the running yard power intent'
  assert_ready
  operator_env find "$RETAINED_SETTINGS_SOURCE" -depth -delete
  ok 'candidate sync migrated retained schema-1 settings without changing yard identity, power or data'
}

verify_combined_codex_policy_migration() {
  # A yard stopped since before 0.31.0 still has the combined layout. The candidate's
  # ordinary init must split the owned policy.
  local combined_policy combined_hash guest_hash
  combined_policy="$(mktemp /tmp/subyard-combined-codex-policy.XXXXXX)"
  cat > "$combined_policy" <<'REQUIREMENTS'
# Managed by Subyard Codex provision.
allowed_approval_policies = ["on-request"]
allowed_approvals_reviewers = ["user"]
check_for_update_on_startup = false
[rules]
prefix_rules = [
  { pattern = [{ token = "git" }, { any_of = ["commit", "push"] }], decision = "prompt" },
  { pattern = [{ token = "sudo" }], decision = "prompt" },
]
[features]
hooks = true
[hooks]
managed_dir = "/etc/codex"
[[hooks.PreToolUse]]
matcher = "Bash"
[[hooks.PreToolUse.hooks]]
type = "command"
command = "/etc/codex/subyard-git-approval-hook --plain git sudo"
timeout = 3
REQUIREMENTS
  e2e_install_guest_file "$PROJECT" "$INSTANCE" "$combined_policy" \
    /etc/codex/requirements.toml -- incus_with_stdin
  guest chmod 0644 /etc/codex/requirements.toml
  guest rm -f -- /etc/codex/49-subyard-approval-hook.toml \
    /etc/codex/50-subyard-git-approval.rules.inc /etc/codex/51-subyard-sudo-approval.rules.inc
  combined_hash="$(sha256sum "$combined_policy" | awk '{print $1}')"
  guest_hash="$(guest sha256sum /etc/codex/requirements.toml | awk '{print $1}')"
  [ "$guest_hash" = "$combined_hash" ] || die 'combined Codex policy seed was not installed'
  guest test ! -e /etc/codex/49-subyard-approval-hook.toml
  guest test ! -e /etc/codex/50-subyard-git-approval.rules.inc
  guest test ! -e /etc/codex/51-subyard-sudo-approval.rules.inc
  ok 'combined Codex policy seed installed: exact bytes and no split fragments before init'
  operator_yard init --yes || die 'init did not reprovision the combined Codex policy'
  guest grep -Fq '{ token = "sudo" }' /etc/codex/51-subyard-sudo-approval.rules.inc \
    || die 'init did not split the combined Codex policy'
  guest codex-policy-check >/dev/null \
    || die 'migrated Codex policies failed readiness'
  guest test ! -e /etc/codex/50-subyard-git-approval.rules.inc \
    || die 'sudo-only migration kept the Git approval policy'
  printf 'ok: ordinary yard reprovisioned the combined Codex policy\n'
}

guest_dev() { guest runuser -u dev -- "$@"; }

# An authored host file override of a shipped Codex rule is local configuration. Every
# update and rollback keeps its bytes, and all-local status/apply converge the yard to it.
seed_host_config_override() {
  operator_env install -d -m 0700 "$(dirname "$HOST_RULES_OVERRIDE")"
  operator_env bash -c 'printf "# published-upgrade host override\n" > "$1"; chmod 0600 "$1"' _ \
    "$HOST_RULES_OVERRIDE"
  HOST_RULES_DIGEST="$(operator_env sha256sum "$HOST_RULES_OVERRIDE" | awk '{print $1}')"
}

verify_config_workflow() { # <label>
  local status_rc=0
  operator_yard config status --all-local >"$STATE_ROOT/config-status.log" 2>&1 || status_rc=$?
  # Only materialized agent drift is expected; apply converges it.
  [ "$status_rc" = 0 ] || { [ "$status_rc" = 1 ] \
    && grep -Fq 'materialized agent config drift in yards:' "$STATE_ROOT/config-status.log"; } \
    || die "$1: config status failed for a reason other than agent drift"
  operator_yard config apply --all-local --yes >"$STATE_ROOT/config-apply.log" 2>&1 \
    || die "$1: config apply --all-local failed"
  operator_yard config status --all-local >"$STATE_ROOT/config-status.log" 2>&1 \
    || die "$1: config status reports drift after apply"
  [ "$(operator_env sha256sum "$HOST_RULES_OVERRIDE" | awk '{print $1}')" = "$HOST_RULES_DIGEST" ] \
    || die "$1: changed the host Codex rules override"
  [ "$(guest_dev sha256sum /home/dev/.codex/rules/repo.rules | awk '{print $1}')" = "$HOST_RULES_DIGEST" ] \
    || die "$1: the host Codex rules override is not applied to the yard"
  ok "$1: all-local config kept and applied the host override"
}

# Activation repair needs no release source: with every release input unusable, the
# current release reports and repairs a removed owned artifact without replaying
# migrations, selecting a release or changing the runtime pair.
verify_offline_activation_repair() {
  local report transaction target previous releases
  local -a offline=(env YARD_RELEASE_BASE_URL="file://$STATE_ROOT/forbidden-release"
    YARD_RELEASE_CACHE="$STATE_ROOT/forbidden-cache" YARD_RELEASE_VERSION=invalid/selected/version
    "$OPERATOR_HOME/.local/bin/yard")
  guest_dev rm /home/dev/.codex/rules/repo.rules
  operator_env cat "$V2_LEDGER" > "$STATE_ROOT/offline-ledger.before"
  operator_env cat "$V2_JOURNAL" > "$STATE_ROOT/offline-journal.before"
  transaction="$(operator_env jq -er '.transaction' "$V2_JOURNAL")"
  target="$(operator_env jq -er '.goal.target' "$V2_JOURNAL")"
  previous="$(operator_env readlink "$OPERATOR_HOME/.subyard/runtime/previous")"
  releases="$(operator_env ls -1 "$OPERATOR_HOME/.subyard/runtime/releases")"
  report="$(operator_env "${offline[@]}" migrate --check --json)" || die 'offline migrate --check failed'
  # shellcheck disable=SC2016 # jq binds $current itself.
  jq -e --arg current "$target" '
    .schemaVersion == 1 and .current == $current and .owner == $current and
    .outcome.status == "migration-required" and .next == "yard migrate" and
    all(.domains[]; .pending == []) and
    any(.decisions[]; .scope == "activation" and .resource == "activation.materialized-config")
  ' <<<"$report" >/dev/null || { printf '%s\n' "$report" >&2; die 'offline migrate --check did not identify the removed artifact'; }
  operator_env cat "$V2_JOURNAL" | cmp -s "$STATE_ROOT/offline-journal.before" - \
    || die 'offline migrate --check changed the journal'
  guest_dev test ! -e /home/dev/.codex/rules/repo.rules || die 'offline migrate --check repaired the artifact'
  operator_env "${offline[@]}" migrate --yes >"$STATE_ROOT/offline-migrate.log" 2>&1 \
    || die 'offline activation repair failed'
  operator_env cat "$V2_LEDGER" | cmp -s "$STATE_ROOT/offline-ledger.before" - \
    || die 'offline activation repair changed the migration ledger'
  # shellcheck disable=SC2016 # jq binds its arguments itself.
  operator_env jq -e --arg transaction "$transaction" --arg target "$target" '
    .goal == {target:$target,direction:"activate-target"} and .releases.target == $target and
    .transaction != $transaction and .steps == [] and .releases.from == $target
  ' "$V2_JOURNAL" >/dev/null || die 'offline activation repair replayed migrations or changed the target'
  [ "$(guest_dev sha256sum /home/dev/.codex/rules/repo.rules | awk '{print $1}')" = "$HOST_RULES_DIGEST" ] \
    || die 'offline activation repair did not restore the materialized rules'
  operator_env cat "$V2_JOURNAL" > "$STATE_ROOT/offline-journal.ready"
  operator_env "${offline[@]}" migrate </dev/null >"$STATE_ROOT/offline-migrate.log" 2>&1 \
    || die 'unconfirmed offline migrate failed on a ready release'
  operator_env cat "$V2_JOURNAL" | cmp -s "$STATE_ROOT/offline-journal.ready" - \
    && operator_env cat "$V2_LEDGER" | cmp -s "$STATE_ROOT/offline-ledger.before" - \
    || die 'ready offline migrate rewrote its journal or ledger'
  [ "$(operator_env ls -1 "$OPERATOR_HOME/.subyard/runtime/releases")" = "$releases" ] \
    && [ "$(operator_env readlink "$OPERATOR_HOME/.subyard/runtime/current")" = "releases/$target" ] \
    && [ "$(operator_env readlink "$OPERATOR_HOME/.subyard/runtime/previous")" = "$previous" ] \
    && [ ! -e "$STATE_ROOT/forbidden-cache" ] \
    || die 'offline migrate selected or published a release'
  assert_ready
  ok 'activation repair without any release source restored the removed artifact'
}

# A release through 0.42.1 ignores ENVIRONMENT_PROFILES_REMOVE and selects the default profile again
# after the rollback. The hop lane saves a removal and checks that outcome; its default yard selects
# the default-selected user-dotfiles profile.
PROFILE_REMOVAL_CHECKS="$HOP_LANE"
expect_user_dotfiles_selected() {
  local stage="$1" want="$2" selected actual=no
  [ "$PROFILE_REMOVAL_CHECKS" = 1 ] || return 0
  selected="$(operator_yard -Y default config show ENVIRONMENT_PROFILES | sed -n 's/^effective: //p')" \
    || die "cannot read the profiles after $stage"
  case " $selected " in *' user-dotfiles '*) actual=yes ;; esac
  [ "$actual" = "$want" ] || die "user-dotfiles selected=$actual after $stage, want $want: $selected"
  ok "user-dotfiles selected=$actual after $stage"
}
save_user_dotfiles_removal() {
  [ "$PROFILE_REMOVAL_CHECKS" = 1 ] || return 0
  expect_user_dotfiles_selected 'the candidate update' yes
  operator_yard -Y default profile disable user-dotfiles --yes >"$STATE_ROOT/user-dotfiles-disable.log" 2>&1 \
    || die 'profile disable user-dotfiles failed'
  operator_env grep -Fxq "ENVIRONMENT_PROFILES_REMOVE='user-dotfiles'" "$SETTINGS/yards/default/config.env" \
    && ! operator_env grep -q '^ENVIRONMENT_PROFILES=' "$SETTINGS/yards/default/config.env" \
    || die 'profile disable did not save the removal'
  expect_user_dotfiles_selected 'the disable' no
}

# A registered yard without an instance, created by the published release.
seed_historical_named_yard() {
  operator_env bash -c 'install -d -m 0700 "$1/yards/pu-old" &&
    printf "SSH_PORT=%s\nCODING_TOOL_INTEGRATIONS=\n" "$2" > "$1/yards/pu-old/config.env" &&
    chmod 0600 "$1/yards/pu-old/config.env"' _ "$SETTINGS" "$((24000 + TOKEN % 1000))"
  operator_yard yards >"$STATE_ROOT/yards-published.log" 2>&1 && grep -Fwq pu-old "$STATE_ROOT/yards-published.log" \
    || die 'the published release does not list its named yard'
}

# Leftovers of the OpenLIT profile of 0.19.0-0.29.0 as an old yard has them: the
# dashboard listener on the host; in the guest both compose projects, their
# volumes and images, state directories, units and agent exporters to the removed
# collector. A fake Docker in front of the guest's own answers only the cleanup's
# calls about these seeded objects and passes every other call to the real one.
OPENLIT_PORT="$((25000 + TOKEN % 1000))"
openlit_leftovers() { incus exec "$INSTANCE" --project "$PROJECT" -- python3 - "$1" < "$ROOT/dev/e2e/openlit-leftovers.py"; }
seed_openlit_leftovers() {
  incus config set "$INSTANCE" user.subyard.openlit_dashboard="v1:$OPENLIT_PORT" --project "$PROJECT"
  incus config device add "$INSTANCE" openlit-dashboard proxy bind=host \
    listen="tcp:127.0.0.1:$OPENLIT_PORT" connect=tcp:127.0.0.1:3000 --project "$PROJECT" >/dev/null
  incus file push --mode 0755 "$ROOT/internal/migration/testdata/openlit-fake-docker.py" \
    "$INSTANCE/usr/local/bin/docker" --project "$PROJECT"
  openlit_leftovers seed || die 'cannot seed the OpenLIT guest leftovers'
  ok 'seeded the OpenLIT dashboard listener and guest leftovers'
}

verify_openlit_leftovers_removed() {
  [ -z "$(incus config get "$INSTANCE" user.subyard.openlit_dashboard --project "$PROJECT")" ] \
    || die 'the update kept the OpenLIT dashboard marker'
  incus query "/1.0/instances/$INSTANCE?project=$PROJECT" \
    | jq -e '.devices | has("openlit-dashboard") | not' >/dev/null || die 'the update kept the OpenLIT dashboard listener'
  openlit_leftovers verify || die 'the update kept OpenLIT guest leftovers'
  guest rm -f /usr/local/bin/docker
  ok 'the update removed the OpenLIT leftovers and kept everything else'
}

runtime_ships_openclaw() { operator_env test -d "$OPERATOR_HOME/.subyard/runtime/current/config/profiles/openclaw"; }

# The profile as an operator has it: selected, with a running QA broker container
# that Docker restarts and its data. The container needs no network or registry.
seed_openclaw_profile() {
  local selected
  runtime_ships_openclaw || { OPENCLAW_CHECKS=0; return 0; }
  selected="$(operator_yard -Y default config show ENVIRONMENT_PROFILES | sed -n 's/^effective: //p')" \
    || die 'cannot read the published profile selection'
  operator_yard -Y default config set ENVIRONMENT_PROFILES "${selected:+$selected }openclaw" --scope yard --yes \
    >"$STATE_ROOT/openclaw-select.log" 2>&1 \
    || { cat "$STATE_ROOT/openclaw-select.log" >&2; die 'the published release does not select its openclaw profile'; }
  # shellcheck disable=SC2016 # The guest shell expands it.
  guest sh -ec 'install -d -m 0700 /srv/qa-pool; printf pool > /srv/qa-pool/keep
    tar -chC / usr/bin/sleep lib64/ld-linux-x86-64.so.2 lib/x86_64-linux-gnu/libc.so.6 | docker import - pu-openclaw:1
    docker run -d --name subyard-qa-broker --network none --restart unless-stopped --label subyard.qa-broker=1 pu-openclaw:1 /usr/bin/sleep infinity
    [ "$(docker inspect -f "{{.State.Running}}" subyard-qa-broker)" = true ]' >/dev/null \
    || die 'cannot seed the OpenClaw QA broker'
  ok 'the published release selects openclaw with a running QA broker'
}

verify_openclaw_profile_retired() { # <update log>
  local expected
  for expected in 'the openclaw profile no longer exists in Subyard' 'docker rm subyard-qa-broker' 'rm -r /srv/qa-pool'; do
    grep -Fq "$expected" "$1" || die "the update did not say: $expected"
  done
  # shellcheck disable=SC2016 # The guest shell expands it.
  guest sh -c '[ "$(docker inspect -f "{{.State.Running}}" subyard-qa-broker)" = false ] && [ "$(cat /srv/qa-pool/keep)" = pool ]' \
    || die 'the update did not stop the QA broker, or removed its container or data'
  operator_yard config validate >/dev/null && operator_yard profile list >/dev/null \
    || die 'a selected removed profile breaks profile list or config validate'
  operator_yard -Y default profile disable openclaw --yes >"$STATE_ROOT/openclaw-disable.log" 2>&1 \
    || { cat "$STATE_ROOT/openclaw-disable.log" >&2; die 'profile disable openclaw failed'; }
  guest sh -c 'docker rm subyard-qa-broker && docker rmi pu-openclaw:1 && rm -r /srv/qa-pool' >/dev/null \
    || die 'the OpenClaw leftovers cannot be deleted'
  ok 'the update stopped the QA broker, kept its data and named what to do'
}

yard_id() { operator_env jq -er '.id | select(test("^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$"))' "$SETTINGS/yards/$1/identity.json"; }

# The update leaves a registered yard without an instance to its init for an ID, so the
# candidate refuses to rename it and changes nothing; the running isolated yard below covers the
# rename under an ID.
verify_historical_yard_rename_refused() {
  operator_env test ! -e "$SETTINGS/yards/pu-old/identity.json" \
    || die 'the update recorded an ID for a yard without an instance'
  if operator_yard -Y pu-old rename pu-new --check >"$STATE_ROOT/rename-check.log" 2>&1; then
    die 'rename --check accepted a yard without a stable ID'
  fi
  grep -Fq 'yard pu-old has no stable yard ID yet; run yard -Y pu-old init, then retry' "$STATE_ROOT/rename-check.log" \
    || { cat "$STATE_ROOT/rename-check.log" >&2; die 'the rename refusal did not name init'; }
  verify_historical_yard_on 'candidate'
}

# The published registration stays readable under its own name.
verify_historical_yard_on() { # <label>
  operator_yard yards >"$STATE_ROOT/yards-historical.log" 2>&1 \
    || { cat "$STATE_ROOT/yards-historical.log" >&2; die "$1: yards failed with the historical yard"; }
  local names
  names="$(awk 'NR > 1 {sub(/^.*\//, "", $1); print $1}' "$STATE_ROOT/yards-historical.log")"
  grep -Fxq pu-old <<<"$names" || die "$1: the historical yard is not listed"
  if grep -Fxq pu-new <<<"$names"; then die "$1: the refused rename left a yard"; fi
  operator_env test ! -e "$SETTINGS/yards/pu-new" || die "$1: the refused rename left a registration"
  ok "$1: the historical yard keeps its registration"
}

# Two isolated, linked yards of the published release with an exclusive credential. The candidate
# converges their network policy, ACL labels and credential assignment on IDs and renames one; the
# rollback target, its boot reconciler and the update after it read what the candidate wrote.
ISO_A=pu-a ISO_B=pu-b ISO_RENAMED=pu-c
iso_project() { printf 'subyard-%s\n' "$1"; }
iso_instance() { printf 'yard-%s\n' "$1"; }
iso_guest() { local native="$1"; shift; incus exec "$(iso_instance "$native")" --project "$(iso_project "$native")" -- "$@"; }
iso_status() { operator_yard -Y "$ISO_B" network status --json; }
# The host egress record; every root apply rewrites it.
ISO_EGRESS_RECORD=/run/lock/subyard-network/egress.json
iso_egress_written() { stat -c %.9Y "$ISO_EGRESS_RECORD" 2>/dev/null || printf 'absent\n'; }
iso_reconciler_written() { stat -c %.9Y "$RECONCILER" 2>/dev/null || printf 'absent\n'; }
iso_converged() { iso_status | jq -e '.converged == true and .isolation == true and ((.diagnostic // "") == "")' >/dev/null; }
iso_names() { iso_status | jq -r '[.bindings[].yard.name] | sort | join(" ")'; }
iso_names_renamed() { # the policy binds the renamed yard and its peer, not the old name
  iso_status | jq -e --arg a "$ISO_A" --arg b "$ISO_B" --arg c "$ISO_RENAMED" \
    '[.bindings[].yard.name] | index($c) != null and index($b) != null and index($a) == null' >/dev/null
}
iso_acl_name() { incus query "/1.0/instances/$(iso_instance "$1")?project=$(iso_project "$1")" | jq -r '.expanded_devices.eth0["security.acls"] // ""'; }
iso_acl_label() { # <native>: the label of the ACL the yard's NIC references
  local acl
  acl="$(iso_acl_name "$1")" && [ -n "$acl" ] || return 1
  incus network acl get "$acl" user.subyard.yard --project default
}
iso_policy_keyed() { # <id...>: the stored policy is schema 2 and binds each ID
  incus project get default user.subyard.network_policy \
    | jq -e '.schema == 2 and ([.bindings[].yard.name] as $names | $ARGS.positional | all(. as $id | $names | index($id) != null))' \
      --args "$@" >/dev/null
}
iso_wait_network() {
  for _ in $(seq 1 120); do
    [[ "$(iso_guest "$1" ip -4 address show dev eth0 scope global 2>/dev/null || true)" = *'inet '* ]] && return 0
    sleep 1
  done
  return 1
}
iso_reach() { # <from native> <to name> <to native>: TCP over the link
  local address
  address="$(iso_status | jq -er --arg y "$2" '.bindings[] | select(.yard.name == $y) | .ipv4')" || return 1
  # shellcheck disable=SC2016 # The guest shell expands it.
  iso_guest "$3" sh -c 'if [ -f /tmp/pu-http.pid ]; then kill "$(cat /tmp/pu-http.pid)" 2>/dev/null || true; fi; nohup python3 -m http.server 18080 --bind 0.0.0.0 >/tmp/pu-http.log 2>&1 </dev/null & echo $! >/tmp/pu-http.pid' || return 1
  for _ in $(seq 1 30); do
    if iso_guest "$3" timeout 1 bash -c 'exec 3<>/dev/tcp/127.0.0.1/18080' >/dev/null 2>&1; then
      iso_guest "$1" timeout 4 bash -c "exec 3<>/dev/tcp/$address/18080" >/dev/null 2>&1
      return
    fi
    sleep 1
  done
  return 1
}
iso_assignment() { # the assigned yard of the credential's newest record
  # shellcheck disable=SC2016 # The operator shell expands it.
  operator_env bash -c 'find "$1" "$2" -path "*/records/$3/*.json" -print0 | xargs -0 jq -s -r "sort_by(.assignmentEpoch // 0) | last | .assignedYard"' \
    _ "$SETTINGS" "$OPERATOR_HOME/.local/share" "$ISO_CREDENTIAL"
}
iso_restart() { # <name> <native>
  operator_yard -Y "$1" stop --yes >"$STATE_ROOT/stop-$1.log" 2>&1 && operator_yard -Y "$1" start --yes >"$STATE_ROOT/start-$1.log" 2>&1 \
    && iso_wait_network "$2" || die "restart of yard $1 failed"
}

seed_isolated_yards() {
  local name port=$((25000 + TOKEN % 1000))
  for name in "$ISO_A" "$ISO_B"; do
    port=$((port + 1))
    # shellcheck disable=SC2016 # The operator shell expands it.
    operator_env bash -c 'install -d -m 0700 "$1/yards/$2" &&
      printf "SSH_PORT=%s\nCODING_TOOL_INTEGRATIONS=\nENVIRONMENT_PROFILES=\nFORWARD_SSH_AGENT=0\n" "$3" > "$1/yards/$2/config.env" &&
      chmod 0600 "$1/yards/$2/config.env"' _ "$SETTINGS" "$name" "$port"
    operator_yard -Y "$name" init --yes >"$STATE_ROOT/init-$name.log" 2>&1 || die "init of yard $name failed"
    incus project set "$(iso_project "$name")" user.p0-power-systemd="$MARKER"
    operator_yard -Y "$name" start --yes >"$STATE_ROOT/start-$name.log" 2>&1 && iso_wait_network "$name" \
      || die "start of yard $name failed"
  done
  operator_yard -Y "$ISO_B" network link "$ISO_A" "$ISO_B" --yes >"$STATE_ROOT/link.log" 2>&1 || die 'network link failed'
  operator_yard -Y "$ISO_B" network isolation on --yes >"$STATE_ROOT/isolation.log" 2>&1 || die 'isolation on failed'
  iso_converged || die 'isolation did not converge on the published release'
  printf 'pu-secret' | operator_yard -Y "$ISO_A" keys add pu-cred --kind token --zone exclusive --consumer none --exclusive --yes \
    >"$STATE_ROOT/keys-add.log" 2>&1 || die 'exclusive credential add failed'
  ISO_CREDENTIAL="$(operator_yard -Y "$ISO_A" keys list | awk -F '\t' '$8=="pu-cred" {print $1}')"
  [ -n "$ISO_CREDENTIAL" ] || die 'the exclusive credential is not listed'
  # 0.37.0 began labelling new ACLs by stable yard ID.
  ISO_A_BASELINE_LABEL="$ISO_A"
  if [ "$BASELINE_037_OR_NEWER" = 1 ]; then
    ISO_A_BASELINE_LABEL="$(yard_id "$ISO_A")" || die 'the published yard ID is unreadable'
  fi
  [ "$(iso_acl_label "$ISO_A")" = "$ISO_A_BASELINE_LABEL" ] \
    || die "the published release did not label the ACL with $ISO_A_BASELINE_LABEL"
  ok 'published release isolated two linked yards and assigned an exclusive credential'
}

# On 0.36.x state, a restart relabels the stopped yard's ACL, a policy write keys the policy,
# and keys sync keys the assignment. Both baselines must converge on IDs before the rename.
verify_isolated_yards_on_candidate() {
  local acl actor
  ISO_A_ID="$(yard_id "$ISO_A")" && ISO_B_ID="$(yard_id "$ISO_B")" || die 'the update did not record the isolated yard IDs'
  [ "$(iso_acl_label "$ISO_A")" = "$ISO_A_BASELINE_LABEL" ] || die 'the update relabelled the ACL of a running yard'
  iso_converged || die 'the update left the policy unconverged'
  # The candidate's power installer installs its engine, then applies the host egress rules
  # with it, on every update: the record is rewritten after the engine was replaced.
  if [ "$ISO_EGRESS_AFTER" = absent ] || [ "$ISO_EGRESS_AFTER" = "$ISO_EGRESS_BEFORE" ] \
    || [ "$ISO_RECONCILER_AFTER" = absent ] || [ "$ISO_RECONCILER_AFTER" = "$ISO_RECONCILER_BEFORE" ] \
    || ! python3 -c 'import sys; sys.exit(float(sys.argv[1]) < float(sys.argv[2]))' "$ISO_EGRESS_AFTER" "$ISO_RECONCILER_AFTER"; then
    die "the update did not apply the host egress rules after installing the power reconciler (record $ISO_EGRESS_BEFORE -> $ISO_EGRESS_AFTER, engine $ISO_RECONCILER_BEFORE -> $ISO_RECONCILER_AFTER)"
  fi
  acl="$(iso_acl_name "$ISO_A")"
  iso_restart "$ISO_A" "$ISO_A"
  [ "$(iso_acl_label "$ISO_A")" = "$ISO_A_ID" ] || die 'the restart did not label the ACL with the yard ID'
  [ "$(iso_acl_name "$ISO_A")" = "$acl" ] || die 'the restart dropped or changed the ACL reference'
  iso_converged && iso_reach "$ISO_B" "$ISO_A" "$ISO_A" || die 'the link does not carry traffic after the relabel'
  operator_yard -Y "$ISO_B" network unlink "$ISO_A" "$ISO_B" --yes >"$STATE_ROOT/unlink.log" 2>&1 \
    && operator_yard -Y "$ISO_B" network link "$ISO_A" "$ISO_B" --yes >"$STATE_ROOT/link.log" 2>&1 || die 'the policy write failed'
  iso_policy_keyed "$ISO_A_ID" "$ISO_B_ID" || die 'the policy write did not key the policy by ID'
  [ "$(iso_acl_label "$ISO_B")" = "$ISO_B_ID" ] || die 'the policy write left an ACL labelled by name'
  operator_yard -Y "$ISO_A" keys sync --yes >"$STATE_ROOT/keys-sync.log" 2>&1 || die 'keys sync failed'
  actor="$(operator_env jq -er .actorId "$SETTINGS/keys/identity.json")" || die 'the credential identity is unreadable'
  ISO_ASSIGNMENT="$actor/$ISO_A_ID"
  [ "$(iso_assignment)" = "$ISO_ASSIGNMENT" ] || die 'keys sync did not assign the credential by ID'
  operator_yard -Y "$ISO_A" rename "$ISO_RENAMED" --yes >"$STATE_ROOT/rename-isolated.log" 2>&1 \
    || die 'rename of the running isolated yard failed'
  [ "$(yard_id "$ISO_RENAMED")" = "$ISO_A_ID" ] || die 'the rename changed the yard ID'
  [ "$(iso_acl_label "$ISO_A")" = "$ISO_A_ID" ] || die 'the rename changed the ACL label'
  iso_names_renamed || die "the policy does not name the renamed yard: $(iso_names)"
  iso_converged && iso_reach "$ISO_B" "$ISO_RENAMED" "$ISO_A" || die 'the renamed yard lost its link'
  assert_ready
  ok 'the candidate keyed the isolated yards and the credential by ID and renamed a running yard'
}

# What the candidate wrote reads the same: the policy converges, names the renamed yard, carries
# the link and keeps the ID labels and the assignment; the renamed yard lists its credential.
verify_isolated_yards_on() { # <label>
  iso_converged || die "$1: the ID-keyed policy is not converged"
  iso_names_renamed || die "$1: the policy names $(iso_names)"
  [ "$(iso_acl_label "$ISO_A")" = "$ISO_A_ID" ] && [ "$(iso_acl_label "$ISO_B")" = "$ISO_B_ID" ] \
    || die "$1: an ACL lost its ID label"
  iso_reach "$ISO_B" "$ISO_RENAMED" "$ISO_A" || die "$1: the link does not carry traffic"
  [ "$(iso_assignment)" = "$ISO_ASSIGNMENT" ] || die "$1: the credential assignment changed"
  [[ "$(operator_yard -Y "$ISO_RENAMED" keys list)" = *pu-cred* ]] || die "$1: the renamed yard does not list its credential"
  ok "$1: the ID-keyed policy, ACL labels and credential assignment read the same"
}

# The rollback target's boot reconciler starts the yards whose policy and ACLs the candidate keyed
# by ID, as after a host restart.
verify_isolated_boot_reconcile() {
  local native running
  for native in "$ISO_A" "$ISO_B"; do
    incus stop --force "$(iso_instance "$native")" --project "$(iso_project "$native")"
  done
  sudo -n systemctl start subyard-power-reconcile.service || die 'the boot reconciler failed'
  for native in "$ISO_A" "$ISO_B"; do
    running=0
    for _ in $(seq 1 120); do
      if [ "$(incus list "$(iso_instance "$native")" --project "$(iso_project "$native")" --format csv -c s)" = RUNNING ]; then
        running=1
        break
      fi
      sleep 1
    done
    [ "$running" = 1 ] && iso_wait_network "$native" || die "the boot reconciler did not start yard $native"
  done
  verify_isolated_yards_on 'boot reconcile after rollback'
}

# A stopped yard of the published release that selects test-vms-client. The candidate grants pool
# access by selection, so its update plan names this yard's access waiting for its next init and
# the running isolated yards, which select nothing but carry the published route mount, losing it.
POOL_YARD=pu-s
seed_stopped_pool_yard() {
  # shellcheck disable=SC2016 # The operator shell expands it.
  operator_env bash -c 'install -d -m 0700 "$1/yards/$2" &&
    printf "SSH_PORT=%s\nCODING_TOOL_INTEGRATIONS=\nENVIRONMENT_PROFILES=test-vms-client\nFORWARD_SSH_AGENT=0\n" "$3" > "$1/yards/$2/config.env" &&
    chmod 0600 "$1/yards/$2/config.env"' _ "$SETTINGS" "$POOL_YARD" "$((25500 + TOKEN % 400))"
  operator_yard -Y "$POOL_YARD" init --yes >"$STATE_ROOT/init-$POOL_YARD.log" 2>&1 \
    || { cat "$STATE_ROOT/init-$POOL_YARD.log" >&2; die "init of yard $POOL_YARD failed"; }
  incus project set "$(iso_project "$POOL_YARD")" user.p0-power-systemd="$MARKER"
  operator_yard -Y "$POOL_YARD" stop --yes >"$STATE_ROOT/stop-$POOL_YARD.log" 2>&1 \
    || { cat "$STATE_ROOT/stop-$POOL_YARD.log" >&2; die "stop of yard $POOL_YARD failed"; }
}

# The candidate's confirmation, declined on a terminal, names both before anything changes.
verify_update_plan_names_pool_access() {
  local log="$STATE_ROOT/candidate-decline.log" command rc=0
  printf -v command '%q ' "$OPERATOR_HOME/.local/bin/yard" update
  printf 'n\n' | operator_env env YARD_RELEASE_BASE_URL="file://$RELEASE_ROOT" YARD_RELEASE_VERSION="$CANDIDATE_VERSION" \
    script -q -e -c "$command" /dev/null >"$log" 2>&1 || rc=$?
  [ "$rc" != 0 ] && grep -Fq 'operation declined' "$log" || { cat "$log" >&2; die 'the candidate update was not declined'; }
  grep -E "yards? ([a-z0-9-]+, )*$POOL_YARD(,|:).*the yard is stopped; its test-VM pool access waits for its next init" "$log" >/dev/null \
    || { cat "$log" >&2; die "the update plan does not name the stopped yard $POOL_YARD that selects test-vms-client"; }
  grep -E "yards? ([a-z0-9-]+, )*$ISO_A(,|:).*loses test-VM pool access; select test-vms-client to keep it" "$log" >/dev/null \
    || { cat "$log" >&2; die "the update plan does not name yard $ISO_A losing test-VM pool access"; }
  [ "$(operator_yard --version)" = "yard $OLD_VERSION" ] || die 'the declined update changed the active release'
  ok 'the update plan named the stopped selecting yard and the running yard that loses pool access'
}

# Plain teardown deletes one yard; --full would remove the whole installation.
retire_isolated_yards() {
  local name
  operator_yard -Y "$ISO_B" network isolation off --yes >"$STATE_ROOT/isolation-off.log" 2>&1 \
    || { cat "$STATE_ROOT/isolation-off.log" >&2; die 'isolation off failed'; }
  local -a yards=("$ISO_RENAMED" "$ISO_B")
  if [ "$POOL_UPGRADE_CHECKS" = 1 ]; then yards+=("$POOL_YARD"); fi
  for name in "${yards[@]}"; do
    operator_yard -Y "$name" teardown --yes >"$STATE_ROOT/teardown-$name.log" 2>&1 \
      || { cat "$STATE_ROOT/teardown-$name.log" >&2; die "teardown of isolated yard $name failed"; }
  done
}

# Cleanup after a failure on the disposable VM: the isolated yards go through their own teardown,
# any marked project left behind is deleted, and the host network policy and managed ACLs go.
published_extra_cleanup() {
  local name native acl failed=0
  operator_yard -Y "$ISO_B" network isolation off --yes >/dev/null 2>&1 || true
  for name in "$ISO_RENAMED" "$ISO_A" "$ISO_B" "$POOL_YARD"; do
    if operator_env test -d "$SETTINGS/yards/$name"; then
      operator_yard -Y "$name" teardown --yes >/dev/null 2>&1 || true
    fi
  done
  for native in "$ISO_A" "$ISO_B" "$POOL_YARD"; do
    (
      PROJECT="$(iso_project "$native")" INSTANCE="$(iso_instance "$native")"
      delete_owned_project
    ) || failed=1
  done
  incus profile device unset default eth0 security.acls --project "$PROJECT" >/dev/null 2>&1 || true
  incus project unset default user.subyard.network_policy >/dev/null 2>&1 || true
  while IFS= read -r acl; do
    [[ "$acl" = subyard-yard-* ]] || continue
    incus network acl delete "$acl" --project default >/dev/null 2>&1 || failed=1
  done < <(incus network acl list --project default --format json 2>/dev/null | jq -r '.[].name' 2>/dev/null || true)
  return "$failed"
}

# A fresh 0.37.0 or newer ledger has a post-quantum-only age.txt. Older baselines
# have a classic age.txt and stay pending until the candidate creates age-pq.txt.
# New and rotated values decrypt across the round trip, including on 0.36.0.
PQ_IDENTITY="$SETTINGS/keys/identity/age-pq.txt"
if [ "$BASELINE_037_OR_NEWER" = 1 ]; then PQ_IDENTITY="$SETTINGS/keys/identity/age.txt"; fi
pq_head_recipients() { # the age recipients of the credential's heads
  # shellcheck disable=SC2016 # The operator shell expands it.
  operator_env bash -c 'jq -rs "[.[] as \$r | select(([.[].parents // []] | flatten | index(\$r.revisionId)) == null) | \$r.sops.age[].recipient] | .[]" "$1/keys/shared/records/$2"/*.json' \
    _ "$SETTINGS" "$PQ_CREDENTIAL"
}
expect_pq_head() { # <label>
  local recipients
  recipients="$(pq_head_recipients)" && [ -n "$recipients" ] || die "$1: the post-quantum credential has no readable head"
  ! grep -vq '^age1pq1' <<<"$recipients" || die "$1: the credential head is not post-quantum: $recipients"
}
# A baseline that ships the openclaw profile writes the file of its staging-env consumer. A release
# without the profile keeps the value encrypted, so the installed SOPS decrypts the head there.
expect_pq_value() { # <label> <value>
  local file value
  operator_yard keys materialize pu-pq --yes >"$STATE_ROOT/pq-materialize.log" 2>&1 \
    || { cat "$STATE_ROOT/pq-materialize.log" >&2; die "$1: the post-quantum value does not materialize"; }
  if [ "$PQ_CONSUMER" = staging-env ] && runtime_ships_openclaw; then
    file="$(operator_env find "$SETTINGS" -path '*/staging/pu-pq.env' -print -quit)"
    [ -n "$file" ] && value="$(operator_env cat "$file")" || die "$1: the post-quantum value has no consumer file"
  else
    # shellcheck disable=SC2016 # The operator shell expands it.
    value="$(operator_env env SOPS_AGE_KEY_FILE="$PQ_IDENTITY" bash -c 'set -o pipefail
      head="$(jq -rs "[.[] as \$r | select(([.[].parents // []] | flatten | index(\$r.revisionId)) == null) | \$r.revisionId] | .[]" "$1/keys/shared/records/$2"/*.json)"
      "$3" decrypt --input-type json --output-type json "$1/keys/shared/records/$2/$head.json" | jq -er .payload | base64 -d' \
      _ "$SETTINGS" "$PQ_CREDENTIAL" "$OPERATOR_HOME/.subyard/tools/bin/sops")" || die "$1: SOPS does not decrypt the post-quantum value"
  fi
  [ "$value" = "$2" ] || die "$1: the post-quantum value differs"
}
PQ_CONSUMER=none
seed_pq_credential() {
  runtime_ships_openclaw || return 0
  PQ_CONSUMER=staging-env
  printf 'TOKEN=pu-pq-0' | operator_yard keys add pu-pq --consumer staging-env --zone pu-pq --yes >"$STATE_ROOT/pq-seed.log" 2>&1 \
    || { cat "$STATE_ROOT/pq-seed.log" >&2; die 'the published release cannot store a credential'; }
}
find_pq_credential() {
  PQ_CREDENTIAL="$(operator_yard keys list | awk -F '\t' '$8=="pu-pq" {print $1}')"
  [ -n "$PQ_CREDENTIAL" ] || die 'the post-quantum credential is not listed'
}
verify_pq_credentials_on_candidate() {
  local expected_status=pending
  if [ "$BASELINE_037_OR_NEWER" = 1 ]; then
    [ "$(operator_env sha256sum "$PQ_IDENTITY")" = "$PUBLISHED_PQ_DIGEST" ] \
      || die 'the update changed the published post-quantum identity'
    expected_status=yes
  else
    ! operator_env test -e "$PQ_IDENTITY" || die 'the update itself created the post-quantum identity'
  fi
  if ! operator_yard keys status >"$STATE_ROOT/pq-status.log" 2>&1 \
    || ! grep -Eq "^keys .* pq=$expected_status\$" "$STATE_ROOT/pq-status.log"; then
    cat "$STATE_ROOT/pq-status.log" >&2
    die "keys status does not show pq=$expected_status after update"
  fi
  local write=(add pu-pq --consumer none --zone pu-pq)
  if [ "$PQ_CONSUMER" != none ]; then find_pq_credential; write=(rotate "$PQ_CREDENTIAL"); fi
  printf 'TOKEN=pu-pq-1' | operator_yard keys "${write[@]}" --yes >"$STATE_ROOT/pq-add.log" 2>&1 \
    || { cat "$STATE_ROOT/pq-add.log" >&2; die 'writing a post-quantum value failed'; }
  operator_env test -f "$PQ_IDENTITY" || die 'the candidate write left no post-quantum identity'
  operator_yard keys status >"$STATE_ROOT/pq-status.log" 2>&1 && grep -Eq '^keys .* pq=yes$' "$STATE_ROOT/pq-status.log" \
    || { cat "$STATE_ROOT/pq-status.log" >&2; die 'keys status does not show this host as post-quantum'; }
  find_pq_credential
  expect_pq_head 'candidate write'
  expect_pq_value 'candidate write' TOKEN=pu-pq-1
  printf 'TOKEN=pu-pq-2' | operator_yard keys rotate "$PQ_CREDENTIAL" --yes >"$STATE_ROOT/pq-rotate.log" 2>&1 \
    || { cat "$STATE_ROOT/pq-rotate.log" >&2; die 'rotating the post-quantum value failed'; }
  expect_pq_head 'candidate rotate'
  expect_pq_value 'candidate rotate' TOKEN=pu-pq-2
  ok 'the candidate writes and decrypts new and rotated post-quantum values'
}

default_power() { # prints the actual and the desired power of the default yard
  printf '%s %s\n' "$(incus list "$INSTANCE" --project "$PROJECT" --format csv -c s)" \
    "$(incus config get "$INSTANCE" user.subyard.desired_power --project "$PROJECT")"
}
journal_field() { operator_env jq -er "$1" "$V2_JOURNAL"; }

# Kill the update once its journal says the candidate is active and still reconciling, stop the
# yard, and let the active release finish that same journal: the yard stays stopped and untouched.
# The started yard still has the published release's integrations; the next update repairs it.
update_interrupted_with_stopped_yard() {
  local transaction target started=$SECONDS observer="$STATE_ROOT/verify-release-upgrades.py" log
  install -m 0644 "$ROOT/dev/verify-release-upgrades.py" "$observer"
  log="$STATE_ROOT/interrupted-update.log"
  operator_env env YARD_RELEASE_BASE_URL="file://$RELEASE_ROOT" YARD_RELEASE_VERSION="$CANDIDATE_VERSION" \
    python3 - "$observer" "$OPERATOR_HOME/.local/bin/yard" "$V2_JOURNAL" >"$log" 2>&1 <<'PY' \
    || { cat "$log" >&2; report_failed_transition; die 'the update was not interrupted while reconciling'; }
import json, os, pathlib, runpy, signal, sys, tempfile
observer, launcher, journal = sys.argv[1:]
journal = pathlib.Path(journal)
# The completed journal of the release that starts the update is not the interrupted one.
predecessor = json.loads(journal.read_text())["transaction"]
with tempfile.TemporaryDirectory() as directory:
    marker = pathlib.Path(directory) / "interrupted"
    try:
        result = runpy.run_path(observer)["run_process"](
            [launcher, "update", "--yes"], os.environ.copy(), timeout=1200,
            interrupt_checkpoint=(journal, "reconciling", marker, predecessor))
    finally:
        for output in pathlib.Path(directory).glob("interrupted.std*"):
            print(output.read_text())
if result.returncode != -signal.SIGKILL:
    raise SystemExit(f"the update ended by itself: {result.returncode}")
PY
  transaction="$(journal_field .transaction)" target="$(journal_field .goal.target)"
  [ "$(journal_field .checkpoint)" = reconciling ] && [ "releases/$target" = "$CANDIDATE_RELEASE_TARGET" ] \
    && [ "$(operator_env readlink "$OPERATOR_HOME/.subyard/runtime/current")" = "$CANDIDATE_RELEASE_TARGET" ] \
    || { cat "$log" >&2; die 'the interrupted update did not activate the candidate'; }
  log="$STATE_ROOT/interrupted-stop.log"
  operator_yard stop --yes >"$log" 2>&1 \
    || { cat "$log" >&2; die 'the yard did not stop during the unfinished update'; }
  [ "$(default_power)" = 'STOPPED stopped' ] || { cat "$log" >&2; die "the stopped yard has power $(default_power)"; }
  # As an operator runs it: no version, so only the unfinished update can be selected.
  log="$STATE_ROOT/resumed-update.log"
  operator_yard update --yes >"$log" 2>&1 \
    || { cat "$log" >&2; report_failed_transition; die 'the unfinished update did not finish with the yard stopped'; }
  [ "$(journal_field .checkpoint)" = complete ] && [ "$(journal_field .transaction)" = "$transaction" ] \
    && [ "$(operator_yard --version)" = "yard $CANDIDATE_VERSION" ] \
    || { cat "$log" >&2; die 'the update did not finish its own journal'; }
  [ "$(default_power)" = 'STOPPED stopped' ] && [ "$(instance_uuid)" = "$UUID_BEFORE" ] \
    || { cat "$log" >&2; die "the finished update changed the stopped yard: $(default_power)"; }
  ok "the active release finished the interrupted update with the yard stopped ($((SECONDS - started))s with the update)"

  started=$SECONDS log="$STATE_ROOT/interrupted-start.log"
  operator_yard start --yes >"$log" 2>&1 \
    || { cat "$log" >&2; die 'the yard stopped during the update did not start'; }
  log="$STATE_ROOT/interrupted-check.log"
  operator_env "$OPERATOR_HOME/.local/bin/yard" migrate --check --json >"$log" 2>"$STATE_ROOT/interrupted-check.stderr" || true
  jq -e '(.outcome // .inspection.outcome).status | . and . != "ready"' "$log" >/dev/null \
    || { cat "$log" "$STATE_ROOT/interrupted-check.stderr" >&2; die 'the started yard has nothing for the next update to repair'; }
  log="$STATE_ROOT/repair-update.log"
  operator_env env YARD_RELEASE_BASE_URL="file://$RELEASE_ROOT" YARD_RELEASE_VERSION="$CANDIDATE_VERSION" \
    "$OPERATOR_HOME/.local/bin/yard" update --yes >"$log" 2>&1 \
    || { cat "$log" >&2; report_failed_transition; die 'the update did not repair the yard stopped during the earlier one'; }
  [ "$(default_power)" = 'RUNNING running' ] || { cat "$log" >&2; die "the repaired yard has power $(default_power)"; }
  ok "the next update repaired the yard stopped during the earlier one ($((SECONDS - started))s)"
}

# Names each declared boundary (any component but the agents notices) that refuses a rollback.
rollback_refusals() { # <version>
  # shellcheck disable=SC2016 # jq binds $version itself.
  operator_env jq -er --arg version "$1" '
    def semver: split(".") | map(tonumber);
    [.boundaries[]? | select(.component != "agents" and (.throughVersion | semver) >= ($version | semver))
      | "\(.component) through \(.throughVersion)"] | join("\n")' \
    "$OPERATOR_HOME/.subyard/runtime/$CANDIDATE_RELEASE_TARGET/config/release-rollback.json" </dev/null
}
# The oldest published baseline that can roll back differs most from the candidate.
oldest_rollback_baseline() {
  local version role refusals
  while IFS=$'\t' read -r version _ _ role; do
    case "$role" in anchor|hop|direct) ;; *) continue ;; esac
    refusals="$(rollback_refusals "$version")" || return 1
    [ -n "$refusals" ] || { printf '%s\n' "$version"; return 0; }
  done < <(sort -V "$ROOT/dev/e2e/published-upgrade-baselines.tsv")
  return 1
}

# Cleanup removes the journal, so a failed update reports its stopping point first.
report_failed_transition() {
  operator_env jq -c '{checkpoint, goal, steps: [.steps[] | {id, checkpoint}]}' "$V2_JOURNAL" >&2 || true
  operator_env "$OPERATOR_HOME/.local/bin/yard" update --check >&2 || true
}

for command in curl incus jq script sha256sum sudo systemctl timeout; do
  command -v "$command" >/dev/null 2>&1 || die "$command is required"
done
sudo -n true || die 'passwordless sudo is required on the disposable VM'
incus info >/dev/null || die 'initialized Incus is required'
image_reference="$(p0_container_image_reference "$CACHED_IMAGE")" || exit $?

prepare_fixture
configure_published_agents
# Published init creates its own project. Resolve the cached image through its public remote
# so both the old and new runtime can use it within the private project image namespace.
operator_env sed -i -E "s/^(BASE_IMAGE|BASE_IMAGE_FALLBACK)=.*/\1=$image_reference/" \
  "$OPERATOR_HOME/.config/subyard/config.env"
install -d "$RELEASE_ROOT"
cp -a "$ROOT/.subyard-acceptance/release/." "$RELEASE_ROOT/"
chmod -R a+rX "$RELEASE_ROOT"

info "installing exact published v$OLD_VERSION"
curl -fsSL --proto '=https' --tlsv1.2 --retry 3 --retry-all-errors --retry-delay 2 --connect-timeout 20 --max-time 300 \
  "https://github.com/Subyard/Subyard/releases/download/v$OLD_VERSION/subyard-install.sh" -o "$INSTALLER"
[ "$(sha256sum "$INSTALLER" | awk '{print $1}')" = "$OLD_INSTALLER_SHA256" ] \
  || die 'published installer checksum changed'
chmod 0755 "$INSTALLER"
operator_env env YARD_RELEASE_VERSION="$OLD_VERSION" "$INSTALLER" --version "$OLD_VERSION" --yes
[ "$(operator_env sha256sum \
  "$OPERATOR_HOME/.subyard/releases/$OLD_VERSION/subyard-$OLD_VERSION-linux-amd64.tar.gz" \
  | awk '{print $1}')" = "$OLD_BUNDLE_SHA256" ] || die 'published runtime archive checksum changed'

printf '%s\n' "$MARKER" > "$PROJECT_MUTATION_ARMED"
published_baseline_init "$STATE_ROOT/baseline-init.log"
incus project set "$PROJECT" user.p0-power-systemd="$MARKER"
operator_yard start --yes
[ "$(operator_yard --version)" = "yard $OLD_VERSION" ] || die 'published runtime is not active'
UUID_BEFORE="$(instance_uuid)"
guest sh -c 'printf "%s\n" "$1" > "$2"' _ "$MARKER" "$GUEST_MARKER"
[ "$(guest cat "$GUEST_MARKER")" = "$MARKER" ] || die 'guest marker was not written'
OLD_RELEASE_TARGET="$(operator_env readlink "$OPERATOR_HOME/.subyard/runtime/current")"
write_fixture_value "$OLD_RELEASE_TARGET_STATE" "$OLD_RELEASE_TARGET"
assert_published_agent_configs
ok 'published runtime created a running yard'
if [ "$CODEX_LANE" = 1 ]; then
  seed_host_config_override
  verify_config_workflow 'published release'
fi
prepare_retained_git_settings
if [ "$ISOLATED_YARD_CHECKS" = 1 ]; then
  seed_historical_named_yard
  seed_isolated_yards
elif [ "$PUBLISHED_MODE" = direct ]; then
  assert_never_isolated 'published release'
fi
[ "$POOL_UPGRADE_CHECKS" = 0 ] || seed_stopped_pool_yard

if [ "$PUBLISHED_MODE" != direct ]; then
  assert_source_refusal
  ok 'update and --check refused without changing protected state'
  exit 0
fi

[ "$POOL_UPGRADE_CHECKS" = 0 ] || verify_update_plan_names_pool_access
[ "$OPENCLAW_CHECKS" = 0 ] || seed_openclaw_profile
[ "$OPENLIT_CHECKS" = 0 ] || seed_openlit_leftovers
seed_pq_credential
if [ "$BASELINE_037_OR_NEWER" = 1 ]; then
  PUBLISHED_PQ_DIGEST="$(operator_env sha256sum "$PQ_IDENTITY")" \
    || die 'the post-quantum identity of the published ledger is unreadable'
fi
info "updating to the frozen candidate $CANDIDATE_VERSION"
# The published launcher starts the update, as it does for an operator. The host egress
# record and the power reconciler engine are observed right around it.
ISO_EGRESS_BEFORE="$(iso_egress_written)" ISO_RECONCILER_BEFORE="$(iso_reconciler_written)"
operator_env env YARD_RELEASE_BASE_URL="file://$RELEASE_ROOT" YARD_RELEASE_VERSION="$CANDIDATE_VERSION" \
  "$OPERATOR_HOME/.local/bin/yard" update --yes 2>&1 | tee "$STATE_ROOT/candidate-update.log" \
  || {
    report_failed_transition
    die 'candidate update failed'
  }
ISO_EGRESS_AFTER="$(iso_egress_written)" ISO_RECONCILER_AFTER="$(iso_reconciler_written)"
CANDIDATE_RELEASE_TARGET="$(operator_env readlink "$OPERATOR_HOME/.subyard/runtime/current")"
write_fixture_value "$CANDIDATE_RELEASE_TARGET_STATE" "$CANDIDATE_RELEASE_TARGET"
assert_ready
[ "$OPENLIT_CHECKS" = 0 ] || verify_openlit_leftovers_removed
[ "$OPENCLAW_CHECKS" = 0 ] || verify_openclaw_profile_retired "$STATE_ROOT/candidate-update.log"
# Check the first candidate credential write before reprovisioning can create an identity.
verify_pq_credentials_on_candidate
migrate_retained_git_settings
case " $PUBLISHED_AGENTS " in *" claude "*)
  [ "$(guest bash -lc 'echo "$CLAUDE_CODE_DISABLE_INLINE_SHELL_RM_PROMPT:$CLAUDE_CODE_DISABLE_SUBSTITUTION_RM_PROMPT"')" = 1:1 ] \
    || die 'updated Claude login-shell environment is missing'
  guest grep -Fq 'Subyard Claude permission policy' /etc/claude-code/CLAUDE.md \
    || die 'candidate activation did not install the managed Claude instructions'
  operator_yard shell -- env > "$STATE_ROOT/shell-environment"
  grep -Fxq 'CLAUDE_CODE_DISABLE_INLINE_SHELL_RM_PROMPT=1' "$STATE_ROOT/shell-environment"
  grep -Fxq 'CLAUDE_CODE_DISABLE_SUBSTITUTION_RM_PROMPT=1' "$STATE_ROOT/shell-environment"
  ;;
esac
[ "$CODEX_LANE" = 0 ] || verify_config_workflow 'candidate update'
save_user_dotfiles_removal
ok 'update reached Ready with the same instance and guest data'
[ "$ISOLATED_YARD_CHECKS" = 1 ] || assert_never_isolated 'candidate update'
[ "$POOL_UPGRADE_CHECKS" = 0 ] || operator_env test ! -e "$SETTINGS/yards/$POOL_YARD/test-vms-grant.json" \
  || die "the update granted the stopped yard $POOL_YARD before its init"
[ "$ISOLATED_YARD_CHECKS" = 0 ] || {
  verify_historical_yard_rename_refused
  verify_isolated_yards_on_candidate
}

# The published release stays the candidate's rollback target unless the candidate
# declares a refusing rollback boundary (any component but the agents notices) through its
# version: those boundaries refuse older releases without changing the links.
runtime="$OPERATOR_HOME/.subyard/runtime"
refusing_boundaries="$(rollback_refusals "$OLD_VERSION")" \
  || die 'cannot read the candidate rollback boundaries'
[ -z "$ROLLBACK_SCENARIO" ] || [ -z "$refusing_boundaries" ] || die 'the rollback scenario needs a rollback target'
if [ -n "$refusing_boundaries" ]; then
  info "expecting the candidate rollback boundaries to refuse rollback to v$OLD_VERSION: ${refusing_boundaries//$'\n'/, }"
  status=0
  operator_yard update --rollback --yes > "$STATE_ROOT/published-rollback.log" 2>&1 || status=$?
  named=1
  while IFS= read -r boundary; do
    grep -Fq "declared rollback boundary for $boundary" "$STATE_ROOT/published-rollback.log" || named=0
  done <<<"$refusing_boundaries"
  [ "$status" != 0 ] && { [ "$named" = 1 ] || grep -Fq 'rollback is blocked by a declared release boundary' "$STATE_ROOT/published-rollback.log"; } \
    && grep -Fq 'code=rollback-incompatible' "$STATE_ROOT/published-rollback.log" \
    && [ "$(operator_env readlink "$runtime/current")" = "$CANDIDATE_RELEASE_TARGET" ] \
    && [ "$(operator_env readlink "$runtime/previous")" = "$OLD_RELEASE_TARGET" ] \
    || { cat "$STATE_ROOT/published-rollback.log" >&2; die "rollback boundaries did not refuse rollback to v$OLD_VERSION (exit=$status)"; }
  cat "$STATE_ROOT/published-rollback.log"
  assert_ready
  ok "rollback boundaries refused rollback to v$OLD_VERSION without changing the runtime links"
else
  if [ -n "$ROLLBACK_SCENARIO" ]; then
    info "running rollback scenario $ROLLBACK_SCENARIO"
    # shellcheck disable=SC1090
    . "$ROOT/$ROLLBACK_SCENARIO"
  fi
  history_before="$(operator_env sha256sum "$V2_STATE_ROOT/history-checkpoint.json" | awk '{print $1}')"
  info "rolling back to the published v$OLD_VERSION"
  operator_yard update --rollback --yes > "$STATE_ROOT/published-rollback.log" 2>&1 \
    || { cat "$STATE_ROOT/published-rollback.log" >&2; die 'rollback to the published release failed'; }
  [ "$(operator_env readlink "$runtime/current")" = "$OLD_RELEASE_TARGET" ] \
    && [ "$(operator_env readlink "$runtime/previous")" = "$CANDIDATE_RELEASE_TARGET" ] \
    && [ "$(operator_yard --version)" = "yard $OLD_VERSION" ] \
    || die 'rollback did not activate the published release'
  [ "$(operator_env sha256sum "$V2_STATE_ROOT/history-checkpoint.json" | awk '{print $1}')" = "$history_before" ] \
    || die 'rollback changed the migration checkpoint'
  operator_yard migrate --check --json >"$STATE_ROOT/rollback-migrate-check.log" 2>&1 \
    && jq -e '(.outcome // .inspection.outcome).status == "ready"' "$STATE_ROOT/rollback-migrate-check.log" >/dev/null \
    || die 'published release does not report Ready after rollback'
  ok 'rollback to the published release kept migration history'
  expect_user_dotfiles_selected 'the rollback' yes
  expect_pq_value 'rollback' TOKEN=pu-pq-2
  ok "v$OLD_VERSION reads the post-quantum value the candidate wrote"
  [ "$ISOLATED_YARD_CHECKS" = 0 ] || {
    verify_historical_yard_on 'rollback'
    verify_isolated_yards_on 'rollback'
    verify_isolated_boot_reconcile
  }
  [ "$CODEX_LANE" = 0 ] || verify_config_workflow 'rollback'
  interrupted_baseline="$(oldest_rollback_baseline)" || die 'no published baseline can roll back'
  if [ "$OLD_VERSION" = "$interrupted_baseline" ] && [ -z "$ROLLBACK_SCENARIO" ]; then
    update_interrupted_with_stopped_yard
  else
    operator_env env YARD_RELEASE_BASE_URL="file://$RELEASE_ROOT" YARD_RELEASE_VERSION="$CANDIDATE_VERSION" \
      "$OPERATOR_HOME/.local/bin/yard" update --yes \
      || { report_failed_transition; die 'update after rollback failed'; }
  fi
  [ "$(operator_env readlink "$runtime/current")" = "$CANDIDATE_RELEASE_TARGET" ] \
    || die 'update after rollback did not reactivate the candidate'
  assert_ready
  expect_user_dotfiles_selected 'the update after rollback' no
  [ "$CODEX_LANE" = 0 ] || verify_config_workflow 'update after rollback'
  expect_pq_value 'update after rollback' TOKEN=pu-pq-2
  printf 'TOKEN=pu-pq-3' | operator_yard keys rotate "$PQ_CREDENTIAL" --yes >"$STATE_ROOT/pq-rotate.log" 2>&1 \
    || { cat "$STATE_ROOT/pq-rotate.log" >&2; die 'rotating after the update after rollback failed'; }
  expect_pq_head 'update after rollback'
  expect_pq_value 'update after rollback' TOKEN=pu-pq-3
  ok 'the update after rollback keeps reading and writing post-quantum values'
  [ "$ISOLATED_YARD_CHECKS" = 0 ] || {
    verify_historical_yard_on 'update after rollback'
    verify_isolated_yards_on 'update after rollback'
    retire_isolated_yards
  }
  ok 'update after rollback reached Ready again'
fi
if [ "$HOP_LANE" = 1 ] && [ "$CODEX_LANE" = 1 ]; then
  verify_combined_codex_policy_migration
  assert_ready
  verify_offline_activation_repair
fi
