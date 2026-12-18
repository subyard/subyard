#!/usr/bin/env bash
# Test VM recipe, publication and cleanup contracts.
set -euo pipefail
umask 0022
PROFILE="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
ROOT="$(cd "$PROFILE/../../.." && pwd)"
export PYTHONDONTWRITEBYTECODE=1 TMPDIR="${SUBYARD_RUN_TEMP:-/tmp}"
# Host-free contracts run the real client against fakes; the check's lease tier must not
# select the hosted runner adapter for them.
unset SUBYARD_E2E_TIER
preflight=0
case "$#:${1:-}" in 0:) ;; 1:--preflight) preflight=1 ;; *) printf 'Usage: tests/run.sh [--preflight]\n' >&2; exit 2 ;; esac
scratch="$(mktemp -d "$TMPDIR/subyard-test-vms-checks.XXXXXX")"
trap 'find "$scratch" -depth -delete' EXIT
log="$scratch/go-test.json"
selection=()
[ "$preflight" = 0 ] || selection=(-run '^(TestBaseRecipeInstallerContract|TestServicePoolFenceIsAtomicWithAdmissionAndDoesNotRevokeBeforeStop|TestServiceProfileAndNativePoolBindingAgree|TestServiceContextRereadsShippedPresetAndPreservesCustomPort|TestServiceRemovedRuntimeIsAbsentForReleaseAdmission)$')
if go -C "$ROOT" test -json -count=1 ./config/profiles/test-vms "${selection[@]}" >"$log"; then :; else
  rc=$?; cat "$log"; exit "$rc"
fi
python3 - "$log" <<'PYCOUNT'
import json,sys
required={'TestBaseRecipeInstallerContract','TestBaseRecipeInstallerContract/subyard-pair','TestBaseRecipeInstallerContract/android-test','TestServicePoolFenceIsAtomicWithAdmissionAndDoesNotRevokeBeforeStop','TestServiceProfileAndNativePoolBindingAgree','TestServiceContextRereadsShippedPresetAndPreservesCustomPort','TestServiceRemovedRuntimeIsAbsentForReleaseAdmission'}
passed=set(); skipped=[]
for line in open(sys.argv[1]):
    event=json.loads(line)
    if event.get('Test') and event.get('Action')=='pass': passed.add(event['Test'])
    if event.get('Test') and event.get('Action')=='skip': skipped.append(event['Test'])
if not passed or required-passed or skipped:
    raise SystemExit('FAIL: missing or skipped test-vms recipe cases: '+','.join(sorted(required-passed)+skipped))
print(f'test-vms Go tests: passed={len(passed)} required_recipe_cases={len(required)} skips=0')
PYCOUNT
python3 -B "$PROFILE/tests/test_service_route.py"
# Cleanup contracts run the source launcher: reuse the runner's prepared engine, else build one.
engine="${YARD_ENGINE_PATH:-}"
if [ -z "$engine" ] && [ "${SUBYARD_TEST_BUILD_ENGINE:-}" = "$ROOT/.build/yard" ]; then
  engine="$SUBYARD_TEST_BUILD_ENGINE"
fi
if [ -z "$engine" ]; then
  engine="$scratch/yard-engine"
  bash "$ROOT/dev/build-engine.sh" --output "$engine"
fi
YARD_ENGINE_PATH="$engine" python3 -B "$PROFILE/tests/test_full_cleanup.py"
python3 -B "$ROOT/dev/e2e/staging-reliability-test.py"
python3 -B "$ROOT/dev/e2e/pregrant-creation-observer-test.py"
