#!/usr/bin/env bash
# Exercise the actual profile transport with a bounded fake Incus guest boundary.
set -euo pipefail
export TMPDIR="${SUBYARD_RUN_TEMP:-/tmp}"
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../.." && pwd)"
state="$(mktemp -d "${TMPDIR:-/tmp}/subyard-git-fetch-owner.XXXXXX")"
trap 'rm -rf -- "$state"' EXIT
mkdir "$state/bin"
cat > "$state/bin/incus" <<'PY'
#!/usr/bin/env python3
import json,os,sys,tarfile
from pathlib import Path
args=sys.argv[1:]
if os.environ.get('GIT_FETCH_FIXTURE_FAIL')==args[0]: sys.exit(1)
if args[0]=='list': print(args[1]+','+os.environ.get('GIT_FETCH_FIXTURE_STATE','RUNNING')); sys.exit()
assert args[0]=='exec'
Path(os.environ['GIT_FETCH_FIXTURE_CALLS']+'.argv').write_text(json.dumps(args))
with tarfile.open(fileobj=sys.stdin.buffer,mode='r|') as archive:
    names=sorted(member.name for member in archive)
assert names==['authority.py','fetch.py','guest.py','subyard-git-fetch.service.in','subyard-git-fetch.timer']
arguments=args[args.index('subyard')+1:]
Path(os.environ['GIT_FETCH_FIXTURE_CALLS']).write_text(json.dumps(arguments))
if arguments[0]=='check' and os.environ.get('GIT_FETCH_FIXTURE_DRIFT')=='1': print('git-fetch-drift')
if arguments[0]=='pause': print('paused')
if arguments[0]=='startup': print(json.dumps({'state':'ready'}))
if arguments[0] in ('observe','refresh'):
    observation={'state':'current','actual':'a'*64,'desired':'a'*64}
    if arguments[0]=='observe' and os.environ.get('GIT_FETCH_FIXTURE_DIAGNOSTICS')=='1':
        observation.update(state='stale',actual='b'*64,diagnostics=[{'parameter':'git-fetch.asset.fetch.py','installed':'changed','desired':'current'}])
    print(json.dumps(observation))
if arguments[0]=='identity-observe': print(json.dumps({'schema':1,'transport':'identity','target':arguments[-2]}))
if arguments[0]=='custody-observe': print(json.dumps({'generation':'0'}))
if arguments[0]=='custody-refresh': print(json.dumps({'state':'current','actual':'a'*64,'desired':'a'*64}))
if arguments[0]=='custody-fence': print(json.dumps({'generation':arguments[-1]}))
PY
chmod 755 "$state/bin/incus"
export PATH="$state/bin:$PATH" GIT_FETCH_FIXTURE_CALLS="$state/calls"
export SUBYARD_ENGINE_CONTEXT=1 SUBYARD_ENGINE_CONTEXT_SCHEMA=1
export SUBYARD_OPERATOR_HOME="$state" SUBYARD_CONFIG_DIR="$root/config" SUBYARD_CONFIG_HOME="$state/config" SUBYARD_HOME="$state/data"
export STORAGE_PATH="$state/storage" HOST_BASE="$state/host" RESTRICTED_DISK_PATHS="$state/host"
export ACCESS_KIND=local YARD_KIND=container YARD_INSTANCE_NAME=yard-fixture INCUS_PROJECT=subyard-fixture INCUS_BRIDGE=fixture SSH_HOST=127.0.0.1
export DEV_USER=dev DEV_UID=1000 DEV_SUDO=no FORWARD_SSH_AGENT=0 NESTED_E2E_VMS=0
export SUBYARD_PROFILE_SELECTED=1 ENVIRONMENT_PROFILES=git-fetch
bash "$root/config/profiles/git-fetch/owner.sh" --yes
python3 - "$state/calls" <<'PY'
import json,sys
assert json.load(open(sys.argv[1]))==['apply','1','dev','0']
PY
SUBYARD_STARTUP_REMAINING_MS=1234 bash "$root/config/profiles/git-fetch/owner.sh" --startup-check > "$state/startup"
python3 - "$state/calls" "$state/startup" "$state/calls.argv" <<'PY_STARTUP'
import json,sys
assert json.load(open(sys.argv[1]))==['startup','1','dev','0']
assert json.load(open(sys.argv[2]))=={'state':'ready'}
assert 'SUBYARD_STARTUP_REMAINING_MS=1234' in json.load(open(sys.argv[3]))
PY_STARTUP
bash "$root/config/profiles/git-fetch/owner.sh" --remove
python3 - "$state/calls" <<'PY'
import json,sys
assert json.load(open(sys.argv[1]))==['apply','0','dev','0']
PY
# A guest that init never provisioned has no fetch timer to remove, pause or resume.
for action in --remove --pause --resume; do
  rm -f "$state/calls"
  SUBYARD_GUEST_NEVER_PROVISIONED=1 bash "$root/config/profiles/git-fetch/owner.sh" "$action"
  [ ! -e "$state/calls" ] || { printf 'never-provisioned %s entered the guest\n' "$action" >&2; exit 1; }
done
# An unselected apply is not a removal: it still reaches the guest.
rm -f "$state/calls"
SUBYARD_GUEST_NEVER_PROVISIONED=1 SUBYARD_PROFILE_SELECTED=0 bash "$root/config/profiles/git-fetch/owner.sh" --yes
python3 - "$state/calls" <<'PY'
import json,sys
assert json.load(open(sys.argv[1]))==['apply','0','dev','0']
PY
# Other modes still reach the guest.
SUBYARD_GUEST_NEVER_PROVISIONED=1 bash "$root/config/profiles/git-fetch/owner.sh" --yes
python3 - "$state/calls" <<'PY'
import json,sys
assert json.load(open(sys.argv[1]))==['apply','1','dev','0']
PY
[ "$(bash "$root/config/profiles/git-fetch/owner.sh" --pause)" = paused ]
GIT_FETCH_FIXTURE_STATE=STOPPED bash "$root/config/profiles/git-fetch/owner.sh" --check
expect_exit() {
  local expected=$1 rc=0
  shift
  "$@" >/dev/null 2>&1 || rc=$?
  [ "$rc" = "$expected" ] || { printf 'unexpected lifecycle exit %s (expected %s)\n' "$rc" "$expected" >&2; exit 1; }
}
expect_exit 1 env GIT_FETCH_FIXTURE_DRIFT=1 bash "$root/config/profiles/git-fetch/owner.sh" --check
expect_exit 2 env GIT_FETCH_FIXTURE_FAIL=list bash "$root/config/profiles/git-fetch/owner.sh" --check
expect_exit 2 env GIT_FETCH_FIXTURE_FAIL=exec bash "$root/config/profiles/git-fetch/owner.sh" --check
expect_exit 2 env GIT_FETCH_FIXTURE_STATE=ERROR bash "$root/config/profiles/git-fetch/owner.sh" --check
bash "$root/config/profiles/git-fetch/runtime.sh" observe > "$state/observation"
python3 - "$state/calls" "$state/observation" <<'PY'
import json,re,sys
args=json.load(open(sys.argv[1]))
assert args[:4]==['observe','1','dev','0'] and len(args)==5 and re.fullmatch('[a-f0-9]{64}',args[4])
assert json.load(open(sys.argv[2]))['state']=='current'
PY
GIT_FETCH_FIXTURE_DIAGNOSTICS=1 SUBYARD_PROFILE_DIAGNOSTICS=0 bash "$root/config/profiles/git-fetch/runtime.sh" observe > "$state/default-diagnostic"
GIT_FETCH_FIXTURE_DIAGNOSTICS=1 SUBYARD_PROFILE_DIAGNOSTICS=1 bash "$root/config/profiles/git-fetch/runtime.sh" observe > "$state/opt-diagnostic"
jq -e --slurpfile normal "$state/default-diagnostic" '
  ($normal[0] | has("diagnostics") | not) and
  .diagnostics == [{parameter:"git-fetch.asset.fetch.py",installed:"changed",desired:"current"}] and
  del(.diagnostics) == $normal[0]' "$state/opt-diagnostic" >/dev/null
expected=$(printf '%064d' 0)
ENVIRONMENT_PROFILES='' bash "$root/config/profiles/git-fetch/runtime.sh" apply operation "$expected" "$expected" > /dev/null
python3 - "$state/calls" "$expected" <<'PY'
import json,sys
args=json.load(open(sys.argv[1]))
assert args[:4]==['refresh','0','dev','0'] and args[5:]==['operation',sys.argv[2],sys.argv[2]]
PY
[ "$(GIT_FETCH_FIXTURE_STATE=STOPPED bash "$root/config/profiles/git-fetch/runtime.sh" observe)" = '{"state":"deferred"}' ]
[ "$(GIT_FETCH_FIXTURE_STATE='' bash "$root/config/profiles/git-fetch/runtime.sh" observe)" = '{"state":"absent"}' ]
expect_exit 2 env GIT_FETCH_FIXTURE_FAIL=exec bash "$root/config/profiles/git-fetch/runtime.sh" observe
ENVIRONMENT_PROFILES='' SUBYARD_YARD=default bash "$root/config/profiles/git-fetch/runtime.sh" observe > /dev/null
python3 - "$root/config/profiles/git-fetch" "$state/calls.argv" <<'PY'
import json,pathlib,runpy,sys
profile=pathlib.Path(sys.argv[1])
fixture=runpy.run_path(str(profile/'tests/release-observation.py'))['read_only_commands']
commands=fixture(profile,project='subyard-fixture',instance='yard-fixture')
assert len(commands)==1
arguments,response=commands[0]
assert json.loads(pathlib.Path(sys.argv[2]).read_text())==arguments
assert json.loads(response)=={'state':'absent'}
assert fixture(profile,yard='named',project='subyard-fixture',instance='yard-fixture')[0][0][-1]!=arguments[-1]
PY
expect_exit 2 env GIT_FETCH_FIXTURE_STATE=STOPPED bash "$root/config/profiles/git-fetch/runtime.sh" apply operation "$expected" "$expected"
generation=$(printf '%064d' 1)
successor=$(printf '%064d' 2)
bash "$root/config/profiles/git-fetch/runtime.sh" custody-observe > "$state/custody"
python3 - "$state/calls" "$state/custody" <<'PY'
import json,sys
args=json.load(open(sys.argv[1]))
assert args[:4]==['custody-observe','1','dev','0'] and len(args)==5
assert json.load(open(sys.argv[2]))=={'generation':'0'}
PY
bash "$root/config/profiles/git-fetch/runtime.sh" custody-apply operation "$expected" "$expected" 0 "$generation" > /dev/null
python3 - "$state/calls" "$expected" "$generation" <<'PY'
import json,sys
args=json.load(open(sys.argv[1]))
assert args[:4]==['custody-refresh','1','dev','0'] and args[5:]==['operation',sys.argv[2],sys.argv[2],'0',sys.argv[3]]
PY
bash "$root/config/profiles/git-fetch/runtime.sh" custody-fence 0 "$generation" "$successor" > "$state/custody"
python3 - "$state/calls" "$generation" "$successor" "$state/custody" <<'PY'
import json,sys
args=json.load(open(sys.argv[1]))
assert args[:4]==['custody-fence','1','dev','0'] and args[5:]==['0',sys.argv[2],sys.argv[3]]
assert json.load(open(sys.argv[4]))=={'generation':sys.argv[3]}
PY
expect_exit 2 env GIT_FETCH_FIXTURE_STATE=STOPPED bash "$root/config/profiles/git-fetch/runtime.sh" custody-fence 0 "$generation" "$successor"
if SUBYARD_ENGINE_CONTEXT=0 bash "$root/config/profiles/git-fetch/owner.sh" --yes >/dev/null 2>&1; then
  echo 'FAIL: unprepared owner invocation accepted' >&2; exit 1
fi
printf 'ok: git-fetch owner transport, lifecycle and release activation selection/absence/stopped/errors\n'

# Exercise the real fixture handoff and its failed-init cleanup without Incus.
python3 - "$root/config/profiles/git-fetch/tests/e2e/installed-activation.sh" <<'PY'
from pathlib import Path
import subprocess
import sys
import tempfile

source = Path(sys.argv[1]).read_text()
def function(name):
    start = source.index(name + '() {')
    return source[start:source.index('\n}\n', start) + 3]
with tempfile.TemporaryDirectory(prefix='subyard-fetch-init-', dir='/tmp') as temporary:
    for tier, failure in (('vm', 0), ('vm', 23), ('vm', -1),
                          ('system-container', 0), ('system-container', 23),
                          ('system-container', 24)):
        calls = Path(temporary) / f'{tier}-{failure}'
        calls.touch()
        script = function('initialize_yard') + function('cleanup') + r'''
set -euo pipefail
STATE=fixture PROJECT=project INSTANCE=yard NAME=named
SUBYARD_HOME=fixture-data SUBYARD_CONFIG_HOME=fixture-config SUBYARD_E2E_TYPE=$3
claimed=1 initialized=0 init_attempted=0 loss_unknown=0 project_state=probe
images=true
calls=$1 failure=$2
[ "$failure" != -1 ] || project_state=foreign
die() { printf '%s\n' "$*" >&2; exit 2; }
incus() {
  case "$*" in
    'project get project user.subyard.git-fetch-fixture')
      case "$project_state" in probe|marked) printf '%s\n' "$STATE" ;; esac ;;
    'project show project') [ "$project_state" != absent ] ;;
    'project delete project')
      [ "$project_state" = probe ] || exit 99
      project_state=absent; printf 'delete-probe\n' >> "$calls" ;;
    'project get project user.subyard.installation')
      if [ "$project_state" = native ]; then printf '1\n'; fi ;;
    'project get project user.subyard.operator_uid') id -u ;;
    'project get project user.subyard.data_home') printf '%s\n' "$SUBYARD_HOME" ;;
    'project get project user.subyard.config_home') printf '%s\n' "$SUBYARD_CONFIG_HOME" ;;
    'project get project features.images') printf '%s\n' "$images" ;;
    'list --project project --format=csv -c n') [ "$project_state" = native ] ;;
    'project set project features.images=false')
      [ "$project_state" = native ] || exit 99
      images=false; printf 'share-images\n' >> "$calls" ;;
    'project set project user.subyard.git-fetch-fixture fixture')
      case "$project_state" in native|marked) ;; *) exit 99 ;; esac
      project_state=marked; printf 'claim\n' >> "$calls" ;;
    'config set yard user.subyard.git-fetch-fixture fixture --project project')
      printf 'instance-claim\n' >> "$calls" ;;
    'list --project project --format=json') printf '[]\n' ;;
    *) printf 'unexpected incus: %s\n' "$*" >&2; exit 99 ;;
  esac
}
yard() {
  [ "$*" = 'init --yes' ] || exit 99
  printf 'init %s\n' "$project_state" >> "$calls"
  case "$project_state" in
    absent)
      if [ "$failure" = 24 ]; then project_state=partial; return 24; fi
      project_state=native
      [ "$SUBYARD_E2E_TYPE" != system-container ] || return 1 ;;
    native) [ "$images" = false ] || return 41 ;;
    marked) ;;
    *) return 41 ;;
  esac
  return "$failure"
}
trap cleanup EXIT
initialize_yard
initialize_yard
trap - EXIT
'''
        result = subprocess.run(['bash', '-c', script, 'fixture', str(calls), str(failure), tier],
                                capture_output=True, text=True)
        log = calls.read_text().splitlines()
        first_init = ['delete-probe', 'init absent']
        if tier == 'system-container' and failure != 24:
            first_init += ['share-images', 'init native']
        if failure == 0:
            assert result.returncode == 0, (result.returncode, result.stdout, result.stderr, log)
            assert log == first_init + ['claim', 'instance-claim',
                                        'init marked', 'claim', 'instance-claim'], log
        elif failure > 0:
            assert result.returncode == 3 and f'original_exit={failure} cleanup_exit=1' in result.stderr, (result.returncode, result.stderr)
            assert log == first_init and 'preserving unclaimed partial init project' in result.stderr, (log, result.stderr)
        else:
            assert result.returncode == 3 and 'original_exit=2 cleanup_exit=1' in result.stderr, (result.returncode, result.stderr)
            assert 'UID probe project ownership changed' in result.stderr and log == [], (result.stderr, log)
print('ok: git-fetch fresh/repeat init owns its project; failed init cannot claim or delete partial state')
PY

bash "$root/config/profiles/git-fetch/runtime.sh" identity-observe fixture-next "$expected" > "$state/identity-observation"
python3 - "$state/calls" "$state/identity-observation" "$expected" <<'PYIDENTITY'
import json,sys
args=json.load(open(sys.argv[1]))
assert args[:4]==['identity-observe','1','dev','0'] and len(args)==7 and args[-2:]==['fixture-next',sys.argv[3]]
assert json.load(open(sys.argv[2]))=={'schema':1,'transport':'identity','target':'fixture-next'}
PYIDENTITY
bash "$root/config/profiles/git-fetch/runtime.sh" identity-apply "$expected"
python3 - "$state/calls" "$expected" <<'PYIDENTITY'
import json,sys
args=json.load(open(sys.argv[1]))
assert args[:4]==['identity-apply','1','dev','0'] and len(args)==6 and args[-1]==sys.argv[2]
PYIDENTITY
expect_exit 2 env GIT_FETCH_FIXTURE_STATE=STOPPED bash "$root/config/profiles/git-fetch/runtime.sh" identity-apply "$expected"
