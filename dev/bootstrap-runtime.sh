#!/usr/bin/env bash
# Bootstrap a host from release assets.
set -euo pipefail
# An interruption always has an exit code, also before there is anything to clean up.
trap 'exit 130' INT
trap 'exit 143' TERM

REPOSITORY="${YARD_RELEASE_REPOSITORY:-Subyard/Subyard}"
CHANNEL=stable
VERSION="${YARD_RELEASE_VERSION:-}"
DATA_HOME="${SUBYARD_HOME:-$HOME/.subyard}"
CONFIG_HOME="${SUBYARD_CONFIG_HOME:-${XDG_CONFIG_HOME:-$HOME/.config}/subyard}"
RUNTIME_ROOT="${YARD_RUNTIME_ROOT:-$DATA_HOME/runtime}"
CACHE_ROOT="${YARD_RELEASE_CACHE:-$DATA_HOME/releases}"
BIN_DIR="${YARD_BIN_DIR:-$HOME/.local/bin}"
OFFLINE=0
PUBLISH_ONLY=0
CHECK=0
JSON=0
ASSUME_YES="${ASSUME_YES:-0}"
channel_explicit=0
runtime_root_explicit=0

# Startup parents and the binary directory may be existing operator directories.
# Unlike install -d, mkdir never resets their permissions or ownership. Create
# only missing components, with private parents and an explicit final mode.
ensure_directory() {
  local directory="$1" mode="${2:-0700}" parent
  [ -d "$directory" ] && return 0
  if [ -e "$directory" ] || [ -L "$directory" ] || [ -z "$directory" ]; then
    printf 'bootstrap-runtime: directory path is unavailable\n' >&2
    return 2
  fi
  parent="$(dirname -- "$directory")"
  [ "$parent" != "$directory" ] || return 2
  ensure_directory "$parent" || return
  # A concurrent creator also owns its directory metadata; never chmod it.
  mkdir -m "$mode" -- "$directory" || [ -d "$directory" ]
}

validate_data_directory() {
  local mode
  [ -d "$DATA_HOME" ] && [ ! -L "$DATA_HOME" ] \
    && [ "$(stat -c '%u' "$DATA_HOME")" = "$(id -u)" ] || return 1
  mode="$(stat -c '%a' "$DATA_HOME")"
  (( (8#$mode & 0022) == 0 ))
}

while [ $# -gt 0 ]; do
  case "$1" in
    --channel) [ $# -ge 2 ] || { printf 'bootstrap-runtime: --channel needs stable\n' >&2; exit 2; }; CHANNEL="$2"; channel_explicit=1; shift 2 ;;
    --version) [ $# -ge 2 ] || { printf 'bootstrap-runtime: --version needs a value\n' >&2; exit 2; }; VERSION="$2"; shift 2 ;;
    --runtime-root) [ $# -ge 2 ] || { printf 'bootstrap-runtime: --runtime-root needs a path\n' >&2; exit 2; }; RUNTIME_ROOT="$2"; runtime_root_explicit=1; shift 2 ;;
    --offline) OFFLINE=1; shift ;;
    --publish-only) PUBLISH_ONLY=1; shift ;;
    --check) CHECK=1; shift ;;
    --json) JSON=1; shift ;;
    -y|--yes) ASSUME_YES=1; shift ;;
    -h|--help)
      printf 'Usage: bootstrap-runtime.sh [--version VERSION] [--offline] [--runtime-root PATH] [--publish-only] [--yes]\n'
      printf '       bootstrap-runtime.sh --check --json [--version VERSION] [--offline] [--runtime-root PATH]\n'
      exit 0 ;;
    *) printf 'bootstrap-runtime: unknown option: %s\n' "$1" >&2; exit 2 ;;
  esac
done
[ "$CHECK" = "$JSON" ] || { printf 'bootstrap-runtime: --check and --json are used together\n' >&2; exit 2; }
[ "$CHECK" = 0 ] || [ "$PUBLISH_ONLY" = 0 ] \
  || { printf 'bootstrap-runtime: --check inspects a full installation, not --publish-only\n' >&2; exit 2; }

# An installation stops at its first refusal. --check collects every refusal it
# can determine, so code after refuse must also be safe when it returns. A check
# reads facts, never other refusals: where a refusal leaves a fact unknown, the
# fact's own variable says so and the checks that read it are skipped.
# Bash before 4.4 needs the guarded form for an array that can be empty.
refusal_codes=()
refusal_texts=()
refuse() { # <code> <exit status> <text>
  if [ "$CHECK" = 1 ]; then
    refusal_codes+=("$1")
    refusal_texts+=("$3")
    return 0
  fi
  printf 'bootstrap-runtime: %s\n' "$3" >&2
  exit "$2"
}

# Reads release metadata and private records from standard input as data. It
# exits with 1 without a word for a malformed, ambiguous or different document.
IFS= read -r -d '' metadata_program <<'PY' || true
import json, re, sys

# Common to subyard-install.sh and subyard-install-runtime-release.sh, which
# are separate downloads. A test compares both copies.
def unique(pairs):
    members = dict(pairs)
    if len(members) != len(pairs):
        raise ValueError("duplicate key")
    return members

def refuse_constant(name):
    raise ValueError(name)

def read_document():
    document = json.loads(sys.stdin.buffer.read().decode("utf-8"),
                          object_pairs_hook=unique, parse_constant=refuse_constant)
    # An escaped lone surrogate is no text; Python alone would keep it.
    json.dumps(document, ensure_ascii=False).encode("utf-8")
    return document

def has(document, **members):
    # True equals 1 in Python, but not in JSON.
    return type(document) is dict and all(
        type(document.get(name)) is type(value) and document[name] == value for name, value in members.items())

def matches_bundle(document, name, version, digest):
    return (has(document, schemaVersion=1, artifact=name, version=version,
                # The v0.1 wire identity; canonicalRepository records the current home.
                sourceRepository="github.com/Dmitry-Borodin/Subyard")
            and type(document.get("sha256")) is str and document["sha256"].lower() == digest
            and document.get("canonicalRepository") in (None, "github.com/Subyard/Subyard")
            and type(document.get("sourceRevision")) is str and document["sourceRevision"] != "")

def has_inventory(document):
    return has(document, schemaVersion=1, contract="installation-inventory-v1") and len(document) == 2

accepted = True
query, *arguments = sys.argv[1:]
# End of the common part.

try:
    document = read_document()
    if query == "manifest":
        version, arch = arguments
        accepted = has(document, schemaVersion=1, kind="runtime", version=version, os="linux", arch=arch)
    elif query == "draft":
        accepted = has(document, bootstrapDraft="private-release-draft-v1")
    elif query == "provenance":
        accepted = matches_bundle(document, *arguments)
    elif query == "inventory":
        accepted = has_inventory(document)
    elif query == "recovery":
        data, config = arguments
        root = document.get("sourceRoot") if has(document, schemaVersion=2, dataHome=data, configHome=config) else None
        accepted = type(root) is str and root.startswith("/")
        if accepted:
            print(root)
    elif query == "registry-boundary":
        boundary = next(entry["throughVersion"] for entry in document["boundaries"] if has(entry, component="registry"))
        accepted = type(boundary) is str
        if accepted:
            print(boundary)
    else:
        sys.exit("bootstrap-runtime: unknown metadata query")
except (ValueError, RecursionError):
    accepted = False
sys.exit(0 if accepted else 1)
PY
metadata() { python3 -I -X utf8 -c "$metadata_program" "$@"; }

# Apply the updater's rule and refuse unclaimed paths under shared parents.
# Prints the normalized path, or fails and prints the reason.
validate_ancestry() {
  python3 -I -X utf8 - "$1" "$2" <<'PY'
import os, stat, sys

def refuse(text):
    print(text)
    sys.exit(1)

path, name = sys.argv[1:]
root = "/" + os.path.normpath(path).lstrip("/")
if not os.path.isabs(path) or root == "/":
    refuse(f"{name} must be an absolute non-root path")
uid = os.getuid()
current, private = "/", False
parent_mode = os.lstat(current).st_mode
parts = root[1:].split("/")
for index, part in enumerate(parts):
    current = os.path.join(current, part)
    try:
        info = os.lstat(current)
    except FileNotFoundError:
        if parent_mode & 0o022 and not private:
            refuse(f"{name} has a missing component under a shared parent: {current!r}")
        break
    except OSError as error:
        refuse(f"{name} cannot be read: {current!r}: {error.strerror}")
    final = index == len(parts) - 1
    if not stat.S_ISDIR(info.st_mode):
        refuse(f"{name} has a symlink or non-directory ancestor: {current!r}")
    if info.st_uid not in (0, uid):
        refuse(f"{name} has unsafe ownership: {current!r}")
    sticky = info.st_uid == 0 and info.st_mode & stat.S_ISVTX and not final
    contained = info.st_uid == uid and private and not final
    if info.st_mode & 0o022 and not (sticky or contained):
        refuse(f"{name} has unsafe permissions: {current!r}")
    private = private or (info.st_uid == uid and not info.st_mode & 0o077)
    if final and info.st_uid != uid:
        refuse(f"{name} is not operator-owned: {current!r}")
    parent_mode = info.st_mode
sys.stdout.buffer.write(os.fsencode(root) + b"\n")
PY
}

# Validate existing installation ownership without changing the target.
if [ -e "$DATA_HOME" ] || [ -L "$DATA_HOME" ]; then
  validate_data_directory \
    || refuse unsafe-data-directory 1 'unsafe installation data directory'
fi
[ "$PUBLISH_ONLY" = 0 ] || [ -n "$VERSION" ] \
  || { printf 'bootstrap-runtime: --publish-only requires an explicitly chosen --version\n' >&2; exit 2; }

[ "$CHANNEL" = stable ] || { printf 'bootstrap-runtime: unsupported channel: %s\n' "$CHANNEL" >&2; exit 2; }
case "$RUNTIME_ROOT" in /*) ;; *) printf 'bootstrap-runtime: runtime root must be absolute\n' >&2; exit 2 ;; esac
[ "$RUNTIME_ROOT" != / ] || { printf 'bootstrap-runtime: refusing filesystem root\n' >&2; exit 2; }
tools=(python3 sha256sum tar gzip rmdir flock)
if [ "$OFFLINE" = 0 ]; then
  # Only a chosen version from a local directory needs no download.
  case "${VERSION:+${YARD_RELEASE_BASE_URL:-}}" in
    file://*) ;;
    *) tools+=(curl) ;;
  esac
fi
missing_tools=()
for tool in "${tools[@]}"; do
  command -v "$tool" >/dev/null 2>&1 || missing_tools+=("$tool")
done
if [ "$CHECK" = 0 ] && [ "${#missing_tools[@]}" != 0 ]; then
  printf 'bootstrap-runtime: %s is required\n' "${missing_tools[@]}" >&2
  exit 2
fi
has_tool() { [[ " ${missing_tools[*]-} " != *" $1 "* ]]; }
# Nothing is concluded from below a runtime root that is refused.
active_release_known=1
if has_tool python3; then
  if runtime_path="$(validate_ancestry "$RUNTIME_ROOT" 'runtime root')"; then
    RUNTIME_ROOT="$runtime_path"
  else
    active_release_known=0
    refuse unsafe-runtime-root 1 "${runtime_path:-could not inspect the runtime root}"
  fi
fi
existing_runtime=0
if [ -e "$RUNTIME_ROOT/current" ] || [ -L "$RUNTIME_ROOT/current" ]; then
  existing_runtime=1
fi

case "$(uname -s)/$(uname -m)" in
  Linux/x86_64) os=linux; arch=amd64 ;;
  Linux/aarch64|Linux/arm64) os=linux; arch=arm64 ;;
  *)
    os="$(uname -s)"; arch="$(uname -m)"
    refuse unsupported-platform 2 "unsupported platform: $os/$arch" ;;
esac

valid_release_repository() {
  [[ "$1" =~ ^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$ && "$1" != */. && "$1" != */.. ]]
}
valid_release_repository "$REPOSITORY" \
  || { printf 'bootstrap-runtime: invalid release repository\n' >&2; exit 2; }

latest_release_tag() (
  local headers response response_headers result status reset retry_after reason metadata_url tag path repository
  local redirects location expected_repository="$REPOSITORY"
  headers="$(umask 077; mktemp /tmp/subyard-latest.XXXXXX)" || return 1
  trap 'rm -f -- "$headers"' EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  # Like Codex provisioning, use the public redirect instead of the shared REST
  # quota. Follow redirects ourselves so every hop is checked before contact.
  metadata_url="https://github.com/$REPOSITORY/releases/latest"
  for ((redirects=0; redirects<10; redirects++)); do
    if response="$(curl --disable --fail --silent --show-error --head \
      --proto '=https' --tlsv1.2 --retry 0 --max-redirs 0 \
      --connect-timeout 20 --max-time 60 --dump-header "$headers" \
      --write-out '%{http_code}' --output /dev/null "$metadata_url")"; then
      status="$response"
    else
      result=$?
      status=''
      # Only curl's HTTP refusal exit identifies a failing HTTP response.
      [ "$result" != 22 ] || status="$response"
    fi
    # A redirect chain can carry unrelated quota headers; classify the final response.
    response_headers="$(awk '/^HTTP\// {block=""} {block=block $0 ORS} END {printf "%s", block}' "$headers")"
    case "$status" in
      200) break ;;
      301|302|303|307|308)
        location="$(awk 'tolower($1) == "location:" {
          sub(/^[^:]*:[ \t]*/, ""); sub(/\r$/, ""); value=$0; count++
        } END {if (count != 1) exit 1; print value}' <<< "$response_headers")" \
          || { printf 'bootstrap-runtime: latest release redirect needs one Location header\n' >&2; return 1; }
        case "$location" in
          /*) [[ "$location" == //* ]] || location="https://github.com$location" ;;
        esac
        if [[ "$location" != https://github.com/* || "$location" == *[$'\r\n\t ']* ]]; then
          printf 'bootstrap-runtime: latest release redirects must use https and stay on github.com\n' >&2
          return 1
        fi
        # GitHub canonicalizes renamed/transferred repositories via this endpoint.
        path="${location#https://github.com/}"
        if [[ "$path" == */releases/latest ]] && valid_release_repository "${path%/releases/latest}"; then
          expected_repository="${path%/releases/latest}"
        fi
        metadata_url="$location"
        continue ;;
    esac
    reason="could not resolve the stable release${status:+ (HTTP $status)}"
    if [ "$status" = 429 ] || { [ "$status" = 403 ] && \
      grep -Eiq $'^x-ratelimit-remaining: *0\r?$|^retry-after:' <<< "$response_headers"; }; then
      reset="$(awk 'tolower($1) == "x-ratelimit-reset:" {gsub(/\r/, "", $2); print $2}' <<< "$response_headers")"
      retry_after="$(awk 'tolower($1) == "retry-after:" {sub(/^[^:]*:[ \t]*/, ""); sub(/\r$/, ""); print}' <<< "$response_headers")"
      if [[ "$retry_after" =~ ^[0-9]+$ ]]; then retry_after="$retry_after seconds"; fi
      reason="GitHub rate limit refused latest release request (HTTP $status)"
      if [ -n "$reset" ]; then reason+=" (reset at Unix time $reset)"
      else reason+=" (reset time unavailable)"; fi
      reason+="${retry_after:+ (retry after $retry_after)}"
    fi
    printf 'bootstrap-runtime: %s\n' "$reason" >&2
    return 1
  done
  if [ "$redirects" = 10 ]; then
    printf 'bootstrap-runtime: too many latest release redirects\n' >&2
    return 1
  fi
  path="${metadata_url#https://github.com/}"
  repository="${path%/releases/tag/*}"
  tag="${path#"$repository/releases/tag/"}"
  if [[ "${repository,,}" != "${expected_repository,,}" || "$path" != "$repository/releases/tag/$tag" ]] || \
    ! [[ "$tag" =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]; then
    printf 'bootstrap-runtime: latest release redirect does not name a valid stable release tag\n' >&2
    return 1
  fi
  printf '%s\n' "$tag"
)

# installed_core_newer LATEST prints the version named by the `current` link's
# release ID when its X.Y.Z core is greater than the stable LATEST core. Only the
# core decides; a name without a canonical core keeps the ordinary path.
installed_core_newer() {
  local latest="$1" target release version core index number='(0|[1-9][0-9]*)'
  [ -L "$RUNTIME_ROOT/current" ] || return 1
  target="$(readlink -- "$RUNTIME_ROOT/current")" || return 1
  release="${target##*/}"
  [[ "$release" == *-* ]] || return 1
  version="${release%-*}"
  core="${version%%[-+]*}"
  [[ "$core" =~ ^$number\.$number\.$number$ ]] || return 1
  local -a installed=("${BASH_REMATCH[@]:1}")
  [[ "$latest" =~ ^$number\.$number\.$number$ ]] || return 1
  local -a published=("${BASH_REMATCH[@]:1}")
  for index in 0 1 2; do
    if [ "${#installed[index]}" != "${#published[index]}" ]; then
      [ "${#installed[index]}" -gt "${#published[index]}" ] || return 1
      break
    fi
    if [ "${installed[index]}" != "${published[index]}" ]; then
      [[ "${installed[index]}" > "${published[index]}" ]] || return 1
      break
    fi
    [ "$index" != 2 ] || return 1
  done
  # The hint repeats only installer-safe characters; anything else shows the core.
  case "$version" in *[!A-Za-z0-9._+-]*) version="$core" ;; esac
  printf '%s\n' "$version"
}

tag=""
channel_selected=0
if [ -z "$VERSION" ]; then
  [ "$OFFLINE" = 0 ] || { printf 'bootstrap-runtime: offline mode requires --version\n' >&2; exit 2; }
  if [ "$CHECK" = 0 ]; then
    tag="$(latest_release_tag)" || exit 1
  elif has_tool curl && ! tag="$(latest_release_tag 2>&1)"; then
    refuse release-unresolved 1 "${tag//bootstrap-runtime: /}"
    tag=''
  fi
  VERSION="${tag#v}"
  channel_selected=1
else
  tag="${YARD_RELEASE_TAG:-v$VERSION}"
fi
# Only --check gets here without a version: the latest release is unknown.
if [ -n "$VERSION" ]; then
  [[ "$VERSION" =~ ^[A-Za-z0-9][A-Za-z0-9._+-]*$ ]] \
    || { printf 'bootstrap-runtime: unsafe version\n' >&2; exit 2; }
  [[ "$tag" =~ ^[A-Za-z0-9][A-Za-z0-9._+-]*$ ]] \
    || { printf 'bootstrap-runtime: invalid release tag\n' >&2; exit 2; }
fi

if [ "$PUBLISH_ONLY" = 0 ]; then
# Pick the files that new interactive and login shells actually read. The stable `current` link
# keeps completion valid across upgrades and rollback.
RC="${YARD_SHELL_RC:-}"
if [ -z "$RC" ]; then
  case "${SHELL:-}" in
    *zsh) RC="${ZDOTDIR:-$HOME}/.zshrc" ;;
    *) RC="$HOME/.bashrc" ;;
  esac
fi
LOGIN_RC="${YARD_LOGIN_RC:-}"
if [ -z "$LOGIN_RC" ]; then
  case "${SHELL:-}" in
    *zsh) LOGIN_RC="${ZDOTDIR:-$HOME}/.zprofile" ;;
    *)
      if [ -f "$HOME/.bash_profile" ]; then LOGIN_RC="$HOME/.bash_profile"
      elif [ -f "$HOME/.bash_login" ]; then LOGIN_RC="$HOME/.bash_login"
      else LOGIN_RC="$HOME/.profile"
      fi
      ;;
  esac
fi
case "${RC##*/}" in
  *zsh*) primary_shell=zsh ;;
  *bash*) primary_shell=bash ;;
  *) case "${SHELL:-}" in *zsh) primary_shell=zsh ;; *) primary_shell=bash ;; esac ;;
esac
completion="$RUNTIME_ROOT/current/completions/yard.$primary_shell"

# Configure both supported shells by default. Explicit startup-file overrides remain scoped to
# the selected files, including the bounded source-install migration entrypoints below.
shell_rcs=("$RC")
shell_completions=("$completion")
login_rcs=("$LOGIN_RC")
login_shells=("$primary_shell")
if [ -z "${YARD_SHELL_RC:-}" ]; then
  case "${SHELL:-}" in
    *zsh) shell_rcs+=("$HOME/.bashrc"); shell_completions+=("$RUNTIME_ROOT/current/completions/yard.bash") ;;
    *) shell_rcs+=("${ZDOTDIR:-$HOME}/.zshrc"); shell_completions+=("$RUNTIME_ROOT/current/completions/yard.zsh") ;;
  esac
fi
if [ -z "${YARD_LOGIN_RC:-}" ]; then
  case "${SHELL:-}" in
    *zsh)
      if [ -f "$HOME/.bash_profile" ]; then login_rcs+=("$HOME/.bash_profile")
      elif [ -f "$HOME/.bash_login" ]; then login_rcs+=("$HOME/.bash_login")
      else login_rcs+=("$HOME/.profile")
      fi
      login_shells+=(bash)
      ;;
    *) login_rcs+=("${ZDOTDIR:-$HOME}/.zprofile"); login_shells+=(zsh) ;;
  esac
fi

# Recovery is an explicit legacy signal; launcher markers alone may be ambiguous.
SOURCE_INGRESS_ROOT=''
SOURCE_INGRESS_CLASS=none
physical_runtime_root="$(readlink -f -- "$RUNTIME_ROOT")" || physical_runtime_root="$RUNTIME_ROOT"
# Runtime ownership takes precedence over checkout markers and recovery metadata:
# another runtime must be selected explicitly before assessing its source state.
yard_link="$BIN_DIR/yard"
sy_link="$BIN_DIR/sy"
yard_target=''
candidate_source=''
if [ -L "$yard_link" ] && [ -L "$sy_link" ]; then
  yard_target="$(readlink -f -- "$yard_link")" || yard_target=''
  sy_target="$(readlink -f -- "$sy_link")" || sy_target=''
  if [ -n "$yard_target" ] && [ "$yard_target" = "$sy_target" ]; then
    case "$yard_target" in
      */bin/yard)
        candidate_source="$(cd "$(dirname "$yard_target")/.." && pwd -P)"
        candidate_parent="$(dirname "$candidate_source")"
        source_runtime="$(dirname "$candidate_parent")"
        if [ "$(basename "$candidate_parent")" = releases ] &&
           [ -f "$candidate_source/bin/yard-engine" ] && [ -L "$source_runtime/current" ] &&
           [ "$source_runtime" != "$physical_runtime_root" ]; then
          SOURCE_INGRESS_CLASS=runtime
          printf -v other_runtime 'entrypoints belong to runtime %s; re-run with --runtime-root %q' \
            "$source_runtime" "$source_runtime"
          active_release_known=0
          refuse other-runtime 1 "$other_runtime"
        fi
        ;;
    esac
  fi
fi
# A crash while switching the two launchers can leave a recognized recovery
# journal but no longer leave two equal source links. Recover the descriptor
# from its operator-owned manifest; the verified candidate revalidates every
# path and resource before it mutates anything.
source_recovery="$DATA_HOME/recovery/pre-go-source"
source_manifest="$source_recovery/source-install-manifest.json"
source_transaction="$source_recovery/transaction"
# Prints the source root of a pending recovery and nothing for a finished one.
# Fails with 1 when the metadata is unsafe or invalid, with 2 without Python.
pending_recovery_source() {
  local file state root physical_home physical_source
  [ -d "$source_recovery" ] && [ ! -L "$source_recovery" ] && [ -O "$source_recovery" ] || return 1
  for file in "$source_manifest" "$source_transaction"; do
    [ -f "$file" ] && [ ! -L "$file" ] && [ -O "$file" ] || return 1
  done
  [ -r "$source_transaction" ] && state="$(<"$source_transaction")" || return 1
  case "$state" in
    $'schema=1\nphase=complete\nstep=complete') return 0 ;;
    $'schema=1\nphase=prepared\nstep=none'|\
    $'schema=1\nphase=applying\nstep=config-import'|\
    $'schema=1\nphase=applying\nstep=legacy-archive'|\
    $'schema=1\nphase=applying\nstep=state-migration'|\
    $'schema=1\nphase=applying\nstep=source-import-ready'|\
    $'schema=1\nphase=applying\nstep=shell-integration'|\
    $'schema=1\nphase=applying\nstep=entrypoint-switch') ;;
    *) return 1 ;;
  esac
  has_tool python3 || return 2
  [ -r "$source_manifest" ] && root="$(metadata recovery "$DATA_HOME" "$CONFIG_HOME" < "$source_manifest")" || return 1
  case "$root" in *$'\n'*|*$'\t'*|'') return 1 ;; esac
  physical_home="$(readlink -f -- "$HOME")" && physical_source="$(readlink -f -- "$root")" &&
    [[ "$physical_source" == "$physical_home"/* ]] || return 1
  printf '%s\n' "$root"
}
# What the metadata says about a source: none, pending, or unknown when it is
# invalid, needs Python, or lies in a data directory that is refused.
recovery=none
if [ -e "$source_recovery" ] || [ -L "$source_recovery" ]; then
  recovery=unknown
  if validate_data_directory; then
    SOURCE_INGRESS_ROOT="$(pending_recovery_source)" && recovery_status=0 || recovery_status=$?
    case "$recovery_status" in
      0) recovery=none; [ -z "$SOURCE_INGRESS_ROOT" ] || { recovery=pending; SOURCE_INGRESS_CLASS=legacy; } ;;
      2) ;;
      *) refuse source-recovery-invalid 1 'source recovery metadata is unsafe or invalid' ;;
    esac
  fi
fi
# A pending recovery keeps its exact source descriptor and owner. Without it,
# only the dispatcher proves a legacy source; a native marker stays ambiguous.
if [ "$recovery" = none ] && [ "$SOURCE_INGRESS_CLASS" = none ] && [ -n "$candidate_source" ]; then
  case "$yard_target" in
    "$physical_runtime_root"/*) ;;
    *)
      if [ -f "$candidate_source/config/commands.registry" ] &&
         [ -f "$candidate_source/completions/yard.bash" ]; then
        if grep -Fqs 'thin dispatcher over scripts/' "$yard_target"; then
          SOURCE_INGRESS_ROOT="$candidate_source"
          SOURCE_INGRESS_CLASS=legacy
        elif grep -Fqs 'Stable launcher for a release-installed native Go control-plane engine.' "$yard_target"; then
          SOURCE_INGRESS_CLASS=checkout
          refuse checkout-entrypoints 1 "entrypoints point at the checkout $candidate_source; if this is an installation older than v0.11.0, see docs/reference/legacy-migration-support.md"
        fi
      fi
      ;;
  esac
fi
# Source-only installations cannot enter the supported update boundary. Refuse
# before publishing a runtime or changing their entrypoints. Existing protected
# journals still route through their exact sealed release owner.
if [ -n "$SOURCE_INGRESS_ROOT" ] && [ "$active_release_known" = 1 ] && [ "$existing_runtime" = 0 ]; then
  refuse unsupported-source 1 "Sources before v0.11.0 are unsupported. Stage verified current tooling with subyard-install.sh --version <version> --publish-only, then run the printed candidate's bin/yard uninstall --full. Full uninstall deletes this installation's owned data; review and confirm its removal plan. After verified cleanup, install a new version separately."
fi

# A channel selection, like a plain yard update, never installs a release older
# than the active one. It refuses before any prompt, cache directory or download;
# explicit selections stay with the candidate's own update.
if [ "$channel_selected" = 1 ] && [ "$active_release_known" = 1 ] && installed_version="$(installed_core_newer "$VERSION")"; then
  root_argument=''
  [ "$RUNTIME_ROOT" = "$DATA_HOME/runtime" ] || root_argument=" --runtime-root $(printf '%q' "$RUNTIME_ROOT")"
  refuse newer-release-installed 1 "$(
    printf 'installed version %s is newer than the latest published release %s; no release was selected and nothing was changed\n' "$installed_version" "$VERSION"
    printf '  to re-run the installed release, which also completes an interrupted install: subyard-install.sh --version %s%s\n' "$installed_version" "$root_argument"
    printf '  (an unpublished build needs its own assets: YARD_RELEASE_BASE_URL, or --offline with a complete release cache)\n'
    printf '  to select the older release explicitly, use its own subyard-install.sh --version %q%s from %q\n' "$VERSION" "$root_argument" "https://github.com/$REPOSITORY/releases/tag/$tag"
  )"
fi
fi

installation_changes=(
  "use verified Subyard $VERSION for $os/$arch"
  "install the immutable runtime under $RUNTIME_ROOT"
  'complete the installed release transition before publishing CLI entrypoints'
  "link yard and sy under $BIN_DIR"
  'configure login PATH and shell completion'
)
[ -z "${SOURCE_INGRESS_ROOT:-}" ] \
  || installation_changes+=('assess the recognized source state with the selected release before continuing')

describe_installation() {
  printf 'Install the yard CLI\nThis will:\n'
  printf '  - %s;\n' "${installation_changes[@]:0:4}"
  printf '  - %s.\n' "${installation_changes[@]:4}"
}

if [ -n "$VERSION" ] && has_tool python3; then
  release_dir="$(validate_ancestry "$CACHE_ROOT/$VERSION" 'versioned release cache')" \
    || refuse unsafe-release-cache 1 "${release_dir:-could not inspect the versioned release cache}"
fi

# The report is written without the tools that can be missing. Bytes that are
# not UTF-8 become U+FFFD: the report stays JSON, but such a path is not exact.
json_string() {
  local LC_ALL=C text="$1" slash="\\" code hex char
  local c=$'[\x80-\xbf]'
  local utf8=$'[\x01-\x7f]|[\xc2-\xdf]'"$c"$'|\xe0[\xa0-\xbf]'"$c"$'|[\xe1-\xec\xee\xef]'"$c$c"
  utf8+=$'|\xed[\x80-\x9f]'"$c"$'|\xf0[\x90-\xbf]'"$c$c"$'|[\xf1-\xf3]'"$c$c$c"$'|\xf4[\x80-\x8f]'"$c$c"
  [[ "$text" =~ ^($utf8)*$ ]] || text="${text//[$'\x80'-$'\xff']/$'\xef\xbf\xbd'}"
  text="${text//"$slash"/"$slash$slash"}"
  text="${text//'"'/"$slash\""}"
  for code in {1..31}; do
    printf -v hex '%02x' "$code"
    printf -v char '%b' "\\x$hex"
    text="${text//"$char"/"${slash}u00$hex"}"
  done
  printf '"%s"' "$text"
}
json_list() {
  local separator='' item
  printf '['
  for item in "$@"; do printf '%s' "$separator"; json_string "$item"; separator=,; done
  printf ']'
}
root_access() {
  if [ "$(id -u)" = 0 ]; then printf ready
  elif ! command -v sudo >/dev/null 2>&1; then printf unavailable
  elif sudo -n true </dev/null >/dev/null 2>&1; then printf ready
  else printf password
  fi
}
report_check() {
  local version=null existing=null active index separator=''
  local -a changes=()
  if [ -n "$VERSION" ]; then
    version="$(json_string "$VERSION")"
    changes=("${installation_changes[@]}")
  fi
  if [ "$existing_runtime" = 1 ]; then
    active="$(readlink -- "$RUNTIME_ROOT/current")" || active=''
    active="${active##*/}"
    existing="{\"release\":$(json_string "$active"),\"version\":$(json_string "${active%-*}")}"
  fi
  printf '{"schemaVersion":1,"version":%s,"platform":{"os":%s,"arch":%s}' \
    "$version" "$(json_string "$os")" "$(json_string "$arch")"
  printf ',"paths":{"runtime":%s,"data":%s,"config":%s,"cache":%s,"bin":%s,"shellFiles":%s}' \
    "$(json_string "$RUNTIME_ROOT")" "$(json_string "$DATA_HOME")" "$(json_string "$CONFIG_HOME")" \
    "$(json_string "$CACHE_ROOT")" "$(json_string "$BIN_DIR")" "$(json_list "${login_rcs[@]}" "${shell_rcs[@]}")"
  printf ',"changes":%s,"existingRuntime":%s,"missingTools":%s,"root":"%s","refusals":[' \
    "$(json_list ${changes[@]+"${changes[@]}"})" "$existing" "$(json_list ${missing_tools[@]+"${missing_tools[@]}"})" "$(root_access)"
  for ((index = 0; index < ${#refusal_codes[@]}; index++)); do
    printf '%s{"code":"%s","text":%s}' "$separator" "${refusal_codes[index]}" "$(json_string "${refusal_texts[index]}")"
    separator=,
  done
  printf ']}\n'
}
if [ "$CHECK" = 1 ]; then
  report_check
  exit 0
fi
name="subyard-$VERSION-$os-$arch.tar.gz"

safe_release_input() {
  local owner mode
  [ -f "$1" ] && [ ! -L "$1" ] || return 1
  read -r owner mode < <(stat -c '%u %a' -- "$1") || return 1
  [ "$owner" = 0 ] || [ "$owner" = "$UID" ] || return 1
  (( (8#$mode & 0022) == 0 ))
}

read_release_asset() {
  local asset="$1"
  if [ "$OFFLINE" = 1 ]; then
    safe_release_input "$release_dir/$asset" && cat -- "$release_dir/$asset"
    return
  fi
  case "${YARD_RELEASE_BASE_URL:-}" in
    file://*) cat -- "${YARD_RELEASE_BASE_URL#file://}/$asset" ;;
    https://*) curl -fsSL --proto '=https' --tlsv1.2 "$YARD_RELEASE_BASE_URL/$asset" ;;
    '') curl -fsSL --proto '=https' --tlsv1.2 "https://github.com/$REPOSITORY/releases/download/$tag/$asset" ;;
    *) printf 'bootstrap-runtime: release base URL must use https:// or file://\n' >&2; return 2 ;;
  esac
}

# Read the capability before writing the cache or invoking the publisher.
bundle_metadata="$(read_release_asset "$name.manifest.json")" \
  || { printf 'bootstrap-runtime: could not read the release manifest\n' >&2; exit 1; }
metadata manifest "$VERSION" "$arch" <<<"$bundle_metadata" \
  || { printf 'bootstrap-runtime: incompatible release manifest\n' >&2; exit 1; }
refuse_unsupported_bootstrap() {
  printf 'bootstrap-runtime: Subyard %q does not support this bootstrap\n' "$VERSION" >&2
  if [ "$PUBLISH_ONLY" = 1 ]; then
    # The tagged bootstrap option parser first adds --publish-only in v0.18.9.
    if ! [[ "$tag" =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]; then
      printf '  Check the selected release\047s own installer help for publication-only staging support.\n' >&2
      exit 1
    fi
    case "$tag" in
      v0.[0-9].*|v0.1[0-7].*|v0.18.[0-8])
        printf '  Publication-only staging is unavailable in this release\047s own installer.\n' >&2
        exit 1 ;;
    esac
  fi
  local arguments=(--version "$VERSION")
  [ "$channel_explicit" = 0 ] || arguments+=(--channel "$CHANNEL")
  if [ "$runtime_root_explicit" = 1 ] || [ "$RUNTIME_ROOT" != "$DATA_HOME/runtime" ]; then
    arguments+=(--runtime-root "$RUNTIME_ROOT")
  fi
  [ "$OFFLINE" = 0 ] || arguments+=(--offline)
  [ "$PUBLISH_ONLY" = 0 ] || arguments+=(--publish-only)
  [ "$ASSUME_YES" != 1 ] || arguments+=(--yes)
  if [ "$OFFLINE" = 0 ]; then
    printf '  Download this release\047s own subyard-install.sh from %q\n' "https://github.com/$REPOSITORY/releases/tag/$tag" >&2
  else
    printf '  Use this release\047s own subyard-install.sh with your offline cache.\n' >&2
  fi
  { printf '  Run bash subyard-install.sh'; printf ' %q' "${arguments[@]}"; printf '\n'; } >&2
  exit 1
}
metadata draft <<<"$bundle_metadata" || refuse_unsupported_bootstrap

bundle="$release_dir/$name"
checksum="$bundle.sha256"
manifest="$bundle.manifest.json"
provenance="$bundle.provenance.json"
draft_root=''
preflight_dir=''
cleanup_bootstrap() {
  if [ -n "$preflight_dir" ]; then
    if ! rm -f -- "$preflight_dir/$name" "$preflight_dir/$name.sha256" "$preflight_dir/$name.provenance.json" ||
       ! rmdir -- "$preflight_dir"; then
      printf 'bootstrap-runtime: verification scratch remains at %q\n' "$preflight_dir" >&2
    fi
  fi
  if [ -n "$draft_root" ]; then
    if ! (
      [ ! -L "$draft_root" ] && cd -- "$draft_root" &&
        rm -f -- update.lock installation.json &&
        { [ ! -e releases ] || rmdir -- releases; }
    ) || ! rmdir -- "$draft_root"; then
      printf 'bootstrap-runtime: draft contains preserved entries at %q\n' "$draft_root" >&2
    fi
  fi
}

# Verify the exact archive before starting its engine. Online inputs are kept
# in private scratch until the probe and any first-install confirmation pass.
probe_dir="$release_dir"
if [ "$OFFLINE" = 0 ]; then
  trap cleanup_bootstrap EXIT
  preflight_dir="$(umask 077; mktemp -d /tmp/subyard-bootstrap-preflight.XXXXXX)"
  probe_dir="$preflight_dir"
  for suffix in '' .sha256 .provenance.json; do
    (umask 077; read_release_asset "$name$suffix" > "$probe_dir/$name$suffix") \
      || { printf 'bootstrap-runtime: release download failed; current runtime was not changed\n' >&2; exit 1; }
  done
fi
probe_bundle="$probe_dir/$name"
for input in "$probe_bundle" "$probe_bundle.sha256" "$probe_bundle.provenance.json"; do
  safe_release_input "$input" \
    || { printf 'bootstrap-runtime: release verification inputs are unavailable\n' >&2; exit 1; }
done
read -r expected _ < "$probe_bundle.sha256" || true
actual="$(sha256sum < "$probe_bundle" | cut -d' ' -f1)"
[[ "$expected" =~ ^[0-9a-fA-F]{64}$ && "${expected,,}" = "$actual" ]] \
  || { printf 'bootstrap-runtime: release checksum mismatch\n' >&2; exit 1; }
metadata provenance "$name" "$VERSION" "$actual" < "$probe_bundle.provenance.json" \
  || { printf 'bootstrap-runtime: provenance does not match the bundle\n' >&2; exit 1; }

probe_engine() { # <plan> <confirmation> [DATA_HOME CONFIG_HOME]
  python3 -I -X utf8 - "$probe_bundle" "$@" <<'PY'
import errno, fcntl, os, shutil, subprocess, sys, tarfile


def legacy_confirmation(tty):
    while True:
        tty.write(b"Proceed? [y/N] ")
        line = tty.readline()
        if not line.endswith(b"\n"):
            return False
        reply = line.strip().lower()
        if reply in (b"y", b"yes"):
            return True
        if reply in (b"", b"n", b"no"):
            return False
        tty.write(b"\nUnrecognized answer; asking again.\n")


try:
    with tarfile.open(sys.argv[1], "r:gz") as bundle:
        engines = [member for member in bundle.getmembers() if member.name in ("./bin/yard-engine", "bin/yard-engine")]
        if len(engines) != 1 or not engines[0].isreg():
            sys.exit("bootstrap-runtime: invalid bundle engine")
        flags = os.MFD_CLOEXEC | os.MFD_ALLOW_SEALING
        try:
            fd = os.memfd_create("subyard-bootstrap-engine", flags | 0x0010)  # Linux MFD_EXEC
        except OSError as err:
            if err.errno != errno.EINVAL:
                raise
            fd = os.memfd_create("subyard-bootstrap-engine", flags)
        with os.fdopen(fd, "wb", buffering=0) as sealed, bundle.extractfile(engines[0]) as engine:
            shutil.copyfileobj(engine, sealed)
            os.fchmod(fd, 0o500)
            fcntl.fcntl(fd, fcntl.F_ADD_SEALS,
                        fcntl.F_SEAL_WRITE | fcntl.F_SEAL_GROW | fcntl.F_SEAL_SHRINK | fcntl.F_SEAL_SEAL)
            executable = f"/proc/self/fd/{fd}"
            options = {"pass_fds": (fd,), "cwd": "/", "env": {"PATH": os.defpath}}
            probe_options = dict(options, stdin=subprocess.DEVNULL, capture_output=True, timeout=15)
            probe = subprocess.run([executable, "_bootstrap-draft-capability"], **probe_options)
            if probe.returncode or probe.stdout != b"private-release-draft-v1\n":
                sys.exit(2)
            if len(sys.argv) == 6:
                # One installation per host: refuse before consent and any write.
                # An older engine prints no capability; a slow Incus does not block.
                check_env = dict(options["env"], **{key: os.environ[key] for key in
                    ("SUBYARD_INCUS_SOCKET", "INCUS_SOCKET", "INCUS_DIR") if key in os.environ})
                try:
                    check = subprocess.run([executable, "_single-installation", sys.argv[4], sys.argv[5]],
                                           **dict(probe_options, env=check_env))
                except subprocess.TimeoutExpired:
                    check = None
                if check is not None and check.stdout.startswith(b"single-installation-v1\n") and check.returncode == 1:
                    sys.stderr.buffer.write(b"bootstrap-runtime: " + check.stderr)
                    sys.exit(5)
            sys.stdout.buffer.write(os.fsencode(sys.argv[2]) + b"\n")
            sys.stdout.buffer.flush()
            if sys.argv[3] != "terminal":
                sys.exit(0)
            capability = subprocess.run([executable, "_confirm", "--supported"], **probe_options)
            with open("/dev/tty", "r+b", buffering=0) as tty:
                # Older releases support private drafts without a native confirmation reader.
                if capability.returncode or capability.stdout != b"terminal-confirmation-v1\n":
                    sys.exit(0 if legacy_confirmation(tty) else 4)
                result = subprocess.run([executable, "_confirm", "n", "Proceed?"],
                                        stdin=tty, stdout=tty, **options)
            sys.exit(0 if result.returncode == 0 else 4)
except KeyboardInterrupt:
    sys.exit(130)
except (OSError, tarfile.TarError, subprocess.TimeoutExpired):
    sys.exit("bootstrap-runtime: could not query the verified release engine")
PY
}

confirmation=none
if [ "$PUBLISH_ONLY" = 0 ]; then
  need_path_line=1
  case ":$PATH:" in *":$BIN_DIR:"*) need_path_line=0 ;; esac
  if [ -f "$RC" ] && grep -qF "export PATH=\"$BIN_DIR:" "$RC"; then
    need_path_line=0
  fi
  plan="$(describe_installation)"
  if [ "$ASSUME_YES" != 1 ] && [ "$existing_runtime" = 0 ]; then
    if [ -t 1 ] && [ -r /dev/tty ]; then
      confirmation=terminal
    else
      confirmation=missing-terminal
    fi
  fi
else
  printf -v plan 'Stage verified Subyard %s for %s/%s under %s; activation requires a separate plan and consent.' "$VERSION" "$os" "$arch" "$RUNTIME_ROOT"
fi

probe_result=0
# Only a first installation can be another installation on this host.
if [ "$PUBLISH_ONLY" = 0 ] && [ "$existing_runtime" = 0 ]; then
  probe_engine "$plan" "$confirmation" "$DATA_HOME" "$CONFIG_HOME" || probe_result=$?
else
  probe_engine "$plan" "$confirmation" || probe_result=$?
fi
case "$probe_result" in
  0) ;;
  2) refuse_unsupported_bootstrap ;;
  4) ;;
  130) exit 130 ;;
  *) exit 1 ;;
esac
if [ "$probe_result" = 4 ]; then
  printf 'bootstrap-runtime: cancelled\n' >&2
  exit 1
fi
if [ "$confirmation" = missing-terminal ]; then
  printf 'bootstrap-runtime: confirmation requires a terminal; rerun with --yes for automation\n' >&2
  exit 1
fi

install -d -m 0700 "$release_dir"

fetch() { # <name> <destination> [metadata already read]
  local asset="$1" destination="$2" temporary
  [ "$OFFLINE" = 0 ] || { safe_release_input "$destination"; return; }
  temporary="$(mktemp "$release_dir/.$asset.download.XXXXXX")" || return
  trap 'rm -f "$temporary"' RETURN
  if [ "$#" = 3 ]; then
    printf '%s\n' "$3" > "$temporary" || return
  elif [ -n "$preflight_dir" ] && [ -f "$preflight_dir/$asset" ]; then
    cat -- "$preflight_dir/$asset" > "$temporary" || return
  else
    read_release_asset "$asset" > "$temporary" || return
  fi
  chmod 0600 "$temporary" || return
  mv -f "$temporary" "$destination" || return
  trap - RETURN
}

fetch "$name.manifest.json" "$manifest" "$bundle_metadata" \
  || { printf 'bootstrap-runtime: could not cache the release manifest\n' >&2; exit 1; }
for suffix in '' .sha256 .provenance.json; do
  fetch "$name$suffix" "$bundle$suffix" \
    || { printf 'bootstrap-runtime: release download failed; current runtime was not changed\n' >&2; exit 1; }
done

installer="$release_dir/subyard-install-runtime-release.sh"
installer_checksum="$installer.sha256"
for suffix in '' .sha256; do
  fetch "subyard-install-runtime-release.sh$suffix" "$installer$suffix" \
    || { printf 'bootstrap-runtime: installer download failed; current runtime was not changed\n' >&2; exit 1; }
done
read -r installer_expected _ < "$installer_checksum" || true
installer_actual="$(sha256sum "$installer" | cut -d' ' -f1)"
[ "${installer_actual,,}" = "${installer_expected,,}" ] && [ "${#installer_actual}" = 64 ] \
  || { printf 'bootstrap-runtime: installer checksum mismatch\n' >&2; exit 1; }
[ "$(stat -c '%a' "$installer")" = 700 ] || chmod 0700 "$installer"

# Keep the exact cache generations verified by the publisher across consent.
cache_request() {
  python3 -I -X utf8 - "$bundle" "$checksum" "$manifest" "$provenance" "$installer" "$installer_checksum" <<'PY'
import json, os, sys
entries = []
for path in sys.argv[1:]:
    info = os.stat(path, follow_symlinks=False)
    entries.append(dict(Path=path, Device=info.st_dev, Inode=info.st_ino,
                        Mode=info.st_mode, UID=info.st_uid, GID=info.st_gid,
                        Size=info.st_size, Modified=info.st_mtime_ns,
                        Changed=info.st_ctime_ns, Link=""))
print(json.dumps({"VerifiedCacheInputs": entries}))
PY
}
if [ "$PUBLISH_ONLY" = 0 ] && [ "$existing_runtime" = 1 ]; then
  verified_cache="$(cache_request)"
fi
# The verified candidate validates both installation scopes before activation.
# The publisher passes this bounded request to that exact engine after verification.
unset SUBYARD_INSTALL_ENTRYPOINTS
unset SUBYARD_INSTALL_RUNTIME_SCOPE SUBYARD_BOOTSTRAP_DRAFT_V1
unset YARD_ENGINE_PATH
unset SUBYARD_SOURCE_INGRESS_V1_CLASS SUBYARD_SOURCE_INGRESS_V1_ROOT SUBYARD_SOURCE_INGRESS_V1_DATA
unset SUBYARD_SOURCE_INGRESS_V1_BIN SUBYARD_SOURCE_INGRESS_V1_RC SUBYARD_SOURCE_INGRESS_V1_LOGIN_RC
if [ "$PUBLISH_ONLY" = 0 ]; then
  trap cleanup_bootstrap EXIT
  # The engine refuses a file that is listed twice.
  startup_files=()
  for file in "${shell_rcs[@]}" "${login_rcs[@]}"; do
    for known in ${startup_files[@]+"${startup_files[@]}"}; do
      [ "$known" != "$file" ] || continue 2
    done
    startup_files+=("$file")
  done
  entrypoints="{\"BinDir\":$(json_string "$BIN_DIR"),\"ShellFiles\":$(json_list "${startup_files[@]}")}"
  export SUBYARD_INSTALL_ENTRYPOINTS="$entrypoints"
fi

printf 'channel=%s available=%s platform=%s/%s\n' "$CHANNEL" "$VERSION" "$os" "$arch"
if [ "$PUBLISH_ONLY" = 1 ]; then
  published_release="$("$installer" --runtime-root "$RUNTIME_ROOT" --publish-only \
    --bundle "$bundle" --checksum "$checksum" --manifest "$manifest" --provenance "$provenance")"
  case "$published_release" in
    releases/"$VERSION"-*) ;;
    *) printf 'bootstrap-runtime: installer returned an invalid published release identity\n' >&2; exit 1 ;;
  esac
  candidate="$RUNTIME_ROOT/$published_release"
  [ -x "$candidate/bin/yard" ] \
    || { printf 'bootstrap-runtime: published candidate launcher is unavailable\n' >&2; exit 1; }
  printf 'staged release=%s candidate=%s\n' "$published_release" "$candidate"
  # Updaters through the candidate's registry boundary cannot read its registry.
  active_release="$(readlink -- "$RUNTIME_ROOT/current" 2>/dev/null || true)"
  active_version="${active_release#releases/}"
  active_version="${active_version%-*}"
  registry_boundary="$(metadata registry-boundary 2>/dev/null < "$candidate/config/release-rollback.json" || true)"
  if [ -n "$active_version" ] && [ -n "$registry_boundary" ] \
    && [ "$(printf '%s\n%s\n' "$active_version" "$registry_boundary" | sort -V | tail -n 1)" = "$registry_boundary" ]; then
    printf 'bootstrap-runtime: the active release %s cannot select this staged release with yard update; finish the update with subyard-install.sh --version %s\n' \
      "$active_version" "$VERSION" >&2
  fi
  exit 0
fi
run_transition=0
if [ "$existing_runtime" = 0 ]; then
  "$installer" --runtime-root "$RUNTIME_ROOT" \
    --bundle "$bundle" --checksum "$checksum" --manifest "$manifest" --provenance "$provenance"
  candidate="$(readlink -f -- "$RUNTIME_ROOT/current")"
else
  # Use a sibling so the approved directory can be renamed into the live store.
  # The publisher verifies the bundle and its engine in the isolated scope.
  draft_root="$(mktemp -d -- "$(dirname -- "$RUNTIME_ROOT")/.subyard-release-draft-XXXXXXXX")"
  chmod 00700 "$draft_root"
  read -r bundle_expected _ < "$checksum" || true
  bundle_expected="${bundle_expected,,}"
  published_release="$(SUBYARD_INSTALL_RUNTIME_SCOPE=private-draft "$installer" --runtime-root "$draft_root" --publish-only \
    --bundle "$bundle" --checksum "$checksum" --manifest "$manifest" --provenance "$provenance")"
  if [[ ! "$bundle_expected" =~ ^[0-9a-f]{64}$ || "$published_release" != "releases/$VERSION-${bundle_expected:0:12}" ]]; then
    printf 'bootstrap-runtime: installer returned an invalid release draft identity\n' >&2
    exit 1
  fi
  candidate="$draft_root/$published_release"
  [ -x "$candidate/bin/yard" ] \
    || { printf 'bootstrap-runtime: verified draft launcher is unavailable\n' >&2; exit 1; }
  run_transition=1
fi

# A crash after initial publication can leave current without configuration.
# Retry creates only a missing root; existing-runtime directories keep their mode.
if [ "$existing_runtime" = 0 ] || [ ! -d "$CONFIG_HOME" ]; then
  install -d -m 0700 "$CONFIG_HOME"
fi
installation() {
  env YARD_RUNTIME_ROOT="$RUNTIME_ROOT" YARD_RELEASE_CACHE="$CACHE_ROOT" \
    SUBYARD_REPOSITORY_ROOT="$candidate" "$candidate/bin/yard-engine" _installation "$@"
}
# An installed release may still own history the candidate cannot read, such as
# its own interrupted first installation. The candidate classifies it; the
# installer runs only the installed release's migrate it names, and otherwise
# the candidate's transition reports its own refusal. A failed query names no
# step: the candidate's transition then reports every refusal it can determine.
history_owner=''
# The commands below only name a pending profile provision: it can wait for a long
# time, and the installer still has steps to finish.
export SUBYARD_INSTALLER_RUN=1
if [ "$run_transition" = 1 ] && [ -z "$SOURCE_INGRESS_ROOT" ]; then
  history_owner="$(installation history-owner "${published_release#releases/}" </dev/null)" || {
    printf 'bootstrap-runtime: the candidate could not classify the installed migration history; continuing with its release transition\n' >&2
    history_owner=''
  }
fi
if [ "$history_owner" = migrate ]; then
  initial_arguments=(migrate)
  if [ "$ASSUME_YES" = 1 ]; then
    initial_arguments+=(--yes)
  fi
  # The installed release gets no installer entrypoint request of the candidate.
  env -u SUBYARD_INSTALL_ENTRYPOINTS -u SUBYARD_INSTALL_VERIFIED_HELPER "YARD_RUNTIME_ROOT=$RUNTIME_ROOT" \
    "$RUNTIME_ROOT/current/bin/yard" "${initial_arguments[@]}"
fi
if [ "$run_transition" = 1 ]; then
  transition_arguments=(update --runtime-root "$RUNTIME_ROOT" --version "$VERSION" --offline)
  transition_environment=(
    "YARD_RELEASE_CACHE=$CACHE_ROOT"
    "YARD_RUNTIME_ROOT=$RUNTIME_ROOT"
    "SUBYARD_BOOTSTRAP_DRAFT_V1=$bundle_expected"
  )
  if [ "$ASSUME_YES" = 1 ]; then
    transition_arguments+=(--yes)
  fi
  if [ -n "$SOURCE_INGRESS_ROOT" ]; then
    transition_environment+=(
      # Diagnostic class travels with the descriptor through CommandInputs to
      # the candidate factory. It grants no migration or deletion authority.
      "SUBYARD_SOURCE_INGRESS_V1_CLASS=$SOURCE_INGRESS_CLASS"
      "SUBYARD_SOURCE_INGRESS_V1_ROOT=$SOURCE_INGRESS_ROOT"
      "SUBYARD_SOURCE_INGRESS_V1_DATA=$DATA_HOME"
      "SUBYARD_SOURCE_INGRESS_V1_BIN=$BIN_DIR"
      "SUBYARD_SOURCE_INGRESS_V1_RC=$RC"
      "SUBYARD_SOURCE_INGRESS_V1_LOGIN_RC=$LOGIN_RC"
    )
  fi
  env "${transition_environment[@]}" \
    "$candidate/bin/yard" "${transition_arguments[@]}"
  unset SUBYARD_INSTALL_ENTRYPOINTS
  candidate="$RUNTIME_ROOT/$published_release"
  if [ "$(readlink -- "$RUNTIME_ROOT/current")" != "$published_release" ] ||
     [ ! -d "$candidate" ] || [ -L "$candidate" ]; then
    printf 'bootstrap-runtime: requested release is not active. Follow the update guidance, then rerun bootstrap.\n' >&2
    exit 1
  fi
  printf '%s\n' "$verified_cache" | installation runtime

else
  unset SUBYARD_INSTALL_ENTRYPOINTS
  # The initial link has no predecessor, but its persisted-state capabilities
  # still need the supported protected transition before init can use them.
  # The bootstrap's installation consent covers this first-install boundary.
  env "YARD_RUNTIME_ROOT=$RUNTIME_ROOT" \
    "$candidate/bin/yard" migrate --yes
fi

ensure_directory "$DATA_HOME"
validate_data_directory \
  || { printf 'bootstrap-runtime: unsafe installation data directory\n' >&2; exit 1; }
[ -f "$candidate/config/installation-capabilities.json" ] && [ ! -L "$candidate/config/installation-capabilities.json" ] \
  && metadata inventory < "$candidate/config/installation-capabilities.json" \
  || { printf 'bootstrap-runtime: unsupported installation capability\n' >&2; exit 1; }
printf '%s\n' "$entrypoints" | installation full

if [ -z "$SOURCE_INGRESS_ROOT" ]; then
  ensure_directory "$BIN_DIR" 0755
  ln -sfn "$RUNTIME_ROOT/current/bin/yard" "$BIN_DIR/yard"
  ln -sfn "$RUNTIME_ROOT/current/bin/yard" "$BIN_DIR/sy"
fi

for index in "${!login_rcs[@]}"; do
  # Source ingress owns its primary startup files and their sealed recovery digests.
  if [ -n "$SOURCE_INGRESS_ROOT" ] && [ "$index" = 0 ]; then continue; fi
  login_rc="${login_rcs[index]}"
  ensure_directory "$(dirname "$login_rc")"
  if [ -f "$login_rc" ] && grep -qF 'Subyard CLI login PATH' "$login_rc"; then
    :
  else
    printf '\n# Subyard CLI login PATH\nexport PATH="%s:$PATH"\n' "$BIN_DIR" >> "$login_rc"
  fi
  # Bash login shells do not necessarily read .bashrc. Keep .profile POSIX-compatible and
  # restrict Readline setup to interactive Bash even when another shell reads this file.
  if [ "${login_shells[index]}" = bash ] &&
     ! grep -qF 'Subyard CLI login completion' "$login_rc"; then
    printf '\n# Subyard CLI login completion\nif [ -n "${BASH_VERSION:-}" ]; then\n  case $- in\n    *i*) [ -f "%s" ] && . "%s" ;;\n  esac\nfi\n' \
      "$RUNTIME_ROOT/current/completions/yard.bash" \
      "$RUNTIME_ROOT/current/completions/yard.bash" >> "$login_rc"
  fi
done
for index in "${!shell_rcs[@]}"; do
  if [ -n "$SOURCE_INGRESS_ROOT" ] && [ "$index" = 0 ]; then continue; fi
  shell_rc="${shell_rcs[index]}"
  completion="${shell_completions[index]}"
  ensure_directory "$(dirname "$shell_rc")"
  if [ -f "$shell_rc" ] && grep -qF "export PATH=\"$BIN_DIR:" "$shell_rc"; then
    :
  else
    printf '\n# Subyard CLI interactive PATH\nexport PATH="%s:$PATH"\n' "$BIN_DIR" >> "$shell_rc"
  fi
  if [ -f "$shell_rc" ] && grep -qF 'Subyard CLI completion' "$shell_rc"; then
    :
  else
    printf '\n# Subyard CLI completion\n[ -f "%s" ] && source "%s"\n' \
      "$completion" "$completion" >> "$shell_rc"
  fi
done

printf 'yard installed: %s/yard\n' "$BIN_DIR"
if [ "$need_path_line" = 1 ]; then
  printf 'activate it in this shell with: export PATH="%s:$PATH"\n' "$BIN_DIR"
fi
printf 'new shells load yard and completion automatically\n'
