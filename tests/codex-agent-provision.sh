#!/usr/bin/env bash
# Hermetic checks for the developer's self-updating Codex install and the managed approval policy.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
HOOK="$ROOT/config/agents/codex/provision.sh"
# The Git-mode cases run without sudo prompts; the default prompt mode is checked below.
export DEV_SUDO=yes
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
need() { command -v "$1" >/dev/null 2>&1 || fail "missing test dependency: $1"; }
for command in jq sha256sum python3; do need "$command"; done
[ -x "$HOOK" ] || fail "Codex provision hook is not executable"
# Deny quoted Git tokens irrespective of whitespace or rule layout.
if grep -Eq "[\"']git[\"']" "$ROOT/config/agents/codex/rules/repo.rules"; then
  fail "Codex home rules carry a Git gate"
fi

tmp="$(mktemp -d "${TMPDIR:-/tmp}/subyard-codex-provision.XXXXXX")"
held=''
trap '[ -z "$held" ] || kill "$held" 2>/dev/null || true; rm -rf "$tmp"' EXIT
fake_bin="$tmp/fake-bin"
curl_log="$tmp/curl.log"
mkdir -p "$fake_bin" "$tmp/work" "$tmp/home"

fake_codex() { # <path> <version>
  mkdir -p "$(dirname "$1")"
  cat > "$1" <<EOF
#!/bin/sh
case "\$*" in
  --version) echo 'codex-cli $2' ;;
  'app-server --help') echo 'Codex app server help' ;;
  *) exit 64 ;;
esac
EOF
  chmod 0755 "$1"
}

# The official installer's layout, as `codex update` maintains it.
cat > "$tmp/install.sh" <<'INSTALLER'
set -eu
printf '%s %s %s\n' "$HOME" "${CODEX_NON_INTERACTIVE:-}" "${PATH%%:*}" >> "$CODEX_TEST_INSTALLER_LOG"
[ "$(wc -l < "$CODEX_TEST_INSTALLER_LOG")" -gt "${CODEX_TEST_INSTALLER_FAIL:-0}" ] || { echo 'installer refused' >&2; exit 7; }
release="$HOME/.codex/packages/standalone/releases/$CODEX_TEST_LATEST-x86_64-unknown-linux-musl"
mkdir -p "$release/bin" "$HOME/.local/bin"
cat > "$release/bin/codex" <<EOF
#!/bin/sh
case "\$*" in
  --version) echo 'codex-cli $CODEX_TEST_LATEST' ;;
  'app-server --help') exit ${CODEX_TEST_APP_SERVER_STATUS:-0} ;;
  *) exit 64 ;;
esac
EOF
chmod 0755 "$release/bin/codex"
ln -sfn "$release" "$HOME/.codex/packages/standalone/current"
ln -sfn "$HOME/.codex/packages/standalone/current/bin/codex" "$HOME/.local/bin/codex"
INSTALLER

cat > "$fake_bin/curl" <<'CURL'
#!/usr/bin/env bash
set -euo pipefail
out='' url='' arguments="$*"
while [ "$#" -gt 0 ]; do
  case "$1" in
    --output|-o) out="$2"; shift 2 ;;
    --proto|--proto-redir|--retry|--retry-max-time|--connect-timeout|--max-time) shift 2 ;;
    --*) shift ;;
    *) url="$1"; shift ;;
  esac
done
[ -n "$out" ] && [ -n "$url" ]
printf '%s\n' "$url" >> "$CODEX_TEST_CURL_LOG"
[ "$url" = https://chatgpt.com/codex/install.sh ] || exit 90
# curl's own bounded retries cover transient failures and Retry-After.
case "$arguments" in *'--retry 5 --retry-all-errors --retry-max-time 120'*) ;; *) exit 91 ;; esac
[ "${CODEX_TEST_DOWNLOAD_FAIL:-0}" = 0 ] || exit 22
cp -- "$CODEX_TEST_INSTALLER" "$out"
CURL
cat > "$fake_bin/bwrap" <<'BWRAP'
#!/usr/bin/env bash
[ -f "$CODEX_TEST_BWRAP_READY" ] || exit 1
case "$*" in
  --version) printf 'bubblewrap 0.11.0\n' ;;
  # A bind of / covers mounts that can go away during the probe.
  *'--ro-bind / /'*)
    printf 'bwrap: Unable to apply mount flags: remount "/newroot/run/user/1000": Invalid argument\n' >&2; exit 1 ;;
  '--unshare-user --unshare-net '*' -- /usr/bin/true')
    [ "${CODEX_TEST_BWRAP_PROBE_FAIL:-0}" = 0 ] \
      || { printf 'bwrap: setting up uid map: Permission denied\n' >&2; exit 1; } ;;
  *) exit 2 ;;
esac
BWRAP
cat > "$fake_bin/apt-get" <<'APT'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> "$CODEX_TEST_APT_LOG"
[ "${CODEX_TEST_APT_FAIL:-0}" = 0 ] || exit 1
case "$*" in
  'update -qq') ;;
  'install -y -qq --no-install-recommends bubblewrap') touch "$CODEX_TEST_BWRAP_READY" ;;
  *) exit 90 ;;
esac
APT
# The pauses between installer runs prove nothing here.
printf '#!/bin/sh\nexit 0\n' > "$fake_bin/sleep"
chmod +x "$fake_bin/curl" "$fake_bin/bwrap" "$fake_bin/apt-get" "$fake_bin/sleep"
original_path="$PATH"
export CODEX_TEST_CURL_LOG="$curl_log" CODEX_TEST_INSTALLER="$tmp/install.sh" CODEX_TEST_LATEST=0.150.0
export CODEX_TEST_INSTALLER_LOG="$tmp/installer.log" CODEX_TEST_BWRAP_READY="$tmp/bwrap-ready"
export CODEX_TEST_APT_LOG="$tmp/apt.log" CODING_TOOL_GIT_APPROVAL=prompt
# Running Codex clients of the caller must not decide when fixture installs go.
export CODEX_TEST_PROCESS_NAME="codex-fixture-$$"
touch "$CODEX_TEST_BWRAP_READY"
fetch_count() { if [ -f "$curl_log" ]; then wc -l < "$curl_log"; else printf '0\n'; fi; }
installer_runs() { if [ -f "$CODEX_TEST_INSTALLER_LOG" ]; then wc -l < "$CODEX_TEST_INSTALLER_LOG"; else printf '0\n'; fi; }

run_hook() { # <root> [environment assignments...]; the developer home is <root>/home/dev
  local install_root="$1"
  shift
  mkdir -p "$install_root/home/dev"
  env PATH="$fake_bin:$original_path" HOME="$tmp/home" TMPDIR="$tmp/work" \
    CODEX_TEST_ALLOW_NON_ROOT=1 \
    DEV_USER="$(id -un)" \
    CODEX_DEV_HOME="$install_root/home/dev" \
    CODEX_INSTALL_ROOT="$install_root/opt/subyard/codex" \
    CODEX_BIN_LINK="$install_root/usr/local/bin/codex" \
    CODEX_CHECK_PATH="$install_root/usr/local/bin/codex-policy-check" \
    CODEX_REQUIREMENTS_PATH="$install_root/etc/codex/requirements.toml" \
    "$@" bash -euo pipefail -s < "$HOOK"
}
check_as_dev() { PATH="$fake_bin:$original_path" "$1/usr/local/bin/codex-policy-check"; }

# A fresh yard gets the latest release from the official installer, run as the developer.
root="$tmp/install"
dev_home="$root/home/dev"
command="$dev_home/.local/bin/codex"
check="$root/usr/local/bin/codex-policy-check"
requirements="$root/etc/codex/requirements.toml"
git_policy="$(dirname "$requirements")/50-subyard-git-approval.rules.inc"
sudo_policy="$(dirname "$requirements")/51-subyard-sudo-approval.rules.inc"
hook_policy="$(dirname "$requirements")/49-subyard-approval-hook.toml"
mkdir -p "$dev_home/.codex"
printf '{"tokens":"yard-local-sentinel"}\n' > "$dev_home/.codex/auth.json"
auth_before="$(sha256sum "$dev_home/.codex/auth.json" | cut -d' ' -f1)"
run_hook "$root" >"$tmp/fresh.out"
[ "$(fetch_count)" -eq 1 ] || fail "fresh install did not download the official installer once"
[ "$(cat "$CODEX_TEST_INSTALLER_LOG")" = "$dev_home 1 $dev_home/.local/bin" ] \
  || fail "the installer did not run non-interactively in the developer's home with its command on PATH"
[ "$("$command" --version)" = 'codex-cli 0.150.0' ] || fail "fresh install reports the wrong version"
grep -Fxq "Installed Codex at $command; it updates itself" "$tmp/fresh.out" || fail "fresh install was not reported"
[ ! -e "$root/usr/local/bin/codex" ] && [ ! -e "$root/opt" ] || fail "fresh install created a root-owned command"
[ "$(check_as_dev "$root")" = 'codex 0.150.0 ready' ] || fail "check rejected the developer's Codex"
python3 - "$requirements" <<'PY'
import pathlib, shlex, sys, tomllib
path = pathlib.Path(sys.argv[1])
policy = tomllib.loads(path.read_text())
# Codex's own update check stays on.
assert 'check_for_update_on_startup' not in policy, policy
assert policy['features']['hooks'] is True
assert policy['hooks']['managed_dir'] == str(path.parent)
group, = policy['hooks']['PreToolUse']
assert group['matcher'] == 'Bash'
hook, = group['hooks']
assert hook['type'] == 'command' and hook['timeout'] == 3
assert shlex.split(hook['command']) == [str(path.parent / 'subyard-git-approval-hook'), '--plain', '--policies',
    str(path.parent / '50-subyard-git-approval.rules.inc'), str(path.parent / '51-subyard-sudo-approval.rules.inc')]
assert policy['allowed_approval_policies'] == ['on-request']
assert policy['allowed_approvals_reviewers'] == ['user']
rule, = policy['rules']['prefix_rules']
assert rule['pattern'] == [{'token': 'git'}, {'any_of': ['commit', 'push']}]
assert rule['decision'] == 'prompt'
PY
[ "$(sha256sum "$dev_home/.codex/auth.json" | cut -d' ' -f1)" = "$auth_before" ] \
  || fail "provision changed yard-local Codex authorization"

# Provisioning never updates an installed Codex from outside: Codex's own updater owns the version.
export CODEX_TEST_LATEST=0.151.0
run_hook "$root" >"$tmp/rerun.out"
[ "$(fetch_count)" -eq 1 ] && [ "$(installer_runs)" -eq 1 ] || fail "rerun contacted the network or ran the installer"
[ "$("$command" --version)" = 'codex-cli 0.150.0' ] || fail "rerun changed the installed version"
grep -Fxq "Codex at $command updates itself" "$tmp/rerun.out" || fail "rerun was not reported"
# A version Codex's updater installed later is ready as it is.
fake_codex "$dev_home/.codex/packages/standalone/releases/0.152.0-x86_64-unknown-linux-musl/bin/codex" 0.152.0
ln -sfn "$dev_home/.codex/packages/standalone/releases/0.152.0-x86_64-unknown-linux-musl" \
  "$dev_home/.codex/packages/standalone/current"
[ "$(check_as_dev "$root")" = 'codex 0.152.0 ready' ] || fail "check rejected a self-updated Codex"

# Bubblewrap is reconciled on every run, before and independent of the installer.
rm "$CODEX_TEST_BWRAP_READY"
if check_as_dev "$root" >/dev/null 2>&1; then fail "missing bubblewrap dependency passed readiness"; fi
run_hook "$root" >/dev/null
[ -f "$CODEX_TEST_BWRAP_READY" ] || fail "provisioning did not repair bubblewrap"
[ "$(wc -l < "$CODEX_TEST_APT_LOG")" -eq 2 ] || fail "dependency repair did not install only bubblewrap"
if CODEX_TEST_BWRAP_PROBE_FAIL=1 check_as_dev "$root" >/dev/null 2>"$tmp/bwrap.err"; then
  fail "bubblewrap version passed readiness with a broken sandbox"
fi
grep -Fq 'could not create the developer sandbox: bwrap: setting up uid map: Permission denied;' "$tmp/bwrap.err" \
  || fail "the check did not report bubblewrap's own error"
rm "$CODEX_TEST_BWRAP_READY"
rm "$requirements"
if run_hook "$root" CODEX_TEST_APT_FAIL=1 >/dev/null 2>&1; then
  fail "failed sandbox dependency installation unexpectedly succeeded"
fi
# The approval policy precedes package installation and every download.
[ -f "$requirements" ] || fail "failed dependency repair left no approval requirements"
touch "$CODEX_TEST_BWRAP_READY"

# Apply off to a previously managed prompt policy, then restore prompt.
cp "$check" "$tmp/prompt-check"
run_hook "$root" CODING_TOOL_GIT_APPROVAL=off >/dev/null
python3 - "$requirements" <<'PY'
import pathlib, sys, tomllib
policy = tomllib.loads(pathlib.Path(sys.argv[1]).read_text())
# The agent process hook is independent of the approval hook.
hooks = policy.pop('hooks')
assert hooks.pop('SessionStart') and hooks == {'managed_dir': str(pathlib.Path(sys.argv[1]).parent)}, hooks
assert policy == {'allowed_approval_policies': ['on-request'], 'allowed_approvals_reviewers': ['user'],
    'features': {'hooks': True}}, policy
PY
[ "$(stat -c '%a' "$requirements")" = 644 ] || fail "off-mode requirements mode drifted"
[ ! -e "$git_policy" ] && [ ! -e "$hook_policy" ] || fail "off mode kept Git rules or the hook registration"
check_as_dev "$root" >/dev/null || fail "off-mode readiness failed"
if PATH="$fake_bin:$original_path" "$tmp/prompt-check" >/dev/null 2>&1; then
  fail "prompt-mode readiness accepted off-mode requirements"
fi
if run_hook "$root" CODING_TOOL_GIT_APPROVAL=sometimes >/dev/null 2>"$tmp/mode.err"; then
  fail "invalid approval mode accepted"
fi
grep -Fq 'CODING_TOOL_GIT_APPROVAL must be prompt or off' "$tmp/mode.err" || fail "invalid mode was not named"
run_hook "$root" >/dev/null
grep -Fq 'decision = "prompt"' "$requirements" || fail "prompt mode was not restored"

# Seed pre-split requirements with no fragments.
cp "$requirements" "$tmp/git-prompt-requirements"
sed -i \
  -e '/^prefix_rules = \[/a\  { pattern = [{ token = "sudo" }], decision = "prompt" },' \
  -e "s|^command = .*|command = \"$(dirname "$requirements")/subyard-git-approval-hook --plain git sudo\"|" \
  "$requirements"
rm -f "$git_policy" "$hook_policy"
run_hook "$root" DEV_SUDO=prompt >/dev/null
python3 - "$requirements" "$git_policy" "$sudo_policy" "$hook_policy" <<'PY'
import pathlib, shlex, sys, tomllib
path, git, sudo, registration = map(pathlib.Path, sys.argv[1:])
policy = tomllib.loads(path.read_text())
rules = policy['rules']['prefix_rules']
def fragment(path):
    return tomllib.loads('rules = [\n' + path.read_text() + ']\n')['rules']
assert rules == fragment(git) + fragment(sudo)
assert [rule['pattern'] for rule in fragment(sudo)] == [
    [{'token': name}] for name in ('sudo', 'su', 'doas', 'pkexec', 'sudoedit', 'run0')]
assert {rule['decision'] for rule in rules} == {'prompt'}
assert policy['hooks'].pop('SessionStart')
assert policy['hooks'] == tomllib.loads(registration.read_text())['hooks']
hook, = policy['hooks']['PreToolUse'][0]['hooks']
assert shlex.split(hook['command']) == [str(path.parent / 'subyard-git-approval-hook'),
    '--plain', '--policies', str(git), str(sudo)]
PY
installed="$(stat -c '%i:%Y' "$requirements" "$git_policy" "$sudo_policy" "$hook_policy")"
run_hook "$root" DEV_SUDO=prompt >/dev/null
[ "$(stat -c '%i:%Y' "$requirements" "$git_policy" "$sudo_policy" "$hook_policy")" = "$installed" ] \
  || fail "repeat provision rewrote the approval policies"
mv "$sudo_policy" "$tmp/sudo-policy"
if check_as_dev "$root" >/dev/null 2>"$tmp/sudo.err"; then fail "missing sudo policy passed readiness"; fi
grep -Fq 'managed sudo approval policy is missing' "$tmp/sudo.err"
(unset DEV_SUDO; run_hook "$root" CODING_TOOL_GIT_APPROVAL=off >/dev/null)
[ ! -e "$git_policy" ] || fail "sudo-only mode kept Git rules"
cmp "$sudo_policy" "$tmp/sudo-policy"
check_as_dev "$root" >/dev/null
# 0 and 1 are deprecated aliases of no and yes.
for sudo_mode in yes no 1 0; do
  run_hook "$root" DEV_SUDO="$sudo_mode" >/dev/null
  [ ! -e "$sudo_policy" ] || fail "disabled sudo policy was retained"
  cmp "$requirements" "$tmp/git-prompt-requirements" || fail "DEV_SUDO=$sudo_mode changed the requirements"
done
if run_hook "$root" DEV_SUDO=true CODING_TOOL_GIT_APPROVAL=sometimes >/dev/null 2>"$tmp/sudo-mode.err"; then
  fail "unsupported DEV_SUDO value accepted"
fi
grep -Fq 'DEV_SUDO must be yes, no or prompt' "$tmp/sudo-mode.err" || fail "invalid DEV_SUDO was not named"
grep -Fq 'CODING_TOOL_GIT_APPROVAL must be prompt or off' "$tmp/sudo-mode.err" \
  || fail "invalid Git mode was not reported with the DEV_SUDO refusal"

# Readiness checks the helper independently of its requirements registration.
git_hook="$(dirname "$requirements")/subyard-git-approval-hook"
mv "$git_hook" "$tmp/expected-git-hook"
if check_as_dev "$root" >/dev/null 2>"$tmp/hook-drift.err"; then fail "missing Git hook passed readiness"; fi
grep -Fq 'managed approval hook is missing' "$tmp/hook-drift.err"
run_hook "$root" >/dev/null
cmp "$git_hook" "$tmp/expected-git-hook" || fail "Git hook was not repaired"
# Missing, modified and writable requirements fail readiness and reconcile on rerun.
cp "$requirements" "$tmp/expected-requirements"
for drift in missing policy permissions directory; do
  case "$drift" in
    missing) rm "$requirements" ;;
    policy) printf '\nallowed_extra = true\n' >> "$requirements" ;;
    permissions) chmod 0666 "$requirements" ;;
    directory) chmod 0777 "$(dirname "$requirements")" ;;
  esac
  if check_as_dev "$root" >/dev/null 2>&1; then fail "$drift requirements drift passed readiness"; fi
  run_hook "$root" >/dev/null
  cmp "$requirements" "$tmp/expected-requirements" || fail "requirements were not repaired"
done

# Independent refusals are all reported, in order.
mv "$requirements" "$requirements.saved"
mv "$command" "$command.saved"
if check_as_dev "$root" >"$tmp/refusals.out" 2>"$tmp/refusals.err"; then fail "readiness passed with refusals"; fi
grep -Fq ' ready' "$tmp/refusals.out" && fail "refused readiness still reported ready"
sed -e 's/^codex-policy-check: //' -e 's/;.*//' "$tmp/refusals.err" > "$tmp/refusals.actual"
cat > "$tmp/refusals.expected" <<REFUSALS
managed approval requirements are missing
codex is not installed in $dev_home/.local/bin
REFUSALS
diff "$tmp/refusals.expected" "$tmp/refusals.actual" >&2 || fail "refusals are incomplete or out of order"
mv "$command.saved" "$command"
mv "$requirements.saved" "$requirements"
CODEX_TEST_APP_SERVER_STATUS=1 run_hook "$tmp/no-app-server" >/dev/null 2>&1 \
  && fail "an installed Codex without app-server was accepted"

# A root-owned install from an earlier release moves to the developer's own install. While a
# Codex client runs, the release tree stays until a later provisioning.
legacy="$tmp/legacy"
lock='check_for_update_on_startup = false'
seed_legacy() { # <root> <version>...
  local base="$1" version
  shift
  for version in "$@"; do
    fake_codex "$base/opt/subyard/codex/releases/$version/bin/codex" "$version"
  done
  mkdir -p "$base/usr/local/bin"
  ln -sfn "releases/$1/bin/codex" "$base/opt/subyard/codex/codex"
  ln -sfn "$base/opt/subyard/codex/codex" "$base/usr/local/bin/codex"
}
assert_retired() { # <root> <label>
  [ ! -e "$1/usr/local/bin/codex" ] && [ ! -L "$1/usr/local/bin/codex" ] || fail "$2: the root-owned command was kept"
  [ ! -e "$1/opt/subyard/codex" ] || fail "$2: the unused root-owned install was kept"
}
seed_legacy "$legacy" 0.148.0 0.147.0
cp /bin/sleep "$tmp/$CODEX_TEST_PROCESS_NAME"
"$tmp/$CODEX_TEST_PROCESS_NAME" 300 &
held=$!
mkdir -p "$legacy/opt/subyard/codex/releases/.stage.interrupted"
# The 0.37.0 requirements carried the update lock as a top-level key.
mkdir -p "$legacy/etc/codex"
printf '# Managed by Subyard Codex provision.\nallowed_approval_policies = ["on-request"]\nallowed_approvals_reviewers = ["user"]\n%s\n' \
  "$lock" > "$legacy/etc/codex/requirements.toml"
export CODEX_TEST_LATEST=0.150.0
: > "$CODEX_TEST_INSTALLER_LOG"
run_hook "$legacy" >"$tmp/legacy.out"
[ "$("$legacy/home/dev/.local/bin/codex" --version)" = 'codex-cli 0.150.0' ] || fail "upgrade did not install the developer's Codex"
[ ! -e "$legacy/usr/local/bin/codex" ] && [ ! -L "$legacy/usr/local/bin/codex" ] || fail "upgrade kept the root-owned command"
grep -Fq "$lock" "$legacy/etc/codex/requirements.toml" && fail "upgrade kept the update lock"
[ -x "$legacy/opt/subyard/codex/releases/0.148.0/bin/codex" ] || fail "upgrade removed the release tree while a Codex client runs"
grep -Fq "Kept $legacy/opt/subyard/codex while a Codex client runs" "$tmp/legacy.out" \
  || fail "the kept release tree was not reported"
[ "$(check_as_dev "$legacy")" = 'codex 0.150.0 ready' ] || fail "upgraded yard failed readiness"
kill "$held"
wait "$held" 2>/dev/null || true
held=''
run_hook "$legacy" >/dev/null
assert_retired "$legacy" 'later run'
[ "$(installer_runs)" -eq 1 ] || fail "a later provisioning ran the installer again"
# A bare binary from the earliest releases goes the same way; a foreign command stays.
bare="$tmp/bare"
fake_codex "$bare/opt/subyard/codex/codex" 0.140.0
mkdir -p "$bare/usr/local/bin"
printf '#!/bin/sh\n' > "$bare/usr/local/bin/codex"
run_hook "$bare" >/dev/null
[ ! -e "$bare/opt/subyard/codex" ] || fail "the bare binary was kept"
[ "$(cat "$bare/usr/local/bin/codex")" = '#!/bin/sh' ] || fail "a foreign command was changed"
# Cleanup keeps unknown release-tree entries and never follows a redirected root.
unknown="$tmp/unknown-entries"
seed_legacy "$unknown" 0.148.0
mkdir -p "$unknown/opt/subyard/codex/releases/operator-notes"
run_hook "$unknown" >/dev/null
[ -d "$unknown/opt/subyard/codex/releases/operator-notes" ] || fail "cleanup removed an unrelated directory"
[ ! -e "$unknown/opt/subyard/codex/releases/0.148.0" ] || fail "cleanup kept an unused release beside an unknown entry"
redirected="$tmp/redirected"
seed_legacy "$redirected" 0.148.0
mv "$redirected/opt/subyard/codex" "$tmp/codex-elsewhere"
ln -s "$tmp/codex-elsewhere" "$redirected/opt/subyard/codex"
run_hook "$redirected" >"$tmp/redirected.out"
[ -x "$tmp/codex-elsewhere/releases/0.148.0/bin/codex" ] || fail "cleanup followed a redirected installation root"
grep -Fq "Left $redirected/opt/subyard/codex unchanged" "$tmp/redirected.out" || fail "the redirected root was not reported"
# A developer copy is never replaced or removed; the earlier install still goes.
own="$tmp/own"
seed_legacy "$own" 0.148.0
fake_codex "$own/home/dev/.codex/packages/standalone/releases/0.152.0-x86_64-unknown-linux-musl/bin/codex" 0.152.0
mkdir -p "$own/home/dev/.local/bin"
ln -s "$own/home/dev/.codex/packages/standalone/releases/0.152.0-x86_64-unknown-linux-musl/bin/codex" "$own/home/dev/.local/bin/codex"
count="$(installer_runs)"
run_hook "$own" >/dev/null
[ "$(installer_runs)" -eq "$count" ] || fail "provisioning ran the installer over a developer Codex"
[ "$(readlink "$own/home/dev/.local/bin/codex")" = "$own/home/dev/.codex/packages/standalone/releases/0.152.0-x86_64-unknown-linux-musl/bin/codex" ] \
  || fail "provisioning changed the developer Codex"
assert_retired "$own" 'developer copy'
# A developer copy that does not answer stays as it is and fails provisioning.
broken="$tmp/broken-dev"
mkdir -p "$broken/home/dev/.local/bin"
printf '#!/bin/sh\nexit 1\n' > "$broken/home/dev/.local/bin/codex"
chmod 0755 "$broken/home/dev/.local/bin/codex"
if run_hook "$broken" >/dev/null 2>"$tmp/broken.err"; then fail "a developer Codex that does not answer passed"; fi
grep -Fq "codex at $broken/home/dev/.local/bin/codex does not answer --version; run yard init" "$tmp/broken.err" \
  || fail "the broken developer Codex was not named"
[ "$(cat "$broken/home/dev/.local/bin/codex")" = $'#!/bin/sh\nexit 1' ] || fail "provisioning changed a broken developer Codex"
# The installed check takes its identity from the provisioned account, never the environment.
grep -q 'CHECK_DEV_USER' "$broken/usr/local/bin/codex-policy-check" && fail "the check reads its identity from the environment"
grep -Fxq "dev_uid=$(id -u)" "$broken/usr/local/bin/codex-policy-check" || fail "the check is not bound to the numeric account"
# A file the developer put at the command path stays, even when it is not executable.
mkdir -p "$tmp/plain/home/dev/.local/bin"
printf 'notes\n' > "$tmp/plain/home/dev/.local/bin/codex"
count="$(installer_runs)"
if run_hook "$tmp/plain" >/dev/null 2>&1; then fail "a non-executable developer file passed"; fi
[ "$(installer_runs)" -eq "$count" ] && [ "$(cat "$tmp/plain/home/dev/.local/bin/codex")" = notes ] \
  || fail "provisioning replaced a developer file at the command path"
# Each probe is its own refusal; a Codex that answers without a version fails readiness.
mkdir -p "$tmp/silent/home/dev/.local/bin"
printf '#!/bin/sh\nexit 0\n' > "$tmp/silent/home/dev/.local/bin/codex"
chmod 0755 "$tmp/silent/home/dev/.local/bin/codex"
if run_hook "$tmp/silent" >/dev/null 2>"$tmp/silent.err"; then fail "a Codex without a version passed"; fi
grep -Fq 'does not answer --version' "$tmp/silent.err" || fail "the missing version was not named"
if grep -Fq 'offers no app-server' "$tmp/silent.err"; then fail "a working app-server was refused"; fi
if check_as_dev "$broken" >/dev/null 2>"$tmp/probes.err"; then fail "a broken Codex passed readiness"; fi
grep -Fq 'does not answer --version' "$tmp/probes.err" && grep -Fq 'offers no app-server' "$tmp/probes.err" \
  || fail "independent Codex probe refusals were not all reported"
# A developer link that leads into the earlier install keeps that install.
through="$tmp/through"
seed_legacy "$through" 0.148.0
mkdir -p "$through/home/dev/.local/bin"
ln -s "$through/usr/local/bin/codex" "$through/home/dev/.local/bin/codex"
run_hook "$through" >"$tmp/through.out"
[ -x "$through/opt/subyard/codex/releases/0.148.0/bin/codex" ] && [ -L "$through/usr/local/bin/codex" ] \
  || fail "retirement broke a developer link into the earlier install"
grep -Fq "Kept the root-owned Codex: $through/home/dev/.local/bin/codex leads into" "$tmp/through.out" \
  || fail "the developer link into the earlier install was not reported"
# The earlier install stays until its replacement passes the check.
seed_legacy "$tmp/unready" 0.148.0
if run_hook "$tmp/unready" CODEX_TEST_APP_SERVER_STATUS=1 >/dev/null 2>&1; then fail "an unready installed Codex passed"; fi
[ -x "$tmp/unready/opt/subyard/codex/releases/0.148.0/bin/codex" ] && [ -L "$tmp/unready/usr/local/bin/codex" ] \
  || fail "retirement ran before the replacement passed the check"
# A failed install fails provisioning and leaves the earlier install for the next run.
offline="$tmp/offline"
seed_legacy "$offline" 0.148.0
if run_hook "$offline" CODEX_TEST_DOWNLOAD_FAIL=1 >/dev/null 2>"$tmp/offline.err"; then
  fail "upgrade passed without a developer Codex"
fi
grep -Fxq 'Codex provision: installer download from https://chatgpt.com/codex/install.sh failed' "$tmp/offline.err" \
  || fail "the failed download was not named"
[ -x "$offline/opt/subyard/codex/releases/0.148.0/bin/codex" ] && [ -L "$offline/usr/local/bin/codex" ] \
  || fail "a failed install touched the earlier install"
[ -f "$offline/etc/codex/requirements.toml" ] || fail "a failed install left no approval requirements"
run_hook "$offline" >/dev/null
assert_retired "$offline" 'next run'
# The installer runs up to three times; its last failure fails provisioning.
: > "$CODEX_TEST_INSTALLER_LOG"
if run_hook "$tmp/installer-broken" CODEX_TEST_INSTALLER_FAIL=3 >/dev/null 2>"$tmp/installer.err"; then
  fail "a failing installer was accepted"
fi
[ "$(installer_runs)" -eq 3 ] || fail "a failing installer did not run three times"
grep -Fxq 'Codex provision: the official installer failed with status 7' "$tmp/installer.err" \
  || fail "the failed installer was not reported"
: > "$CODEX_TEST_INSTALLER_LOG"
run_hook "$tmp/installer-recovers" CODEX_TEST_INSTALLER_FAIL=2 >/dev/null 2>"$tmp/installer.err" \
  || fail "provisioning gave up although the third installer run succeeded"
[ "$(installer_runs)" -eq 3 ] || fail "a passed installer ran again"

# Existing operator-managed requirements and checks are never overwritten; preflight reports
# every refusal in order and changes nothing.
policy_conflict="$tmp/policy-conflict"
mkdir -p "$policy_conflict/etc/codex" "$policy_conflict/usr/local/bin"
printf 'allowed_approval_policies = ["never"]\n' > "$policy_conflict/etc/codex/requirements.toml"
cp "$policy_conflict/etc/codex/requirements.toml" "$tmp/operator-policy"
printf '#!/bin/sh\n' > "$policy_conflict/usr/local/bin/codex-policy-check"
count="$(fetch_count)"
if run_hook "$policy_conflict" CODING_TOOL_GIT_APPROVAL=sometimes >/dev/null 2>"$tmp/preflight.err"; then
  fail "preflight refusals were accepted"
fi
sed -e 's/^Codex provision: //' -e "s|$policy_conflict||" -e 's/ — .*//' "$tmp/preflight.err" > "$tmp/preflight.actual"
cat > "$tmp/preflight.expected" <<'REFUSALS'
CODING_TOOL_GIT_APPROVAL must be prompt or off
/usr/local/bin/codex-policy-check is managed by another install
/etc/codex/requirements.toml is managed by another policy
REFUSALS
diff "$tmp/preflight.expected" "$tmp/preflight.actual" >&2 || fail "preflight refusals are incomplete or out of order"
cmp "$policy_conflict/etc/codex/requirements.toml" "$tmp/operator-policy" || fail "operator policy changed on refusal"
[ "$(fetch_count)" -eq "$count" ] || fail "preflight refusal fetched before failing"
[ ! -e "$policy_conflict/home/dev/.local" ] || fail "preflight refusal installed Codex"

# Hermetic callers without an explicit fixture home must never reach the caller's own home.
if env PATH="$fake_bin:$original_path" HOME="$tmp/home" CODEX_TEST_ALLOW_NON_ROOT=1 DEV_USER="$(id -un)" \
  CODEX_INSTALL_ROOT="$tmp/nohome/opt" CODEX_BIN_LINK="$tmp/nohome/codex" CODEX_CHECK_PATH="$tmp/nohome/check" \
  CODEX_REQUIREMENTS_PATH="$tmp/nohome/etc/requirements.toml" bash -s < "$HOOK" >/dev/null 2>"$tmp/nohome.err"; then
  fail "provision without a developer home succeeded"
fi
grep -Fq 'could not resolve the home directory' "$tmp/nohome.err" || fail "missing developer home was not named"
[ ! -e "$tmp/home/.local" ] || fail "provision reached the caller's home"

# Production invocation is root-only.
nonroot_err="$tmp/nonroot.err"
if [ "$(id -u)" -eq 0 ]; then
  need setpriv
  if env -u CODEX_TEST_ALLOW_NON_ROOT \
    setpriv --reuid=65534 --regid=65534 --clear-groups bash -s < "$HOOK" >/dev/null 2>"$nonroot_err"; then
    fail "non-root provision unexpectedly succeeded"
  fi
elif env -u CODEX_TEST_ALLOW_NON_ROOT bash "$HOOK" >/dev/null 2>"$nonroot_err"; then
  fail "non-root provision unexpectedly succeeded"
fi
grep -Fq 'must run as root' "$nonroot_err" || fail "non-root refusal is unclear"
printf 'ok: developer Codex install, self-update ownership, legacy retirement and approval policy\n'
