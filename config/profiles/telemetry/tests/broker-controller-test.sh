#!/usr/bin/env bash
# Optional correlation and observer calls preserve native controller boundaries.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../.." && pwd)"
tmp="$(mktemp -d "${TMPDIR:-/tmp}/subyard-telemetry-controller.XXXXXX")"
trap 'rm -rf -- "$tmp"' EXIT
# shellcheck source=dev/agent-e2e.sh
. "$ROOT/dev/agent-e2e.sh"
STATE_ROOT="$tmp/controller"
install -d -m 0700 "$STATE_ROOT"
printf '%032d\n' 1 > "$STATE_ROOT/client-id"
chmod 0600 "$STATE_ROOT/client-id"
facade_request() {
  case "$1" in
    status) printf '%s\n' '{"schema_version":1,"status":"ok","capabilities":["resource-observe-v1"]}' ;;
    'observe-v1 00000000000000000000000000000001 - 100')
      printf '%s\n' '{"schema_version":1,"status":"ok","observation":{"events":[],"observations":[],"next_cursor":"-","gap":false,"more":false}}' ;;
    *) return 91 ;;
  esac
}
configure_yard_scope() { :; }
# Select the fixture route instead of discovering an installed owner service.
main --yard test-yard --observe - | jq -e '.status == "ok" and .observation.events == []' >/dev/null
if (main --yard test-yard --observe invalid) >"$tmp/refusal" 2>&1; then exit 1; fi
grep -Fq 'invalid observer cursor' "$tmp/refusal"
export SUBYARD_AGENT_RUN_ID=fixture-agent-run SUBYARD_TELEMETRY_DATA_DIR="$tmp/data"
install -d -m 0700 "$SUBYARD_TELEMETRY_DATA_DIR"
# Consumed by the native correlation function sourced above.
# shellcheck disable=SC2034
LEASE_YARD=yard LEASE_PROJECT=project LEASE_RUN=12345678 LEASE_SLOT=slot-001 LEASE_GENERATION=2 LEASE_EPOCH=3
# Exercise the candidate hook even on a host with a released helper installed.
timeout() {
  if [ "$#" -eq 4 ] && [ "${4##*/}" = broker-correlation.py ]; then
    command timeout "${guard:-$1}" "$2" "$3" "${candidate:-$ROOT/config/profiles/telemetry/broker-correlation.py}"
  else
    command timeout "$@"
  fi
}
"$SUBYARD_TELEMETRY_COLLECTOR" prepare --data-dir "$SUBYARD_TELEMETRY_DATA_DIR"
# Per-client controller state authenticates to the bastion with a separately granted key.
# A relative path is recorded from the controller's directory.
export SUBYARD_E2E_BASTION_IDENTITY=granted/id_ed25519
(cd "$tmp" && telemetry_correlation held)
unset SUBYARD_E2E_BASTION_IDENTITY
python3 -B - "$tmp/data" "$ROOT/config/profiles/telemetry" "$tmp/granted/id_ed25519" <<'PY'
import json
from pathlib import Path
import sys
root = Path(sys.argv[1])
sys.path.insert(0, sys.argv[2])
import os
import sources
sources.merge_intents(root, root/'sources')
config = json.loads(next((root / 'sources').glob('*.json')).read_text())
binding = config['associations']['12345678']
assert binding['agent_run_id'] == 'fixture-agent-run'
assert binding['resource_generation'] == 2 and binding['lease_epoch'] == 3
assert next((root / 'sources').glob('*.json')).stat().st_mode & 0o777 == 0o600
# The observer runs outside the controller environment: the route carries the granted key.
calls = []
sources.command_page = lambda command, request=None, environment=None: calls.append(environment) or {
    'schema_version': 1, 'status': 'ok', 'observation': {}}
sources.fetch(dict(config, transport=sources.read_transport(root, config['route_id'])))
assert calls[0]['SUBYARD_E2E_BASTION_IDENTITY'] == sys.argv[3], 'observer lost the granted bastion identity'
# A route without that key keeps the controller identity, not the observer's own override.
os.environ['SUBYARD_E2E_BASTION_IDENTITY'] = '/observer/override'
transport = sources.read_transport(root, config['route_id'])
del transport['bastion_identity']
sources.fetch(dict(config, transport=transport))
assert 'SUBYARD_E2E_BASTION_IDENTITY' not in calls[1]
PY
# The controller key itself is not recorded twice, so older collectors keep accepting the route.
install -d -m 0700 "$tmp/controller"
: > "$tmp/controller/id_ed25519"
(cd "$tmp/controller" && IDENTITY="$tmp/controller/id_ed25519" SUBYARD_E2E_BASTION_IDENTITY=./id_ed25519 \
  LEASE_RUN=12345679 LEASE_SLOT=slot-002 telemetry_correlation held)
python3 -B - "$tmp/data" "$ROOT/config/profiles/telemetry" <<'PY'
import json
from pathlib import Path
import sys
root = Path(sys.argv[1])
sys.path.insert(0, sys.argv[2])
import sources
sources.merge_intents(root, root/'sources')
configs = [json.loads(path.read_text()) for path in (root/'sources').glob('*.json')]
config = next(item for item in configs if '12345679' in item['associations'])
assert 'bastion_identity' not in sources.read_transport(root, config['route_id'])
PY
# A slow helper is awaited until it stored the registration.
candidate="$tmp/slow.py"
printf 'import runpy, sys, time\ntime.sleep(1.5)\n' > "$candidate"
printf 'sys.path.insert(0, "%s")\nrunpy.run_path("%s", run_name="__main__")\n' "$ROOT/config/profiles/telemetry" \
  "$ROOT/config/profiles/telemetry/broker-correlation.py" >> "$candidate"
LEASE_RUN=12345680 LEASE_SLOT=slot-003 telemetry_correlation held 2> "$tmp/slow.err"
[ ! -s "$tmp/slow.err" ]
jq -se 'map(select(.request.correlation_id == "12345680")) | length == 1' \
  "$SUBYARD_TELEMETRY_DATA_DIR"/sources/intents/intent-*.json >/dev/null \
  || { printf 'FAIL: a slow helper lost the VM registration\n' >&2; exit 1; }
# A stuck helper costs only the link: the lease goes on and one line says so.
printf 'import time\ntime.sleep(60)\n' > "$candidate"
guard=0.2
telemetry_correlation request 2> "$tmp/stuck.err"
telemetry_correlation held 2>> "$tmp/stuck.err"
[ "$(wc -l < "$tmp/stuck.err")" = 1 ]
grep -Fq 'telemetry did not answer' "$tmp/stuck.err"
unset candidate guard
# An unavailable observer cannot replace native controller success.
SUBYARD_TELEMETRY_DATA_DIR="$tmp/unavailable/file"
printf unavailable > "$tmp/unavailable"
telemetry_correlation held
printf 'ok: broker observer reads and optional explicit correlation\n'
