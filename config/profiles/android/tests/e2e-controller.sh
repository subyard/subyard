#!/usr/bin/env bash
# Check controller dispatch without acquiring a VM lease.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../.." && pwd)"
# shellcheck source=tests/helpers/profile-controller.sh
. "$ROOT/tests/helpers/profile-controller.sh"
setup_profile_controller "$ROOT" config/profiles/android/tests/e2e/acceptance.sh
assert_controller_missing_slot
for lane in full diagnostics projects recovery viewer viewer-native-debug sdk-images memory-budget memory-lease gradle share share-vm; do
  arguments=(--slot 7)
  [[ "$lane" = full ]] || arguments+=(--lane "$lane")
  bash "$tmp/$controller" "${arguments[@]}" > "$tmp/calls"
  grep -Fxq -- "--slot 7 --type android-test --vm-count 1 --purpose android-pool-runtime --vm 1 -- bash config/profiles/android/tests/e2e/android-pool-runtime.sh --lane $lane" "$tmp/calls"
  assert_controller_failure "${arguments[@]}"
done
bash "$tmp/$controller" --slot 7 --lane skills > "$tmp/calls"
grep -Fxq -- '--slot 7 --type subyard-pair --vm-count 1 --purpose android-pool-runtime --vm 1 -- bash config/profiles/android/tests/e2e/android-pool-runtime.sh --lane skills' "$tmp/calls"
assert_controller_failure --slot 7 --lane skills
SUBYARD_E2E_ROLLOUT_YARD=fixture-route bash "$tmp/$controller" --slot 7 --lane projects > "$tmp/calls"
grep -Fxq -- '--yard fixture-route --slot 7 --type android-test --vm-count 1 --purpose android-pool-runtime --vm 1 -- bash config/profiles/android/tests/e2e/android-pool-runtime.sh --lane projects' "$tmp/calls"
SUBYARD_E2E_ROLLOUT_YARD=fixture-route assert_controller_failure --slot 7 --lane projects
for arguments in '--slot' '--slot 0' '--slot 7 --lane' '--slot 7 --lane unknown' '--slot 7 --unknown' '--slot 7 --lane projects extra'; do
  read -r -a argv <<< "$arguments"
  assert_controller_rejects 2 "${argv[@]}"
done
# The viewer lane, with the remote --control relay, runs in default Periodic E2E on the runner
# image; recovery runs only when a dispatch names it.
python3 -B - "$ROOT" <<'PY'
import json, pathlib, subprocess, sys
root = pathlib.Path(sys.argv[1])
planner = [sys.executable, '-B', 'dev/ci/plan-periodic-checks.py']
def planned(image, *arguments):
    plan = json.loads(subprocess.check_output([*planner, '--image', image, *arguments], cwd=root))
    return {entry['id']: entry for matrix in plan.values() for entry in matrix['include']}
default, catalog = planned('ubuntu-24.04', '--checks='), planned('ubuntu-24.04')
assert 'profile:android/viewer' in default and 'profile:android/recovery' not in default
assert not catalog['profile:android/viewer'].get('manual') and catalog['profile:android/recovery']['manual']
for lane in ('viewer', 'recovery'):
    assert catalog['profile:android/' + lane]['command'][-4:] == ['--lane', lane, '--slot', '1']
for image in ('debian-13', 'ubuntu-26.04'):
    assert not {'profile:android/viewer', 'profile:android/recovery'} & set(planned(image))
# share-vm runs its emulator in a VM yard on the runner, so only it takes the Intel-gated nested job.
selected = json.loads(subprocess.check_output(
    [*planner, '--image', 'ubuntu-24.04', '--checks', 'profile:android/share-vm profile:android/share'], cwd=root))
assert [entry['id'] for entry in selected['nested']['include']] == ['profile:android/share-vm']
assert [entry['id'] for entry in selected['checks']['include']] == ['profile:android/share']
assert 'profile:android/share-vm' in catalog and catalog['profile:android/share-vm']['manual']
PY
python3 -B "$ROOT/config/profiles/android/tests/helpers/android-e2e-evidence-test.py"
python3 -B "$ROOT/config/profiles/android/tests/helpers/scrcpy-view-window-test.py"
printf 'ok: Android lane dispatch, arity, failure and cleanup contracts\n'
