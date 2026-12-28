#!/usr/bin/env bash
# Sourced by the focused Orca bootstrap mode on a disposable lease VM.
# Run: bash config/profiles/orca/tests/e2e/acceptance.sh --slot N --lane managed-agents
# Variables such as pairing are owned by the sourcing bootstrap fixture.
# shellcheck disable=SC2154
set -Eeuo pipefail
# Errexit would otherwise end this lane without naming the failed command.
trap 'printf "managed-agents: command failed at line %s\n" "$LINENO" >&2' ERR

[ "${SUBYARD_E2E_VM:-}" = 1 ] && [ "${MANAGED_AGENTS:-}" = 1 ] \
  && [ -f "${STATE:-}/.marker" ] \
  && [ "$(<"$STATE/.marker")" = subyard-orca-bootstrap-e2e-v1 ] \
  || { printf 'managed-agents-e2e: use the marked focused Orca bootstrap fixture\n' >&2; exit 2; }

helper=/tmp/subyard-managed-agents.py
codex_provider=/tmp/subyard-managed-codex-provider.py
lane_output=/tmp/subyard-orca-lane-output.bash
workspace=/srv/workspaces/managed-agents/src
claude_policy=/etc/claude-code/managed-settings.d/50-subyard-git-approval.json
claude_sudo_policy=/etc/claude-code/managed-settings.d/51-subyard-sudo-approval.json
claude_update_lock=/etc/claude-code/managed-settings.d/48-subyard-update-lock.json
legacy_lock_json='{"$comment":"Subyard Claude permission policy","env":{"DISABLE_UPDATES":"1"}}'
e2e_install_guest_file "$PROJECT" "$INSTANCE" "$ROOT/config/profiles/orca/tests/e2e/managed-agents.py" \
  "$helper" --mode 0644
e2e_install_guest_file "$PROJECT" "$INSTANCE" "$ROOT/config/profiles/orca/tests/e2e/codex-permissions.py" \
  "$codex_provider" --mode 0644
e2e_install_guest_file "$PROJECT" "$INSTANCE" "$ROOT/config/profiles/orca/tests/e2e/orca-lane-output.bash" \
  "$lane_output" --mode 0644
install_person_client
as_dev() { guest_root runuser -u dev -- env HOME=/home/dev PATH=/home/dev/.local/bin:/usr/local/bin:/usr/bin:/bin "$@"; }
login_dev() { guest_root runuser -l dev -c "$1"; }

orca_pid="$(guest_root systemctl show -p MainPID --value subyard-orca.service)"
# Earlier Orca units gave Orca's agents this data home; the server now uses the developer's homes.
orca_xdg=/srv/agents/orca/data
if guest_root sh -c "tr '\\0' '\\n' < /proc/$orca_pid/environ" | grep -E '^XDG_(DATA|STATE)_HOME=' >/dev/null; then
  die "Orca server replaces the developer's data or state home"
fi
# The adoption fixture installed the developer's Claude with Orca's data home, so the developer's
# command leads into Orca's copy. Discovery passes ran since then and kept that copy.
if [ "$CLAUDE_ADOPTION" = 1 ]; then
  case "$(guest_root readlink -e /home/dev/.local/bin/claude)" in
    "$orca_xdg/claude/versions/"*) ;;
    *) die "Orca's copy that the developer's command leads into was not kept" ;;
  esac
fi

# Claude and Codex are the developer's own self-updating commands in ~/.local/bin.
assert_developer_agents() { # phase
  local agent target
  for agent in claude codex; do
    guest_root test ! -e "/usr/local/bin/$agent" || die "$1: a root-owned $agent command remains"
    guest_root test ! -L "/usr/local/bin/$agent" || die "$1: a dangling root-owned $agent link remains"
    [ "$(login_dev "command -v $agent")" = "/home/dev/.local/bin/$agent" ] \
      || die "$1: a login shell runs another $agent"
    target="$(guest_root readlink -f "/home/dev/.local/bin/$agent")" || die "$1: $agent is not installed"
    [ "$(guest_root stat -c %U "$target")" = dev ] || die "$1: $agent is not the developer's"
  done
  guest_root test ! -e "$claude_update_lock" || die "$1: the Claude update lock remains"
  if guest_root python3 -c 'import sys, tomllib; sys.exit("check_for_update_on_startup" not in tomllib.load(open(sys.argv[1], "rb")))' \
    /etc/codex/requirements.toml; then
    die "$1: the Codex update check is still locked"
  fi
  guest_root claude-policy-check >/dev/null || die "$1: Claude readiness failed"
  guest_root codex-policy-check >/dev/null || die "$1: Codex readiness failed"
  codex_runtime="$(guest_root readlink -f /home/dev/.local/bin/codex)"
  # The Orca chat launcher and a login shell must settle on the developer's process image.
  as_dev python3 -B "$helper" exe-of --expect "$codex_runtime" /usr/local/libexec/subyard/orca-codex/codex app-server \
    || die "$1: Orca Codex launcher reached another runtime"
  login_dev "python3 -B $helper exe-of --expect $codex_runtime bash -lc 'exec codex app-server'" \
    || die "$1: a login shell reached another Codex runtime"
}
assert_root_agents_gone() { # phase
  guest_root test ! -e /opt/subyard/claude || die "$1: root-owned Claude files remain"
  guest_root test ! -e /opt/subyard/codex || die "$1: root-owned Codex releases remain"
}

stage 'checking the fresh yard installs the developer agents without update locks'
assert_developer_agents fresh
assert_root_agents_gone fresh
stage 'checking release readiness with the installed prompt packages and the new default'
inventory=/var/lib/subyard/integrations/inventory.json
package_records() {
  guest_root cat "$inventory" | jq -ce '
    [.entries[] | select(.kind == "package" and (.id == "claude" or .id == "codex"))]
    | sort_by(.id) | select(map(.id) == ["claude", "codex"])'
}
prompt_packages="$(package_records)" || die 'prompt package records were not installed'
guest_root cat "$inventory" | jq -e '.applied_settings | type == "object" and (has("CODING_TOOL_GIT_APPROVAL") | not)' >/dev/null \
  || die 'prompt inventory does not use the historical encoding'
sed -i '/^CODING_TOOL_GIT_APPROVAL=prompt$/d' "$SUBYARD_CONFIG_HOME/config.env"
yard migrate --check --json >"$STATE/git-approval-upgrade-readiness.json" \
  || die 'installed prompt packages blocked release readiness'
jq -e '.outcome.status == "ready" and .outcome.reachedGoal == true' "$STATE/git-approval-upgrade-readiness.json" >/dev/null \
  || die 'release readiness did not report ready before ordinary init'
[ "$(package_records)" = "$prompt_packages" ] || die 'readiness changed the installed packages'
yard init --yes || die 'ordinary init did not apply the new default'
guest_root test ! -e "$claude_policy" \
  || die 'ordinary init kept Claude Git prompts'
guest_root jq -e '.permissions.ask | index("Bash(sudo:*)")' "$claude_sudo_policy" >/dev/null \
  || die 'the default DEV_SUDO=prompt did not install the Claude sudo ask rules'
guest_root test ! -e /etc/codex/50-subyard-git-approval.rules.inc \
  || die 'ordinary init kept Codex Git prompts'
guest_root cat "$inventory" | jq -e '.applied_settings.CODING_TOOL_GIT_APPROVAL == "off"' >/dev/null \
  || die 'ordinary init did not record the new mode'
off_packages="$(package_records)"
jq -en --argjson prompt "$prompt_packages" --argjson off "$off_packages" \
  'all(range(2); $prompt[.].digest != $off[.].digest)' >/dev/null \
  || die 'ordinary init did not update both package records'
printf 'CODING_TOOL_GIT_APPROVAL=prompt\n' >> "$SUBYARD_CONFIG_HOME/config.env"
yard init --yes || die 'ordinary init did not restore prompt mode'
[ "$(package_records)" = "$prompt_packages" ] || die 'prompt package identities did not return'
printf 'ok: release ready with installed prompt packages; ordinary init applied off and restored prompt\n'

daemon_home=/home/dev/.codex/app-server-daemon
daemon_package=/home/dev/.codex/packages/app-server-daemon
daemon_control=/home/dev/.codex/app-server-control
codex_routing_fail() {
  # Redact inside the guest before writing the bounded tail to the lane diagnostics.
  # shellcheck disable=SC2016
  as_dev timeout 10 bash -c '
    . "$1"
    if [ -s "$2" ]; then
      show_output "$2"
    else
      printf "codex-routing: daemon stderr log unavailable at %s\n" "$2" >&2
    fi
  ' bash "$lane_output" "$daemon_home/daemon.stderr.log" || true
  die "$1"
}
stage 'routing plain and --no-daemon Codex clients from a login shell on a fresh yard'
as_dev python3 -B "$helper" codex-routing --provider "$codex_provider" --package absent \
  || codex_routing_fail 'Codex client routing on a fresh yard changed'
guest_root test ! -e "$daemon_home/daemon.pid" || codex_routing_fail 'the routing check left a daemon running'

guest_root rm -rf "$daemon_package" "$daemon_home" "$daemon_control"

stage 'launching agents under the Orca server environment'
# Orca's Claude command runs the developer's Claude with the developer's data home.
as_dev python3 -B "$helper" launch --cli /usr/local/libexec/subyard/orca-claude/claude --xdg "$orca_xdg" \
  || die 'Claude launch through the Orca Claude launcher failed'
status=0
as_dev env XDG_DATA_HOME="$orca_xdg" timeout 15 /home/dev/.local/bin/codex exec --skip-git-repo-check \
  -c 'model_provider="fixture"' \
  -c 'model_providers.fixture={name="Fixture",base_url="http://127.0.0.1:9/v1",wire_api="responses",requires_openai_auth=false,request_max_retries=0,stream_max_retries=0}' \
  fixture >/dev/null 2>&1 </dev/null || status=$?
[ "$status" != 0 ] || die 'Codex fixture unexpectedly reached a model'
assert_developer_agents after-launch

# Recreate the layout releases up to 0.37.0 installed: root-owned agents behind /usr/local/bin with
# their updates locked, and no developer command. The locks fail both readiness checks.
seed_root_agents() {
  local claude_runtime codex_version
  claude_runtime="$(guest_root readlink -f /home/dev/.local/bin/claude)"
  codex_version="$(as_dev /home/dev/.local/bin/codex --version)"
  codex_version="${codex_version#codex-cli }"
  guest_root env CLAUDE_RUNTIME="$claude_runtime" CODEX_RUNTIME="$codex_runtime" \
    CODEX_VERSION="$codex_version" sh -euc '
    install -d -m 0755 /opt/subyard/claude "/opt/subyard/codex/releases/$CODEX_VERSION"
    install -m 0755 "$CLAUDE_RUNTIME" /opt/subyard/claude/claude
    cp -R "${CODEX_RUNTIME%/bin/codex}/." "/opt/subyard/codex/releases/$CODEX_VERSION"
    chown -R root:root /opt/subyard/codex
    chmod -R go-w /opt/subyard/codex
    ln -sfn "releases/$CODEX_VERSION/bin/codex" /opt/subyard/codex/codex
    ln -sfn /opt/subyard/claude/claude /usr/local/bin/claude
    ln -sfn /opt/subyard/codex/codex /usr/local/bin/codex
    printf "%s\n" "$2" > "$1"
    chmod 0644 "$1"
    sed -i "1a check_for_update_on_startup = false" /etc/codex/requirements.toml
    rm -f /home/dev/.local/bin/claude /home/dev/.local/bin/codex
  ' sh "$claude_update_lock" "$legacy_lock_json"
  legacy_codex_exe="/opt/subyard/codex/releases/$codex_version/bin/codex"
}
seed_root_agents
guest_root python3 -c 'import sys, tomllib; sys.exit("check_for_update_on_startup" not in tomllib.load(open(sys.argv[1], "rb")))' \
  /etc/codex/requirements.toml || die 'the seeded Codex lock is not a top-level requirement'
[ "$(login_dev 'command -v claude')" = /usr/local/bin/claude ] || die 'the root-owned Claude is not the command'
if guest_root claude-policy-check >/dev/null 2>&1; then die 'locked Claude passed readiness'; fi
if guest_root codex-policy-check >/dev/null 2>&1; then die 'locked Codex passed readiness'; fi
report_status() { # phase
  local output="$STATE/managed-status-$1.out" status=0
  yard status >"$output" 2>&1 || status=$?
  printf 'managed-agents-status: %s: yard status exit %s\n' "$1" "$status"
  sed 's/^/managed-agents-status: /' "$output"
}
report_status root-agents

hold_codex() { # command expected-executable
  local pid_file=/tmp/subyard-held-codex.pid deadline=$((SECONDS + 30))
  guest_root rm -f "$pid_file"
  guest_root sh -c "setsid runuser -u dev -- env HOME=/home/dev PATH=/usr/local/bin:/usr/bin:/bin python3 -B $helper hold --pid-file $pid_file $1 app-server >/dev/null 2>&1 </dev/null &"
  until guest_root test -s "$pid_file"; do
    ((SECONDS < deadline)) || die 'held Codex session did not start'
    sleep 1
  done
  held_codex_pid="$(guest_root cat "$pid_file")"
  deadline=$((SECONDS + 15))
  until [ "$(guest_root readlink "/proc/$held_codex_pid/exe")" = "$2" ]; do
    ((SECONDS < deadline)) || die "held Codex session is not running $2"
    sleep 1
  done
}

stage 'holding sessions on the root-owned agents across release activation'
guest_root sh -c "setsid runuser -u dev -- env HOME=/home/dev PATH=/usr/local/bin:/usr/bin:/bin python3 -B $helper launch --cli /usr/local/bin/claude --xdg $orca_xdg --seconds 8 --pid-file /tmp/subyard-held-claude.pid >/dev/null 2>&1 </dev/null &"
deadline=$((SECONDS + 30))
until guest_root test -s /tmp/subyard-held-claude.pid; do
  ((SECONDS < deadline)) || die 'held root-owned Claude session did not start'
  sleep 1
done
held_pid="$(guest_root cat /tmp/subyard-held-claude.pid)"
hold_codex /usr/local/bin/codex "$legacy_codex_exe"

focused_release_ready root-agent-drift || die 'release activation did not move the agents to the developer'
assert_developer_agents release-activation
[ "$(guest_root readlink "/proc/$held_pid/exe")" = /opt/subyard/claude/claude ] \
  || die 'running root-owned Claude session did not survive activation'
[ "$(guest_root readlink "/proc/$held_codex_pid/exe")" = "$legacy_codex_exe" ] \
  || die 'running root-owned Codex session did not survive activation'
guest_root test -f /opt/subyard/claude/claude || die 'activation removed a running Claude binary'
guest_root test -f "$legacy_codex_exe" || die 'activation removed a running Codex release'
[ "$(guest_root systemctl show -p MainPID --value subyard-orca.service)" = "$orca_pid" ] \
  || die 'activation restarted Orca'
printf 'ok: held root-owned sessions survived activation: claude %s, codex %s\n' "$held_pid" "$held_codex_pid"
guest_root kill "$held_pid" "$held_codex_pid" 2>/dev/null || true

stage 'removing unused root-owned agents through yard init'
deadline=$((SECONDS + 30))
while guest_root test -e "/proc/$held_pid" || guest_root test -e "/proc/$held_codex_pid"; do
  ((SECONDS < deadline)) || die 'held root-owned sessions did not exit'
  sleep 1
done
# Retirement waits for every Codex, including the developer's daemon that a plain app-server
# client started above and that outlives it.
guest_root sh -c 'pgrep -a -x codex || true; pkill -x codex || true'
deadline=$((SECONDS + 30))
while guest_root pgrep -x codex >/dev/null; do
  ((SECONDS < deadline)) || die 'Codex processes did not exit'
  sleep 1
done
guest_root rm -rf "$daemon_package" "$daemon_home" "$daemon_control"
# The next provisioning, here forced by a reappearing lock, removes what no process runs.
guest_root sed -i '1a check_for_update_on_startup = false' /etc/codex/requirements.toml
guest_root sh -c 'printf "%s\n" "$2" > "$1"; chmod 0644 "$1"' sh "$claude_update_lock" "$legacy_lock_json"
yard init --yes >"$STATE/managed-agents-init.out" 2>"$STATE/managed-agents-init.err" \
  || die 'yard init did not reconcile the agents'
assert_developer_agents yard-init
assert_root_agents_gone yard-init
if grep -Eiq 'warn.*(claude|codex)|(claude|codex).*warn' \
  "$STATE/managed-agents-init.out" "$STATE/managed-agents-init.err"; then
  die 'expected agent drift was reported as a warning'
fi

stage 'keeping a running Codex daemon through yard init'
# The updater stays off here only so that a selection cannot move the daemon during these assertions.
as_dev sh -c "install -d -m 0700 $daemon_home; printf '%s\n' '{\"updater\":{\"autoUpdateEnabled\":false}}' > $daemon_home/settings.json"
as_dev sh -c 'cd && timeout 150 /home/dev/.local/bin/codex app-server daemon bootstrap >/tmp/subyard-codex-bootstrap.out 2>&1 </dev/null' \
  || die 'upstream Codex daemon bootstrap failed'
daemon_pid="$(as_dev jq -er .pid "$daemon_home/daemon.pid")"
daemon_exe="$(guest_root readlink "/proc/$daemon_pid/exe")"
case "$daemon_exe" in "$daemon_package"/releases/*) ;; *) die 'Codex daemon runs another binary' ;; esac
yard init --yes >/dev/null 2>&1 || die 'yard init failed with a running Codex daemon'
assert_developer_agents codex-daemon
[ "$(guest_root readlink "/proc/$daemon_pid/exe")" = "$daemon_exe" ] || die 'yard init stopped the running Codex daemon'
stage 'routing Codex clients through a kept daemon package'
as_dev python3 -B "$helper" codex-routing --provider "$codex_provider" --package present \
  || codex_routing_fail 'Codex client routing through a kept daemon package changed'
guest_root test ! -e "$daemon_home/daemon.pid" || codex_routing_fail 'the routing check left a daemon running'
guest_root rm -f /tmp/subyard-codex-bootstrap.out

stage 'installing sudo approval prompts before Claude sessions start'
# An explicit prompt matches the default the yard already applied.
printf 'DEV_SUDO=prompt\n' >> "$SUBYARD_CONFIG_HOME/config.env"
yard init --yes >/dev/null || die 'yard init did not apply DEV_SUDO=prompt'
guest_root jq -e '.permissions.ask | index("Bash(sudo:*)")' "$claude_sudo_policy" >/dev/null \
  || die 'DEV_SUDO=prompt did not install the Claude sudo ask rules'
guest_root runuser -u dev -- sudo -n true || die 'DEV_SUDO=prompt removed the passwordless grant'
stage 'preparing a registered Git workspace for Claude prompts'
mkdir -p "$STATE/managed-agents"
printf 'Managed agents fixture\n' > "$STATE/managed-agents/fixture.txt"
yard sync "$STATE/managed-agents" --name managed-agents --yes >/dev/null
guest_root runuser -u dev -- bash -euc '
  cd "$1"
  git init -q
  git config user.name Fixture
  git config user.email fixture@example.invalid
  git commit -q --allow-empty -m seed
  git remote add fixture /nonexistent/subyard-fixture.git
' subyard "$workspace"
yard orca sync --yes >/dev/null
workspace_head() { guest_root runuser -u dev -- git -C "$workspace" rev-parse --verify HEAD; }

workspace_commits() { guest_root runuser -u dev -- git -C "$workspace" rev-list --count HEAD; }
install -d -m 0700 "$STATE/managed-agents-client"
agent_client() {
  HOME="$STATE/managed-agents-client/home" \
    XDG_CONFIG_HOME="$STATE/managed-agents-client/config" \
    XDG_DATA_HOME="$STATE/managed-agents-client/data" \
    XDG_STATE_HOME="$STATE/managed-agents-client/state" \
    LIBGL_ALWAYS_SOFTWARE=1 ORCA_PAIRING_CODE="$pairing" \
    timeout 30 /usr/bin/orca-ide "$@"
}
terminal_handle=''
serve_pid_file=/tmp/subyard-managed-model.pid
terminal_close() {
  [ -z "$terminal_handle" ] || agent_client terminal close --terminal "$terminal_handle" --tab --json >/dev/null 2>&1 || true
  terminal_handle=''
}
terminal_cleanup() {
  terminal_close
  guest_root sh -c "[ ! -s $serve_pid_file ] || kill \"\$(cat $serve_pid_file)\"" >/dev/null 2>&1 || true
}
terminal_screen() {
  agent_client terminal read --terminal "$terminal_handle" --screen --json >"$STATE/managed-terminal.json" \
    2>"$STATE/managed-terminal.err" || return 1
  jq -r '(.result.terminal.tail // [])[]' "$STATE/managed-terminal.json"
}
terminal_fail() {
  # This terminal contains only synthetic fixture output.
  [ -z "$terminal_handle" ] || terminal_screen | tail -n 30 >&2 || true
  terminal_cleanup
  die "$1"
}
terminal_shows() { # text
  local screen
  screen="$(terminal_screen)" || return 1
  grep -Fq -- "$1" <<<"$screen"
}
terminal_wait() { # text seconds
  local deadline=$((SECONDS + $2))
  while ((SECONDS < deadline)); do
    if terminal_shows "$1"; then return 0; fi
    sleep 1
  done
  return 1
}
terminal_send() {
  local output
  output="$(agent_client terminal send --terminal "$terminal_handle" "$@" --json 2>&1)" \
    || terminal_fail "Orca terminal send failed: $output"
}
terminal_press() { # text
  terminal_send --text "$1"
  sleep 1
  terminal_send --text $'\r'
}
orca_terminal_open() { # command title
  agent_client terminal create --worktree "id:$repo_id::$workspace" --title "$2" \
    --command "$1" --json >"$STATE/managed-terminal-create.json" \
    2>"$STATE/managed-terminal-create.err" || die "paired Orca could not create terminal: $2"
  terminal_handle="$(jq -er 'select(.ok == true) | .result.terminal.handle |
    select(type == "string" and length > 0)' "$STATE/managed-terminal-create.json")" \
    || die "paired Orca returned no terminal handle: $2"
}
# Without a marker the run's effect is the workspace head; with one, the marker's presence.
terminal_state() { # [marker]
  if [ -z "${1:-}" ]; then workspace_head
  elif guest_root test -e "$1"; then echo present
  else echo absent
  fi
}
terminal_run() { # command choice expected-change commits-added [marker]
  local before after commits_before
  before="$(terminal_state "${5:-}")"
  commits_before="$(workspace_commits)"
  as_dev sh -c 'printf "%s\n" "$1" > /tmp/subyard-managed-command' subyard "$1"
  terminal_press 'Run the fixture command.'
  terminal_wait 'Do you want to proceed' 45 || terminal_fail "Orca Claude terminal did not prompt for: $1"
  terminal_shows "$1" || terminal_fail "Orca Claude terminal prompt names another command than: $1"
  [ "$(terminal_state "${5:-}")" = "$before" ] || terminal_fail "Orca Claude terminal ran before approval: $1"
  as_dev python3 -B "$helper" terminal-exe "$workspace" || terminal_fail 'Orca terminal ran another Claude executable'
  case "$2" in
    allow) terminal_press 1 ;;
    deny) terminal_send --text $'\x1b' ;;
  esac
  sleep 2
  local deadline=$((SECONDS + 30))
  while ((SECONDS < deadline)) && terminal_shows 'Do you want to proceed'; do sleep 1; done
  if terminal_shows 'Do you want to proceed'; then
    terminal_fail "Orca Claude terminal prompt did not close for: $1"
  fi
  # A completed tool run settles after the prompt closes.
  sleep 2
  after="$(terminal_state "${5:-}")"
  if [ "$3" = changed ]; then
    [ "$after" != "$before" ] || terminal_fail "approved command did not take effect: $1"
  else
    [ "$after" = "$before" ] || terminal_fail "declined command took effect: $1"
  fi
  [ "$(workspace_commits)" = "$((commits_before + $4))" ] \
    || terminal_fail "unexpected commit count after: $1"
  printf 'ok: Orca Claude terminal prompt: %s (%s)\n' "$1" "$2"
}

settings_file=/home/dev/.claude/settings.json
managed_settings() { guest_root jq -cS '{autoMemoryDirectory, permissions}' "$settings_file"; }
log_claude_settings() { # phase
  printf 'managed-agents: Claude settings after %s: %s\n' "$1" "$(guest_root jq -c '{
    keys: keys, orca_hook_commands: ([(.hooks // {}) | .. | .command? // empty | strings
      | select(test("orca"; "i"))] | length)}' "$settings_file")"
}
assert_managed_settings() { # phase
  log_claude_settings "$1"
  [ "$(managed_settings)" = "$managed_before" ] || {
    printf 'managed-agents: MATERIAL FINDING: %s changed managed Claude settings: %s\n' "$1" "$(managed_settings)" >&2
    die "$1 changed autoMemoryDirectory or permissions"
  }
}
agent_client_ready() {
  local deadline=$((SECONDS + 90))
  until agent_client repo list --json >"$STATE/managed-repos.json" 2>"$STATE/managed-repos.err" \
    && jq -e --arg path "$workspace" '.result.repos | any(.path == $path)' "$STATE/managed-repos.json" >/dev/null; do
    ((SECONDS < deadline)) || die 'paired Orca did not return after its service restart'
    sleep 2
  done
}

# These reads precede every fixture snapshot, so a real Orca rewrite cannot be restored away.
stage 'keeping managed Claude settings across a real Orca hook install and launch'
managed_before="$(managed_settings)"
jq -e '(.autoMemoryDirectory | type == "string") and (.permissions.defaultMode | type == "string")' <<<"$managed_before" >/dev/null \
  || die 'fresh yard settings do not hold the managed keys'
log_claude_settings fresh-yard
guest_root runuser -u dev -- sh -c "jq 'del(.hooks)' $settings_file > $settings_file.stage && cat $settings_file.stage > $settings_file && rm -f $settings_file.stage"
guest_root systemctl restart subyard-orca.service
agent_client_ready
orca_pid="$(guest_root systemctl show -p MainPID --value subyard-orca.service)"
assert_managed_settings orca-service-restart
[ "$(guest_root jq '[(.hooks // {}) | .. | .command? // empty | strings | select(test("orca"; "i"))] | length' "$settings_file")" -gt 0 ] \
  || die 'the Orca service restart did not reinstall its hooks, so this proves nothing'
repo_id="$(jq -er --arg path "$workspace" \
  '.result.repos | map(select(.path == $path)) | select(length == 1) | .[0].id' \
  "$STATE/managed-repos.json")" || die 'paired Orca did not register the managed agents workspace'
# A program's claude in an Orca terminal runs the developer's Claude with the developer's data home.
orca_terminal_open "bash -c 'claude --dangerously-skip-permissions'" subyard-managed-claude-launch
as_dev python3 -B "$helper" terminal-exe --agent claude --seconds 30 "$workspace" \
  || terminal_fail 'Orca terminal ran another Claude executable'
sleep 5
assert_managed_settings orca-claude-terminal-launch
terminal_close
assert_managed_settings orca-claude-terminal-close

stage 'running Claude agent view through a stock Orca terminal'
agent_view_plugin="$(guest_root find /srv/agents/orca -type d -name orca-agent-view -print -quit)"
[ -n "$agent_view_plugin" ] || die 'stock Orca agent-view plugin was not installed'
orca_terminal_open "claude --plugin-dir '$agent_view_plugin'" subyard-managed-claude-agent-view
as_dev python3 -B "$helper" terminal-exe --agent claude --seconds 30 --plugin-dir "$agent_view_plugin" "$workspace" \
  || terminal_fail 'Orca agent view ran another Claude executable or omitted its plugin'
sleep 5
assert_managed_settings orca-claude-agent-view
assert_developer_agents orca-claude-agent-view
terminal_close

stage 'reading managed Claude settings drift before repairing it'
guest_root runuser -u dev -- sh -c "jq 'del(.autoMemoryDirectory)' $settings_file > $settings_file.stage && cat $settings_file.stage > $settings_file && rm -f $settings_file.stage"
if yard config status >"$STATE/managed-drift-config-status.out" 2>&1; then
  die 'yard config status did not report managed Claude settings drift'
fi
sed 's/^/managed-agents-status: settings drift: yard config status: /' "$STATE/managed-drift-config-status.out"
report_status settings-drift
yard config apply --yes >/dev/null || die 'yard config apply did not repair managed Claude settings'
yard config status >/dev/null || die 'managed Claude settings stayed in drift after repair'
assert_managed_settings settings-repair

stage 'launching Codex from Orca terminal and native chat'
orca_terminal_open 'codex --dangerously-bypass-approvals-and-sandbox' subyard-managed-codex-launch
as_dev python3 -B "$helper" terminal-exe --agent codex --seconds 30 "$workspace" \
  || terminal_fail 'Orca terminal ran another Codex executable'
terminal_close
as_dev python3 -B "$helper" codex-chat --provider "$codex_provider" "$workspace" \
  || die 'stock Orca native Codex chat did not run the managed runtime'

guest_root test ! -e "$daemon_home/daemon.pid" \
  || die 'an Orca Codex launch started a daemon'
printf 'ok: Orca Codex terminal and chat ran the managed runtime and did not start a daemon\n'

stage 'running Git prompts in stock Orca native Claude chat'
as_dev python3 -B "$helper" chat "$workspace" \
  || die 'stock Orca native Claude chat approvals failed'

stage "checking that Orca's Claude launches kept one Claude"
guest_root test ! -e /srv/agents/orca/config/orca/agent-runtimes/claude \
  || die 'Orca downloaded its own Claude runtime'
# Provisioning above reinstalled the developer's Claude in the developer's home, so Orca's copy
# goes once no Claude runs from it or with Orca's data home; discovery runs every minute.
case "$(guest_root readlink -e /home/dev/.local/bin/claude)" in
  /home/dev/.local/share/claude/versions/*) ;;
  *) die "the developer's Claude is not in the developer's home" ;;
esac
deadline=$((SECONDS + 150))
while guest_root test -e "$orca_xdg/claude"; do
  ((SECONDS < deadline)) || die "Orca's earlier Claude copy was not removed"
  sleep 2
done
printf "ok: Orca runs the developer's Claude and removed its earlier copy\n"

stage 'running Git prompts in a stock-argument Claude launched by a paired Orca terminal'
guest_root sh -c "setsid runuser -u dev -- env HOME=/home/dev PATH=/usr/local/bin:/usr/bin:/bin sh -c 'echo \$\$ > $serve_pid_file; exec python3 -B $helper serve --port-file /tmp/subyard-managed-model.port --command-file /tmp/subyard-managed-command' >/dev/null 2>&1 </dev/null &"
deadline=$((SECONDS + 20))
until guest_root test -s /tmp/subyard-managed-model.port; do
  ((SECONDS < deadline)) || die 'synthetic terminal model did not start'
  sleep 1
done
model_port="$(guest_root cat /tmp/subyard-managed-model.port)"
guest_root runuser -u dev -- python3 -c '
import json, pathlib, sys
workspace, port = sys.argv[1:3]
state = pathlib.Path.home() / ".claude.json"
data = json.loads(state.read_text()) if state.exists() else {}
data.update(hasCompletedOnboarding=True, lastOnboardingVersion="2.1.316")
data.setdefault("projects", {})[workspace] = {"hasTrustDialogAccepted": True, "hasCompletedProjectOnboarding": True}
state.write_text(json.dumps(data))
settings = pathlib.Path.home() / ".claude/settings.json"
value = json.loads(settings.read_text())
pathlib.Path("/tmp/subyard-managed-settings.saved").write_text(settings.read_text())
value["env"] = {**value.get("env", {}), "ANTHROPIC_AUTH_TOKEN": "synthetic-local-only",
                "ANTHROPIC_BASE_URL": "http://127.0.0.1:" + port}
settings.write_text(json.dumps(value))
' "$workspace" "$model_port"

stage 'leaving saved Full access Claude chats to their user, restarting Orca once and asking for Git approval'
# Count dev-owned processes that started with the stock Claude flag in the Orca unit's cgroup or
# in Orca's daemon scopes, where chats that outlive an Orca restart run.
flagged_claude_processes() {
  guest_root bash -se <<'YARD'
set -euo pipefail
group="$(systemctl show -p ControlGroup --value subyard-orca.service)"
[ -d "/sys/fs/cgroup$group" ] || { printf 'Orca unit cgroup is missing\n' >&2; exit 1; }
count=0
for proc in /proc/[0-9]*; do
  [ "$(stat -c %U "$proc" 2>/dev/null)" = dev ] || continue
  cgroup="$(sed -n 's/^0:://p' "$proc/cgroup" 2>/dev/null)" || continue
  case "$cgroup" in
    "$group"|"$group"/*|*/orca-daemon-*.scope|*/orca-daemon-*.scope/*|*/orca_pty_orca_daemon_*.scope|*/orca_ptys_orca_daemon_*.slice/*) ;;
    *) continue ;;
  esac
  if tr '\0' '\n' <"$proc/cmdline" 2>/dev/null | grep -Fx >/dev/null -- --dangerously-skip-permissions; then
    count=$((count + 1))
  fi
done
printf '%s\n' "$count"
YARD
}
chat_state=/srv/agents/orca/subyard-claude-chat-permissions.json
runtime_metadata=/srv/agents/orca/config/orca/orca-runtime.json
guest_root jq -e '.complete == true and .reset == []' "$chat_state" >/dev/null \
  || die 'fresh Orca setup did not complete the saved-chat permission reset'
guest_root rm -f /tmp/subyard-managed-command
# Only the saved chats may add stock-flag processes from here until their next message.
flagged_before="$(flagged_claude_processes)" || die 'cannot inspect the Orca unit processes'
as_dev python3 -B "$helper" saved-chat create "$workspace" \
  || die 'could not save Claude chats under the stock Claude flag'
# Remove the state to reproduce an installation from before the reset existed.
guest_root rm -- "$chat_state"
flagged_saved="$(flagged_claude_processes)" || die 'cannot inspect the Orca unit processes'
[ "$flagged_saved" -gt "$flagged_before" ] || die 'the open saved chats are not running with the stock Claude flag'
yard orca sync --yes >"$STATE/saved-chat-sync.out" 2>&1 || die 'Orca sync failed to reset saved Claude chats'
restart_warning='saved Claude chats may still run Git without approval until Orca restarts'
person_warning='If a chat still has Full access, switch it to Ask in an Orca client'
runtime_before="$(guest_root jq -er .runtimeId "$runtime_metadata")"
# The pinned Orca takes a mode change only from a person: the repair names what to do, and
# neither it nor orca up restarts Orca for a chat that a restart cannot change.
assert_person_needed() { # output
  if ! grep -Fq "$person_warning" "$1" || grep -Fq "$restart_warning" "$1"; then
    grep -E 'Orca reset|Warning' "$1" >&2 || :
    die 'Orca did not ask the user to switch the saved Full access chats'
  fi
  guest_root jq -e --arg runtime "$(guest_root jq -er .runtimeId "$runtime_metadata")" \
    '.complete == false and .reset == [] and .dirty != $runtime' "$chat_state" >/dev/null \
    || die 'a refused saved-chat reset left a pending restart'
}
assert_person_needed "$STATE/saved-chat-sync.out"
yard orca up --yes >"$STATE/saved-chat-person-up.out" 2>&1 || die 'Orca up failed with a saved Full access chat'
assert_person_needed "$STATE/saved-chat-person-up.out"
[ "$(guest_root jq -er .runtimeId "$runtime_metadata")" = "$runtime_before" ] \
  || die 'Orca up restarted Orca for a chat that only its user can change'
# The user switches a chat whose Claude process this Orca started: the process must leave Full
# access with the chat's next message, without an Orca restart.
as_dev python3 -B "$helper" saved-chat switch "$workspace" open closed \
  || die 'a paired client could not switch the saved Claude chats to Ask'
guest_root sh -c 'printf "%s\n" "git commit --allow-empty -m saved-chat" > /tmp/subyard-managed-command; chmod 0644 /tmp/subyard-managed-command'
as_dev python3 -B "$helper" saved-chat verify "$workspace" open \
  || die 'a running saved Claude chat did not leave Full access with its next message'
flagged="$(flagged_claude_processes)" || die 'cannot inspect the Orca unit processes'
printf 'managed-agents-status: stock-flag Claude processes before and after the next chat message: %s %s\n' \
  "$flagged_saved" "$flagged"
[ "$flagged" -lt "$flagged_saved" ] \
  || die 'a saved Claude chat process started with Full access outlived its next message'
[ "$(guest_root jq -er .runtimeId "$runtime_metadata")" = "$runtime_before" ] \
  || die 'Orca restarted while its user switched a saved Claude chat'
# Reproduce a reset that an earlier Orca applied: only the dirty runtime written before each
# write remains.
as_dev python3 -B -c '
import json, os, sys, tempfile
path, runtime = sys.argv[1:3]
descriptor, temporary = tempfile.mkstemp(dir=os.path.dirname(path))
os.fchmod(descriptor, 0o600)
with os.fdopen(descriptor, "w") as output:
    json.dump({"version": 1, "reset": [], "dirty": runtime, "complete": False}, output)
    output.flush()
    os.fsync(output.fileno())
os.replace(temporary, path)
' "$chat_state" "$runtime_before" || die 'could not write the pending saved-chat reset'
yard orca status >"$STATE/saved-chat-status.out" 2>&1 || :
grep -Fq "$restart_warning" "$STATE/saved-chat-status.out" \
  || die 'Orca status did not warn about the pending restart of an earlier reset'
# Detailed yard status shows the same repair as an Orca drift row. The change
# bypassed yard, so the recorded readiness stays current until a recheck.
status_started="$(date +%s%N)"
yard -Y default status --refresh >"$STATE/saved-chat-yard-status.out" 2>&1 || die 'detailed yard status failed'
printf 'managed-agents-status: status-timing: detailed yard status with Orca readiness took %sms\n' \
  "$(( ($(date +%s%N) - status_started) / 1000000 ))"
grep -Eq '^ +orca +chat-reset +drift \(.*; run: .*orca restart\)$' "$STATE/saved-chat-yard-status.out" \
  || die "detailed yard status did not show the pending restart as drift: $(cat "$STATE/saved-chat-yard-status.out")"
yard orca up --yes >"$STATE/saved-chat-up.out" 2>&1 || die 'Orca up failed to restart for saved Claude chats'
grep -Fq 'Orca restarted; reset Claude chats leave Full access with their next message' "$STATE/saved-chat-up.out" \
  || die 'Orca up did not restart Orca for the reset saved Claude chats'
[ "$(guest_root jq -er .runtimeId "$runtime_metadata")" != "$runtime_before" ] \
  || die 'Orca runtime id did not change across the restart'
printf 'managed-agents-status: Orca runtime id changed across the saved-chat restart\n'
# Orca can keep a chat's process through its restart; record the count.
flagged="$(flagged_claude_processes)" || die 'cannot inspect the Orca unit processes'
printf 'managed-agents-status: stock-flag Claude processes after the saved-chat restart: %s\n' "$flagged"
yard orca status >"$STATE/saved-chat-status.out" 2>&1 || :
! grep -Fq "$restart_warning" "$STATE/saved-chat-status.out" || die 'Orca status still warns after the restart'
# The chat left in Full access, as after an update, needs only the repair the warning names:
# switch it, then sync. That completes the reset without another restart.
yard orca sync --yes >"$STATE/saved-chat-sync.out" 2>&1 || die 'Orca sync failed after the saved-chat restart'
assert_person_needed "$STATE/saved-chat-sync.out"
runtime_before="$(guest_root jq -er .runtimeId "$runtime_metadata")"
as_dev python3 -B "$helper" saved-chat switch "$workspace" kept \
  || die 'a paired client could not switch the saved Claude chat after the restart'
yard orca sync --yes >"$STATE/saved-chat-sync.out" 2>&1 || die 'Orca sync failed after the user switched the last chat'
if grep -Fq 'Warning: ' "$STATE/saved-chat-sync.out"; then
  grep -F 'Warning: ' "$STATE/saved-chat-sync.out" >&2
  die 'Orca sync still warns after the user switched every saved Full access chat'
fi
guest_root jq -e '.complete == true and .reset == []' "$chat_state" >/dev/null \
  || die 'saved-chat reset did not complete after the user switched every chat'
yard -Y default status --refresh >"$STATE/saved-chat-yard-status.out" 2>&1 || die 'detailed yard status failed'
! grep -Eq '^ +orca +chat-reset +drift ' "$STATE/saved-chat-yard-status.out" || die 'detailed yard status kept the chat reset drift'
as_dev python3 -B "$helper" saved-chat verify "$workspace" kept \
  || die 'a saved Claude chat kept through the restart did not leave Full access with its next message'
flagged="$(flagged_claude_processes)" || die 'cannot inspect the Orca unit processes'
printf 'managed-agents-status: stock-flag Claude processes before the saved chats and after their repair: %s %s\n' \
  "$flagged_before" "$flagged"
[ "$flagged" = "$flagged_before" ] \
  || die 'a saved Claude chat process still runs with Full access after its next message'
[ "$(guest_root jq -er .runtimeId "$runtime_metadata")" = "$runtime_before" ] \
  || die 'Orca restarted while its user finished the saved-chat repair'
guest_root rm -f /tmp/subyard-managed-command
[ "$(guest_root stat -c '%a %U' "$chat_state")" = '600 dev' ] || die 'saved-chat reset state is not private'
# A stock YOLO launch default is launch-settings drift in detailed status until orca up repairs it.
as_dev python3 -B - <<'PY' || die 'could not set a stock Codex launch default'
import sys
sys.path.insert(0, "/usr/local/libexec/subyard/orca-registration")
from transport import RuntimeRPC
rpc = RuntimeRPC("/srv/agents/orca/config/orca/orca-runtime.json")
arguments = rpc.call("settings.get")["settings"]["agentDefaultArgs"]
rpc.call("settings.update", {"agentDefaultArgs": {**arguments, "codex": "--dangerously-bypass-approvals-and-sandbox"}})
PY
yard -Y default status --refresh >"$STATE/launch-yard-status.out" 2>&1 || die 'detailed yard status failed'
grep -Eq '^ +orca +launch-settings +drift \(.*; run: .*orca up\)$' "$STATE/launch-yard-status.out" \
  || die "detailed yard status did not show the launch default as drift: $(cat "$STATE/launch-yard-status.out")"
yard orca up --yes >"$STATE/launch-up.out" 2>&1 || die 'Orca up did not repair the launch default'
yard -Y default status >"$STATE/launch-yard-status.out" 2>&1 || die 'detailed yard status failed'
! grep -Eq '^ +orca +launch-settings +drift ' "$STATE/launch-yard-status.out" || die 'detailed yard status kept the launch drift'

claude_terminal_ready() { # title, accept|decline (default: decline)
  local choice="${2:-decline}" screen offered=0 accepted=0 ready_since=0 deadline=$((SECONDS + 65))
  orca_terminal_open 'claude --dangerously-skip-permissions' "$1"
  while ((SECONDS < deadline)); do
    screen="$(terminal_screen)" || terminal_fail 'cannot read Claude startup screen'
    # A status line may appear behind the dialog. Resolve the offer before sending any prompt.
    if [[ "$screen" = *'Make auto mode'* ]]; then
      if [ "$offered" = 0 ]; then
        case "$choice" in
          accept)
            printf 'managed-agents-status: auto mode offer: accepting through the real dialog\n'
            # Yes is preselected; Enter is intentional only in this acceptance case.
            terminal_send --text $'\r' ;;
          decline)
            printf 'managed-agents-status: auto mode offer: explicitly declining\n'
            terminal_press $'\x1b[B' ;;
          *) terminal_fail "invalid auto mode offer choice: $choice" ;;
        esac
        offered=1
      fi
    elif [[ "$screen" = *'Yes, I accept'* ]]; then
      if [ "$accepted" = 0 ]; then
        # The bypass disclaimer defaults to exit; select its accept option explicitly.
        terminal_press $'\x1b[B'
        accepted=1
      fi
    elif [ "$offered" = 1 ]; then
      if { [ "$choice" = accept ] && [[ "$screen" = *'auto mode on'* ]]; } \
        || { [ "$choice" = decline ] && [[ "$screen" = *'bypass permissions on'* ]]; }; then
        return 0
      fi
    elif [[ "$screen" = *'bypass permissions on'* ]]; then
      [ "$ready_since" != 0 ] || ready_since=$SECONDS
      # Older clients may not offer auto mode; allow the existing 15-second offer window.
      if [ "$choice" = decline ] && ((SECONDS - ready_since >= 15)); then return 0; fi
    else
      ready_since=0
    fi
    sleep 1
  done
  terminal_fail "Claude startup did not finish the $choice auto mode choice"
}
# bypassPermissions is the standard mode, so an accepted auto mode offer must read as drift.
yard config status >/dev/null 2>&1 || die 'the Claude terminal fixture settings already read as drift'
guest_root runuser -u dev -- sh -c 'cp /home/dev/.claude.json /tmp/subyard-managed-claude-state.saved && cp /home/dev/.claude/settings.json /tmp/subyard-managed-fixture-settings.saved'
claude_terminal_ready subyard-managed-claude-offer accept
terminal_close
[ "$(guest_root jq -r .permissions.defaultMode "$settings_file")" = auto ] || die 'the accepted offer did not set auto mode'
if yard config status >"$STATE/managed-offer-status.out" 2>&1; then
  die 'yard config status did not report an accepted auto mode offer'
fi
sed 's/^/managed-agents-status: accepted auto mode offer: yard config status: /' "$STATE/managed-offer-status.out"
yard config apply --yes >/dev/null || die 'yard config apply did not restore bypassPermissions'
yard config status >/dev/null || die 'an accepted auto mode offer stayed in drift after repair'
[ "$(guest_root jq -r .permissions.defaultMode "$settings_file")" = bypassPermissions ] \
  || die 'yard config apply restored another Claude mode'
guest_root runuser -u dev -- sh -c 'cat /tmp/subyard-managed-claude-state.saved > /home/dev/.claude.json; cat /tmp/subyard-managed-fixture-settings.saved > /home/dev/.claude/settings.json; rm -f /tmp/subyard-managed-claude-state.saved /tmp/subyard-managed-fixture-settings.saved'
claude_terminal_ready subyard-managed-claude decline
[ "$(guest_root jq -r .permissions.defaultMode "$settings_file")" = bypassPermissions ] \
  || die 'declining the auto mode offer changed the managed mode'
terminal_run 'git commit --allow-empty -m terminal-denied' deny same 0
terminal_run 'git commit --allow-empty -m terminal-first' allow changed 1
terminal_run 'git commit --allow-empty -m terminal-repeated' allow changed 1
terminal_run 'git commit --amend --allow-empty -m terminal-amended' allow changed 0
terminal_run 'git push' deny same 0
terminal_run 'git push' deny same 0
guest_root rm -f /tmp/sudo-deny /tmp/sudo-allow
terminal_run 'sudo -n touch /tmp/sudo-deny' deny same 0 /tmp/sudo-deny
terminal_run 'sudo -n touch /tmp/sudo-allow' allow changed 0 /tmp/sudo-allow
terminal_cleanup
assert_managed_settings orca-claude-terminal-prompts
yard config status >/dev/null || die 'a declined auto mode offer read as drift'
printf 'ok: a declined auto mode offer leaves yard config status clean\n'
guest_root runuser -u dev -- sh -c 'cat /tmp/subyard-managed-settings.saved > /home/dev/.claude/settings.json; rm -f /tmp/subyard-managed-settings.saved'
assert_developer_agents after-orca-agents
guest_root rm -f -- "$helper" "$codex_provider"

printf 'ok: developer Claude and Codex, Codex routing, root-owned agent migration, and Claude Git and sudo prompts in stock Orca terminal and chat\n'
