#!/usr/bin/env bash
# Shared resources own hooks in projects-changed.d; selected agent hooks live in the list.
set -euo pipefail
observe_scope() {
  python3 - <<'SUBYARD_HOOK_OBSERVATION'
import hashlib,json,os,stat
from pathlib import Path
limit=4096
# Bound canonical workspace metadata and hook sources, not working-tree discovery.
observed_paths=set()
def observe_path(p):
 observed_paths.add(p)
 if len(observed_paths)>limit:
  raise RuntimeError('project hook scope exceeds observation limit')
def digest(paths,read=False,stable=False):
 h=hashlib.sha256()
 for p in sorted(set(paths),key=str):
  observe_path(p)
  s=p.lstat()
  h.update(str(p).encode()+b'\0')
  identity=(s.st_mode,s.st_uid,s.st_gid,s.st_dev,s.st_ino)
  if not stable: identity+=(s.st_size,s.st_mtime_ns,s.st_ctime_ns)
  h.update(str(identity).encode()+b'\0')
  if stat.S_ISLNK(s.st_mode): h.update(os.readlink(p).encode())
  elif read and stat.S_ISREG(s.st_mode):
   if s.st_size>1048576: raise RuntimeError('project hook input exceeds observation limit')
   try: fd=os.open(p,os.O_RDONLY|os.O_NOFOLLOW|os.O_NONBLOCK)
   except PermissionError:
    if not stable: raise
    # The registered project metadata validator reports access refusals together.
    h.update(b'\0')
    continue
   if stable: h.update(b'\1')
   with os.fdopen(fd,'rb') as source:
    opened=os.fstat(source.fileno())
    if not stat.S_ISREG(opened.st_mode) or not os.path.samestat(s,opened):
     raise RuntimeError('project hook input changed during observation')
    payload=source.read(1048577)
    if len(payload)>1048576: raise RuntimeError('project hook input exceeds observation limit')
    h.update(payload)
 return h.hexdigest()
def optional_stat(path):
 try: return path.lstat()
 except FileNotFoundError: return None
root=Path('/srv/workspaces')
projects=[]
metadata=[]
roots=[]
# Bind canonical project inputs. Native hooks own nested checkout discovery.
if root.exists():
 projects.append(root)
 for workspace in root.iterdir():
  observe_path(workspace)
  entry=optional_stat(workspace)
  if entry is None or not stat.S_ISDIR(entry.st_mode): continue
  source=workspace/'src'
  meta=workspace/'.subyard-meta.json'
  has_source=optional_stat(source) is not None
  has_meta=optional_stat(meta) is not None
  if not (has_source or has_meta): continue
  roots.append(str(workspace))
  projects.append(workspace)
  if has_source: projects.append(source)
  if has_meta: metadata.append(meta)
project_digest=hashlib.sha256((digest(projects,stable=True)+digest(metadata,read=True,stable=True)).encode()).hexdigest()
wiring=[]
hookpaths=[]
resolved={}
def resolve_hook(hook):
 p=Path(hook)
 if p.is_absolute(): return str(p)
 if not hook or any(c not in 'abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-' for c in hook):
  raise RuntimeError('invalid installed hook command')
 for directory in ['/usr/local/bin','/usr/bin','/bin']:
  candidate=Path(directory)/hook
  if candidate.is_file() and os.access(candidate,os.X_OK): return str(candidate)
 return ''
def hook_sources(path):
 p=Path(path)
 paths=[p]
 if p.is_symlink(): paths.append(p.resolve(strict=True))
 return paths
for p in [Path('/usr/local/libexec/subyard/projects-changed'),Path('/etc/subyard/agent-project-hooks')]:
 if p.exists() or p.is_symlink(): wiring.append(p)
hookdir=Path('/usr/local/libexec/subyard/projects-changed.d')
if hookdir.exists():
 for p in hookdir.iterdir():
  if p.is_symlink() or not p.is_file(): raise RuntimeError('invalid installed hook')
  if os.access(p,os.X_OK): hookpaths.append(str(p));resolved[str(p)]=str(p)
  wiring.append(p)
listing=Path('/etc/subyard/agent-project-hooks')
if listing.exists():
 for line in listing.read_text().splitlines():
  if not line: continue
  path=resolve_hook(line)
  resolved[line]=path
  if path: wiring.extend(hook_sources(path))
  hookpaths.append(line)
print(json.dumps(dict(projects=project_digest,wiring=digest(wiring,read=True),facts={hook:digest(hook_sources(path),read=True) for hook,path in sorted(resolved.items()) if path and (Path(path).exists() or Path(path).is_symlink())},resolved=resolved,hooks=sorted(set(hookpaths)),roots=sorted(roots)),separators=(',',':')))
SUBYARD_HOOK_OBSERVATION
}
if [ "${1:-}" = --observe ]; then
  observe_scope
  exit 0
fi

run_hook() {
  local path="$1"
  if [ "${SUBYARD_PROJECT_HOOK_REPORT:-}" = 1 ] || [ -n "${SUBYARD_PROJECT_HOOK_SCOPE:-}" ]; then
    # Close the advisory reporting fd in the hook's inherited descriptors.
    "$path" 3>&- >/dev/null 2>&1 && return 0
  else
    "$path" && return 0
  fi
  status=1
  if [ "${SUBYARD_PROJECT_HOOK_REPORT:-}" = 1 ] && [[ "$path" = /* ]]; then
    printf 'subyard-project-hook-failed:%s\n' "$path" >&3
  fi
}

if [ -n "${SUBYARD_PROJECT_HOOK_SCOPE:-}" ]; then
  observed="$(observe_scope)"
  # Validate before invoking any hook. Keep approved paths as data, never shell code.
  approved="$(python3 - "$observed" <<'SUBYARD_HOOK_APPROVAL'
import json,os,sys
scope=json.loads(os.environ['SUBYARD_PROJECT_HOOK_SCOPE'])
observed=json.loads(sys.argv[1])
if observed['projects']!=scope['projects'] or observed['roots']!=scope['roots']:
 raise SystemExit('project hook project scope changed')
if any(observed['facts'].get(p)!=v for p,v in scope.get('facts',{}).items() if p in observed['facts']):
 raise SystemExit('project hook source changed')
if any(observed['resolved'].get(hook)!=path for hook,path in scope.get('resolved',{}).items() if observed['resolved'].get(hook)):
 raise SystemExit('project hook command identity changed')
if set(observed['hooks'])-set(scope['hooks']):
 raise SystemExit('project hook installed scope expanded')
for path in scope['hooks']:
 if (not path.startswith('/') and any(c not in 'abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-' for c in path)) or any(c in path for c in '\r\n\x00'):
  raise SystemExit('invalid approved project hook path')
for path in scope['hooks']:
 binding=scope.get('bindings',{}).get(path,'')
 if binding and binding!='conditional' and (len(binding)!=64 or any(c not in '0123456789abcdef' for c in binding)):
  raise SystemExit('invalid native project hook binding')
 resolved=observed['resolved'].get(path,'')
 if resolved: print(resolved+'\t'+binding)
SUBYARD_HOOK_APPROVAL
)"
  status=0
  while IFS=$'\t' read -r hook binding; do
    [ -n "$hook" ] && [ -x "$hook" ] || continue
    SUBYARD_PROJECT_HOOK_BINDING="$binding" run_hook "$hook"
  done <<< "$approved"
  exit "$status"
fi
status=0
for hook in /usr/local/libexec/subyard/projects-changed.d/*; do
  [ -x "$hook" ] || continue
  run_hook "$hook"
done
while IFS= read -r hook; do
  [ -n "$hook" ] || continue
  if [[ "$hook" != */* ]] && ! hook="$(type -P -- "$hook")"; then
    status=1
    continue
  fi
  run_hook "$hook"
done < /etc/subyard/agent-project-hooks
exit "$status"
