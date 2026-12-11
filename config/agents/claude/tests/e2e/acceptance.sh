#!/usr/bin/env bash
# Native Claude CLI and root-managed policy. Run only through dev/agent-e2e.sh.
set -euo pipefail
[ "${SUBYARD_E2E_VM:-}" = 1 ] || exit 2
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../../.." && pwd)"
fixture="$(mktemp -d /tmp/subyard-claude-native.XXXXXX)"
trap 'rm -rf -- "$fixture"' EXIT
if [ "${1:-}" != --installed-policy ]; then
  if [ "${1:-}" = --install-only ]; then
    sudo -n env CODING_TOOL_GIT_APPROVAL=off bash "$ROOT/config/agents/claude/provision.sh"
  else
    sudo -n env CODING_TOOL_GIT_APPROVAL=prompt bash "$ROOT/config/agents/claude/provision.sh"
  fi
fi
if [ "${1:-}" = --install-only ]; then
  # The developer's own Claude, which updates itself in place.
  claude="$HOME/.local/bin/claude"
  version="$("$claude" --version)"
  "$claude" --help >/dev/null
  [ ! -e /usr/local/bin/claude ] && [ ! -e /opt/subyard/claude ]
  [ ! -e /etc/claude-code/managed-settings.d/48-subyard-update-lock.json ]
  instructions=/etc/claude-code/CLAUDE.md
  [ "$(stat -c '%a:%U:%G' "$instructions")" = 644:root:root ]
  grep -Fq 'Subyard Claude permission policy' "$instructions"
  before="$(readlink -f "$claude"; stat -c '%i:%Y' "$instructions")"
  sudo -n env CODING_TOOL_GIT_APPROVAL=off bash "$ROOT/config/agents/claude/provision.sh"
  [ "$before" = "$(readlink -f "$claude"; stat -c '%i:%Y' "$instructions")" ]
  claude-policy-check
  # Mode and content drift are separate findings, each repaired by provisioning.
  # The developer cannot read a 0600 root file, so that read failure is reported too.
  instructions_drift() { # expected findings...
    local finding
    if claude-policy-check 2>"$fixture/drift.err"; then
      printf 'FAIL: drifted managed instructions passed readiness\n' >&2
      exit 1
    fi
    for finding in "$@"; do grep -Fq "managed Claude instructions $finding" "$fixture/drift.err"; done
    [ "$(grep -c 'managed Claude instructions' "$fixture/drift.err")" = "$#" ]
    sudo -n env CODING_TOOL_GIT_APPROVAL=off bash "$ROOT/config/agents/claude/provision.sh"
    claude-policy-check
  }
  sudo -n chmod 0600 "$instructions"
  instructions_drift 'permissions drifted' 'could not be read'
  sudo -n sh -c 'printf "drift\n" >> /etc/claude-code/CLAUDE.md'
  instructions_drift 'content drifted'
  printf 'ok: developer Claude installation, repeat provision and instructions drift: %s\n' "$version"
  exit 0
fi
if ! python3 -m venv "$fixture/venv"; then
  sudo -n apt-get update -qq
  sudo -n apt-get install -y python3-venv
  python3 -m venv "$fixture/venv"
fi
"$fixture/venv/bin/pip" install --disable-pip-version-check -q claude-agent-sdk
result=0
if [ "${1:-}" = --installed-policy ] && [ "${PARITY_SUDO:-}" = 1 ]; then
  # The yard installed DEV_SUDO=prompt; check only the sudo prompts with the managed CLI.
  PARITY_CLAUDE_CLI="$HOME/.local/bin/claude" \
    "$fixture/venv/bin/python" -B "$ROOT/config/agents/claude/tests/e2e/permission-policy.py" \
    "$ROOT/config/agents/claude/settings.json" "$fixture/evidence-sudo" || result=$?
  for log in "$fixture"/evidence-sudo/*.jsonl; do
    [ ! -f "$log" ] || cat "$log"
  done
  exit "$result"
fi
"$fixture/venv/bin/python" -B "$ROOT/config/agents/claude/tests/e2e/permission-policy.py" \
  "$ROOT/config/agents/claude/settings.json" "$fixture/evidence" || result=$?
if [ "$result" = 0 ]; then
  PARITY_HOST_PROBE=1 \
    "$fixture/venv/bin/python" -B "$ROOT/config/agents/claude/tests/e2e/permission-policy.py" \
    "$ROOT/config/agents/claude/settings.json" "$fixture/evidence" || result=$?
fi
if [ "$result" = 0 ]; then
  # The SDK bundles its own CLI; yard sessions run the managed one.
  PARITY_CLAUDE_CLI="$HOME/.local/bin/claude" \
    "$fixture/venv/bin/python" -B "$ROOT/config/agents/claude/tests/e2e/permission-policy.py" \
    "$ROOT/config/agents/claude/settings.json" "$fixture/evidence-managed" || result=$?
fi
if [ "$result" = 0 ] && [ "${1:-}" != --installed-policy ]; then
  # Prompts off removes only the ask rules; restore the prompt fixture afterwards.
  sudo -n env CODING_TOOL_GIT_APPROVAL=off bash "$ROOT/config/agents/claude/provision.sh"
  claude-policy-check
  PARITY_GIT_APPROVAL=off PARITY_CLAUDE_CLI="$HOME/.local/bin/claude" \
    "$fixture/venv/bin/python" -B "$ROOT/config/agents/claude/tests/e2e/permission-policy.py" \
    "$ROOT/config/agents/claude/settings.json" "$fixture/evidence-off" || result=$?
  sudo -n env CODING_TOOL_GIT_APPROVAL=off DEV_SUDO=prompt bash "$ROOT/config/agents/claude/provision.sh"
  claude-policy-check
  PARITY_SUDO=1 PARITY_CLAUDE_CLI="$HOME/.local/bin/claude" \
    "$fixture/venv/bin/python" -B "$ROOT/config/agents/claude/tests/e2e/permission-policy.py" \
    "$ROOT/config/agents/claude/settings.json" "$fixture/evidence-sudo" || result=$?
  sudo -n env CODING_TOOL_GIT_APPROVAL=prompt bash "$ROOT/config/agents/claude/provision.sh"
  claude-policy-check
fi
# These logs contain only fixture commands and the synthetic loopback model exchange.
for log in "$fixture"/evidence/*.jsonl "$fixture"/evidence-managed/*.jsonl "$fixture"/evidence-off/*.jsonl \
  "$fixture"/evidence-sudo/*.jsonl; do
  [ ! -f "$log" ] || cat "$log"
done
exit "$result"
