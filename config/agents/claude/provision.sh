#!/usr/bin/env bash
# Install Claude for the developer with its official installer when it is missing, and the
# mandatory rules, without touching authorization. Claude updates itself.
set -euo pipefail

# Releases before this one installed a root-owned binary here, behind $BIN_LINK.
# Provisioning removes it once the developer's own Claude works.
INSTALL_ROOT="${CLAUDE_INSTALL_ROOT:-/opt/subyard/claude}"
RUNTIME_PATH="$INSTALL_ROOT/claude"
BIN_LINK="${CLAUDE_BIN_LINK:-/usr/local/bin/claude}"
INSTALLER_URL=https://claude.ai/install.sh
POLICY_DIR="${CLAUDE_POLICY_DIR:-/etc/claude-code/managed-settings.d}"
CHECK_PATH="${CLAUDE_POLICY_CHECK_PATH:-/usr/local/bin/claude-policy-check}"
MARKER='Subyard Claude permission policy'
PROCESSES=/usr/local/share/subyard/skills/subyard-cleanup/agent-processes.py
DEV_USER="${DEV_USER:-dev}"
# Root provisioning resolves the account; hermetic non-root callers name their fixture home.
DEV_HOME=''
DEV_HOME_FIXTURE=''
if [ "$(id -u)" = 0 ]; then
  DEV_HOME="$(getent passwd "$DEV_USER" | cut -d: -f6 || true)"
elif [ "${CLAUDE_POLICY_TEST_ALLOW_NON_ROOT:-0}" = 1 ]; then
  DEV_HOME="${CLAUDE_DEV_HOME:-}"
  DEV_HOME_FIXTURE="$DEV_HOME"
fi
DEV_UID="$(id -u -- "$DEV_USER" 2>/dev/null || true)"
# Any process whose executable has this name is a Claude session; hermetic tests name their own.
AGENT_PROCESS=claude
[ "$(id -u)" = 0 ] || [ "${CLAUDE_POLICY_TEST_ALLOW_NON_ROOT:-0}" != 1 ] || AGENT_PROCESS="${CLAUDE_TEST_PROCESS_NAME:-claude}"
expected_owner="$(id -u):$(id -g)"
die() { printf 'Claude policy: %s\n' "$*" >&2; exit 1; }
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

# The preflight changes nothing, so it reports every refusal in this order before stopping.
refusals=0
refuse() { printf 'Claude policy: %s\n' "$*" >&2; refusals=$((refusals + 1)); }
case "$GIT_APPROVAL" in prompt|off) ;; *) refuse 'CODING_TOOL_GIT_APPROVAL must be prompt or off' ;; esac
case "$DEV_SUDO" in yes|no|prompt) ;; *) refuse 'DEV_SUDO must be yes, no or prompt' ;; esac
[ "$(id -u)" = 0 ] || [ "${CLAUDE_POLICY_TEST_ALLOW_NON_ROOT:-0}" = 1 ] || refuse 'must run as root'
ETC_DIR="${CLAUDE_ETC_DIR:-/etc}"
case "$ETC_DIR" in /*) ;; *) refuse 'environment directory must be absolute' ;; esac
case "${1:-}" in
  --remove)
    [ "$refusals" = 0 ] || exit 1
    rm -f -- "$ETC_DIR/profile.d/subyard-claude.sh"
    if [ -f "$ETC_DIR/environment" ]; then
      sed -i '/^# >>> subyard-claude >>>$/,/^# <<< subyard-claude <<<$/d' "$ETC_DIR/environment"
    fi
    exit 0
    ;;
  '') ;;
  *) die "unknown argument: $1" ;;
esac
for path in "$INSTALL_ROOT" "$BIN_LINK"; do
  case "$path" in /*) ;; *) refuse 'install paths must be absolute'; break ;; esac
done
policy_paths_valid=1
case "$POLICY_DIR:$CHECK_PATH" in /*:/*) ;; *) refuse 'policy paths must be absolute'; policy_paths_valid=0 ;; esac
case "$ETC_DIR" in
  /*) [ -f "$ETC_DIR/pam.d/runuser" ] || refuse 'runuser PAM configuration is missing' ;;
esac
case "$DEV_USER" in
  ''|*[!A-Za-z0-9._-]*) refuse 'DEV_USER is invalid' ;;
  *)
    case "$DEV_UID" in
      ''|*[!0-9]*) refuse "DEV_USER $DEV_USER does not exist" ;;
      0) refuse 'DEV_USER must not be root' ;;
    esac
    case "$DEV_HOME" in /*) ;; *) refuse "could not resolve the home directory of $DEV_USER" ;; esac
    ;;
esac
# Claude lives in the developer's home, where its own updater replaces it in place.
COMMAND="$DEV_HOME/.local/bin/claude"
# Earlier releases locked Claude's own updates with this drop-in; provisioning removes it.
update_policy="$POLICY_DIR/48-subyard-update-lock.json"
hook_policy="$POLICY_DIR/49-subyard-approval-hook.json"
git_policy="$POLICY_DIR/50-subyard-git-approval.json"
sudo_policy="$POLICY_DIR/51-subyard-sudo-approval.json"
git_hook="$(dirname "$POLICY_DIR")/subyard-git-approval-hook"
processes_policy="$POLICY_DIR/52-subyard-agent-processes.json"
# Claude Code loads this managed memory file in every session; nothing else may own it.
instructions="$(dirname "$POLICY_DIR")/CLAUDE.md"
instructions_md="$(printf '<!-- %s: yard init installs and checks this file. -->\n' "$MARKER"; cat <<'INSTRUCTIONS'
# Subyard rules

- Delete by literal absolute path: no globs, relative paths, variables or `$(...)` in `rm` targets.
- `kill $!` ends one process of a pipeline or of `cd DIR && COMMAND &` and leaves the rest running.
  Stop the whole job, for example a background task by its ID.
INSTRUCTIONS
)"
if [ "$policy_paths_valid" = 1 ]; then
  for path in "$(dirname "$CHECK_PATH")" "$(dirname "$POLICY_DIR")" "$POLICY_DIR"; do
    if [ -L "$path" ] || { [ -e "$path" ] && [ ! -d "$path" ]; }; then
      refuse "managed directory is not a regular directory: $path"
    elif [ -d "$path" ]; then
      if [ "$(stat -c '%u:%g' "$path")" != "$expected_owner" ]; then
        refuse "managed directory has a foreign owner: $path"
      elif (( (8#$(stat -c '%a' "$path") & 0022) != 0 )); then
        refuse "managed directory is writable by another user: $path"
      fi
    fi
  done
  if [ "$GIT_APPROVAL" = prompt ] || [ "$DEV_SUDO" = prompt ]; then
    [ -x /usr/bin/python3 ] || refuse '/usr/bin/python3 is required for managed approval'
    if [ -L "$git_hook" ] || { [ -e "$git_hook" ] && [ ! -f "$git_hook" ]; }; then
      refuse 'managed approval hook is not a regular file'
    elif [ -f "$git_hook" ] && ! grep -Fxq '# Managed by Subyard Git approval provision.' "$git_hook"; then
      refuse 'existing approval hook belongs to another policy'
    fi
  fi
  for path in "$update_policy" "$hook_policy" "$git_policy" "$sudo_policy" "$processes_policy" "$instructions" "$CHECK_PATH"; do
    if [ -L "$path" ] || { [ -e "$path" ] && [ ! -f "$path" ]; }; then
      refuse "managed path is not a regular file: $path"
    elif [ -f "$path" ] && ! grep -Fq "$MARKER" "$path"; then
      refuse "existing file belongs to another policy: $path"
    fi
  done
fi
for tool in curl jq sha256sum stat timeout; do
  command -v "$tool" >/dev/null 2>&1 || refuse "$tool is required"
done
if [ "$(id -u)" = 0 ]; then
  command -v runuser >/dev/null 2>&1 || refuse 'runuser is required'
fi
[ "$refusals" = 0 ] || exit 1
approval_rules() {
  jq -n --arg marker "$MARKER" --args '
    {"$comment": $marker, permissions: {ask: ($ARGS.positional | map("Bash(\(.))", "Bash(\(.):*)"))}}
  ' -- "$@"
}
git_approval_policy() {
  [ "$GIT_APPROVAL" != prompt ] || approval_rules 'git commit' 'git push'
}
sudo_approval_policy() {
  [ "$DEV_SUDO" != prompt ] || approval_rules sudo su doas pkexec sudoedit run0
}
approval_hook_policy() {
  [ -n "$git_policy_json" ] || [ -n "$sudo_policy_json" ] || return 0
  jq -n --arg marker "$MARKER" --argjson command "$(approval_command)" '
    {"$comment": $marker, hooks: {PreToolUse: [{matcher: "Bash", hooks: [{
      type: "command", command: $command, timeout: 3, onFailure: "block"
    }]}]}}'
}
processes_policy() {
  # The core skill delivers the script. A session starts normally while it is missing.
  jq -n --arg marker "$MARKER" --arg script "$PROCESSES" '
    {"$comment": $marker, hooks: {SessionStart: [{hooks: [{
      type: "command", command: "[ ! -r \($script) ] || /usr/bin/python3 -IS \($script) hook", timeout: 5
    }]}]}}'
}
check_policy_json() {
  if approval_file_present "$1" "$2" 644 "$3"; then
    jq -e --argjson expected "$2" '. == $expected' "$1" >/dev/null 2>&1 \
      || refuse "$3 drifted or could not be read; run yard init"
  fi
}

# Shared with the generated check, which embeds these functions: everything that runs the
# developer's Claude runs as the developer, in the developer's home, with one environment.
dev_uid="$DEV_UID" dev_user="$DEV_USER" dev_home="$DEV_HOME"
run_as_dev() {
  local -a command=(env -u CLAUDE_CONFIG_DIR -u XDG_CONFIG_HOME -u XDG_DATA_HOME -u XDG_CACHE_HOME -u XDG_STATE_HOME
    HOME="$dev_home" USER="$dev_user" LOGNAME="$dev_user" PATH="$dev_home/.local/bin:/usr/local/bin:/usr/bin:/bin" "$@")
  if [ "$(id -u)" = "$dev_uid" ]; then
    (cd / && "${command[@]}")
  else
    (cd / && runuser -u "$dev_user" -- "${command[@]}")
  fi
}
# shellcheck disable=SC2034 # agent_output is read by the generated check.
agent_answers() { # command; sets agent_output
  agent_output=''
  [ -x "$1" ] || return 1
  agent_output="$(run_as_dev timeout 30 "$1" --version 2>/dev/null)" && [ -n "${agent_output//[[:space:]]/}" ]
}
# Releases before this one installed a root-owned binary at $RUNTIME_PATH behind $BIN_LINK.
# Once the developer has Claude, the command goes at once and the binary when no Claude runs.
legacy_command_ours() {
  [ -L "$BIN_LINK" ] && [ "$(readlink "$BIN_LINK")" = "$RUNTIME_PATH" ]
}
# Only a real directory with the expected owner, closed to other writers, is ours to clean.
legacy_dir_trusted() { # directory
  [ -d "$1" ] && [ ! -L "$1" ] && [ ! -L "$(dirname "$1")" ] || return 1
  [ "$(stat -c '%u:%g' "$1")" = "$expected_owner" ] || return 1
  (( (8#$(stat -c '%a' "$1") & 0022) == 0 ))
}
# Some process of the agent runs, whichever install it came from. Root reads every executable
# link, so a user process whose link root cannot read counts too; kernel threads have no command line.
# Returns 0 for a match, 2 when root cannot identify a user process (named in unidentified), else 1.
agent_running() { # name
  local proc target arg state versions
  unidentified=''
  versions="$(readlink -f -- "$DEV_HOME/.local/share/claude/versions" 2>/dev/null || true)"
  for proc in /proc/[0-9]*; do
    if target="$(readlink "$proc/exe" 2>/dev/null)"; then
      target="${target% (deleted)}"
      [ "${target##*/}" != "$1" ] || return 0
      # Claude's native install runs each version from its versions directory.
      [ -z "$versions" ] || case "$target" in "$versions"/*) return 0 ;; esac
    elif [ "$(id -u)" = 0 ]; then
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
# Unlinking a name never affects a running process; the binary stays while any Claude runs.
retire_legacy() {
  local stage running
  [ -x "$COMMAND" ] || return 0
  if leads_into_legacy; then
    result="Kept the root-owned Claude: $COMMAND leads into $INSTALL_ROOT; replace it to finish the update"
    return 0
  fi
  if legacy_command_ours && legacy_dir_trusted "$(dirname "$BIN_LINK")"; then
    rm -f -- "$BIN_LINK"
    printf 'Removed the root-owned %s; claude runs from %s and updates itself\n' "$BIN_LINK" "$COMMAND"
  fi
  [ -e "$INSTALL_ROOT" ] || [ -L "$INSTALL_ROOT" ] || return 0
  if ! legacy_dir_trusted "$INSTALL_ROOT"; then
    printf 'Left %s unchanged: it is not a directory only root can write\n' "$INSTALL_ROOT"
    return 0
  fi
  running=0
  agent_running "$AGENT_PROCESS" || running=$?
  if [ "$running" = 0 ]; then
    printf 'Kept %s while a Claude session runs; a later provisioning removes it\n' "$INSTALL_ROOT"
    return 0
  elif [ "$running" = 2 ]; then
    printf 'Kept %s: process %s could not be identified; a later provisioning checks again\n' "$INSTALL_ROOT" "$unidentified"
    return 0
  fi
  [ ! -f "$RUNTIME_PATH" ] || [ -L "$RUNTIME_PATH" ] || rm -f -- "$RUNTIME_PATH"
  for stage in "$INSTALL_ROOT"/.claude.*; do
    [ ! -f "$stage" ] || [ -L "$stage" ] || rm -f -- "$stage"
  done
  rmdir -- "$INSTALL_ROOT" 2>/dev/null || true
}

tmp="$(mktemp -d)"
stage=""
cleanup() {
  rm -rf -- "$tmp"
  [ -z "$stage" ] || rm -f -- "$stage"
}
trap cleanup EXIT
# Subyard streams this script behind the download helper; a direct run loads it.
# shellcheck source=scripts/lib/download.sh
declare -F subyard_download_https_atomic >/dev/null \
  || . "$(dirname "${BASH_SOURCE[0]:?a streamed script needs scripts/lib/download.sh in front of it}")/../../../scripts/lib/download.sh"

# The official installer verifies the binary against the release manifest's SHA-256 and runs
# `claude install`, which publishes the layout Claude's own updater maintains.
install_official() {
  local status attempt
  subyard_download_https_atomic "$INSTALLER_URL" "$tmp/install.sh" 0644 \
    || { reason="installer download from $INSTALLER_URL failed"; return 1; }
  # The developer reads the root-owned copy.
  chmod 0711 "$tmp"
  # The installer's own downloads may have no retry.
  for attempt in 1 2 3; do
    status=0
    run_as_dev bash "$tmp/install.sh" </dev/null >&2 || status=$?
    [ "$status" != 0 ] && [ "$attempt" -lt 3 ] || break
    printf 'The official installer failed with status %s; trying again\n' "$status" >&2
    sleep "$((attempt * 5))"
  done
  [ "$status" = 0 ] || { reason="the official installer failed with status $status"; return 1; }
  [ -x "$COMMAND" ] || { reason="the official installer left no claude at $COMMAND"; return 1; }
}
# The approval policy precedes every download, the binary it governs and every developer-tree
# repair, so a failed or slow download never leaves the CLI without it. The update lock goes
# first: `claude install` creates nothing while it is present.
install -d -m 0755 "$(dirname "$POLICY_DIR")" "$POLICY_DIR" "$(dirname "$CHECK_PATH")"
git_policy_json="$(git_approval_policy)"
sudo_policy_json="$(sudo_approval_policy)"
hook_policy_json="$(approval_hook_policy)"
processes_policy_json="$(processes_policy)"
reconcile_approval_file "$update_policy" ''
if [ -n "$hook_policy_json" ]; then
  git_approval_hook | publish_approval_file "$git_hook" 755
  reconcile_approval_file "$hook_policy" "$hook_policy_json"
fi
# Supersede the old combined policy only after the replacement sudo rules and hook exist.
reconcile_approval_file "$sudo_policy" "$sudo_policy_json"
reconcile_approval_file "$git_policy" "$git_policy_json"
[ -n "$hook_policy_json" ] || reconcile_approval_file "$hook_policy" ''
reconcile_approval_file "$instructions" "$instructions_md"
reconcile_approval_file "$processes_policy" "$processes_policy_json"
# In a yard shell, which opens no login session, only the developer's lingering service manager can
# give an agent a cgroup of its own. Without it agents run as before and keep what they leave.
if [ "$(id -u)" = 0 ] && [ "$(loginctl show-user "$DEV_USER" --property=Linger --value 2>/dev/null)" != yes ]; then
  loginctl enable-linger "$DEV_USER" \
    || printf 'Lingering is off for %s: processes that agents leave in a yard shell are not ended\n' "$DEV_USER"
fi
# /etc/profile.d covers login shells; PAM reads /etc/environment for yard shell -- cmd.
# These Claude safety switches are ignored in settings env: they must precede CLI startup.
install -d -m 0755 "$ETC_DIR/profile.d"
cat > "$ETC_DIR/profile.d/subyard-claude.sh" <<'ENV'
# Subyard Claude process environment — generated by provision.sh.
export CLAUDE_CODE_DISABLE_INLINE_SHELL_RM_PROMPT=1
export CLAUDE_CODE_DISABLE_SUBSTITUTION_RM_PROMPT=1
ENV
chmod 0644 "$ETC_DIR/profile.d/subyard-claude.sh"
if [ -f "$ETC_DIR/environment" ]; then
  sed -i '/^# >>> subyard-claude >>>$/,/^# <<< subyard-claude <<<$/d' "$ETC_DIR/environment"
else
  install -m 0644 /dev/null "$ETC_DIR/environment"
fi
cat >> "$ETC_DIR/environment" <<'ENV'
# >>> subyard-claude >>>
CLAUDE_CODE_DISABLE_INLINE_SHELL_RM_PROMPT=1
CLAUDE_CODE_DISABLE_SUBSTITUTION_RM_PROMPT=1
# <<< subyard-claude <<<
ENV
# Unlike su/sshd, Debian's runuser PAM stack does not load /etc/environment by default.
# yard shell -- cmd uses runuser without a login shell, so enable its system environment read.
pam_runuser="$ETC_DIR/pam.d/runuser"
[ -f "$pam_runuser" ] || die 'runuser PAM configuration is missing'
pam_environment='session required pam_env.so readenv=1'
if ! grep -Fxq "$pam_environment" "$pam_runuser"; then
  printf '\n%s\n' "$pam_environment" >> "$pam_runuser"
fi

# A Claude the developer already has stays as it is: its own updater owns the version.
# Anything at the command path is the developer's; a dangling link is no command.
if [ -e "$COMMAND" ]; then
  result="Claude at $COMMAND updates itself"
else
  install_official || die "$reason"
  result="Installed Claude at $COMMAND; it updates itself"
fi
stage="$(mktemp "$(dirname "$CHECK_PATH")/.claude-policy-check.XXXXXX")"
{
  printf '#!/usr/bin/env bash\n# %s\nset -euo pipefail\n' "$MARKER"
  printf 'policy_dir=%q\nexpected_owner=%q\n' "$POLICY_DIR" "$expected_owner"
  printf 'update_policy=%q\nhook_policy=%q\ngit_policy=%q\nsudo_policy=%q\n' \
    "$update_policy" "$hook_policy" "$git_policy" "$sudo_policy"
  printf 'hook_policy_json=%q\ngit_policy_json=%q\nsudo_policy_json=%q\n' \
    "$hook_policy_json" "$git_policy_json" "$sudo_policy_json"
  printf 'processes_policy=%q\nprocesses_policy_json=%q\n' "$processes_policy" "$processes_policy_json"
  printf 'dev_uid=%q\ndev_home_fixture=%q\n' "$DEV_UID" "$DEV_HOME_FIXTURE"
  printf 'git_hook=%q\ngit_hook_sha=%q\n' "$git_hook" "$(git_approval_hook | sha256sum | cut -d' ' -f1)"
  printf 'instructions=%q\ninstructions_sha=%q\n' "$instructions" "$(printf '%s\n' "$instructions_md" | sha256sum | cut -d' ' -f1)"
  declare -f approval_file_present check_approval_hash check_git_approval_hook check_policy_json \
    run_as_dev agent_answers
  cat <<'CHECK'
# Report every refusal that does not depend on a failed read, in this order.
refusals=0
refuse() { printf 'claude-policy-check: %s\n' "$*" >&2; refusals=$((refusals + 1)); }
[ ! -L "$policy_dir" ] && [ "$(stat -c '%a:%u:%g' "$policy_dir" 2>/dev/null)" = "755:$expected_owner" ] \
  || refuse 'managed policy directory drifted; run yard init'
check_policy_json "$update_policy" '' 'Claude update lock'
check_policy_json "$git_policy" "$git_policy_json" 'managed Git approval policy'
check_policy_json "$sudo_policy" "$sudo_policy_json" 'managed sudo approval policy'
check_policy_json "$hook_policy" "$hook_policy_json" 'managed approval hook registration'
check_policy_json "$processes_policy" "$processes_policy_json" 'agent process hook registration'
claude_dir="$(dirname "$git_hook")"
[ ! -L "$claude_dir" ] && [ "$(stat -c '%a:%u:%g' "$claude_dir" 2>/dev/null)" = "755:$expected_owner" ] \
  || refuse 'managed Claude directory drifted; run yard init'
check_approval_hash "$instructions" "$instructions_sha" 644 'managed Claude instructions'
[ -z "$hook_policy_json" ] || check_git_approval_hook
# The check stays bound to the provisioned numeric account, whatever its current name and home.
account="$(getent passwd "$dev_uid" || true)"
dev_user="${account%%:*}"
dev_home="$(printf '%s\n' "$account" | cut -d: -f6)"
[ -z "$dev_home_fixture" ] || dev_home="$dev_home_fixture"
can_run=1
if [ -z "$account" ] || [ "$dev_uid" = 0 ]; then
  refuse "developer account $dev_uid is missing; run yard init"
  can_run=0
elif [ "$(id -u)" != "$dev_uid" ] && [ "$(id -u)" != 0 ]; then
  refuse 'must run as root or as the developer'
  can_run=0
fi
if [ "$(id -u)" = 0 ] && ! command -v runuser >/dev/null 2>&1; then
  refuse 'runuser is required'
  can_run=0
fi
# The developer's Claude answers; its version is upstream's choice.
version=''
if [ "$can_run" = 1 ]; then
  command="$dev_home/.local/bin/claude"
  if agent_answers "$command"; then
    version="${agent_output%% *}"
  elif [ -e "$command" ] || [ -L "$command" ]; then
    refuse "claude at $command does not answer; run yard init"
  else
    refuse "claude is not installed in $dev_home/.local/bin; run yard init"
  fi
fi
if [ "$refusals" = 0 ]; then
  printf 'Claude %s ready. ' "$version"
  if [ -z "$git_policy_json" ]; then
    printf 'Managed Git prompts off (CODING_TOOL_GIT_APPROVAL=off).'
  else
    printf 'Managed Claude Git ask rules and Git hook installed; inspect /status and /permissions in the active client.'
  fi
  [ -z "$sudo_policy_json" ] || printf ' Managed sudo ask rules installed (DEV_SUDO=prompt).'
  printf '\n'
fi
[ "$refusals" = 0 ]
CHECK
} > "$stage"
chmod 0755 "$stage"
mv -fT -- "$stage" "$CHECK_PATH"
stage=""
# The integration adapter reruns the check and reports readiness once; show only its findings here.
"$CHECK_PATH" >/dev/null
# The earlier install goes only once its replacement passed the check.
retire_legacy
printf '%s\n' "$result"
