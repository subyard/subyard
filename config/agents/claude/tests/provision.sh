#!/usr/bin/env bash
# Hermetic checks for the developer's self-updating Claude install and the managed policy; no account or model API.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../.." && pwd)"
hook="$ROOT/config/agents/claude/provision.sh"
# The Git-mode cases run without sudo prompts; the default prompt mode is checked below.
export DEV_SUDO=yes
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
tmp="$(mktemp -d /tmp/subyard-claude-provision.XXXXXX)"
held=''
trap '[ -z "$held" ] || kill "$held" 2>/dev/null || true; rm -rf -- "$tmp"' EXIT
mkdir -p "$tmp/bin" "$tmp/home"

fake_claude() { # path version
  mkdir -p "$(dirname "$1")"
  printf '#!/bin/sh\n[ "$*" = --version ] && echo "%s (Claude Code)" || exit 64\n' "$2" > "$1"
  chmod 0755 "$1"
}
# The official installer's layout, as Claude's own updater maintains it.
cat > "$tmp/install.sh" <<'INSTALLER'
set -eu
printf '%s %s\n' "$HOME" "${PATH%%:*}" >> "$CLAUDE_TEST_ROOT/installer.log"
# `claude install` creates nothing while the update lock is present.
[ ! -e "$CLAUDE_TEST_LOCK" ] || { echo 'updates are disabled by the administrator' >&2; exit 0; }
[ "$(wc -l < "$CLAUDE_TEST_ROOT/installer.log")" -gt "${CLAUDE_TEST_INSTALLER_FAIL:-0}" ] || exit 7
version="$HOME/.local/share/claude/versions/$CLAUDE_TEST_LATEST"
mkdir -p "$(dirname "$version")" "$HOME/.local/bin"
if [ "${CLAUDE_TEST_INSTALL_SILENT:-0}" = 1 ]; then
  printf '#!/bin/sh\nexit 0\n' > "$version"
else
  printf '#!/bin/sh\n[ "$*" = --version ] && echo "%s (Claude Code)" || exit 64\n' "$CLAUDE_TEST_LATEST" > "$version"
fi
chmod 0755 "$version"
ln -sfn "$version" "$HOME/.local/bin/claude"
INSTALLER
cat > "$tmp/bin/curl" <<'CURL'
#!/usr/bin/env bash
set -euo pipefail
out='' url='' arguments="$*"
while [ "$#" -gt 0 ]; do
  case "$1" in
    --output) out="$2"; shift 2 ;;
    --proto|--proto-redir|--retry|--retry-max-time|--connect-timeout|--max-time) shift 2 ;;
    -*) shift ;;
    *) url="$1"; shift ;;
  esac
done
printf '%s\n' "$url" >> "$CLAUDE_TEST_ROOT/fetch.log"
# curl's own bounded retries cover transient failures and Retry-After.
case "$arguments" in *'--retry 5 --retry-all-errors --retry-max-time 120'*) ;; *) exit 90 ;; esac
[ "${CLAUDE_TEST_DOWNLOAD_FAIL:-0}" = 0 ] || exit 22
[ "$url" = https://claude.ai/install.sh ] || exit 90
cp -- "$CLAUDE_TEST_ROOT/install.sh" "$out"
CURL
# The pauses between installer runs prove nothing here.
printf '#!/bin/sh\nexit 0\n' > "$tmp/bin/sleep"
chmod 0755 "$tmp/bin/curl" "$tmp/bin/sleep"
# Running Claude sessions of the caller must not decide when fixture installs go.
export CLAUDE_TEST_ROOT="$tmp" CODING_TOOL_GIT_APPROVAL=prompt CLAUDE_TEST_LATEST=2.1.0
export CLAUDE_TEST_PROCESS_NAME="claude-fixture-$$"
fetch_count() { if [ -f "$tmp/fetch.log" ]; then wc -l < "$tmp/fetch.log"; else printf '0\n'; fi; }
installer_runs() { if [ -f "$tmp/installer.log" ]; then wc -l < "$tmp/installer.log"; else printf '0\n'; fi; }
run_hook() { # installation root; the developer home is <root>/home/dev
  local root="$1"
  # Model the distro's runuser stack without changing the host's PAM configuration.
  if [ "${CLAUDE_TEST_NO_PAM:-0}" != 1 ] && [ ! -f "$root/etc/pam.d/runuser" ]; then
    install -d -m 0755 "$root/etc/pam.d"
    install -m 0644 /dev/null "$root/etc/pam.d/runuser"
    printf 'session required pam_unix.so\n' > "$root/etc/pam.d/runuser"
  fi
  mkdir -p "$root/home/dev"
  env PATH="$tmp/bin:$PATH" HOME="$tmp/home" TMPDIR=/tmp \
    CLAUDE_POLICY_TEST_ALLOW_NON_ROOT=1 DEV_USER="$(id -un)" CLAUDE_DEV_HOME="$root/home/dev" \
    CLAUDE_TEST_LOCK="$root/etc/claude-code/managed-settings.d/48-subyard-update-lock.json" \
    CLAUDE_ETC_DIR="$root/etc" \
    CLAUDE_INSTALL_ROOT="${CLAUDE_TEST_INSTALL_ROOT:-$root/opt/subyard/claude}" \
    CLAUDE_BIN_LINK="$root/usr/local/bin/claude" \
    CLAUDE_POLICY_DIR="$root/etc/claude-code/managed-settings.d" \
    CLAUDE_POLICY_CHECK_PATH="$root/usr/local/bin/claude-policy-check" \
    bash -euo pipefail -s < "$hook"
}
root="$tmp/install"
dev_home="$root/home/dev"
command="$dev_home/.local/bin/claude"
link="$root/usr/local/bin/claude"
check="$root/usr/local/bin/claude-policy-check"
policy_dir="$root/etc/claude-code/managed-settings.d"
policy="$policy_dir/50-subyard-git-approval.json"
sudo_policy="$policy_dir/51-subyard-sudo-approval.json"
hook_policy="$policy_dir/49-subyard-approval-hook.json"
update_policy="$policy_dir/48-subyard-update-lock.json"
git_hook="$(dirname "$policy_dir")/subyard-git-approval-hook"
instructions="$(dirname "$policy_dir")/CLAUDE.md"
lock_json='{"$comment":"Subyard Claude permission policy","env":{"DISABLE_UPDATES":"1"}}'
mkdir -p "$dev_home/.claude"
printf '{"credential":"fixture-only"}\n' > "$dev_home/.claude/.credentials.json"
auth_before="$(sha256sum "$dev_home/.claude/.credentials.json")"
install -d -m 0755 "$policy_dir"
printf '{"permissions":{"deny":["Bash(secret *)"]}}\n' > "$policy_dir/10-foreign.json"
before="$(sha256sum "$policy_dir/10-foreign.json")"

# A fresh yard gets the latest release from the official installer, run as the developer.
run_hook "$root" >"$tmp/first.out"
grep -Fq ' ready' "$tmp/first.out" && fail 'provisioning repeated the adapter readiness line'
grep -Fxq "Installed Claude at $command; it updates itself" "$tmp/first.out" || fail 'fresh install was not reported'
[ "$(cat "$tmp/installer.log")" = "$dev_home $dev_home/.local/bin" ] \
  || fail "the installer did not run in the developer's home with its command on PATH"
[ "$("$command" --version)" = '2.1.0 (Claude Code)' ] || fail 'wrong installed version'
[ ! -e "$link" ] && [ ! -e "$root/opt" ] || fail 'fresh install created a root-owned command'
[ ! -e "$update_policy" ] || fail 'provisioning installed the update lock'
"$check" | grep -F >/dev/null 'Claude 2.1.0 ready.' || fail 'check rejected the developer Claude'
[ "$(stat -c '%a:%u:%g' "$instructions")" = "644:$(id -u):$(id -g)" ] || fail 'incorrect instructions mode or owner'
[ "$(head -n 1 "$instructions")" = '<!-- Subyard Claude permission policy: yard init installs and checks this file. -->' ] \
  || fail 'instructions lack the ownership marker'
grep -Fq '`$(...)` in `rm` targets' "$instructions" || fail 'instructions lack the deletion rule'

# Provisioning never updates an installed Claude from outside: Claude's own updater owns the version.
export CLAUDE_TEST_LATEST=2.2.0
run_hook "$root" >"$tmp/rerun.out"
[ "$(fetch_count)" -eq 1 ] && [ "$(installer_runs)" -eq 1 ] || fail 'rerun downloaded or ran the installer'
[ "$("$command" --version)" = '2.1.0 (Claude Code)' ] || fail 'rerun changed the installed version'
grep -Fxq "Claude at $command updates itself" "$tmp/rerun.out" || fail 'rerun was not reported'
# A version Claude's updater installed later is ready as it is.
fake_claude "$dev_home/.local/share/claude/versions/2.3.0" 2.3.0
ln -sfn "$dev_home/.local/share/claude/versions/2.3.0" "$command"
"$check" | grep -F >/dev/null 'Claude 2.3.0 ready.' || fail 'check rejected a self-updated Claude'
# A lock left by an earlier release fails readiness and goes on the next run.
printf '%s\n' "$lock_json" > "$update_policy"
if "$check" >/dev/null 2>"$tmp/lock.err"; then fail 'a remaining update lock passed readiness'; fi
grep -Fxq 'claude-policy-check: Claude update lock should be absent; run yard init' "$tmp/lock.err" || fail 'the update lock was not named'
run_hook "$root" >/dev/null
[ ! -e "$update_policy" ] || fail 'provisioning kept the update lock'

# A root-owned install from an earlier release: its command, binary and update lock.
seed_legacy() { # root version
  fake_claude "$1/opt/subyard/claude/claude" "$2"
  mkdir -p "$1/usr/local/bin" "$1/etc/claude-code/managed-settings.d"
  ln -sfn "$1/opt/subyard/claude/claude" "$1/usr/local/bin/claude"
  printf '%s\n' "$lock_json" > "$1/etc/claude-code/managed-settings.d/48-subyard-update-lock.json"
}
assert_retired() { # root label
  [ ! -e "$1/usr/local/bin/claude" ] && [ ! -L "$1/usr/local/bin/claude" ] || fail "$2: the root-owned command was kept"
  [ ! -e "$1/opt/subyard/claude" ] || fail "$2: the unused root-owned install was kept"
  [ ! -e "$1/etc/claude-code/managed-settings.d/48-subyard-update-lock.json" ] || fail "$2: the update lock was kept"
}
# Upgrade: the developer gets the official install, then the earlier one goes.
export CLAUDE_TEST_LATEST=2.2.0
seed_legacy "$tmp/upgrade" 2.0.0
run_hook "$tmp/upgrade" >/dev/null
[ "$("$tmp/upgrade/home/dev/.local/bin/claude" --version)" = '2.2.0 (Claude Code)' ] || fail 'upgrade did not install the developer Claude'
assert_retired "$tmp/upgrade" upgrade
"$tmp/upgrade/usr/local/bin/claude-policy-check" | grep -F >/dev/null 'Claude 2.2.0 ready.' || fail 'upgrade check failed'
# A developer copy is never replaced or removed; the earlier install still goes.
seed_legacy "$tmp/own" 2.0.0
fake_claude "$tmp/own/home/dev/.local/share/claude/versions/2.3.0" 2.3.0
mkdir -p "$tmp/own/home/dev/.local/bin"
ln -s "$tmp/own/home/dev/.local/share/claude/versions/2.3.0" "$tmp/own/home/dev/.local/bin/claude"
installs="$(installer_runs)"
run_hook "$tmp/own" >/dev/null
[ "$(installer_runs)" = "$installs" ] || fail 'provisioning ran the installer over a developer Claude'
[ "$(readlink "$tmp/own/home/dev/.local/bin/claude")" = "$tmp/own/home/dev/.local/share/claude/versions/2.3.0" ] \
  || fail 'provisioning changed the developer Claude'
assert_retired "$tmp/own" 'developer copy'
# A developer copy that does not answer stays as it is and fails provisioning.
mkdir -p "$tmp/broken/home/dev/.local/bin"
printf '#!/bin/sh\nexit 1\n' > "$tmp/broken/home/dev/.local/bin/claude"
chmod 0755 "$tmp/broken/home/dev/.local/bin/claude"
if run_hook "$tmp/broken" >/dev/null 2>"$tmp/broken.err"; then fail 'a developer Claude that does not answer passed'; fi
grep -Fq "claude at $tmp/broken/home/dev/.local/bin/claude does not answer; run yard init" "$tmp/broken.err" \
  || fail 'the broken developer Claude was not named'
[ "$(cat "$tmp/broken/home/dev/.local/bin/claude")" = $'#!/bin/sh\nexit 1' ] || fail 'provisioning changed a broken developer Claude'
# A file the developer put at the command path stays, even when it is not executable.
mkdir -p "$tmp/plain/home/dev/.local/bin"
printf 'notes\n' > "$tmp/plain/home/dev/.local/bin/claude"
installs="$(installer_runs)"
if run_hook "$tmp/plain" >/dev/null 2>&1; then fail 'a non-executable developer file passed'; fi
[ "$(installer_runs)" = "$installs" ] && [ "$(cat "$tmp/plain/home/dev/.local/bin/claude")" = notes ] \
  || fail 'provisioning replaced a developer file at the command path'
# A Claude that answers without a version fails readiness.
mkdir -p "$tmp/silent/home/dev/.local/bin"
printf '#!/bin/sh\nexit 0\n' > "$tmp/silent/home/dev/.local/bin/claude"
chmod 0755 "$tmp/silent/home/dev/.local/bin/claude"
if run_hook "$tmp/silent" >/dev/null 2>&1; then fail 'a Claude without a version passed'; fi
# A developer link that leads into the earlier install keeps that install.
seed_legacy "$tmp/through" 2.0.0
mkdir -p "$tmp/through/home/dev/.local/bin"
ln -s "$tmp/through/usr/local/bin/claude" "$tmp/through/home/dev/.local/bin/claude"
run_hook "$tmp/through" >"$tmp/through.out"
[ -x "$tmp/through/opt/subyard/claude/claude" ] && [ -L "$tmp/through/usr/local/bin/claude" ] \
  || fail 'retirement broke a developer link into the earlier install'
grep -Fq "Kept the root-owned Claude: $tmp/through/home/dev/.local/bin/claude leads into" "$tmp/through.out" \
  || fail 'the developer link into the earlier install was not reported'
# The earlier install stays until its replacement passes the check.
seed_legacy "$tmp/unready" 2.0.0
if CLAUDE_TEST_INSTALL_SILENT=1 run_hook "$tmp/unready" >/dev/null 2>&1; then fail 'an unready installed Claude passed'; fi
[ -x "$tmp/unready/opt/subyard/claude/claude" ] && [ -L "$tmp/unready/usr/local/bin/claude" ] \
  || fail 'retirement ran before the replacement passed the check'
# A Claude running from the developer's versions directory keeps the earlier binary.
seed_legacy "$tmp/versions" 2.0.0
# The versions directory may itself be a link; the running image is its target.
mkdir -p "$tmp/versions-store" "$tmp/versions/home/dev/.local/share/claude"
ln -s "$tmp/versions-store" "$tmp/versions/home/dev/.local/share/claude/versions"
fake_claude "$tmp/versions/home/dev/.local/share/claude/versions/2.3.0" 2.3.0
mkdir -p "$tmp/versions/home/dev/.local/bin"
ln -s "$tmp/versions/home/dev/.local/share/claude/versions/2.3.0" "$tmp/versions/home/dev/.local/bin/claude"
cp /bin/sleep "$tmp/versions/home/dev/.local/share/claude/versions/2.2.9"
"$tmp/versions/home/dev/.local/share/claude/versions/2.2.9" 300 &
held=$!
run_hook "$tmp/versions" >"$tmp/versions.out"
kill "$held"; wait "$held" 2>/dev/null || true; held=''
[ -x "$tmp/versions/opt/subyard/claude/claude" ] || fail 'a Claude running from its versions directory lost the earlier binary'
# A failed install fails provisioning and leaves the earlier install for the next run.
seed_legacy "$tmp/offline" 2.0.0
if CLAUDE_TEST_DOWNLOAD_FAIL=1 run_hook "$tmp/offline" >/dev/null 2>"$tmp/offline.err"; then
  fail 'upgrade passed without a developer Claude'
fi
grep -Fxq 'Claude policy: installer download from https://claude.ai/install.sh failed' "$tmp/offline.err" \
  || fail 'the failed download was not named'
[ -x "$tmp/offline/opt/subyard/claude/claude" ] && [ -L "$tmp/offline/usr/local/bin/claude" ] \
  || fail 'a failed install touched the earlier install'
run_hook "$tmp/offline" >/dev/null
assert_retired "$tmp/offline" 'next run'

# A running Claude, from either install, keeps the root-owned binary but never its command.
held_root="$tmp/held"
seed_legacy "$held_root" 2.0.0
cp /bin/sleep "$tmp/$CLAUDE_TEST_PROCESS_NAME"
"$tmp/$CLAUDE_TEST_PROCESS_NAME" 300 &
held=$!
run_hook "$held_root" >"$tmp/held.out"
[ -x "$held_root/opt/subyard/claude/claude" ] || fail 'the root-owned binary went while a Claude session runs'
[ ! -L "$held_root/usr/local/bin/claude" ] || fail 'the root-owned command was kept while a Claude session runs'
grep -Fq "Kept $held_root/opt/subyard/claude while a Claude session runs" "$tmp/held.out" || fail 'the kept install was not reported'
"$held_root/usr/local/bin/claude-policy-check" >/dev/null || fail 'a kept install failed readiness'
kill "$held"
wait "$held" 2>/dev/null || true
held=''
run_hook "$held_root" >/dev/null
[ ! -e "$held_root/opt/subyard/claude" ] || fail 'a later provisioning kept the unused install'
# Cleanup never follows a redirected installation root, and keeps unknown files.
redirected="$tmp/redirected"
seed_legacy "$redirected" 2.0.0
mv "$redirected/opt/subyard/claude" "$tmp/elsewhere"
ln -s "$tmp/elsewhere" "$redirected/opt/subyard/claude"
run_hook "$redirected" >"$tmp/redirected.out"
[ -x "$tmp/elsewhere/claude" ] && [ -L "$redirected/opt/subyard/claude" ] || fail 'cleanup followed a redirected installation root'
grep -Fq "Left $redirected/opt/subyard/claude unchanged" "$tmp/redirected.out" || fail 'the redirected root was not reported'
seed_legacy "$tmp/unknown-root" 2.0.0
touch "$tmp/unknown-root/opt/subyard/claude/operator-notes"
run_hook "$tmp/unknown-root" >/dev/null
[ -f "$tmp/unknown-root/opt/subyard/claude/operator-notes" ] || fail 'cleanup removed an unknown file'
[ ! -e "$tmp/unknown-root/opt/subyard/claude/claude" ] || fail 'cleanup kept the unused binary beside an unknown file'
# The installed check takes its identity from the provisioned account, never the environment.
grep -q 'CHECK_DEV_USER' "$root/usr/local/bin/claude-policy-check" && fail 'the check reads its identity from the environment'
grep -Fxq "dev_uid=$(id -u)" "$root/usr/local/bin/claude-policy-check" || fail 'the check is not bound to the numeric account'
# The preflight names every independent refusal before stopping, each gated on its own inputs.
mkdir -p "$tmp/many/etc/claude-code/managed-settings.d"
printf 'foreign\n' > "$tmp/many/etc/claude-code/managed-settings.d/50-subyard-git-approval.json"
printf 'foreign\n' > "$tmp/many/etc/claude-code/CLAUDE.md"
rm -f "$tmp/many/etc/pam.d/runuser"
if CODING_TOOL_GIT_APPROVAL=bogus DEV_SUDO=bogus CLAUDE_TEST_INSTALL_ROOT=relative/claude CLAUDE_TEST_NO_PAM=1 \
  run_hook "$tmp/many" >/dev/null 2>"$tmp/many.err"; then
  fail 'the preflight accepted refusals'
fi
cat > "$tmp/many.expected" <<MANY
Claude policy: CODING_TOOL_GIT_APPROVAL must be prompt or off
Claude policy: DEV_SUDO must be yes, no or prompt
Claude policy: install paths must be absolute
Claude policy: runuser PAM configuration is missing
Claude policy: existing file belongs to another policy: $tmp/many/etc/claude-code/managed-settings.d/50-subyard-git-approval.json
Claude policy: existing file belongs to another policy: $tmp/many/etc/claude-code/CLAUDE.md
MANY
diff "$tmp/many.expected" "$tmp/many.err" >&2 || fail 'the preflight did not report every refusal in order'
[ ! -e "$tmp/many/usr/local/bin/claude-policy-check" ] || fail 'the preflight wrote before refusing'
# The download uses curl's own bounded retries; the installer, whose downloads have none, runs up to three times.
if CLAUDE_TEST_DOWNLOAD_FAIL=1 run_hook "$tmp/unavailable" >/dev/null 2>"$tmp/unavailable.err"; then
  fail 'fresh install accepted an unavailable installer'
fi
grep -Fxq 'Claude policy: installer download from https://claude.ai/install.sh failed' "$tmp/unavailable.err" \
  || fail 'unavailable installer was not named'
[ -f "$tmp/unavailable/etc/claude-code/managed-settings.d/50-subyard-git-approval.json" ] \
  || fail 'a failed install left no approval policy'
: > "$tmp/installer.log"
if CLAUDE_TEST_INSTALLER_FAIL=3 run_hook "$tmp/installer-broken" >/dev/null 2>"$tmp/installer.err"; then
  fail 'a failing installer was accepted'
fi
[ "$(installer_runs)" -eq 3 ] || fail 'a failing installer did not run three times'
grep -Fxq 'Claude policy: the official installer failed with status 7' "$tmp/installer.err" \
  || fail 'the failed installer was not reported'
: > "$tmp/installer.log"
CLAUDE_TEST_INSTALLER_FAIL=2 run_hook "$tmp/installer-recovers" >/dev/null 2>"$tmp/installer.err" \
  || fail 'provisioning gave up although the third installer run succeeded'
[ "$(installer_runs)" -eq 3 ] || fail 'a passed installer ran again'
# A foreign command at the old path stays unchanged and is no refusal.
foreign="$tmp/foreign"
mkdir -p "$foreign/usr/local/bin"
printf 'foreign install\n' > "$foreign/usr/local/bin/claude"
run_hook "$foreign" >/dev/null || fail 'a foreign command at the old path refused provisioning'
[ "$(cat "$foreign/usr/local/bin/claude")" = 'foreign install' ] || fail 'foreign command changed'
# Hermetic callers without an explicit fixture home must never reach the caller's own home.
if env PATH="$tmp/bin:$PATH" HOME="$tmp/home" CLAUDE_POLICY_TEST_ALLOW_NON_ROOT=1 CLAUDE_ETC_DIR="$tmp/nohome/etc" \
  CLAUDE_POLICY_DIR="$tmp/nohome/etc/claude-code/managed-settings.d" CLAUDE_POLICY_CHECK_PATH="$tmp/nohome/check" \
  bash "$hook" >/dev/null 2>"$tmp/nohome.err"; then fail 'provision without a developer home succeeded'; fi
grep -Fq 'could not resolve the home directory' "$tmp/nohome.err" || fail 'missing developer home was not named'

# Readiness includes the CLI, and provisioning repairs owned policy drift.
jq '. + {allowManagedPermissionRulesOnly:true}' "$policy" > "$tmp/drift.json"
cp "$tmp/drift.json" "$policy"
if "$check" >/dev/null 2>&1; then fail 'policy drift passed readiness'; fi
run_hook "$root" >/dev/null
chmod 0666 "$policy"
if "$check" >/dev/null 2>&1; then fail 'policy mode drift passed readiness'; fi
run_hook "$root" >/dev/null
[ "$before" = "$(sha256sum "$policy_dir/10-foreign.json")" ] || fail 'foreign policy was modified'
[ "$auth_before" = "$(sha256sum "$dev_home/.claude/.credentials.json")" ] || fail 'authorization was modified'
printf '{}\n' > "$policy"
if run_hook "$root" >/dev/null 2>&1; then fail 'foreign policy was overwritten'; fi
rm "$policy"
ln -s "$policy_dir/10-foreign.json" "$policy"
if run_hook "$root" >/dev/null 2>&1; then fail 'policy symlink accepted'; fi
# Foreign instructions are refused before any managed file changes.
rm "$policy"
cp "$instructions" "$tmp/instructions"
printf '# operator rules\n' > "$instructions"
if run_hook "$root" >/dev/null 2>"$tmp/error"; then fail 'foreign instructions were overwritten'; fi
grep -Fxq "Claude policy: existing file belongs to another policy: $instructions" "$tmp/error" || fail 'foreign instructions refusal not named'
[ ! -e "$policy" ] && [ "$(cat "$instructions")" = '# operator rules' ] || fail 'foreign instructions refusal mutated'
rm "$instructions"
ln -s "$tmp/instructions" "$instructions"
if run_hook "$root" >/dev/null 2>"$tmp/error"; then fail 'instructions symlink accepted'; fi
grep -Fxq "Claude policy: managed path is not a regular file: $instructions" "$tmp/error" || fail 'instructions symlink refusal not named'
rm "$instructions"

# The arbiter is independent of either approval policy.
rm -f "$policy"
run_hook "$root" >/dev/null
python3 "$ROOT/dev/sync-git-approval-hook.py" --check
python3 "$ROOT/config/agents/shared/tests/git-approval-hook-test.py" "$git_hook"
registration="$(jq -r '.hooks.PreToolUse[0].hooks[0].command' "$hook_policy")"
jq -e '.hooks.PreToolUse == [{matcher:"Bash", hooks:[{
  type:"command", command:.hooks.PreToolUse[0].hooks[0].command, timeout:3, onFailure:"block"
}]}]' "$hook_policy" >/dev/null
printf '# fixture drift\n' >> "$git_hook"
chmod 0666 "$git_hook"
if "$check" >/dev/null 2>"$tmp/hook-drift.err"; then fail 'Git hook drift passed readiness'; fi
grep -Fq 'managed approval hook permissions drifted' "$tmp/hook-drift.err"
grep -Fq 'managed approval hook content drifted' "$tmp/hook-drift.err"
run_hook "$root" >/dev/null

# Git can be removed and restored.
jq -e '.permissions.ask == ["Bash(git commit)","Bash(git commit:*)","Bash(git push)","Bash(git push:*)"]' "$policy" >/dev/null
cp "$policy" "$tmp/git-policy"
CODING_TOOL_GIT_APPROVAL=off run_hook "$root" >/dev/null
[ ! -e "$policy" ] && [ ! -e "$hook_policy" ] || fail 'off mode kept the Git policy or hook registration'
jq -e '.hooks.SessionStart | length == 1' "$policy_dir/52-subyard-agent-processes.json" >/dev/null || fail 'off mode dropped the agent process hook'
cmp "$instructions" "$tmp/instructions" || fail 'off mode changed the instructions'
"$check" | grep -F >/dev/null 'Managed Git prompts off'
# The managed directory is checked without any approval hook as well.
assert_claude_dir_drift() {
  chmod 0775 "$(dirname "$policy_dir")"
  if "$check" >/dev/null 2>"$tmp/dir-drift.err"; then fail "managed Claude directory drift passed readiness: $1"; fi
  grep -Fxq 'claude-policy-check: managed Claude directory drifted; run yard init' "$tmp/dir-drift.err" \
    || fail "managed Claude directory drift was not reported: $1"
  chmod 0755 "$(dirname "$policy_dir")"
  "$check" >/dev/null || fail "restored managed Claude directory failed readiness: $1"
}
assert_claude_dir_drift 'prompts off'
cp "$tmp/git-policy" "$policy"
if "$check" >/dev/null 2>&1; then fail 'off mode accepted a stale Git policy'; fi
if CODING_TOOL_GIT_APPROVAL=sometimes run_hook "$root" >/dev/null 2>&1; then fail 'invalid mode accepted'; fi
run_hook "$root" >/dev/null
cmp "$policy" "$tmp/git-policy"
[ "$before" = "$(sha256sum "$policy_dir/10-foreign.json")" ] || fail 'mode change modified a foreign policy'
assert_claude_dir_drift 'prompts on'

# Migrate an old combined file. Both policies and the one arbiter survive reprovision.
jq -s '.[0] * .[1] | .permissions.ask += ["Bash(sudo)", "Bash(sudo:*)"] |
  .hooks.PreToolUse[0].hooks[0].command = ($hook + " git sudo")' --arg hook "$git_hook" \
  "$policy" "$hook_policy" > "$tmp/legacy-policy.json"
cp "$tmp/legacy-policy.json" "$policy"
rm -f "$hook_policy"
DEV_SUDO=prompt run_hook "$root" >/dev/null
cmp "$policy" "$tmp/git-policy"
jq -e '.permissions.ask == ["Bash(sudo)","Bash(sudo:*)","Bash(su)","Bash(su:*)","Bash(doas)","Bash(doas:*)","Bash(pkexec)","Bash(pkexec:*)","Bash(sudoedit)","Bash(sudoedit:*)","Bash(run0)","Bash(run0:*)"]' "$sudo_policy" >/dev/null
[ "$(jq -r '.hooks.PreToolUse[0].hooks[0].command' "$hook_policy")" = "$registration" ]
installed="$(stat -c '%i:%Y' "$policy" "$sudo_policy" "$hook_policy" "$instructions")"
DEV_SUDO=prompt run_hook "$root" >/dev/null
[ "$(stat -c '%i:%Y' "$policy" "$sudo_policy" "$hook_policy" "$instructions")" = "$installed" ]
"$check" | grep -F >/dev/null 'Managed sudo ask rules installed (DEV_SUDO=prompt)'
if printf '{"tool_input":{"command":"env sudo id"}}' | bash -c "$registration" >/dev/null 2>&1; then
  fail 'installed hook allowed a wrapped sudo'
fi
printf '{"tool_input":{"command":"echo sudo | git push"}}' | bash -c "$registration"
mv "$sudo_policy" "$tmp/sudo-policy"
if "$check" >/dev/null 2>"$tmp/sudo-drift.err"; then fail 'missing sudo policy passed readiness'; fi
grep -Fq 'managed sudo approval policy is missing' "$tmp/sudo-drift.err"

# The sudo-only upgrade removes the combined Git file and preserves the sudo policy.
cp "$tmp/legacy-policy.json" "$policy"
(unset DEV_SUDO; CODING_TOOL_GIT_APPROVAL=off run_hook "$root" >/dev/null)
[ ! -e "$policy" ] || fail 'sudo-only mode kept the legacy combined policy'
cmp "$sudo_policy" "$tmp/sudo-policy"
"$check" >/dev/null
# 0 and 1 are deprecated aliases of no and yes.
for sudo_mode in no yes 0 1; do
  DEV_SUDO="$sudo_mode" run_hook "$root" >/dev/null
  cmp "$policy" "$tmp/git-policy"
  [ ! -e "$sudo_policy" ] || fail 'disabled sudo policy was retained'
  if "$check" | grep -F >/dev/null 'sudo ask'; then fail "DEV_SUDO=$sudo_mode readiness named sudo prompts"; fi
done
if DEV_SUDO=true CODING_TOOL_GIT_APPROVAL=sometimes run_hook "$root" >/dev/null 2>"$tmp/sudo-mode.err"; then
  fail 'unsupported DEV_SUDO value accepted'
fi
grep -Fq 'DEV_SUDO must be yes, no or prompt' "$tmp/sudo-mode.err" || fail 'invalid DEV_SUDO was not named'
grep -Fq 'CODING_TOOL_GIT_APPROVAL must be prompt or off' "$tmp/sudo-mode.err" \
  || fail 'invalid Git mode was not reported with the DEV_SUDO refusal'
"$check" >/dev/null || fail 'restored default sudo mode failed readiness'

# Independent refusals are all reported, in order. Findings about a missing file are skipped.
mv "$policy" "$policy.saved"
mv "$instructions" "$instructions.saved"
mv "$command" "$command.saved"
if "$check" >"$tmp/refusals.out" 2>"$tmp/refusals.err"; then fail 'readiness passed with refusals'; fi
grep -Fq ' ready' "$tmp/refusals.out" && fail 'refused readiness still reported ready'
sed -e 's/^claude-policy-check: //' -e 's/;.*//' "$tmp/refusals.err" > "$tmp/refusals.actual"
cat > "$tmp/refusals.expected" <<REFUSALS
managed Git approval policy is missing
managed Claude instructions is missing
claude is not installed in $dev_home/.local/bin
REFUSALS
diff "$tmp/refusals.expected" "$tmp/refusals.actual" >&2 || fail 'refusals are incomplete or out of order'
mv "$command.saved" "$command"
mv "$instructions.saved" "$instructions"
# A missing policy alone still fails.
if "$check" >/dev/null 2>"$tmp/refusals.err"; then fail 'a missing policy passed readiness'; fi
[ "$(cat "$tmp/refusals.err")" = 'claude-policy-check: managed Git approval policy is missing; run yard init' ] \
  || fail 'a missing policy reported something else'
mv "$policy.saved" "$policy"
# A Claude that does not answer its version fails readiness.
printf '#!/bin/sh\nexit 1\n' > "$tmp/broken-claude"
chmod 0755 "$tmp/broken-claude"
ln -sfn "$tmp/broken-claude" "$command"
if "$check" >/dev/null 2>"$tmp/refusals.err"; then fail 'a broken Claude passed readiness'; fi
grep -Fxq "claude-policy-check: claude at $command does not answer; run yard init" "$tmp/refusals.err" || fail 'a broken Claude was not named'
ln -sfn "$dev_home/.local/share/claude/versions/2.3.0" "$command"
# Process environment is delivered through both login-shell and PAM paths, never settings env.
profile_env="$root/etc/profile.d/subyard-claude.sh"
environment="$root/etc/environment"
[ "$(stat -c '%a' "$profile_env")" = 644 ] || fail 'incorrect profile environment mode'
[ "$(stat -c '%a' "$environment")" = 644 ] || fail 'incorrect PAM environment mode'
env -u CLAUDE_CODE_DISABLE_INLINE_SHELL_RM_PROMPT -u CLAUDE_CODE_DISABLE_SUBSTITUTION_RM_PROMPT \
  bash -euc '. "$1"; bash -euc '\''[ "$CLAUDE_CODE_DISABLE_INLINE_SHELL_RM_PROMPT:$CLAUDE_CODE_DISABLE_SUBSTITUTION_RM_PROMPT" = 1:1 ]'\''' \
  environment-test "$profile_env" || fail 'login environment was not exported to child processes'
grep -q '^CLAUDE_CODE_DISABLE_INLINE_SHELL_RM_PROMPT=1$' "$environment" || fail 'PAM inline switch missing'
grep -q '^CLAUDE_CODE_DISABLE_SUBSTITUTION_RM_PROMPT=1$' "$environment" || fail 'PAM substitution switch missing'
cp "$environment" "$tmp/environment.expected"
pam_runuser="$root/etc/pam.d/runuser"
printf 'session required pam_unix.so\n\nsession required pam_env.so readenv=1\n' > "$tmp/runuser.expected"
cmp "$pam_runuser" "$tmp/runuser.expected" || fail 'runuser PAM environment read missing or existing stack changed'
run_hook "$root" >/dev/null
cmp "$environment" "$tmp/environment.expected" || fail 'environment rerun was not idempotent'
cmp "$pam_runuser" "$tmp/runuser.expected" || fail 'runuser PAM configuration was not idempotent'
# Replace the whole owned block, retaining unrelated entries before and after it.
printf 'FOREIGN_BEFORE=keep\n' > "$environment"
cat "$tmp/environment.expected" >> "$environment"
sed -i '/^# <<< subyard-claude <<</i RETIRED_CLAUDE_SETTING=1' "$environment"
printf 'FOREIGN_AFTER=keep\n' >> "$environment"
run_hook "$root" >/dev/null
! grep -q RETIRED_CLAUDE_SETTING "$environment" || fail 'old block entries survived'
[ "$(grep -c '^# >>> subyard-claude >>>$' "$environment")" = 1 ] || fail 'duplicate environment blocks'
printf 'FOREIGN_BEFORE=keep\nFOREIGN_AFTER=keep\n' > "$tmp/environment.foreign"
env CLAUDE_POLICY_TEST_ALLOW_NON_ROOT=1 CLAUDE_ETC_DIR="$root/etc" bash "$hook" --remove
[ ! -e "$profile_env" ] || fail 'removal kept the login environment'
cmp "$instructions" "$tmp/instructions" || fail 'removal changed the instructions'
cmp "$environment" "$tmp/environment.foreign" || fail 'removal changed unrelated environment'
env CLAUDE_POLICY_TEST_ALLOW_NON_ROOT=1 CLAUDE_ETC_DIR="$root/etc" bash "$hook" --remove
cmp "$environment" "$tmp/environment.foreign" || fail 'removal was not idempotent'
run_hook "$root" >/dev/null

# The home template carries no Git ask rules; the managed drop-in owns them.
jq -e '.permissions.ask == []' "$ROOT/config/agents/claude/settings.json" >/dev/null \
  || fail 'Claude home template carries Git ask rules'
printf 'ok: developer Claude install, self-update ownership, legacy retirement, readiness and policy\n'
