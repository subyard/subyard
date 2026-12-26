#!/usr/bin/env bash
# Sourced by the focused Orca bootstrap mode on a disposable lease VM.
# Run: SUBYARD_E2E_ORCA_BOOTSTRAP=1 SUBYARD_E2E_ORCA_CODEX_PERMISSIONS=1 \
#   dev/agent-e2e.sh --slot N --purpose codex-permissions -- bash config/profiles/orca/tests/e2e/orca-bootstrap.sh
# Variables such as pairing are owned by the sourcing bootstrap fixture.
# shellcheck disable=SC2154
set -euo pipefail

[ "${SUBYARD_E2E_VM:-}" = 1 ] && [ "${CODEX_PERMISSIONS:-}" = 1 ] \
  && [ -f "${STATE:-}/.marker" ] \
  && [ "$(<"$STATE/.marker")" = subyard-orca-bootstrap-e2e-v1 ] \
  || { printf 'codex-yard-e2e: use the marked focused Orca bootstrap fixture\n' >&2; exit 2; }

helper="$ROOT/config/profiles/orca/tests/e2e/codex-permissions.py"
guest_helper=/tmp/subyard-codex-permissions.py
workspace_one=/srv/workspaces/codex-policy-one/src
workspace_two=/srv/workspaces/codex-policy-two/src

[ -f "$helper" ] || die 'Codex permissions helper is unavailable'

if guest_root test -f /var/lib/subyard/bwrap-apparmor-ownership; then
  stage 'repairing live Bubblewrap policy and boot registration drift'
  profiles=/sys/kernel/security/apparmor/profiles
  boot_link=/etc/systemd/system/multi-user.target.wants/subyard-bwrap-apparmor.service
  guest_root unlink "$boot_link"
  yard init --yes >/dev/null || die 'yard init did not repair Bubblewrap boot registration'
  guest_root test -L "$boot_link" || die 'yard init omitted Bubblewrap boot registration'

  guest_root sh -c 'printf %s bwrap > /sys/kernel/security/apparmor/.remove'
  if guest_root grep -Fxq 'bwrap (enforce)' "$profiles"; then die 'Bubblewrap attachment stayed loaded'; fi
  guest_root grep -Fxq 'unpriv_bwrap (enforce)' "$profiles" || die 'Bubblewrap payload policy was also removed'
  yard init --yes >/dev/null || die 'yard init did not repair the partial Bubblewrap policy'
  guest_root grep -Fxq 'bwrap (enforce)' "$profiles" || die 'yard init omitted the Bubblewrap attachment'
  guest_root runuser -u dev -- /usr/bin/bwrap --unshare-user --unshare-net \
    --ro-bind /usr /usr --ro-bind /lib /lib --ro-bind-try /lib64 /lib64 --chdir / -- /usr/bin/true \
    || die 'repaired Bubblewrap policy failed the namespace probe'
fi

# The narrow lane rechecks approvals without repeating independently owned delivery/drift checks.
if [ "${CODEX_APPROVALS_ONLY:-0}" = 0 ]; then
stage 'checking installed Claude policy delivery and repeat reconciliation'
claude_policy=/etc/claude-code/managed-settings.d/50-subyard-git-approval.json
claude_sudo_policy=/etc/claude-code/managed-settings.d/51-subyard-sudo-approval.json
guest_root claude-policy-check >/dev/null || die 'installed Claude managed policy is unavailable'
guest_root sh -c 'printf "{\"permissions\":{\"deny\":[\"Bash(foreign-private-fixture *)\"]}}\\n" > /etc/claude-code/managed-settings.d/10-foreign-fixture.json'
claude_foreign_before="$(guest_root sha256sum /etc/claude-code/managed-settings.d/10-foreign-fixture.json)"
yard init --yes >/dev/null || die 'Claude policy repeat init failed'
guest_root python3 - "$claude_policy" <<'PY'
import json
from pathlib import Path
import sys
path = Path(sys.argv[1])
value = json.loads(path.read_text())
value['allowManagedPermissionRulesOnly'] = True
path.write_text(json.dumps(value))
PY
if guest_root claude-policy-check >/dev/null 2>&1; then die 'Claude policy top-level drift was accepted'; fi
yard init --yes >/dev/null || die 'Claude policy top-level drift repair failed'
guest_root chmod 0666 "$claude_policy"
if guest_root claude-policy-check >/dev/null 2>&1; then die 'Claude policy mode drift was accepted'; fi
yard init --yes >/dev/null || die 'Claude policy drift repair failed'
guest_root claude-policy-check >/dev/null || die 'Claude policy drift remained'
[ "$claude_foreign_before" = "$(guest_root sha256sum /etc/claude-code/managed-settings.d/10-foreign-fixture.json)" ] \
  || die 'Claude policy reconciliation replaced a foreign managed drop-in'
guest_root cp "$claude_policy" /tmp/subyard-claude-policy.saved
guest_root sh -c 'printf "{}\\n" > /etc/claude-code/managed-settings.d/50-subyard-git-approval.json'
if yard init --yes >/dev/null 2>&1; then die 'Claude policy init overwrote a foreign policy'; fi
guest_root mv /tmp/subyard-claude-policy.saved "$claude_policy"
yard init --yes >/dev/null || die 'Claude policy restore did not reconcile'

stage 'running native Claude approval with installed root-managed policy'
guest_root install -d -m 0755 /tmp/subyard-claude-policy/config/agents
claude_source="$ROOT/config/agents/claude"
find "$claude_source" -print0 | while IFS= read -r -d '' path; do
  target="/tmp/subyard-claude-policy/config/agents/claude${path#"$claude_source"}"
  read -r mode uid gid < <(stat -c '%a %u %g' -- "$path")
  if [ -d "$path" ]; then
    guest_root install -d -m "$mode" -o "$uid" -g "$gid" -- "$target" </dev/null
  else
    e2e_install_guest_file "$PROJECT" "$INSTANCE" "$path" "$target" --mode "$mode" --uid "$uid" --gid "$gid"
  fi
done
guest_root runuser -u dev -- env HOME=/home/dev SUBYARD_E2E_VM=1 \
  bash /tmp/subyard-claude-policy/config/agents/claude/tests/e2e/acceptance.sh --installed-policy \
  || die 'native Claude installed policy acceptance failed'

stage 'removing the sudo grant before restoring the default DEV_SUDO=prompt'
yard config set DEV_SUDO no --scope yard --yes >/dev/null || die 'DEV_SUDO=no was refused'
yard init --yes >/dev/null || die 'yard init did not apply DEV_SUDO=no'
if guest_root runuser -u dev -- sudo -n true 2>/dev/null; then die 'DEV_SUDO=no kept the passwordless grant'; fi

stage 'running native Claude sudo approval with the default DEV_SUDO=prompt'
# Unset DEV_SUDO is prompt. From no, init publishes the new grant only after the agent
# approval policies.
yard config unset DEV_SUDO --scope yard --yes >/dev/null || die 'DEV_SUDO unset was refused'
grep -Fxq 'effective: prompt' <<<"$(yard config show DEV_SUDO)" || die 'unset DEV_SUDO is not prompt'
yard init --yes >/dev/null || die 'yard init did not apply the default DEV_SUDO=prompt'
sudo_status="$(yard status 2>&1 || true)"
grep -Fq 'sudo     prompt' <<<"$sudo_status" \
  || { printf '%s\n' "$sudo_status" >&2; die 'yard status does not name the sudo prompt mode'; }
sudo_ready="$(guest_root claude-policy-check)" || die 'Claude readiness failed with DEV_SUDO=prompt'
grep -Fq 'DEV_SUDO=prompt' <<<"$sudo_ready" || die 'Claude readiness omits the sudo prompt'
guest_root runuser -u dev -- sudo -n true || die 'DEV_SUDO=prompt removed the passwordless grant'
guest_root runuser -u dev -- env HOME=/home/dev SUBYARD_E2E_VM=1 PARITY_SUDO=1 \
  bash /tmp/subyard-claude-policy/config/agents/claude/tests/e2e/acceptance.sh --installed-policy \
  || die 'native Claude sudo approval acceptance failed'
stage 'running native Codex sudo approval with installed DEV_SUDO=prompt'
# A directory outside registered projects keeps the Codex fixture out of Orca's assessment.
sudo_fixture=/home/dev/codex-sudo-fixture
guest_root runuser -u dev -- mkdir -p "$sudo_fixture/one" "$sudo_fixture/two" \
  "$sudo_fixture/probe-one" "$sudo_fixture/probe-two"
e2e_install_guest_file "$PROJECT" "$INSTANCE" "$helper" "$guest_helper" --mode 0644
codex_sudo() {
  guest_root runuser -u dev -- env \
    HOME=/home/dev CODEX_HOME=/home/dev/.codex \
    PATH=/home/dev/.local/bin:/home/dev/.npm-global/bin:/usr/local/bin:/usr/bin:/bin \
    python3 -B "$guest_helper" "$@"
}
# Record native Codex behavior on the forms the hook refuses, with the hook stubbed to pass.
codex_hook=/etc/codex/subyard-git-approval-hook
guest_root cp -p -- "$codex_hook" /root/codex-hook.saved
guest_root sh -c 'printf "#!/bin/sh\nexit 0\n" > "$1"' _ "$codex_hook"
probe_rc=0
codex_sudo --sudo-probe "$sudo_fixture/probe-one" "$sudo_fixture/probe-two" || probe_rc=$?
guest_root cp -p -- /root/codex-hook.saved "$codex_hook"
guest_root rm -f -- /root/codex-hook.saved
guest_root /usr/local/bin/codex-policy-check >/dev/null || die 'the restored Codex hook failed its check'
[ "$probe_rc" = 0 ] || die 'native Codex sudo probe failed'
codex_sudo --sudo "$sudo_fixture/one" "$sudo_fixture/two" || die 'native Codex sudo approval failed'
guest_root rm -rf -- "$sudo_fixture"
guest_root rm -f -- "$guest_helper"
stage 'ending what killed Claude and Codex leave in a real yard shell'
owner_helper=/tmp/subyard-agent-processes-yard.py
e2e_install_guest_file "$PROJECT" "$INSTANCE" "$ROOT/config/skills/tests/e2e/agent-processes-yard.py" "$owner_helper" --mode 0644
yard shell -- python3 -B "$owner_helper" claude codex || die 'a killed agent left processes in a yard shell'
guest_root rm -f -- "$owner_helper"
# The remaining checks run without sudo prompts.
yard config set DEV_SUDO yes --scope yard --yes >/dev/null || die 'DEV_SUDO=yes was refused'
yard init --yes >/dev/null || die 'yard init did not apply DEV_SUDO=yes'
guest_root test ! -e "$claude_sudo_policy" || die 'DEV_SUDO=yes kept the Claude sudo policy'
if guest_root grep -Fq '{ token = "sudo" }' /etc/codex/requirements.toml; then die 'DEV_SUDO=yes kept the Codex sudo rules'; fi
guest_root runuser -u dev -- sudo -n true || die 'DEV_SUDO=yes removed the passwordless grant'

fi

stage 'creating two registered workspaces for Codex policy coverage'
for name in codex-policy-one codex-policy-two; do
  mkdir -p "$STATE/$name"
  printf 'Codex permissions fixture\n' > "$STATE/$name/fixture.txt"
  yard sync "$STATE/$name" --name "$name" --yes >/dev/null
done
yard orca sync --yes >/dev/null

e2e_install_guest_file "$PROJECT" "$INSTANCE" "$helper" "$guest_helper" --mode 0644
if [ "${CODEX_APPROVALS_ONLY:-0}" = 0 ]; then
stage 'repairing a legacy Codex chat launch environment through yard init'
codex_orca_pid="$(guest_root systemctl show -p MainPID --value subyard-orca.service)"
guest_root python3 - <<'PY'
from pathlib import Path

Path('/usr/local/libexec/subyard/orca-codex/codex').unlink()
profile = Path('/etc/profile.d/subyard-orca-codex.sh')
profile.write_text('''if [ "${SUBYARD_ORCA_CODEX_CONFIG:-}" = 1 ]; then
  codex() { /usr/bin/python3 -B /usr/local/libexec/subyard/orca-registration/codex_launch.py "$@"; }
fi
''')
PY
yard init --yes >"$STATE/codex-launch-repair.out" 2>"$STATE/codex-launch-repair.err" \
  || die 'yard init did not repair the legacy Codex launch environment'
guest_root test -x /usr/local/libexec/subyard/orca-codex/codex \
  || die 'yard init omitted the Codex chat launcher'
guest_root grep -Fq 'export PATH=/usr/local/libexec/subyard/orca-codex:' /etc/profile.d/subyard-orca-codex.sh \
  || die 'yard init retained the legacy Codex login integration'
[ "$(guest_root systemctl show -p MainPID --value subyard-orca.service)" = "$codex_orca_pid" ] \
  || die 'Codex launcher repair restarted Orca'

fi

stage 'running stock Orca native Codex chat start and resume'
chat_helper="$ROOT/config/profiles/orca/tests/e2e/codex-chat.py"
e2e_install_guest_file "$PROJECT" "$INSTANCE" "$chat_helper" /tmp/subyard-codex-chat.py --mode 0644
install_person_client
guest_root runuser -u dev -- env HOME=/home/dev \
  python3 -B /tmp/subyard-codex-chat.py "$guest_helper" "$workspace_two" \
  || die 'stock Orca native Codex chat permissions failed'

stage 'running Codex permission and Orca terminal coverage as the developer'
for surface in appserver terminal managed-relay; do
  helper_args=()
  [ "$surface" != terminal ] || helper_args+=(--terminal)
  [ "$surface" != managed-relay ] || helper_args+=(--managed-relay --codex /usr/local/libexec/subyard/orca-codex/codex)
  guest_root runuser -u dev -- env \
    HOME=/home/dev CODEX_HOME=/home/dev/.codex \
    PATH=/home/dev/.local/bin:/home/dev/.npm-global/bin:/usr/local/bin:/usr/bin:/bin \
    python3 -B "$guest_helper" "${helper_args[@]}" "$workspace_one" "$workspace_two" \
    || die 'Codex permissions helper failed'
done

codex_terminal=''
codex_client() {
  HOME="$STATE/codex-permissions-client/home" \
    XDG_CONFIG_HOME="$STATE/codex-permissions-client/config" \
    XDG_DATA_HOME="$STATE/codex-permissions-client/data" \
    XDG_STATE_HOME="$STATE/codex-permissions-client/state" \
    LIBGL_ALWAYS_SOFTWARE=1 ORCA_PAIRING_CODE="$pairing" \
    timeout 30 /usr/bin/orca-ide "$@"
}
codex_terminal_close() {
  [ -z "$codex_terminal" ] || codex_client terminal close --terminal "$codex_terminal" --tab --json \
    >/dev/null 2>&1 || true
  codex_terminal=''
}
codex_terminal_fail() {
  # This terminal contains only the isolated helper's synthetic fixture output.
  jq -r '.result.terminal.tail[-20:][]?' "$STATE/codex-permissions-terminal-read.json" >&2 2>/dev/null || true
  guest_root tail -n 25 "$workspace_one/codex-orca.log" >&2 2>/dev/null || true
  codex_terminal_close
  die 'paired Orca Codex permissions terminal failed'
}

stage 'running Codex permissions through an actual paired Orca terminal'
codex_client repo list --json >"$STATE/codex-permissions-repos.json" \
  2>"$STATE/codex-permissions-repos.err" || die 'paired Orca could not list Codex workspaces'
codex_repo_id="$(jq -er --arg path "$workspace_one" \
  '.result.repos | map(select(.path == $path)) | select(length == 1) | .[0].id' \
  "$STATE/codex-permissions-repos.json")" || die 'paired Orca did not register the first Codex workspace'
codex_worktree="$(jq -er --arg id "$codex_repo_id" \
  '.result.repos[] | select(.id == $id) | .path' "$STATE/codex-permissions-repos.json")" \
  || die 'paired Orca returned an invalid Codex worktree'
[ "$codex_worktree" = "$workspace_one" ] || die 'paired Orca selected an unexpected Codex worktree'
# Keep the terminal alive after the helper exits so the paired CLI can read its output.
codex_client terminal create --worktree "id:$codex_repo_id::$codex_worktree" \
  --title subyard-codex-permissions-e2e \
  --command "exec bash -c 'python3 -B $guest_helper --orca $workspace_one $workspace_two 2>&1 | tee $workspace_one/codex-orca.log; read -r -t 360'" --json \
  >"$STATE/codex-permissions-terminal-create.json" \
  2>"$STATE/codex-permissions-terminal-create.err" || die 'paired Orca could not create the Codex permissions terminal'
codex_terminal="$(jq -er 'select(.ok == true) | .result.terminal.handle |
  select(type == "string" and length > 0)' "$STATE/codex-permissions-terminal-create.json")" \
  || die 'paired Orca returned no Codex permissions terminal handle'

deadline=$((SECONDS + 300))
completed=0
while ((SECONDS < deadline)); do
  codex_client terminal read --terminal "$codex_terminal" --json \
    >"$STATE/codex-permissions-terminal-read.json" \
    2>"$STATE/codex-permissions-terminal-read.err" || codex_terminal_fail
  jq -e '.ok == true' "$STATE/codex-permissions-terminal-read.json" >/dev/null \
    || codex_terminal_fail
  if jq -e '(.result.terminal.tail | any(contains("Error:")))' \
    "$STATE/codex-permissions-terminal-read.json" >/dev/null; then
    codex_terminal_fail
  fi
  if jq -e '(.result.terminal.tail | any(contains("ok: codex-permissions complete")))' \
    "$STATE/codex-permissions-terminal-read.json" >/dev/null; then
    completed=1
    break
  fi
  sleep 1
done
[ "$completed" = 1 ] || codex_terminal_fail
codex_terminal_close
guest_root rm -f -- "$guest_helper"

if [ "${CODEX_APPROVALS_ONLY:-0}" = 1 ]; then
  printf 'ok: focused stock Codex chat approval/reconnect, native relay and paired terminal coverage\n'
else
stage 'checking native requirements drift denial and authorized release repair'
home_config_before="$(guest_root sha256sum /home/dev/.codex/config.toml | cut -d' ' -f1)" \
  || die 'Codex user configuration is unavailable before requirements repair'
guest_root /usr/local/bin/codex-policy-check >/dev/null \
  || die 'native Codex requirements did not pass their managed check'
guest_root sh -c 'printf "\n# e2e requirements drift\n" >> /etc/codex/requirements.toml'
if guest_root /usr/local/bin/codex-policy-check >/dev/null 2>&1; then
  die 'native Codex requirements drift passed its managed check'
fi
focused_release_ready requirements-drift || die 'native requirements release repair failed'
guest_root /usr/local/bin/codex-policy-check >/dev/null \
  || die 'authorized release repair did not restore native Codex requirements'
yard init --yes >/dev/null
guest_root /usr/local/bin/codex-policy-check >/dev/null \
  || die 'native Codex requirements did not remain ready after public yard init'
[ "$(guest_root sha256sum /home/dev/.codex/config.toml | cut -d' ' -f1)" = "$home_config_before" ] \
  || die 'native requirements repair changed the Codex user configuration'

printf 'ok: native Codex drift denied and repaired through release migration, init verified policy, user config preserved, and two workspaces passed direct and Orca coverage\n'
fi
