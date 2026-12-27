#!/usr/bin/env bash
# Install Codex for the developer with its official installer when it is missing, and reconcile
# the managed approval policy without touching user authorization. Codex updates itself.
set -euo pipefail

# Releases before this one installed a root-owned package here, behind $BIN_LINK -> $RUNTIME_LINK.
# Provisioning removes it once the developer's own Codex works.
INSTALL_ROOT="${CODEX_INSTALL_ROOT:-/opt/subyard/codex}"
RELEASES_ROOT="$INSTALL_ROOT/releases"
RUNTIME_LINK="$INSTALL_ROOT/codex"
BIN_LINK="${CODEX_BIN_LINK:-/usr/local/bin/codex}"
CHECK_PATH="${CODEX_CHECK_PATH:-/usr/local/bin/codex-policy-check}"
REQUIREMENTS_PATH="${CODEX_REQUIREMENTS_PATH:-/etc/codex/requirements.toml}"
INSTALLER_URL=https://chatgpt.com/codex/install.sh
DEV_USER="${DEV_USER:-dev}"
DEV_UID="$(id -u -- "$DEV_USER" 2>/dev/null || true)"
# Any process whose executable has this name is a Codex client; hermetic tests name their own.
AGENT_PROCESS=codex
[ "$(id -u)" -eq 0 ] || [ "${CODEX_TEST_ALLOW_NON_ROOT:-0}" != 1 ] || AGENT_PROCESS="${CODEX_TEST_PROCESS_NAME:-codex}"
MANAGED_CHECK_MARKER='# Managed by Subyard Codex provision.'
PROCESSES=/usr/local/share/subyard/skills/subyard-cleanup/agent-processes.py
GIT_APPROVAL="${CODING_TOOL_GIT_APPROVAL:-prompt}"
DEV_SUDO="${DEV_SUDO:-prompt}"
# 0 and 1 are deprecated aliases of no and yes.
case "$DEV_SUDO" in 0) DEV_SUDO=no ;; 1) DEV_SUDO=yes ;; esac
# BEGIN generated Git approval hook
git_approval_hook() {
  cat <<'GIT_APPROVAL_HOOK'
#!/usr/bin/python3 -I
# Managed by Subyard Git approval provision.
"""Refuse a literal mention of a gated command unless the client's own prompt covers it.

Arguments name the gates: git (commit and push) and sudo (privilege escalation).
--plain selects the Codex rules, which require the whole command to be plain; without
it, the Claude rules check the plain prefix up to the first direct gated command.
"""

import collections
import json
import os
import posixpath
import re
import shlex
import sys

# A flat lexer: shell separators, comments and quoted words, without evaluating anything.
TOKEN = re.compile(r"""[^\S\n]+|\#[^\n]*|[;&|\n]+|[()`]|<{1,3}|>+|(?:'[^']*'|"(?:\\.|[^"\\])*"|\\.|[^\s'"`;&|()<>\\])+""", re.S)
ASSIGNMENT = re.compile(r"^[A-Za-z_][A-Za-z_0-9]*\+?=")
GIT_VALUE_OPTIONS = {"-C", "-c", "--git-dir", "--work-tree",
                     "--namespace", "--config-env", "--super-prefix"}
GIT_FLAGS = {"-p", "--paginate", "-P", "--no-pager", "--no-replace-objects",
             "--no-optional-locks", "--no-lazy-fetch", "--literal-pathspecs",
             "--glob-pathspecs", "--noglob-pathspecs", "--icase-pathspecs",
             "--bare", "--no-advice"}
ESCALATION = ("sudo", "su", "doas", "pkexec", "sudoedit", "run0")
GIT_ACTIONS = ("git commit", "git push")
RESERVED = {"!", "{", "}", "[[", "]]", "case", "coproc", "do", "done", "elif", "else", "esac",
            "fi", "for", "function", "if", "in", "select", "then", "time", "until", "while"}
# Commands that only print, search or list their arguments, so a mention there is text.
INERT = {"echo", "printf", "grep", "rg", "which", "type", "ls", "cat", "head", "tail", "wc",
         "cut", "uniq", "cd", "true"}
PLAIN_SEPARATORS = {";", "|", "&&", "||"}
# Codex runs a command with a glob, tilde, brace or escape without asking, so its plain words
# use only these characters outside quotes, and quotes without expansions or escapes.
CODEX_WORD = re.compile(r"""(?:[A-Za-z0-9_@%+=:,./-]|'[^'\n]*'|"[^"\\$`\n]*")+""")
RESCAN = re.compile(r"""[\s;&|()<>`$#'"\\]""")
# Larger commands are refused: scanning them could outlast the client's hook timeout.
MAX_COMMAND_BYTES = 256 * 1024
ANSI_C = re.compile(r"""(?<!\\)\$'((?:\\.|[^'\\])*)'""", re.S)
ANSI_C_ESCAPE = re.compile(r"\\(x[0-9A-Fa-f]{1,2}|u[0-9A-Fa-f]{1,4}|U[0-9A-Fa-f]{1,8}|[0-7]{1,3}|c.|.)", re.S)
ANSI_C_NAMED = {"a": "\a", "b": "\b", "e": "\x1b", "E": "\x1b", "f": "\f", "n": "\n",
                "r": "\r", "t": "\t", "v": "\v"}
# Brace expansion, option values and history expansion glue names to other text.
NAME_PARTS = re.compile(r"[{},=!]")


def git_action(words, start=0):
    """Return the subcommand git runs from words[start:]; ... marks one hidden by an expansion."""
    index = start
    while index < len(words):
        arg = words[index]
        index += 1
        if arg is None or "$" in arg or "`" in arg:
            return "..."
        if arg in GIT_VALUE_OPTIONS:
            index += 1
        elif not (arg in GIT_FLAGS or (
            "=" in arg and arg.partition("=")[0] in GIT_VALUE_OPTIONS | {"--exec-path"}
        )):
            return arg
    return None


def ansi_c(match):
    """Return a $'…' body with its escapes decoded, quoted again for shlex."""
    def decode(escape):
        code = escape[1]
        if code[0] in "xuU":
            value = chr(min(int(code[1:], 16), 0x10FFFF))
        elif code[0] in "01234567":
            value = chr(int(code, 8) & 0xFF)
        elif code[0] == "c" and len(code) == 2:
            value = chr(ord(code[1]) & 0x1F)
        else:
            value = ANSI_C_NAMED.get(code, code)
        return value
    # Bash ends the string at the first NUL, from \0, \x0, \u0000 or \c@ alike.
    return shlex.quote(ANSI_C_ESCAPE.sub(decode, match[1]).partition("\0")[0])


def unquote(raw):
    """Return the value of one shell word; $'…' is decoded and $"…" loses its prefix."""
    raw = ANSI_C.sub(ansi_c, raw)
    raw = re.sub(r"""(?<!\\)\$(?=["])""", "", raw)
    try:
        return "".join(shlex.split(raw, comments=False))
    except ValueError:
        return re.sub(r"""[\\'"]""", "", raw)


def names(value):
    """Return the command names a word spells, also inside braces, after = or !, or after -S."""
    parts = [value, *NAME_PARTS.split(value)]
    if value.startswith("-S"):
        # env -S takes its command in the same word.
        parts.append(value[2:])
    return {posixpath.basename(part) for part in parts}


def git_mention(run):
    """Return the git action that a git word in one command's words runs."""
    later, action = [None] * (len(run) + 1), None
    for index in range(len(run) - 1, -1, -1):
        action = f"git {run[index]}" if run[index] in ("commit", "push") else action
        later[index] = action
    for index, word in enumerate(run):
        if word is not None and "git" in names(word):
            action = git_action(run, index + 1)
            if action in ("commit", "push"):
                return f"git {action}"
            if action == "...":
                # An expansion hides the subcommand; a later literal commit or push counts.
                return later[index + 1]
    return None


def mention(text, gates):
    """Return the first gated command the text names anywhere, in any position."""
    pending = collections.deque([text])
    while pending:
        current = pending.popleft()
        run = []
        offset = 0
        while offset <= len(current):
            token = TOKEN.match(current, offset) if offset < len(current) else None
            raw = token[0] if token else ""
            if token is None or raw.isspace() and "\n" in raw or raw[0] in ";&|\n#":
                # The end of a command's words: name a git subcommand in them.
                found = "git" in gates and git_mention(run)
                if found:
                    return found
                run = []
                if token is None:
                    offset += 1
                    continue
                if raw[0] == "#":
                    pending.append(raw[1:])
            elif raw.isspace():
                pass
            elif raw[0] in "()`<>":
                run.append(None)
            else:
                value = unquote(raw)
                spelled = names(value)
                found = "sudo" in gates and next((n for n in ESCALATION if n in spelled), None)
                if found:
                    return found
                # Git runs git-commit and git-push from its exec path.
                found = "git" in gates and next((f"git {n[4:]}" for n in ("git-commit", "git-push")
                                                 if n in spelled), None)
                if found:
                    return found
                if len(value) < len(raw) and RESCAN.search(value):
                    pending.append(value)
                run.append(value)
            offset = token.end()
    return None


def native(text, gates, start=0):
    """Return the gated command text[start:] starts with literally, as the client's rules match it."""
    for name in (ESCALATION if "sudo" in gates else ()) + (GIT_ACTIONS if "git" in gates else ()):
        end = start + len(name)
        if text.startswith(name, start) and (end == len(text) or text[end] in " ;&|\n"):
            return name
    return None


def inert(segment):
    return segment.split(None, 1)[0] in INERT or segment == "git commit" or segment.startswith("git commit ")


def pipelines(command, gates, claude):
    """Split a plain command into pipelines of (text, direct) segments, or return None.

    Plain means simple commands of words joined by &&, ||, ; or |, with no expansion,
    redirect, grouping, newline or comment, and no reserved word or assignment first.
    Claude prompts once for a whole call, so its check ends at the first direct segment.
    """
    result, pipeline, offset = [], [], 0
    while True:
        while command.startswith((" ", "\t"), offset):
            offset += 1
        start = offset
        if claude and native(command, gates, start):
            return result + [pipeline + [(command[start:], True)]]
        words, separator = [], None
        while offset < len(command):
            token = TOKEN.match(command, offset)
            if token is None:
                return None
            raw = token[0]
            if raw in PLAIN_SEPARATORS:
                separator = raw
                break
            if raw.isspace():
                if raw.strip(" \t"):
                    return None
                offset = token.end()
                continue
            if raw[0] in "#;&|\n()`<>" or any(char in raw for char in "$`\n"):
                return None
            if not claude and not CODEX_WORD.fullmatch(raw):
                return None
            words.append(raw)
            offset = token.end()
        if not words or words[0] in RESERVED or ASSIGNMENT.match(words[0]):
            return None
        segment = command[start:offset].rstrip(" \t")
        pipeline.append((segment, bool(native(segment, gates))))
        if separator is None:
            return result + [pipeline]
        offset += len(separator)
        if separator != "|":
            result.append(pipeline)
            pipeline = []


def refused(command, gates, claude):
    """Return the mention that the client's own prompt does not cover, if any."""
    first = mention(command, gates)
    if not first:
        return None, True
    split = pipelines(command, gates, claude)
    if split is None:
        return first, False
    for pipeline in split:
        # A mention is text only when no command of its pipeline can run it.
        inert_pipeline = all(d or inert(s) for s, d in pipeline)
        for segment, direct in pipeline:
            found = not direct and mention(segment, gates)
            if found and not (inert_pipeline and inert(segment)):
                return found, True
    return None, True


def main():
    args = sys.argv[1:]
    if "--policies" in args:
        index = args.index("--policies")
        # Provision supplies the two paths under the client-owned managed directory.
        gates = {gate for gate, path in zip(("git", "sudo"), args[index + 1:], strict=True)
                 if os.path.isfile(path)}
        if not gates:
            return 0
        args = args[:index]
    else:
        # Existing sessions can still invoke the original registration.
        gates = {arg for arg in args if not arg.startswith("--")} or {"git"}
    codex = "--plain" in args
    command = json.load(sys.stdin)["tool_input"]["command"]
    if len(command.encode(errors="surrogatepass")) > MAX_COMMAND_BYTES:
        print(f"Approval refuses a command longer than {MAX_COMMAND_BYTES // 1024} KiB; "
              f"write long scripts to a file first.", file=sys.stderr)
        return 2
    action, plain = refused(command, gates, claude=not codex)
    if not action:
        return 0
    if codex and not plain:
        print(f"Approval requires `{action}` in a plain command: words joined only by "
              f"&&, ||, ; or |, without redirects, variables, substitutions or grouping.",
              file=sys.stderr)
    elif action.startswith("git "):
        print(f"Git approval requires a direct `{action}` command. "
              f"For another directory, use `cd <directory> && {action}`.",
              file=sys.stderr)
    else:
        print(f"Sudo approval requires a direct `{action}` command at the start of a command, "
              f"without a path, wrapper, keyword, substitution or nested shell.",
              file=sys.stderr)
    if not codex or plain:
        print("Another command may name it only in a plain command that starts with "
              + ", ".join(sorted(INERT)) + ".", file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main())
GIT_APPROVAL_HOOK
}
# Publish each file atomically and preserve an already converged inode.
publish_approval_file() {
  local path="$1" mode="$2" stage
  stage="$(mktemp "$(dirname "$path")/.approval.XXXXXX")"
  cat > "$stage"
  chmod "$mode" "$stage"
  if [ "$(id -u)" = 0 ]; then chown "$expected_owner" "$stage"; fi
  if [ -f "$path" ] && [ ! -L "$path" ] \
    && [ "$(stat -c '%a:%u:%g' "$path")" = "$mode:$expected_owner" ] && cmp -s "$stage" "$path"; then
    rm -f -- "$stage"
  else
    mv -fT -- "$stage" "$path"
  fi
}

reconcile_approval_file() {
  local path="$1" content="$2"
  if [ -n "$content" ]; then
    printf '%s\n' "$content" | publish_approval_file "$path" 644
  else
    rm -f -- "$path"
  fi
}

# Shared with Codex, which passes --plain; Claude needs no extra argument.
# shellcheck disable=SC2120
approval_command() {
  jq -n --args '$ARGS.positional | map(@sh) | join(" ")' -- \
    "$git_hook" "$@" --policies "$git_policy" "$sudo_policy"
}

# A content check can still run when permissions drifted.
approval_file_present() {
  local path="$1" expected="$2" mode="$3" label="$4"
  if [ -z "$expected" ]; then
    [ ! -e "$path" ] && [ ! -L "$path" ] || refuse "$label should be absent; run yard init"
  elif [ -f "$path" ] && [ ! -L "$path" ]; then
    [ "$(stat -c '%a:%u:%g' "$path" 2>/dev/null)" = "$mode:$expected_owner" ] \
      || refuse "$label permissions drifted; run yard init"
    return 0
  else
    refuse "$label is missing; run yard init"
  fi
  return 1
}

check_approval_hash() {
  local actual
  if approval_file_present "$1" "$2" "$3" "$4"; then
    if actual="$(sha256sum 2>/dev/null < "$1")"; then
      [ "${actual%% *}" = "$2" ] || refuse "$4 content drifted; run yard init"
    else
      refuse "$4 could not be read; run yard init"
    fi
  fi
}

check_git_approval_hook() {
  [ -x /usr/bin/python3 ] || refuse 'managed approval hook interpreter is missing; run yard init'
  # The generated policy check assigns the expected hash before calling this helper.
  # shellcheck disable=SC2154
  check_approval_hash "$git_hook" "$git_hook_sha" 755 'managed approval hook'
}
# END generated Git approval hook

git_approval_rules() {
  [ "$GIT_APPROVAL" = prompt ] || return 0
  printf '%s\n' "$MANAGED_CHECK_MARKER"
  cat <<'RULES'
  { pattern = [{ token = "git" }, { any_of = ["commit", "push"] }], decision = "prompt", justification = "Creating or amending commits and pushing require explicit operator approval." },
RULES
}

sudo_approval_rules() {
  [ "$DEV_SUDO" = prompt ] || return 0
  local command
  printf '%s\n' "$MANAGED_CHECK_MARKER"
  for command in sudo su doas pkexec sudoedit run0; do
    printf '  { pattern = [{ token = "%s" }], decision = "prompt", justification = "Privilege escalation requires explicit operator approval." },\n' "$command"
  done
}

approval_hook_requirements() {
  [ -n "$git_rules" ] || [ -n "$sudo_rules" ] || return 0
  cat <<REQUIREMENTS
$MANAGED_CHECK_MARKER

[features]
hooks = true

[hooks]
managed_dir = $(jq -n --arg path "$requirements_dir" '$path')

[[hooks.PreToolUse]]
matcher = "Bash"

[[hooks.PreToolUse.hooks]]
type = "command"
# Codex matches its prompt rules only against plain command sequences; the hook refuses the rest.
command = $(approval_command --plain)
timeout = 3
REQUIREMENTS
}

# Codex loads one system requirements file. Publish the native projection atomically.
requirements() {
  cat <<'REQUIREMENTS'
# Managed by Subyard Codex provision.
allowed_approval_policies = ["on-request"]
allowed_approvals_reviewers = ["user"]
REQUIREMENTS
  if [ -f "$hook_policy" ]; then
    printf '\n[rules]\nprefix_rules = [\n'
    local policy
    for policy in "$git_policy" "$sudo_policy"; do
      [ ! -f "$policy" ] || tail -n +2 -- "$policy"
    done
    printf ']\n'
    tail -n +2 -- "$hook_policy"
  else
    printf '\n[features]\nhooks = true\n\n[hooks]\nmanaged_dir = %s\n' "$(jq -n --arg path "$requirements_dir" '$path')"
  fi
  # The core skill delivers the script. A session starts normally while it is missing.
  cat <<REQUIREMENTS

[[hooks.SessionStart]]

[[hooks.SessionStart.hooks]]
type = "command"
command = "[ ! -r $PROCESSES ] || /usr/bin/python3 -IS $PROCESSES hook"
timeout = 5
REQUIREMENTS
}

die() { printf 'Codex provision: %s\n' "$*" >&2; exit 1; }
# The preflight changes nothing, so it reports every refusal in this order before stopping.
refusals=0
refuse() { printf 'Codex provision: %s\n' "$*" >&2; refusals=$((refusals + 1)); }

if [ "$(id -u)" -ne 0 ] && [ "${CODEX_TEST_ALLOW_NON_ROOT:-0}" != 1 ]; then
  refuse "must run as root"
fi

for path in "$INSTALL_ROOT" "$BIN_LINK" "$CHECK_PATH" "$REQUIREMENTS_PATH"; do
  case "$path" in /*) ;; *) refuse "install paths must be absolute" ;; esac
done
case "$DEV_USER" in ''|*[!A-Za-z0-9._-]*) refuse "DEV_USER is invalid" ;; esac
case "$GIT_APPROVAL" in prompt|off) ;; *) refuse "CODING_TOOL_GIT_APPROVAL must be prompt or off" ;; esac
case "$DEV_SUDO" in yes|no|prompt) ;; *) refuse "DEV_SUDO must be yes, no or prompt" ;; esac

for tool in curl jq sha256sum od stat timeout; do
  command -v "$tool" >/dev/null 2>&1 || refuse "$tool is required"
done
if [ "$(id -u)" -eq 0 ]; then
  command -v runuser >/dev/null 2>&1 || refuse "runuser is required"
fi

expected_owner="$(id -u):$(id -g)"
if [ "$(id -u)" -eq 0 ]; then expected_owner=0:0; fi
# Root provisioning resolves the account; hermetic non-root callers name their fixture home.
DEV_HOME=''
DEV_HOME_FIXTURE=''
if [ "$(id -u)" -eq 0 ]; then
  DEV_HOME="$(getent passwd "$DEV_USER" | cut -d: -f6 || true)"
elif [ "${CODEX_TEST_ALLOW_NON_ROOT:-0}" = 1 ]; then
  DEV_HOME="${CODEX_DEV_HOME:-}"
  DEV_HOME_FIXTURE="$DEV_HOME"
fi
case "$DEV_USER" in
  ''|*[!A-Za-z0-9._-]*) ;;
  *)
    case "$DEV_UID" in
      ''|*[!0-9]*) refuse "DEV_USER $DEV_USER does not exist" ;;
      0) refuse "DEV_USER must not be root" ;;
    esac
    case "$DEV_HOME" in
      /*) ;;
      *) refuse "could not resolve the home directory of $DEV_USER" ;;
    esac
    ;;
esac
# Codex lives in the developer's home, where its own updater replaces it in place.
COMMAND="$DEV_HOME/.local/bin/codex"

if [ -L "$CHECK_PATH" ] || { [ -e "$CHECK_PATH" ] && [ ! -f "$CHECK_PATH" ]; }; then
  refuse "$CHECK_PATH is not a managed regular file — leaving it unchanged"
elif [ -f "$CHECK_PATH" ] && ! grep -Fxq "$MANAGED_CHECK_MARKER" "$CHECK_PATH"; then
  refuse "$CHECK_PATH is managed by another install — leaving it unchanged"
fi
requirements_dir="$(dirname "$REQUIREMENTS_PATH")"
if [ -L "$requirements_dir" ] || { [ -e "$requirements_dir" ] && [ ! -d "$requirements_dir" ]; }; then
  refuse "$requirements_dir is not a regular directory — leaving it unchanged"
fi
hook_policy="$requirements_dir/49-subyard-approval-hook.toml"
git_policy="$requirements_dir/50-subyard-git-approval.rules.inc"
sudo_policy="$requirements_dir/51-subyard-sudo-approval.rules.inc"
for path in "$REQUIREMENTS_PATH" "$hook_policy" "$git_policy" "$sudo_policy"; do
  if [ -L "$path" ] || { [ -e "$path" ] && [ ! -f "$path" ]; }; then
    refuse "$path is not a managed regular file — leaving it unchanged"
  elif [ -f "$path" ] && ! grep -Fxq "$MANAGED_CHECK_MARKER" "$path"; then
    refuse "$path is managed by another policy — leaving it unchanged"
  fi
done
git_hook="$requirements_dir/subyard-git-approval-hook"
if [ "$GIT_APPROVAL" = prompt ] || [ "$DEV_SUDO" = prompt ]; then
  [ -x /usr/bin/python3 ] || refuse '/usr/bin/python3 is required for managed approval'
  if [ -L "$git_hook" ] || { [ -e "$git_hook" ] && [ ! -f "$git_hook" ]; }; then
    refuse 'managed approval hook is not a regular file'
  elif [ -f "$git_hook" ] && ! grep -Fxq '# Managed by Subyard Git approval provision.' "$git_hook"; then
    refuse 'existing approval hook belongs to another policy'
  fi
fi
[ "$refusals" = 0 ] || exit 1

git_rules="$(git_approval_rules)"
sudo_rules="$(sudo_approval_rules)"
hook_rules="$(approval_hook_requirements)"

install_requirements() {
  install -d -m 0755 "$requirements_dir"
  if [ "$(id -u)" -eq 0 ]; then chown 0:0 "$requirements_dir"; fi
  if [ -n "$hook_rules" ]; then
    git_approval_hook | publish_approval_file "$git_hook" 755
  fi
  reconcile_approval_file "$git_policy" "$git_rules"
  reconcile_approval_file "$sudo_policy" "$sudo_rules"
  reconcile_approval_file "$hook_policy" "$hook_rules"
  requirements | publish_approval_file "$REQUIREMENTS_PATH" 644
}

approval_hash() {
  [ -z "$1" ] || printf '%s\n' "$1" | sha256sum | cut -d' ' -f1
}

# Shared with the generated check, which embeds these functions: everything that runs the
# developer's Codex runs as the developer, in the developer's home, with one environment.
dev_uid="$DEV_UID" dev_user="$DEV_USER" dev_home="$DEV_HOME"
run_as_dev() {
  local -a command=(env -u CODEX_HOME -u XDG_CONFIG_HOME -u XDG_DATA_HOME -u XDG_CACHE_HOME -u XDG_STATE_HOME
    HOME="$dev_home" USER="$dev_user" LOGNAME="$dev_user" PATH="$dev_home/.local/bin:/usr/local/bin:/usr/bin:/bin" "$@")
  if [ "$(id -u)" = "$dev_uid" ]; then
    (cd / && "${command[@]}")
  else
    (cd / && runuser -u "$dev_user" -- "${command[@]}")
  fi
}
# A usable Codex answers its version and offers the app-server that Orca and the daemon run.
# shellcheck disable=SC2034 # agent_output is read by the generated check.
agent_answers() { # command; sets agent_output
  agent_output=''
  [ -x "$1" ] || return 1
  agent_output="$(run_as_dev timeout 30 "$1" --version 2>/dev/null)" && [ -n "${agent_output//[[:space:]]/}" ]
}
agent_app_server() { # command
  [ -x "$1" ] && run_as_dev timeout 30 "$1" app-server --help >/dev/null 2>&1
}

# Releases before this one installed a root-owned package behind $BIN_LINK -> $RUNTIME_LINK.
# Once the developer has Codex, the command goes at once and the package when no Codex runs.
legacy_command_ours() {
  [ -L "$BIN_LINK" ] && [ "$(readlink "$BIN_LINK")" = "$RUNTIME_LINK" ]
}

# Some process of the agent runs, whichever install it came from. Root reads every executable
# link, so a user process whose link root cannot read counts too; kernel threads have no command line.
# Returns 0 for a match, 2 when root cannot identify a user process (named in unidentified), else 1.
agent_running() { # name
  local proc target arg state
  unidentified=''
  for proc in /proc/[0-9]*; do
    if target="$(readlink "$proc/exe" 2>/dev/null)"; then
      target="${target% (deleted)}"
      [ "${target##*/}" != "$1" ] || return 0
    elif [ "$(id -u)" -eq 0 ]; then
      # Kernel threads have an empty command line; a process that exited or is a zombie runs nothing.
      if arg="$( { tr -d '\0' < "$proc/cmdline"; } 2>/dev/null)"; then
        [ -z "$arg" ] || unidentified="${proc##*/}"
      elif [ -d "$proc" ]; then
        state="$(sed -n 's/.*) \(.\).*/\1/p' "$proc/stat" 2>/dev/null || true)"
        # A process that exits meanwhile leaves no state and no directory.
        [ "$state" = Z ] || { [ -z "$state" ] && [ ! -d "$proc" ]; } || unidentified="${proc##*/}"
      fi
    fi
  done
  [ -z "$unidentified" ] || return 2
  return 1
}
# The developer's command may lead through the earlier install, as a link made by hand.
leads_into_legacy() {
  local target root
  target="$(readlink -f -- "$COMMAND" 2>/dev/null)" || return 1
  root="$(readlink -f -- "$INSTALL_ROOT" 2>/dev/null)" || return 1
  case "$target" in "$root"/*) return 0 ;; esac
  return 1
}

# Only a real directory with the expected owner, closed to other writers, is ours to clean.
legacy_dir_trusted() { # directory
  [ -d "$1" ] && [ ! -L "$1" ] && [ ! -L "$(dirname "$1")" ] || return 1
  [ "$(stat -c '%u:%g' "$1")" = "$expected_owner" ] || return 1
  (( (8#$(stat -c '%a' "$1") & 0022) == 0 ))
}

# Unlinking a name never affects a running process; the package stays while any Codex runs.
# Only release and staging directories an earlier release created go, anything else stays.
retire_legacy() {
  local entry name running
  [ -x "$COMMAND" ] || return 0
  if leads_into_legacy; then
    result="Kept the root-owned Codex: $COMMAND leads into $INSTALL_ROOT; replace it to finish the update"
    return 0
  fi
  if legacy_command_ours && legacy_dir_trusted "$(dirname "$BIN_LINK")"; then
    rm -f -- "$BIN_LINK"
    printf 'Removed the root-owned %s; codex runs from %s and updates itself\n' "$BIN_LINK" "$COMMAND"
  fi
  [ -e "$INSTALL_ROOT" ] || [ -L "$INSTALL_ROOT" ] || return 0
  if ! legacy_dir_trusted "$INSTALL_ROOT" || { { [ -e "$RELEASES_ROOT" ] || [ -L "$RELEASES_ROOT" ]; } \
    && ! legacy_dir_trusted "$RELEASES_ROOT"; }; then
    printf 'Left %s unchanged: it is not a directory only root can write\n' "$INSTALL_ROOT"
    return 0
  fi
  running=0
  agent_running "$AGENT_PROCESS" || running=$?
  if [ "$running" = 0 ]; then
    printf 'Kept %s while a Codex client runs; a later provisioning removes it\n' "$INSTALL_ROOT"
    return 0
  elif [ "$running" = 2 ]; then
    printf 'Kept %s: process %s could not be identified; a later provisioning checks again\n' "$INSTALL_ROOT" "$unidentified"
    return 0
  fi
  if [ -L "$RUNTIME_LINK" ] || [ -f "$RUNTIME_LINK" ]; then rm -f -- "$RUNTIME_LINK"; fi
  if [ -d "$RELEASES_ROOT" ]; then
    for entry in "$RELEASES_ROOT"/* "$RELEASES_ROOT"/.stage.*; do
      [ -d "$entry" ] && [ ! -L "$entry" ] || continue
      name="${entry##*/}"
      [[ "$name" =~ ^([0-9]+\.[0-9]+\.[0-9]+|\.stage\..+)$ ]] || continue
      rm -rf -- "$entry"
    done
    rmdir -- "$RELEASES_ROOT" 2>/dev/null || true
  fi
  rmdir -- "$INSTALL_ROOT" 2>/dev/null || true
}

install_check() {
  local hook_sha check_dir check_stage q_uid q_home q_owner q_requirements requirements_sha
  check_dir="$(dirname "$CHECK_PATH")"
  mkdir -p "$check_dir"
  check_stage="$(mktemp "$check_dir/.codex-policy-check.XXXXXX")"
  printf -v q_uid '%q' "$DEV_UID"
  printf -v q_home '%q' "$DEV_HOME_FIXTURE"
  printf -v q_owner '%q' "$expected_owner"
  printf -v q_requirements '%q' "$REQUIREMENTS_PATH"
  hook_sha="$(git_approval_hook | sha256sum | cut -d' ' -f1)"
  requirements_sha="$(requirements | sha256sum | cut -d' ' -f1)"
  cat > "$check_stage" <<EOF
#!/usr/bin/env bash
$MANAGED_CHECK_MARKER
set -euo pipefail
dev_uid=$q_uid
dev_home_fixture=$q_home
expected_owner=$q_owner
requirements=$q_requirements
git_hook=$(printf %q "$git_hook")
hook_policy_sha=$(approval_hash "$hook_rules")
git_hook_sha=$hook_sha
# Report every refusal that does not depend on a failed read, in this order.
refusals=0
refuse() { printf 'codex-policy-check: %s\\n' "\$*" >&2; refusals=\$((refusals + 1)); }
$(declare -f approval_file_present check_approval_hash check_git_approval_hook run_as_dev agent_answers agent_app_server)
requirements_present=0
if [ -f "\$requirements" ] && [ ! -L "\$requirements" ]; then
  requirements_present=1
else
  refuse "managed approval requirements are missing"
fi
[ ! -L "\$(dirname "\$requirements")" ] \
  && [ "\$(stat -c '%a:%u:%g' "\$(dirname "\$requirements")" 2>/dev/null)" = "755:\$expected_owner" ] \
  || refuse "managed approval requirements directory drifted"
if [ "\$requirements_present" = 1 ]; then
  check_approval_hash "\$requirements" '$requirements_sha' 644 'managed approval requirements'
fi
check_approval_hash $(printf %q "$git_policy") '$(approval_hash "$git_rules")' 644 'managed Git approval policy'
check_approval_hash $(printf %q "$sudo_policy") '$(approval_hash "$sudo_rules")' 644 'managed sudo approval policy'
check_approval_hash $(printf %q "$hook_policy") "\$hook_policy_sha" 644 'managed approval hook registration'
[ -z "\$hook_policy_sha" ] || check_git_approval_hook
# The check stays bound to the provisioned numeric account, whatever its current name and home.
account="\$(getent passwd "\$dev_uid" || true)"
dev_user="\${account%%:*}"
dev_home="\$(printf '%s\n' "\$account" | cut -d: -f6)"
[ -z "\$dev_home_fixture" ] || dev_home="\$dev_home_fixture"
can_run_as_dev=1
if [ -z "\$account" ] || [ "\$dev_uid" = 0 ]; then
  refuse "developer account \$dev_uid is missing; run yard init"
  can_run_as_dev=0
elif [ "\$(id -u)" != "\$dev_uid" ] && [ "\$(id -u)" != 0 ]; then
  refuse "must run as root or as the developer"
  can_run_as_dev=0
fi
if [ "\$(id -u)" = 0 ] && ! command -v runuser >/dev/null 2>&1; then
  refuse "runuser is required"
  can_run_as_dev=0
fi
# The developer's Codex answers; its version is upstream's choice.
version=''
if [ "\$can_run_as_dev" = 1 ]; then
  # Bind only /usr: with / bwrap remounts every mount in the yard and fails when an unrelated
  # one goes away meanwhile, such as /run/user/UID ten seconds after the developer's last logout.
  bwrap_path="\$(command -v bwrap || true)"
  if [ -z "\$bwrap_path" ]; then
    refuse "bubblewrap is not installed; run yard init"
  elif ! bwrap_error="\$(run_as_dev "\$bwrap_path" --unshare-user --unshare-net --ro-bind /usr /usr --ro-bind /lib /lib \
    --ro-bind-try /lib64 /lib64 --chdir / -- /usr/bin/true 2>&1 >/dev/null)"; then
    bwrap_error="\${bwrap_error//[^[:print:]]/ }"
    refuse "bubblewrap could not create the developer sandbox: \${bwrap_error:0:300}; check yard user namespace permissions"
  fi
  command="\$dev_home/.local/bin/codex"
  if [ -e "\$command" ] || [ -L "\$command" ]; then
    agent_answers "\$command" && version="\${agent_output##* }" \
      || refuse "codex at \$command does not answer --version; run yard init"
    agent_app_server "\$command" || refuse "codex at \$command offers no app-server; run yard init"
  else
    refuse "codex is not installed in \$dev_home/.local/bin; run yard init"
  fi
fi
[ "\$refusals" != 0 ] || printf 'codex %s ready\\n' "\$version"
[ "\$refusals" = 0 ]
EOF
  chmod 0755 "$check_stage"
  if [ "$(id -u)" -eq 0 ]; then chown 0:0 "$check_stage"; fi
  mv -fT -- "$check_stage" "$CHECK_PATH"
}

# The integration adapter reruns the check and reports readiness once; show only its findings here.
run_check() {
  "$CHECK_PATH" >/dev/null
}

# The approval policy precedes package installation, every download and the binary it governs,
# so a failed or slow step never leaves the CLI without it.
install_requirements
# In a yard shell, which opens no login session, only the developer's lingering service manager can
# give an agent a cgroup of its own. Without it agents run as before and keep what they leave.
if [ "$(id -u)" = 0 ] && [ "$(loginctl show-user "$DEV_USER" --property=Linger --value 2>/dev/null)" != yes ]; then
  loginctl enable-linger "$DEV_USER" \
    || printf 'Lingering is off for %s: processes that agents leave in a yard shell are not ended\n' "$DEV_USER"
fi

# Reconcile the system sandbox runtime on reruns as well as fresh installs.
if ! command -v bwrap >/dev/null 2>&1 || ! bwrap --version >/dev/null 2>&1; then
  command -v apt-get >/dev/null 2>&1 || die 'apt-get is required to install the bubblewrap sandbox runtime'
  DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=a apt-get update -qq
  DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=a apt-get install -y -qq --no-install-recommends bubblewrap
  command -v bwrap >/dev/null 2>&1 && bwrap --version >/dev/null 2>&1 \
    || die 'bubblewrap sandbox runtime is unavailable after package installation'
fi

tmp="$(mktemp -d)"
cleanup() { rm -rf -- "$tmp"; }
trap cleanup EXIT

# Subyard streams this script behind the download helper; a direct run loads it.
# shellcheck source=scripts/lib/download.sh
declare -F subyard_download_https_atomic >/dev/null \
  || . "$(dirname "${BASH_SOURCE[0]:?a streamed script needs scripts/lib/download.sh in front of it}")/../../../scripts/lib/download.sh"

# The official installer verifies the package against the release's SHA-256 manifest and
# publishes the layout `codex update` maintains.
install_official() {
  local status attempt
  subyard_download_https_atomic "$INSTALLER_URL" "$tmp/install.sh" 0644 \
    || { reason="installer download from $INSTALLER_URL failed"; return 1; }
  # The developer reads the root-owned copy.
  chmod 0711 "$tmp"
  # The installer's own downloads may have no retry.
  for attempt in 1 2 3; do
    status=0
    run_as_dev env CODEX_NON_INTERACTIVE=1 sh "$tmp/install.sh" </dev/null >&2 || status=$?
    [ "$status" != 0 ] && [ "$attempt" -lt 3 ] || break
    printf 'The official installer failed with status %s; trying again\n' "$status" >&2
    sleep "$((attempt * 5))"
  done
  [ "$status" = 0 ] || { reason="the official installer failed with status $status"; return 1; }
  [ -x "$COMMAND" ] || { reason="the official installer left no codex at $COMMAND"; return 1; }
}

# A Codex the developer already has stays as it is: its own updater owns the version.
# Anything at the command path is the developer's; a dangling link is no command.
if [ -e "$COMMAND" ]; then
  result="Codex at $COMMAND updates itself"
else
  install_official || die "$reason"
  result="Installed Codex at $COMMAND; it updates itself"
fi
install_check
run_check
# The earlier install goes only once its replacement passed the check.
retire_legacy
printf '%s\n' "$result"
