#!/usr/bin/env bash
# Broker and integration checks owned by the GitHub profile.
set -euo pipefail
umask 0022
export TMPDIR="${SUBYARD_RUN_TEMP:-/tmp}"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../.." && pwd)"
preflight=0
case "$#:${1:-}" in 0:) ;; 1:--preflight) preflight=1 ;; *) printf 'Usage: tests/run.sh [--preflight]\n' >&2; exit 2 ;; esac
log="$(mktemp "${TMPDIR:-/tmp}/subyard-github-checks.XXXXXX")"
trap 'rm -f -- "$log"' EXIT
required='TestConnectionFixtureIssuerLocal|TestClientHandlerAndFakeGitHubContractOverUnixSocket|TestRuntimeStatusReportsLoadedExecutableWithoutCredentials|TestClientRuntimeStatusRejectsPredecessorAndIncompatibleIdentity'
if [ "$preflight" = 1 ]; then
  selection=(-run "^($required)$" ./config/profiles/github/broker)
else
  selection=(./config/profiles/github/...)
fi
printf 'GitHub profile race tests: required protocol/identity cases; umask=0022 preflight=%s\n' "$preflight"
if (umask 0022; go -C "$ROOT" test -json -race -count=1 "${selection[@]}") >"$log"; then :; else
  rc=$?; cat "$log"; exit "$rc"
fi
python3 - "$log" "$required" <<'PY'
import json,sys
required=set(sys.argv[2].split('|'))
passed=set()
count=0
for line in open(sys.argv[1]):
    event=json.loads(line)
    name=event.get('Test')
    if event.get('Action')=='pass' and name:
        count+=1
        passed.add(name)
    if name in required and event.get('Action') in ('skip','fail'):
        raise SystemExit('FAIL: required GitHub protocol case '+name+' '+event['Action'])
if required-passed or not count:
    raise SystemExit('FAIL: required GitHub protocol cases absent: '+','.join(sorted(required-passed)))
print(f'GitHub Go tests: passed={count} required_protocol_cases={len(required)} skips=0(required)')
PY
python3 -B "$ROOT/config/profiles/github/tests/skills-test.py"
python3 -B "$ROOT/config/profiles/github/tests/owner-registration-test.py"
python3 "$ROOT/config/profiles/github/tests/release-activation-test.py"
python3 -B "$ROOT/config/profiles/github/tests/e2e/runtime-hook-trace-test.py"
[ "$preflight" = 0 ] || exit 0
mapfile -t unformatted < <(gofmt -l "$ROOT/config/profiles/github")
[ "${#unformatted[@]}" -eq 0 ] \
  || { printf 'FAIL: gofmt required: %s\n' "${unformatted[*]}" >&2; exit 1; }
go -C "$ROOT" vet ./config/profiles/github/...
bash "$ROOT/tests/helpers/go-permission-umasks.sh" "$ROOT" \
  './config/profiles/github/broker:TestLoadConfigAndKeyRejectUnsafeFiles|TestProtectedFilesRejectSymlinksAndOversize'
bash "$ROOT/config/profiles/github/tests/cleanup.sh"
bash "$ROOT/config/profiles/github/tests/teardown-identity.sh"
bash "$ROOT/config/profiles/github/tests/composition.sh"
python3 -B "$ROOT/config/profiles/github/tests/git-wiring-test.py"
python3 -B "$ROOT/config/profiles/github/tests/git-remote-test.py"
python3 "$ROOT/config/profiles/github/tests/runtime-test.py"
python3 -B "$ROOT/config/profiles/github/tests/release-observation-test.py"
bash "$ROOT/config/profiles/github/tests/runner-permissions.sh"
