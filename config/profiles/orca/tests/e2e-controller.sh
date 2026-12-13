#!/usr/bin/env bash
# Check controller dispatch without acquiring a VM lease.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf -- "$tmp"' EXIT
controller=config/profiles/orca/tests/e2e/acceptance.sh
mkdir -p "$tmp/$(dirname "$controller")" "$tmp/dev"
cp "$ROOT/$controller" "$tmp/$controller"
cp "$ROOT/config/profiles/orca/tests/e2e/acceptance-lanes.json" "$tmp/config/profiles/orca/tests/e2e/"
export PROFILE_CONTROLLER_CALLS="$tmp/broker-calls"
cat > "$tmp/dev/agent-e2e.sh" <<'SH'
#!/usr/bin/env bash
printf '%s\n' "$*" >> "$PROFILE_CONTROLLER_CALLS"
exit "${PROFILE_CONTROLLER_EXIT:-0}"
SH
reject_before_broker() {
  local rc=0
  : > "$PROFILE_CONTROLLER_CALLS"
  bash "$tmp/$controller" "$@" > "$tmp/rejected" 2>&1 || rc=$?
  [ "$rc" -eq 2 ] && [ ! -s "$PROFILE_CONTROLLER_CALLS" ] || {
    printf 'FAIL: expected argument rejection before broker: %s\n' "$*" >&2; exit 1
  }
}
reject_before_broker
reject_before_broker --slot
reject_before_broker --slot 0
reject_before_broker --slot abc
reject_before_broker --slot 7 --lane
reject_before_broker --slot 7 --lane ''
reject_before_broker --slot 7 --lane invalid
reject_before_broker --slot 7 --lane --slot 8
reject_before_broker --slot 7 --lane bootstrap --unknown
reject_before_broker --slot 7 --native-loss invalid
reject_before_broker --slot 7 --native-loss group
reject_before_broker --slot 7 --lane projects --native-loss helper
reject_before_broker --slot 7 --lane bootstrap --native-loss owner --native-loss group

cat > "$tmp/expected" <<'CALLS'
--slot 7 --vm-count 1 --purpose orca-bootstrap --vm 1 -- env SUBYARD_E2E_ORCA_BOOTSTRAP=1 bash config/profiles/orca/tests/e2e/orca-bootstrap.sh
--slot 7 --vm-count 1 --purpose orca-bootstrap --vm 1 -- env SUBYARD_E2E_ORCA_BOOTSTRAP=1 SUBYARD_E2E_ORCA_EXISTING_YARD=1 bash config/profiles/orca/tests/e2e/orca-bootstrap.sh
--slot 7 --vm-count 1 --purpose orca-resource --vm 1 -- env SUBYARD_E2E_ORCA_RESOURCE=1 bash config/profiles/orca/tests/e2e/orca-resource.sh
--slot 7 --vm-count 1 --purpose orca-projects --vm 1 -- env SUBYARD_E2E_ORCA_PROJECTS=1 bash config/profiles/orca/tests/e2e/orca-projects.sh
--slot 7 --vm-count 1 --purpose orca-ssh-agent --vm 1 -- env SUBYARD_E2E_ORCA_BOOTSTRAP=1 SUBYARD_E2E_ORCA_SSH_AGENT=1 bash config/profiles/orca/tests/e2e/orca-bootstrap.sh
--slot 7 --vm-count 1 --purpose codex-permissions --vm 1 -- env SUBYARD_E2E_ORCA_BOOTSTRAP=1 SUBYARD_E2E_ORCA_CODEX_PERMISSIONS=1 bash config/profiles/orca/tests/e2e/orca-bootstrap.sh
--slot 7 --vm-count 1 --purpose managed-agents --vm 1 -- env SUBYARD_E2E_ORCA_BOOTSTRAP=1 SUBYARD_E2E_ORCA_MANAGED_AGENTS=1 bash config/profiles/orca/tests/e2e/orca-bootstrap.sh
--slot 7 --vm-count 1 --purpose orca-identity --vm 1 -- bash config/profiles/orca/tests/e2e/identity-rename.sh
CALLS
# Periodic-only lanes are dispatched one at a time and never by the default full run.
{ cat "$tmp/expected"
  printf '%s\n' '--slot 7 --vm-count 1 --purpose orca-bootstrap --vm 1 -- env SUBYARD_E2E_ORCA_BOOTSTRAP=1 SUBYARD_E2E_ORCA_STUCK_RECOVERY=1 SUBYARD_E2E_ORCA_UPGRADE_TARGET=0.29.0 bash config/profiles/orca/tests/e2e/orca-bootstrap.sh'
} > "$tmp/expected-lanes"
: > "$PROFILE_CONTROLLER_CALLS"
bash "$tmp/$controller" --slot 7
diff -u "$tmp/expected" "$PROFILE_CONTROLLER_CALLS"
: > "$PROFILE_CONTROLLER_CALLS"
bash "$tmp/$controller" --slot 7 --lane full
diff -u "$tmp/expected" "$PROFILE_CONTROLLER_CALLS"

manifest="$ROOT/config/profiles/orca/tests/e2e/acceptance-lanes.json"
jq -e 'def lane: .id | split("/") | last;
  .schema_version == 3 and [.checks[] | lane] ==
  ["bootstrap", "existing-yard", "resource", "projects", "ssh-agent", "codex-permissions", "managed-agents", "identity-rename", "stuck-recovery"] and
  all(.checks[]; .command == ["bash", "config/profiles/orca/tests/e2e/acceptance.sh", "--lane", lane]) and
  [.checks[] | select(.release == false and .schedule == "periodic") | lane] == ["stuck-recovery"]' "$manifest" > /dev/null
jq -r '.checks[].id | split("/") | last' "$manifest" > "$tmp/lanes"
index=0
while IFS= read -r lane; do
  index=$((index + 1))
  : > "$PROFILE_CONTROLLER_CALLS"
  bash "$tmp/$controller" --lane "$lane" --slot 7
  sed -n "${index}p" "$tmp/expected-lanes" > "$tmp/expected-lane"
  diff -u "$tmp/expected-lane" "$PROFILE_CONTROLLER_CALLS"
done < "$tmp/lanes"

# Focused approval repair does not change the full acceptance manifest/default dispatch.
: > "$PROFILE_CONTROLLER_CALLS"
bash "$tmp/$controller" --lane codex-approvals --slot 7
printf '%s\n' '--slot 7 --vm-count 1 --purpose codex-approvals --vm 1 -- env SUBYARD_E2E_ORCA_BOOTSTRAP=1 SUBYARD_E2E_ORCA_CODEX_PERMISSIONS=1 SUBYARD_E2E_ORCA_CODEX_APPROVALS_ONLY=1 bash config/profiles/orca/tests/e2e/orca-bootstrap.sh' > "$tmp/expected-approvals"
diff -u "$tmp/expected-approvals" "$PROFILE_CONTROLLER_CALLS"

: > "$PROFILE_CONTROLLER_CALLS"
bash "$tmp/$controller" --lane claude-recovery --slot 7
printf '%s\n' '--slot 7 --vm-count 1 --purpose claude-recovery --vm 1 -- env SUBYARD_E2E_ORCA_BOOTSTRAP=1 SUBYARD_E2E_ORCA_MANAGED_AGENTS=1 SUBYARD_E2E_ORCA_CLAUDE_RECOVERY_ONLY=1 bash config/profiles/orca/tests/e2e/orca-bootstrap.sh' > "$tmp/expected-recovery"
diff -u "$tmp/expected-recovery" "$PROFILE_CONTROLLER_CALLS"

rc=0
: > "$PROFILE_CONTROLLER_CALLS"
PROFILE_CONTROLLER_EXIT=23 bash "$tmp/$controller" --slot 7 > "$tmp/failure" 2>&1 || rc=$?
[ "$rc" -eq 23 ]
[ "$(wc -l < "$PROFILE_CONTROLLER_CALLS")" -eq 1 ]
rc=0
: > "$PROFILE_CONTROLLER_CALLS"
PROFILE_CONTROLLER_EXIT=23 bash "$tmp/$controller" --slot 7 --lane projects > "$tmp/failure" 2>&1 || rc=$?
[ "$rc" -eq 23 ]
sed -n '4p' "$tmp/expected" > "$tmp/expected-lane"
diff -u "$tmp/expected-lane" "$PROFILE_CONTROLLER_CALLS"
python3 -B - "$ROOT/config/profiles/orca/tests/e2e/orca-projects-helper.py" <<'PY'
import importlib.util
import shlex
import sys

spec = importlib.util.spec_from_file_location("orca_projects_helper", sys.argv[1])
helper = importlib.util.module_from_spec(spec)
spec.loader.exec_module(helper)
for name, argv, accepted in (
    ("selected yard", ["-Y", "fixture", "_project-state", "check-role"], True),
    ("default yard", ["_project-state", "check-role"], True),
    ("extra argument", ["-Y", "fixture", "_project-state", "check-role", "extra"], False),
    ("foreign yard", ["-Y", "foreign", "_project-state", "check-role"], False),
):
    inner = "SUBYARD_OPERATION_ID=fixture:role exec " + shlex.join(["yard", *argv])
    command, environment = helper.parse_yard_command(shlex.join(["bash", "-lc", inner]))
    assert command == argv and environment == {"SUBYARD_OPERATION_ID": "fixture:role"}, name
    assert helper.valid_yard_action(command, "fixture") is accepted, name
print("ok: owner role check preserves exact arity and selected yard")
PY
# Native chat journals key prompts by tool-call identity across turns.
python3 -B - "$ROOT/config/profiles/orca/tests/e2e/codex-permissions.py" <<'PYTEST'
import http.server
import importlib.util
import json
import os
from pathlib import Path
import sys
import threading
import urllib.request

spec = importlib.util.spec_from_file_location('provider_fixture', sys.argv[1])
helper = importlib.util.module_from_spec(spec)
spec.loader.exec_module(helper)
app = helper.App.__new__(helper.App)
child = """
import os
import sys
sys.stdin.readline()
os.close(1)
sys.stderr.write('discarded-prefix' + 'x' * 1800 + 'child diagnostic\\n')
sys.exit(23)
"""
try:
    app.__init__([sys.executable, '-c', child], os.environ, '/tmp')
except RuntimeError as error:
    message = str(error)
    assert 'exit status 23' in message, message
    assert message.endswith('child diagnostic\n'), message
    assert 'discarded-prefix' not in message, message
else:
    raise AssertionError('Codex unexpectedly answered initialize')
finally:
    app.process.wait(timeout=5)
    app.process.stdin.close()
    app.process.stdout.close()
    app.stderr.close()
print('ok: Codex EOF reports the exit status and stderr tail')

provider = http.server.ThreadingHTTPServer(('127.0.0.1', 0), helper.Provider)
provider.workspace, provider.failure = Path('/tmp'), None
thread = threading.Thread(target=provider.serve_forever, daemon=True)
thread.start()
try:
    responses = []
    for _ in range(2):
        provider.command = 'true'
        request = urllib.request.Request(
            'http://127.0.0.1:' + str(provider.server_port) + '/v1/responses',
            data=json.dumps({'tools': [{'name': 'shell'}]}).encode(),
            headers={'Content-Type': 'application/json'})
        with urllib.request.urlopen(request, timeout=5) as response:
            events = [json.loads(line[6:]) for line in response.read().decode().splitlines()
                      if line.startswith('data: ')]
        assert events[0]['response']['id'] == events[-1]['response']['id']
        responses.append((events[0]['response']['id'], events[1]['item']['id'],
                          events[1]['item']['call_id']))
    assert all(responses[0][index] != responses[1][index] for index in range(3)), responses
    assert provider.failure is None
finally:
    provider.shutdown()
    provider.server_close()
    thread.join(timeout=5)
print('ok: synthetic native-chat responses keep distinct response/tool/call identities')
PYTEST
python3 -B - "$ROOT/config/profiles/orca/tests/e2e/managed-agents.py" <<'PYTEST'
import importlib.util
import json
import os
from pathlib import Path
import socket
import sys
import tempfile
from unittest.mock import patch

spec = importlib.util.spec_from_file_location('managed_agents', sys.argv[1])
helper = importlib.util.module_from_spec(spec)
spec.loader.exec_module(helper)
with tempfile.TemporaryDirectory() as temporary, socket.socket(socket.AF_UNIX) as listener:
    home = Path(temporary)
    pid_file = home / 'app-server-daemon/daemon.pid'
    control_socket = home / 'app-server-control/app-server-control.sock'
    pid_file.parent.mkdir()
    control_socket.parent.mkdir()
    package = Path(sys.executable)
    steps = iter((lambda: pid_file.touch(),
                  lambda: listener.bind(str(control_socket)),
                  lambda: pid_file.write_text(json.dumps({'pid': os.getpid()})),
                  listener.listen))
    probes = []

    def drain(_seconds):
        next(steps)()

    def probe(seconds):
        probes.append(seconds)
        with socket.socket(socket.AF_UNIX) as client:
            client.settimeout(seconds)
            return client.connect_ex(str(control_socket)) == 0

    helper.wait_for_codex_daemon(home, package, drain, probe)
    assert probes == [3, 3], probes

    # A listening socket still needs to answer initialize within the startup budget.
    with patch.object(helper.time, 'monotonic', side_effect=[10, 10, 10.25, 10.75, 11]):
        try:
            helper.wait_for_codex_daemon(home, package, probes.append,
                                       lambda seconds: probes.append(seconds) or False, timeout=1)
        except TimeoutError as error:
            assert f'waiting for an initialize reply on {control_socket}' in str(error), error
        else:
            raise AssertionError('daemon startup succeeded without an initialize reply')
    assert probes[-2:] == [0.75, 0.1], probes
print('ok: cold Codex routing waits for a live daemon and an answering control socket')

# A rejected Orca RPC names Orca's refusal, so a lane failure shows its cause.
sys.path.insert(0, str(Path(sys.argv[1]).parents[2] / 'resources/orca/registration'))
from transport import _rejection
refusal = {'refusal': {'code': 'agent_session_identity_required', 'details': {'reason': 'recordMissing'}}}
line = helper.failure_line(_rejection('agentSession.history', {
    'code': 'runtime_error', 'message': 'agent_session_identity_required', 'data': refusal}))
assert line == ('managed-agents: RpcError: Orca runtime rejected agentSession.history (runtime_error) data='
                + json.dumps(refusal, sort_keys=True)), line
assert helper.failure_line(AssertionError('finding')) == 'managed-agents: finding'
print('ok: a rejected Orca RPC in the managed-agents lane reports Orca refusal data')
PYTEST
diagnostic=config/profiles/orca/tests/e2e/load-diagnostic.sh
cp "$ROOT/$diagnostic" "$tmp/$diagnostic"
: > "$PROFILE_CONTROLLER_CALLS"
bash "$tmp/$diagnostic" --help > "$tmp/help"
[ ! -s "$PROFILE_CONTROLLER_CALLS" ]
for roots in 1000 1400; do
  : > "$PROFILE_CONTROLLER_CALLS"
  bash "$tmp/$diagnostic" --slot 7 --roots "$roots"
  printf '%s\n' "--slot 7 --vm-count 1 --purpose orca-load-diagnostic --vm 1 -- env SUBYARD_E2E_ORCA_PROJECTS=1 SUBYARD_E2E_ORCA_LOAD_DIAGNOSTIC=1 SUBYARD_E2E_ORCA_LOAD_ROOTS=$roots SUBYARD_E2E_ORCA_LOAD_LANE=load timeout --signal=TERM --kill-after=30s 45m bash config/profiles/orca/tests/e2e/orca-projects.sh" > "$tmp/expected-load"
  diff -u "$tmp/expected-load" "$PROFILE_CONTROLLER_CALLS"
done
: > "$PROFILE_CONTROLLER_CALLS"
bash "$tmp/$diagnostic" --slot 7 --roots 1400 --lane cleanup
sed 's/SUBYARD_E2E_ORCA_LOAD_LANE=load/SUBYARD_E2E_ORCA_LOAD_LANE=cleanup/' "$tmp/expected-load" > "$tmp/expected-cleanup"
diff -u "$tmp/expected-cleanup" "$PROFILE_CONTROLLER_CALLS"
controller="$diagnostic"
reject_before_broker
reject_before_broker --slot 0
reject_before_broker --slot 7 --roots 999
reject_before_broker --slot 7 --roots
reject_before_broker --slot 7 --unknown
reject_before_broker --slot 7 --lane invalid
reject_before_broker --slot 7 --lane
# Environment flags cannot authorize local fixture creation without a matching lease.
# Reach the lease check independently of the host-free runner's username.
mkdir "$tmp/bin"
cat > "$tmp/bin/id" <<'SH'
#!/usr/bin/env bash
[ "$#" -eq 1 ] && [ "$1" = -un ] || exit 2
printf 'dev\n'
SH
chmod 0755 "$tmp/bin/id"
rc=0
env PATH="$tmp/bin:$PATH" SUBYARD_E2E_ORCA_PROJECTS=1 SUBYARD_E2E_ORCA_LOAD_DIAGNOSTIC=1 \
  SUBYARD_E2E_VM=1 SUBYARD_E2E_RUN_ID=invalid SUBYARD_E2E_SLOT=invalid \
  bash "$ROOT/config/profiles/orca/tests/e2e/orca-projects.sh" > "$tmp/local-guard" 2>&1 || rc=$?
[ "$rc" -eq 1 ]
grep -Fq 'load diagnostic requires the matching disposable VM lease' "$tmp/local-guard"
# Exercise bounded convergence without creating repositories or contacting a runtime.
sed -n '/^load_sync() {$/,/^}$/p' "$ROOT/config/profiles/orca/tests/e2e/load-discovery.sh" > "$tmp/load-sync-function"
cat > "$tmp/load-sync-check" <<'SH'
set -euo pipefail
die() { printf '%s\n' "$*" >&2; exit 1; }
stage() { printf '%s\n' "$*" >&2; }
sleep() { :; }
guest_dev() {
  local count=0
  [ ! -f "$CHECK_DIR/progress" ] || count="$(<"$CHECK_DIR/progress")"
  printf '%s' "$((count + 1))" > "$CHECK_DIR/progress"
  if [ "$count" -eq 0 ] || [ "$CHECK_CASE" = no-progress ]; then printf '4\n'; else printf '0\n'; fi
}
yard() {
  local count=0
  [ ! -f "$CHECK_DIR/calls" ] || count="$(<"$CHECK_DIR/calls")"
  printf '%s' "$((count + 1))" > "$CHECK_DIR/calls"
  [ "$count" -eq 0 ] || return 0
  case "$CHECK_CASE" in
    lock) printf '%s\n' 'Orca registration error: Another Orca registration invocation holds the lock' ;;
    *) printf '%s\n' 'Orca registration error: Orca registration time budget exhausted' ;;
  esac
  if [ "$CHECK_CASE" = mixed ]; then
    printf '%s\n' 'Orca registration error: private fixture: Orca runtime request timed out: repo.rm (5.0s)'
  fi
  return 1
}
load_root=/unused
. "$CHECK_FUNCTION"
load_sync
SH
for check_case in progress lock no-progress mixed; do
  mkdir "$tmp/$check_case"
  rc=0
  ROOT="$ROOT" CHECK_CASE="$check_case" CHECK_DIR="$tmp/$check_case" \
    CHECK_FUNCTION="$tmp/load-sync-function" bash "$tmp/load-sync-check" \
    > "$tmp/$check_case/output" 2>&1 || rc=$?
  case "$check_case" in
    progress|lock) [ "$rc" -eq 0 ] && [ "$(<"$tmp/$check_case/calls")" -eq 2 ] ;;
    no-progress|mixed) [ "$rc" -eq 1 ] && [ "$(<"$tmp/$check_case/calls")" -eq 1 ] ;;
  esac
  ! grep -Fq 'private fixture' "$tmp/$check_case/output"
done
# Execute the public unlock PTY driver with synthetic stalled and stopped children.
python3 -B - "$ROOT/config/profiles/orca/tests/e2e/ssh-agent.sh" <<'PY'
import ast
import json
from pathlib import Path
import subprocess
import sys
import tempfile

source = Path(sys.argv[1]).read_text().split("<<'PY'\n", 1)[1].split('\nPY\n', 1)[0]

class HostFreeDeadline(ast.NodeTransformer):
    def visit_Assign(self, node):
        # Shorten only this test's waits; native group enrollment is not under test.
        names = {target.id for target in node.targets if isinstance(target, ast.Name)}
        if names & {'deadline', 'cleanup_deadline'}:
            node.value.right = ast.Constant(0.7 if 'deadline' in names else 0.25)
        elif 'group' in names:
            node.value = ast.parse('os.getgid()', mode='eval').body
        return node

driver = ast.unparse(ast.fix_missing_locations(HostFreeDeadline().visit(ast.parse(source))))
with tempfile.TemporaryDirectory(prefix='subyard-orca-pty-', dir='/tmp') as temporary:
    root = Path(temporary)
    for scenario in ('stalled', 'stopped'):
        child = root / scenario
        child.write_text('''#!/usr/bin/env python3
import os
import signal
import subprocess
import time
print('Operation plan: fixture', flush=True)
print('  [apply] ssh-agent.grant', flush=True)
print('yard: PRIVATE-TRANSCRIPT-SENTINEL', flush=True)
worker = None
def stop(signum, frame):
    if worker is not None:
        worker.terminate()
        worker.wait()
    raise SystemExit(0)
signal.signal(signal.SIGTERM, stop)
if os.path.basename(__file__) == 'stopped':
    os.kill(os.getpid(), signal.SIGSTOP)
else:
    worker = subprocess.Popen(['/bin/sleep', '60'])
time.sleep(60)
''')
        child.chmod(0o700)
        result = subprocess.run([sys.executable, '-c', driver, str(child),
                                 'PRIVATE-KEY-PATH-SENTINEL', '2m', 'PRIVATE-PASSPHRASE-SENTINEL'],
                                capture_output=True, text=True, timeout=5)
        assert result.returncode == 1, (scenario, result.returncode)
        assert 'public terminal unlock timed out; passphrase prompts=0' in result.stderr
        assert 'PRIVATE-' not in result.stdout + result.stderr
        prefix = 'ssh-agent-e2e: wait='
        records = [json.loads(line[len(prefix):]) for line in result.stderr.splitlines()
                   if line.startswith(prefix)]
        assert len(records) == 1, (scenario, result.stderr)
        record = records[0]
        assert record['progress'] == dict(operation_plan=True, grant_step=True,
                                         passphrase_sent=False, native_rejection=False), record
        process = record['processes'][0]
        assert process == dict(role='child', state='T' if scenario == 'stopped' else 'S',
                               executable='python3'), record
        assert not record['process_limit'], record
        if scenario == 'stalled':
            assert dict(role='descendant', state='S', executable='sleep') in record['processes'], record
print('ok: Orca unlock timeout preserves bounded safe progress and process states')
PY

{
  printf 'set -euo pipefail\n'
  sed -n '/^resource_step() {/,/^}/p; /^set_server_isolation() {/,/^}/p; /^client_status() {/,/^}/p' \
    "$ROOT/config/profiles/orca/tests/e2e/orca-resource.sh"
  cat <<'ORCA_STATUS'
work="$1" scenario="$2"
instance=fixture
incus=(guest)
run_orca() { printf 'ORCA-PRIVATE-CANARY\n'; }
guest() {
  printf 'ORCA-PRIVATE-CANARY\n' >&2
  case "$4" in
    systemctl)
      if [ "$scenario" = active ]; then printf 'active\n'; return; fi
      printf 'inactive\n'
      if [ "$scenario" = state-read ]; then return 125; fi ;;
    jq) printf 'ORCA-PRIVATE-CANARY\n' ;;
  esac
}
server_cli() {
  printf 'export\n' >> "$work/recovery-calls"
  printf 'ORCA-PRIVATE-CANARY\n' >&2
  case "$3" in
    exports)
      if [ "$scenario" = export ]; then return 43; fi
      printf '{"ok":true,"result":{"dataFile":"/export"}}\n' ;;
    rollback) printf '{"ok":true,"result":{"storage":"sqlite","dataFile":"/export"}}\n' ;;
  esac
}
profile_isolation_json() { printf 'isolation %s\n' "$2" >> "$work/recovery-calls"; }
client_cli() {
  printf 'ORCA-PRIVATE-CANARY\n' >&2
  if [ "$scenario" = status ]; then return 44; fi
  printf '{"ok":true,"result":{"runtime":{"reachable":false,"detail":"ORCA-PRIVATE-CANARY"}}}\n'
}
case "$scenario" in
  state-read|active) set_server_isolation false ;;
  *) set_server_isolation read ;;
esac
ORCA_STATUS
} > "$tmp/resource-failure"
for scenario in state-read active export status unreachable; do
  resource_work="$tmp/resource-$scenario"
  mkdir "$resource_work"
  rc=0
  bash "$tmp/resource-failure" "$resource_work" "$scenario" > "$resource_work/output" 2>&1 || rc=$?
  case "$scenario" in
    state-read) [ "$rc" = 125 ] && expected='server isolation read runtime state failed (exit=125)' || exit 1 ;;
    active) [ "$rc" = 1 ] && expected='server isolation verify runtime stopped failed (exit=1)' || exit 1 ;;
    export) [ "$rc" = 43 ] && expected='server isolation list state exports failed (exit=43)' || exit 1 ;;
    status) [ "$rc" = 44 ] && expected='paired status command failed (exit=44)' || exit 1 ;;
    unreachable) [ "$rc" = 1 ] && expected='paired status validation failed (exit=1)' || exit 1 ;;
  esac
  case "$scenario" in
    state-read|active) [ ! -e "$resource_work/recovery-calls" ] || exit 1 ;;
  esac
  printf 'orca-resource: %s\n' "$expected" | diff -u - "$resource_work/output"
done
printf 'ok: Orca verifies the runtime stopped before recovery and preserves private child output\n'

# The remote belongs to the home passed to native init, including relocated fixture homes.
(
  STATE="$tmp/identity-seed"
  SUBYARD_OPERATOR_HOME="$STATE/operator" SUBYARD_CONFIG_HOME="$STATE/config" SUBYARD_HOME="$STATE/data"
  e2e_seed_open() {
    [ "$SUBYARD_E2E_TYPE" = system-container ] && [ -d "$SUBYARD_OPERATOR_HOME" ] &&
      [ "$*" = "$STATE subyard-e2e-debian-13-minimal-container owner env HOME=$SUBYARD_OPERATOR_HOME /usr/bin/incus" ] || return 98
    seed_image=fixture-seed:seed
  }
  die() { printf '%s\n' "$*" >&2; exit 1; }
  # shellcheck source=config/profiles/orca/tests/e2e/identity-image.bash
  . "$ROOT/config/profiles/orca/tests/e2e/identity-image.bash"
  SUBYARD_E2E_TYPE=vm
  prepare_identity_image
  [ "$image" = images:debian/13/cloud ]
  SUBYARD_E2E_TYPE=system-container
  prepare_identity_image
  [ "$image" = fixture-seed:seed ]
)
printf 'ok: complete and independent lane dispatch, argument rejection and failure propagation\n'
