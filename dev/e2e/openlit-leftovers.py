"""Seed and check the OpenLIT leftovers of an old yard, as guest root.

The OpenLIT cleanup's fake Docker stands in for these containers, volumes and
images and passes every other call to the guest's Docker. Usage: python3 - seed|verify
"""
import json
import os
from pathlib import Path
import pwd
import sys
import tomllib

ACCOUNT = pwd.getpwnam('dev')
HOME = Path(ACCOUNT.pw_dir)
CODEX = HOME/'.codex/config.toml'
CLAUDE = HOME/'.claude/settings.json'
STATE = Path('/var/lib/subyard/openlit')
WORKAROUND = Path('/var/lib/subyard/openlit-traces-workaround')
UNITS = [Path('/etc/systemd/system')/name for name in ('subyard-openlit.service', 'subyard-openlit-trace-cutover.service', 'subyard-openlit-trace-cutover.timer')]
DOCKER = Path('/var/tmp/subyard-openlit-fake-docker.json')
EXPECTED = Path('/var/tmp/subyard-openlit-expected.json')
ORIGINAL = {'otlp-http': {'endpoint': 'https://collector.invalid/v1/logs', 'protocol': 'json'}}
FOREIGN = {'id': 'c3', 'project': 'lane-openlit', 'image': 'sha256:clickhouse'}
CLICKHOUSE = 'clickhouse/clickhouse-server:24.4.1'


def owned(path, content):
    mode = path.stat().st_mode & 0o777 if path.exists() else 0o600
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(content)
    os.chmod(path, mode)
    os.chown(path, ACCOUNT.pw_uid, ACCOUNT.pw_gid)
    os.chown(path.parent, ACCOUNT.pw_uid, ACCOUNT.pw_gid)


def seed():
    STATE.mkdir(mode=0o700, parents=True)
    (STATE/'marker').write_text('subyard-openlit-v1\n')
    (STATE/'native.json').write_text(json.dumps({'schema': 1, 'agents': {
        'codex': {'exporter': {'present': True, 'value': ORIGINAL, 'managed': {'otlp-http': {'endpoint': 'http://127.0.0.1:4318/v1/logs', 'protocol': 'binary'}}}},
        'claude': {'OTEL_EXPORTER_OTLP_LOGS_ENDPOINT': {'present': False, 'value': None, 'managed': 'http://127.0.0.1:4318/v1/logs'},
                   'CLAUDE_CODE_ENABLE_TELEMETRY': {'present': False, 'value': None, 'managed': '1'}}}}))
    WORKAROUND.mkdir(mode=0o700, parents=True)
    (WORKAROUND/'compose.yaml').write_text('services: {}\n')
    for unit in UNITS:
        unit.write_text('# Managed by Subyard OpenLIT profile.\n[Unit]\n')
    DOCKER.write_text(json.dumps({'running': True, 'log': [], 'containers': [
        {'id': 'c1', 'project': 'subyard-openlit', 'image': 'sha256:openlit'},
        {'id': 'c2', 'project': 'subyard-openlit-traces-workaround', 'image': 'sha256:collector'}, FOREIGN],
        'networks': [{'id': 'n1', 'project': 'subyard-openlit'}],
        'volumes': ['subyard-openlit_clickhouse-data', 'subyard-openlit_openlit-data', 'lane-openlit_data'],
        'images': {'ghcr.io/openlit/openlit@sha256:94552ccd09379b5e2fec3c51c4fec1b41d88d6b56b0a5ccc895c116673884fa8': 'sha256:openlit',
                   'otel/opentelemetry-collector-contrib@sha256:39923a8e431bd1f57be82411999d389fcfe40857492e4365456d97a4c1f74be6': 'sha256:collector',
                   CLICKHOUSE: 'sha256:clickhouse'}}))
    codex = CODEX.read_text() if CODEX.exists() else ''
    if 'otel' in tomllib.loads(codex):
        raise SystemExit('the Codex configuration already has telemetry settings')
    expected = tomllib.loads(codex)
    expected['otel'] = {'exporter': ORIGINAL}
    owned(CODEX, codex + '\n[otel.exporter.otlp-http]\nendpoint = "http://127.0.0.1:4318/v1/logs"\nprotocol = "binary"\n'
          '\n[otel.trace_exporter.otlp-http]\nendpoint = "http://127.0.0.1:4319/v1/traces"\nprotocol = "binary"\n')
    claude = json.loads(CLAUDE.read_text()) if CLAUDE.exists() else {}
    claude.setdefault('env', {}).update({'OTEL_EXPORTER_OTLP_LOGS_ENDPOINT': 'http://127.0.0.1:4318/v1/logs', 'CLAUDE_CODE_ENABLE_TELEMETRY': '1', 'SUBYARD_LANE_KEEP': '1'})
    owned(CLAUDE, json.dumps(claude, indent=2) + '\n')
    EXPECTED.write_text(json.dumps(expected['otel']))


def verify():
    left = [str(path) for path in [STATE, WORKAROUND, *UNITS] if path.exists()]
    docker = json.loads(DOCKER.read_text())
    otel = tomllib.loads(CODEX.read_text()).get('otel')
    env = json.loads(CLAUDE.read_text()).get('env', {})
    problems = left + [
        'containers' if docker['containers'] != [FOREIGN] else '',
        'networks' if docker['networks'] else '',
        'volumes' if docker['volumes'] != ['lane-openlit_data'] else '',
        'images' if list(docker['images']) != [CLICKHOUSE] else '',
        'codex' if otel != json.loads(EXPECTED.read_text()) else '',
        'claude' if {'OTEL_EXPORTER_OTLP_LOGS_ENDPOINT', 'CLAUDE_CODE_ENABLE_TELEMETRY'} & set(env) or env.get('SUBYARD_LANE_KEEP') != '1' else '']
    if any(problems):
        raise SystemExit('OpenLIT leftovers remain: ' + ' '.join(item for item in problems if item))


{'seed': seed, 'verify': verify}[sys.argv[1]]()
