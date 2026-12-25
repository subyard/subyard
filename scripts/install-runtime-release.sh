#!/usr/bin/env bash
# Verify and atomically activate a self-contained Subyard runtime bundle.
set -euo pipefail
original_arguments=("$@")

RUNTIME_ROOT="${YARD_RUNTIME_ROOT:-${SUBYARD_HOME:-$HOME/.subyard}/runtime}"
BUNDLE=''; CHECKSUM=''; MANIFEST=''; PROVENANCE=''; ROLLBACK=0; CHECK_ONLY=0; PUBLISH_ONLY=0

while [ $# -gt 0 ]; do
  case "$1" in
    --bundle) [ $# -ge 2 ] || { printf 'install-runtime-release: --bundle needs a path\n' >&2; exit 2; }; BUNDLE="$2"; shift 2 ;;
    --checksum) [ $# -ge 2 ] || { printf 'install-runtime-release: --checksum needs a path\n' >&2; exit 2; }; CHECKSUM="$2"; shift 2 ;;
    --manifest) [ $# -ge 2 ] || { printf 'install-runtime-release: --manifest needs a path\n' >&2; exit 2; }; MANIFEST="$2"; shift 2 ;;
    --provenance) [ $# -ge 2 ] || { printf 'install-runtime-release: --provenance needs a path\n' >&2; exit 2; }; PROVENANCE="$2"; shift 2 ;;
    --runtime-root) [ $# -ge 2 ] || { printf 'install-runtime-release: --runtime-root needs a path\n' >&2; exit 2; }; RUNTIME_ROOT="$2"; shift 2 ;;
    --check) CHECK_ONLY=1; shift ;;
    --publish-only) PUBLISH_ONLY=1; shift ;;
    --rollback) ROLLBACK=1; shift ;;
    *) printf 'install-runtime-release: unknown option: %s\n' "$1" >&2; exit 2 ;;
  esac
done

# Reads release metadata from standard input as data. It exits with 1 without a
# word for a malformed, ambiguous or different document.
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
    if query == "cache-inputs":
        print(json.dumps({"CacheInputs": arguments}))
    else:
        document = read_document()
        if query == "manifest":
            accepted = has(document, schemaVersion=1, kind="runtime", os="linux", arch=arguments[0],
                           projectStateSchema=1, credentialSchema=1)
            if accepted:
                rpc, migration, layout, version = map(document.get, ("rpc", "migrationSchema", "configLayout", "version"))
                accepted = (type(rpc) is dict and type(rpc.get("min")) is int and type(rpc.get("max")) is int
                            and rpc["min"] <= 1 <= rpc["max"]
                            and (migration is None or has(document, migrationSchema=1))
                            and (layout is None or type(layout) is int and layout >= 1)
                            # The version names the release directory.
                            and type(version) is str and re.fullmatch(r"[0-9A-Za-z.+-]+", version) is not None)
            if accepted:
                print(version)
        elif query == "provenance":
            accepted = matches_bundle(document, *arguments)
        elif query == "inventory":
            accepted = has_inventory(document)
        else:
            sys.exit("install-runtime-release: unknown metadata query")
except (ValueError, RecursionError):
    accepted = False
sys.exit(0 if accepted else 1)
PY
metadata() { python3 -I -X utf8 -c "$metadata_program" "$@"; }

case "$RUNTIME_ROOT" in /*) ;; *) printf 'install-runtime-release: runtime root must be absolute\n' >&2; exit 2 ;; esac
[ "$RUNTIME_ROOT" != / ] || { printf 'install-runtime-release: refusing filesystem root\n' >&2; exit 2; }
export YARD_RUNTIME_ROOT="$RUNTIME_ROOT"
command -v python3 >/dev/null 2>&1 \
  || { printf 'install-runtime-release: Python 3 is required\n' >&2; exit 2; }
if [ "$CHECK_ONLY" = 0 ]; then
  # Share the exact account/data-home barrier with CLI/source entrypoints. A
  # Delegated installers receive the exact held descriptor; independent calls
  # wait and recheck their original epoch and target generation.
  owner_barrier=(python3 -I -X utf8)
  # An independent invocation transfers the whole shell to the barrier. An
  # inherited invocation only validates the descriptor held by its own shell.
  [ -n "${SUBYARD_INSTALL_OWNER_FD:-}" ] || owner_barrier=(exec python3 -I -X utf8)
  "${owner_barrier[@]}" - "${SUBYARD_HOME:-$HOME/.subyard}" "$RUNTIME_ROOT" "$0" "${original_arguments[@]}" <<'PY_BARRIER'
import fcntl,hashlib,os,pathlib,stat,sys,time
home,runtime,script=sys.argv[1:4];uid=os.getuid()
lock_root=os.environ.get("SUBYARD_OWNER_LOCK_ROOT","") or "/tmp"
if not lock_root.startswith("/") or lock_root.startswith("//") or os.path.normpath(lock_root)!=lock_root:
 print("install-runtime-release: SUBYARD_OWNER_LOCK_ROOT must be a clean absolute path",file=sys.stderr);raise SystemExit(2)
directory=pathlib.Path(lock_root)/("subyard-owner-locks-"+str(uid))
path=directory/(hashlib.sha256(os.path.normpath(home).encode()).hexdigest()+".lock")
epoch_path=pathlib.Path(str(path)+".epoch")
def epoch():
 try:
  fd=os.open(epoch_path,os.O_RDONLY|os.O_NOFOLLOW)
 except FileNotFoundError:return "0"
 try:
  info=os.fstat(fd)
  if stat.S_ISREG(info.st_mode) and info.st_uid==uid and info.st_nlink==1 and stat.S_IMODE(info.st_mode)!=0o600:os.fchmod(fd,0o600);info=os.fstat(fd)
  body=os.read(fd,32)
  if not stat.S_ISREG(info.st_mode) or stat.S_IMODE(info.st_mode)!=0o600 or info.st_uid!=uid or not body.endswith(b"\n") or not body[:-1].isdigit():raise ValueError()
  return body[:-1].decode("ascii")
 finally:os.close(fd)
def identity(target):
 try:info=os.lstat(target)
 except FileNotFoundError:return None
 return (info.st_dev,info.st_ino,info.st_uid,info.st_gid,info.st_mode,info.st_size if not stat.S_ISDIR(info.st_mode) else 0,info.st_mtime_ns if not stat.S_ISDIR(info.st_mode) else 0,info.st_ctime_ns if not stat.S_ISDIR(info.st_mode) else 0)

try:
 original=epoch();targets=[runtime,os.path.join(runtime,"current"),os.path.join(runtime,"installation.json")]
 before=[identity(target) for target in targets]
 try:directory.mkdir(mode=0o700);directory.chmod(0o700)
 except FileExistsError:pass
 directory_info=directory.lstat()
 if stat.S_ISDIR(directory_info.st_mode) and directory_info.st_uid==uid and stat.S_IMODE(directory_info.st_mode)!=0o700:
  # O_PATH pins even a directory its owner cannot read; chmod changes that inode.
  pinned=os.open(directory,os.O_PATH|os.O_DIRECTORY|os.O_NOFOLLOW|os.O_CLOEXEC)
  try:
   info=os.fstat(pinned)
   if stat.S_ISDIR(info.st_mode) and info.st_uid==uid:os.chmod(f"/proc/self/fd/{pinned}",0o700)
  finally:os.close(pinned)
  directory_info=directory.lstat()
 if not stat.S_ISDIR(directory_info.st_mode) or stat.S_IMODE(directory_info.st_mode)!=0o700 or directory_info.st_uid!=uid:raise ValueError()
 inherited=os.environ.get("SUBYARD_INSTALL_OWNER_FD")
 if inherited:
  fd=int(inherited);info=os.fstat(fd);current=os.lstat(path)
  if not os.path.samestat(info,current) or os.environ.get("SUBYARD_INSTALL_OWNER_EPOCH")!=original:raise ValueError()
 else:
  parent=os.open(directory,os.O_RDONLY|os.O_DIRECTORY|os.O_NOFOLLOW)
  try:
   try:fd=os.open(path.name,os.O_RDWR|os.O_CREAT|os.O_EXCL|os.O_NOFOLLOW,0o600,dir_fd=parent);os.fchmod(fd,0o600)
   except FileExistsError:fd=os.open(path.name,os.O_RDWR|os.O_NOFOLLOW,dir_fd=parent)
  finally:os.close(parent)
  info=os.fstat(fd)
  if stat.S_ISREG(info.st_mode) and info.st_uid==uid and info.st_nlink==1 and stat.S_IMODE(info.st_mode)!=0o600:os.fchmod(fd,0o600);info=os.fstat(fd)
 if not stat.S_ISREG(info.st_mode) or stat.S_IMODE(info.st_mode)!=0o600 or info.st_uid!=uid:raise ValueError()
 deadline=time.monotonic()+600
 while True:
  try:fcntl.flock(fd,fcntl.LOCK_EX|fcntl.LOCK_NB);break
  except BlockingIOError:
   if inherited or time.monotonic()>=deadline:raise ValueError()
   time.sleep(0.1)
 if epoch()!=original or before!=[identity(target) for target in targets] or os.path.lexists(home+".uninstall"):raise ValueError()
 config_home=pathlib.Path(os.environ.get("SUBYARD_CONFIG_HOME",os.path.join(os.environ.get("XDG_CONFIG_HOME",os.path.expanduser("~/.config")),"subyard")))
 identity_path=pathlib.Path(runtime)/"installation.json"
 if identity_path.exists():
  import json
  identity_record=json.loads(identity_path.read_bytes())
  config_home=pathlib.Path(identity_record.get("configHome",str(config_home)))
 if any(config_home.glob(".developer-identity-*.json")):
  print("install-runtime-release: developer identity transition is pending; finish plain init before replacing the runtime",file=sys.stderr)
  raise SystemExit(75)
 if inherited:raise SystemExit(0)
 safe_fd=fcntl.fcntl(fd,fcntl.F_DUPFD,10);os.close(fd);os.set_inheritable(safe_fd,True)
 environment=dict(os.environ,SUBYARD_INSTALL_OWNER_FD=str(safe_fd),SUBYARD_INSTALL_OWNER_EPOCH=original)
 os.execvpe("bash",["bash",script]+sys.argv[4:],environment)
except (ValueError,OSError,KeyError):
 print("install-runtime-release: installation ownership changed or full uninstall is pending; rerun the installer after completing recovery",file=sys.stderr)
 raise SystemExit(75)
PY_BARRIER
fi
releases="$RUNTIME_ROOT/releases"; current="$RUNTIME_ROOT/current"; previous="$RUNTIME_ROOT/previous"
install -d -m 0700 "$releases"
if [ "$CHECK_ONLY" = 0 ]; then
  command -v flock >/dev/null 2>&1 \
    || { printf 'install-runtime-release: flock is required\n' >&2; exit 2; }
  exec 9>"$RUNTIME_ROOT/update.lock"
  chmod 0600 "$RUNTIME_ROOT/update.lock"
  flock 9
fi

safe_link_target() { # <link>
  local value
  [ -L "$1" ] || return 1
  value="$(readlink "$1")"
  case "$value" in releases/*) [ -d "$RUNTIME_ROOT/$value" ] ;; *) return 1 ;; esac
}

activate_link() { # <link> <relative target>
  local link="$1" target="$2" temporary
  temporary="$(mktemp "$RUNTIME_ROOT/.link.XXXXXX")"
  rm -f -- "$temporary"
  ln -s "$target" "$temporary"
  mv -Tf "$temporary" "$link"
}

if [ "$ROLLBACK" = 1 ]; then
  printf 'install-runtime-release: rollback is owned by yard update --rollback\n' >&2
  exit 2
fi
[ "$PUBLISH_ONLY" = 0 ] || [ "$CHECK_ONLY$ROLLBACK" = 00 ] \
  || { printf 'install-runtime-release: publish-only cannot be combined with check or rollback\n' >&2; exit 2; }

[ -n "$BUNDLE" ] && [ -n "$CHECKSUM" ] && [ -n "$MANIFEST" ] && [ -n "$PROVENANCE" ] \
  || { printf 'install-runtime-release: bundle, checksum, manifest and provenance are required\n' >&2; exit 2; }
for release_file in "$BUNDLE" "$CHECKSUM" "$MANIFEST" "$PROVENANCE"; do
  [ -f "$release_file" ] && [ ! -L "$release_file" ] \
    || { printf 'install-runtime-release: release inputs must be regular non-symlink files\n' >&2; exit 2; }
done
command -v sha256sum >/dev/null 2>&1 || { printf 'install-runtime-release: sha256sum is required\n' >&2; exit 2; }

read -r expected _ < "$CHECKSUM" || true
case "$expected" in
  ????????????????????????????????????????????????????????????????) ;;
  *) printf 'install-runtime-release: invalid SHA-256 file\n' >&2; exit 2 ;;
esac
case "$expected" in *[!0-9a-fA-F]*) printf 'install-runtime-release: invalid SHA-256 value\n' >&2; exit 2 ;; esac
actual="$(sha256sum "$BUNDLE" | cut -d' ' -f1)"
[ "${actual,,}" = "${expected,,}" ] \
  || { printf 'install-runtime-release: checksum mismatch\n' >&2; exit 1; }
case "$(uname -m)" in x86_64) host_arch=amd64 ;; aarch64|arm64) host_arch=arm64 ;; *) host_arch=unsupported ;; esac
version="$(metadata manifest "$host_arch" < "$MANIFEST")" \
  || { printf 'install-runtime-release: incompatible release manifest\n' >&2; exit 1; }
metadata provenance "$(basename "$BUNDLE")" "$version" "${actual,,}" < "$PROVENANCE" \
  || { printf 'install-runtime-release: provenance does not match the bundle\n' >&2; exit 1; }

unsafe_path="$(tar -tzf "$BUNDLE" | awk '/^\/|(^|\/)\.\.(\/|$)/ { unsafe=1 } END { if (unsafe) print "yes" }')" \
  || { printf 'install-runtime-release: could not list bundle paths\n' >&2; exit 1; }
if [ "$unsafe_path" = yes ]; then
  printf 'install-runtime-release: bundle contains an unsafe path\n' >&2
  exit 1
fi
unsafe_type="$(tar -tvzf "$BUNDLE" | awk '
  substr($1, 1, 1) != "-" && substr($1, 1, 1) != "d" { invalid=1 }
  END { if (invalid) print "yes" }
')" || { printf 'install-runtime-release: could not list bundle member types\n' >&2; exit 1; }
if [ "$unsafe_type" = yes ]; then
  printf 'install-runtime-release: bundle contains a non-regular entry\n' >&2
  exit 1
fi
release_id="$version-${actual:0:12}"
destination="$releases/$release_id"
candidate="$(mktemp -d "$releases/.candidate.XXXXXX")"
published=0
cleanup_candidate() { [ "$published" = 1 ] || rm -rf -- "$candidate"; }
actual_files=''; listed_files=''
cleanup() {
  [ -z "$actual_files" ] || rm -f -- "$actual_files"
  [ -z "$listed_files" ] || rm -f -- "$listed_files"
  cleanup_candidate
}
trap cleanup EXIT
tar -xzf "$BUNDLE" -C "$candidate" --no-same-owner --no-same-permissions
if find "$candidate" -type l -print -quit | grep -a >/dev/null .; then
  printf 'install-runtime-release: bundle contains a symbolic link\n' >&2
  exit 1
fi
for required in bin/yard bin/yard-engine config/commands.registry config/migrations.json config/release-transition.json scripts/install-runtime-release.sh; do
  [ -f "$candidate/$required" ] && [ ! -L "$candidate/$required" ] \
    || { printf 'install-runtime-release: bundle is missing %s\n' "$required" >&2; exit 1; }
done
[ -f "$candidate/runtime-files.sha256" ] && [ ! -L "$candidate/runtime-files.sha256" ] \
  || { printf 'install-runtime-release: runtime file manifest is missing\n' >&2; exit 1; }
(
  cd "$candidate" &&
  sha256sum -c runtime-files.sha256 >/dev/null
) || { printf 'install-runtime-release: runtime file manifest verification failed\n' >&2; exit 1; }
actual_files="$(mktemp "$releases/.actual-files.XXXXXX")"
listed_files="$(mktemp "$releases/.listed-files.XXXXXX")"
(
  cd "$candidate"
  find . -type f ! -path './runtime-files.sha256' -print | sort > "$actual_files"
  sed -E 's/^[0-9a-fA-F]{64}  //' runtime-files.sha256 | sort > "$listed_files"
)
cmp -s "$actual_files" "$listed_files" \
  || { printf 'install-runtime-release: runtime file manifest is not exact\n' >&2; exit 1; }
rm -f -- "$actual_files" "$listed_files"
chmod 0755 "$candidate/bin/yard" "$candidate/bin/yard-engine"
candidate_version="$(SUBYARD_REPOSITORY_ROOT="$candidate" "$candidate/bin/yard-engine" --version 2>/dev/null | awk '{print $2}')" \
  || { printf 'install-runtime-release: candidate self-check failed\n' >&2; exit 1; }
[ "$candidate_version" = "$version" ] \
  || { printf 'install-runtime-release: candidate version does not match manifest\n' >&2; exit 1; }
# Consume the already verified candidate; this bounded metadata preflight does
# not rescan runtime assets or publish inventory on the read-only path.
inventory_capable=0
if [ -e "$candidate/config/installation-capabilities.json" ]; then
  metadata inventory 2>/dev/null < "$candidate/config/installation-capabilities.json" \
    || { printf 'install-runtime-release: unsupported installation capability\n' >&2; exit 1; }
  inventory_capable=1
  entrypoints="${SUBYARD_INSTALL_ENTRYPOINTS:-}"
  [ -n "$entrypoints" ] || entrypoints='{}'
  printf '%s\n' "$entrypoints" \
    | SUBYARD_REPOSITORY_ROOT="$candidate" "$candidate/bin/yard-engine" _installation inspect
elif [ -n "${SUBYARD_INSTALL_ENTRYPOINTS:-}" ]; then
  printf 'install-runtime-release: full bootstrap requires installation-inventory-v1 capability\n' >&2
  exit 1
fi

if [ "$CHECK_ONLY" = 1 ]; then
  printf 'verified runtime yard %s\n' "$version"
  exit 0
fi

if [ ! -e "$destination" ] && [ ! -L "$destination" ]; then
  if mv -T "$candidate" "$destination"; then
    published=1
  fi
fi
if [ "$published" = 0 ]; then
  [ -d "$destination" ] && [ ! -L "$destination" ] \
    && cmp -s "$candidate/runtime-files.sha256" "$destination/runtime-files.sha256" \
    && ! find "$destination" -type l -print -quit | grep -a >/dev/null . \
    && (
      cd "$destination" &&
      sha256sum -c runtime-files.sha256 >/dev/null &&
      find . -type f ! -path './runtime-files.sha256' -print | sort > "$actual_files" &&
      sed -E 's/^[0-9a-fA-F]{64}  //' runtime-files.sha256 | sort > "$listed_files" &&
      cmp -s "$actual_files" "$listed_files"
    ) \
    || { printf 'install-runtime-release: published release identity conflicts with verified candidate\n' >&2; exit 1; }
  rm -rf -- "$candidate"
  published=1
fi

# The verified candidate owns schema-1 identity and scoped publication. Reuse
# the installer barrier; metadata inspection is bounded and matching is no-op.
if [ "$inventory_capable" = 1 ]; then
cache_inputs=("$BUNDLE" "$CHECKSUM" "$MANIFEST" "$PROVENANCE")
case "$0" in
  "${YARD_RELEASE_CACHE:-${SUBYARD_HOME:-$HOME/.subyard}/releases}"/*)
    cache_inputs+=("$0" "$0.sha256") ;;
esac
metadata cache-inputs "${cache_inputs[@]}" \
  | env SUBYARD_OWNER_LOCK_FD="${SUBYARD_INSTALL_OWNER_FD:-}" \
    SUBYARD_REPOSITORY_ROOT="$destination" \
    "$destination/bin/yard-engine" _installation runtime
fi

if [ "$PUBLISH_ONLY" = 1 ]; then
  printf 'releases/%s\n' "$release_id"
  exit 0
fi

# Initial installation has no release transition source. It may create the
# first current link, but an existing installation is activated only by the Go
# ReleaseTransition module.
if [ -e "$previous" ] || [ -L "$previous" ]; then
  safe_link_target "$previous" \
    || { printf 'install-runtime-release: previous runtime link is unsafe\n' >&2; exit 1; }
fi
if [ -e "$current" ] || [ -L "$current" ]; then
  safe_link_target "$current" \
    || { printf 'install-runtime-release: current runtime link is unsafe\n' >&2; exit 1; }
  [ "$(readlink "$current")" = "releases/$release_id" ] \
    || { printf 'install-runtime-release: existing runtime activation is owned by yard update\n' >&2; exit 2; }
  printf 'runtime yard %s is already installed\n' "$version"
  exit 0
fi
[ ! -e "$previous" ] && [ ! -L "$previous" ] \
  || { printf 'install-runtime-release: previous runtime exists without current\n' >&2; exit 1; }
activate_link "$current" "releases/$release_id" \
  || { printf 'install-runtime-release: could not activate initial runtime\n' >&2; exit 1; }
printf 'installed runtime %s\n' \
  "$(SUBYARD_REPOSITORY_ROOT="$destination" "$destination/bin/yard-engine" --version)"
