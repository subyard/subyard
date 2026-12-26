#!/usr/bin/env bash
# One host-free entrypoint used locally and in CI.
set -euo pipefail
umask 0022

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
[ "${SUBYARD_TEST_PROCESS_OWNER:-}" = "$PPID" ] \
  || exec python3 "$ROOT/dev/test-processes.py" bash "$0" "$@"
# Disposable fixtures must not become workspace repositories in Orca.
if ! python3 "$ROOT/dev/test-run-temp.py" check; then
  exec python3 "$ROOT/dev/test-run-temp.py" enter bash "$0" "$@"
fi
# Python helpers imported by tests must not leave bytecode in the checkout.
export PYTHONDONTWRITEBYTECODE=1

trap 'rc=$?; exec {SUBYARD_RUN_TEMP_FD}<&-; python3 "$ROOT/dev/test-run-temp.py" clean || { [ "$rc" -ne 0 ] || rc=1; }; exit "$rc"' EXIT

selection=all
case "${1:-}" in
  --go) selection=go; shift ;;
  --shell) selection=shell; shift ;;
esac
usage() { printf 'Usage: %s [--go|--shell] [--part I/N] [--shuffle SEED] [TEST.sh ...]\n' "$0" >&2; exit 2; }
part=1 parts=1
if [ "${1:-}" = --part ]; then
  # One of N disjoint parts of the shell checks; all N together run each check once.
  [[ "${2:-}" =~ ^([1-9][0-9]?)/([1-9][0-9]?)$ && "$selection" = shell ]] || usage
  part="${BASH_REMATCH[1]}" parts="${BASH_REMATCH[2]}"
  [ "$part" -le "$parts" ] || usage
  shift 2
fi
seed=''
if [ "${1:-}" = --shuffle ]; then
  [[ "${2:-}" =~ ^[0-9]+$ && "$selection" != go ]] || usage
  seed="$2"; shift 2
fi
[ "$#" -eq 0 ] || [[ "$selection" = shell && "$parts" -eq 1 ]] || usage
declare -A requested=()
for test_name in "$@"; do
  [[ "$test_name" =~ ^[a-zA-Z0-9_-]+\.sh$ ]] && grep -Fxq -- "$test_name" "$ROOT"/tests/suites/{preflight,unit,contract,integration}.list \
    || { printf 'Unknown shell test: %s\n' "$test_name" >&2; exit 2; }
  requested["$test_name"]=1
done

mkdir -p "$ROOT/.build/test-runs"
RUN_DIR="$(mktemp -d "$ROOT/.build/test-runs/run.XXXXXX")"
exec {run_log_fd}<"$RUN_DIR"
flock -x "$run_log_fd"
python3 "$ROOT/dev/test-run-temp.py" retain "$ROOT/.build/test-runs"
# Tests keep disposable state outside the checkout; see tests/helpers/checkout-guard.sh.
CHECKOUT_TRACKED=0
if prefix="$(git -C "$ROOT" rev-parse --show-prefix 2>/dev/null)" && [ -z "$prefix" ]; then
  CHECKOUT_TRACKED=1
  bash "$ROOT/tests/helpers/checkout-guard.sh" start "$ROOT" "$RUN_DIR"
fi
SUMMARY="$RUN_DIR/summary.tsv"
printf 'kind\tsuite\tcheck\tstatus\texit_code\tduration_seconds\tlog\n' > "$SUMMARY"
printf 'RESULTS %s\n' "$SUMMARY"
[ -z "$seed" ] || printf 'SHUFFLE seed=%s\n' "$seed"
RUN_STARTED=$SECONDS
CHECK_NAME=''
CHECK_COUNT=0
CURRENT_SUITE=preflight

record_check() {
  local rc="$1" status=passed duration=$((SECONDS - CHECK_STARTED))
  [ "$rc" -eq 0 ] || status=failed
  printf 'check\t%s\t%s\t%s\t%s\t%s\t%s\n' \
    "$CURRENT_SUITE" "$CHECK_NAME" "$status" "$rc" "$duration" "$CHECK_LOG" >> "$SUMMARY"
  printf '%s %s duration_seconds=%s exit_code=%s\n' \
    "$status" "$CHECK_NAME" "$duration" "$rc"
  if [ "$rc" -ne 0 ]; then
    if [ "$CURRENT_SUITE" = go ]; then
      printf 'LOG %s/%s (full failing Go output)\n' "$RUN_DIR" "$CHECK_LOG" >&2
      cat "$RUN_DIR/$CHECK_LOG" >&2
    else
      printf 'LOG %s/%s (last 40 lines)\n' "$RUN_DIR" "$CHECK_LOG" >&2
      tail -n 40 "$RUN_DIR/$CHECK_LOG" >&2
    fi
  else
    # The log of a passed check stays hidden; what it did not run must not.
    grep '^SKIP: ' "$RUN_DIR/$CHECK_LOG" || true
  fi
  CHECK_NAME=''
}

finish() {
  local rc="$1" status=passed
  trap - EXIT
  set +e
  local failed_check="$CHECK_NAME"
  [ -z "$CHECK_NAME" ] || record_check "$rc"
  [ "$rc" -eq 0 ] || status=failed
  # A failed run still reports its leaks, which the next run's snapshot would accept.
  if [ "$rc" -ne 0 ] && [ "$CHECKOUT_TRACKED" = 1 ] && [ "$failed_check" != checkout-unchanged ]; then
    bash "$ROOT/tests/helpers/checkout-guard.sh" check "$ROOT" "$RUN_DIR"
  fi
  printf 'run\t%s\tall\t%s\t%s\t%s\t-\n' \
    "$selection" "$status" "$rc" "$((SECONDS - RUN_STARTED))" >> "$SUMMARY"
  printf 'SUMMARY status=%s checks=%s duration_seconds=%s exit_code=%s results=%s\n' \
    "$status" "$CHECK_COUNT" "$((SECONDS - RUN_STARTED))" "$rc" "$SUMMARY"
  exec {SUBYARD_RUN_TEMP_FD}<&-
  python3 "$ROOT/dev/test-run-temp.py" clean || { [ "$rc" -ne 0 ] || rc=1; }
  exit "$rc"
}
trap 'finish "$?"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

run_check() {
  CHECK_NAME="$1"; shift
  CHECK_COUNT=$((CHECK_COUNT + 1))
  CHECK_STARTED=$SECONDS
  local log_subdir
  printf -v log_subdir '%03d' "$CHECK_COUNT"
  CHECK_LOG="$log_subdir/output.log"
  mkdir "$RUN_DIR/$log_subdir"
  printf 'RUN %s\n' "$CHECK_NAME"
  # Do not put this command in an if/||: that disables errexit inside functions.
  (
    trap - EXIT
    scratch="$(mktemp -d "$SUBYARD_RUN_TEMP/c.XXXX")"
    export SUBYARD_RUN_TEMP="$scratch" TMPDIR="$scratch" GOTMPDIR="$scratch"
    export SUBYARD_OWNER_LOCK_ROOT="$scratch" SUBYARD_TEST_LOG_DIR="$RUN_DIR/$log_subdir"
    "$@"
  ) < /dev/null > "$RUN_DIR/$CHECK_LOG" 2>&1
  record_check 0
}

check_syntax() {
  mapfile -t syntax_files < <(
    printf '%s\n' "$ROOT/bin/yard"
    find "$ROOT/scripts" "$ROOT/dev" "$ROOT/config/profiles" "$ROOT/config/agents" "$ROOT/tests" \
      -type f -name '*.sh' -print | sort
  )
  for file in "${syntax_files[@]}"; do bash -n "$file"; done
}

check_format() {
  mapfile -t unformatted < <(gofmt -l "$ROOT/cmd" "$ROOT/internal" "$ROOT/keyanswer")
  [ "${#unformatted[@]}" -eq 0 ] \
    || { printf 'FAIL: gofmt required: %s\n' "${unformatted[*]}" >&2; exit 1; }
}

check_build_layout() {
  [ -x "$ROOT/.build/yard" ] \
    || { printf 'FAIL: development engine was not built\n' >&2; exit 1; }
  [ -L "$ROOT/.build/runtime/current" ] \
    && [ -f "$ROOT/.build/runtime/current/runtime-files.sha256" ] \
    && cmp -s "$ROOT/.build/yard" "$ROOT/.build/runtime/current/bin/yard-engine" \
    || { printf 'FAIL: normal Go tooling was not staged with the development engine\n' >&2; exit 1; }
  [ ! -e "$ROOT/bin/yard-engine" ] \
    || { printf 'FAIL: tracked/source-tree bootstrap engine must not return\n' >&2; exit 1; }
}

check_manifests() {
  mapfile -t actual_tests < <(find "$ROOT/tests" -maxdepth 1 -type f -name '*.sh' ! -name run.sh -printf '%f\n' | sort)
  mapfile -t declared_tests < <(sed '/^[[:space:]]*#/d; /^[[:space:]]*$/d' \
    "$ROOT"/tests/suites/{preflight,unit,contract,integration}.list | sort)
  [ "${#actual_tests[@]}" -eq "${#declared_tests[@]}" ] \
    || { printf 'FAIL: test suite manifests omit or duplicate a top-level test\n' >&2; exit 1; }
  for i in "${!actual_tests[@]}"; do
    [ "${actual_tests[$i]}" = "${declared_tests[$i]}" ] \
      || { printf 'FAIL: test suite manifests drifted near %s / %s\n' \
        "${actual_tests[$i]}" "${declared_tests[$i]}" >&2; exit 1; }
  done
}

check_go_race() {
  printf 'Go race tests: full suite umask=0022\n'
  (umask 0022; go -C "$ROOT" test -race -count=1 -timeout=30m ./cmd/... ./internal/... github.com/Subyard/Subyard/keyanswer/...)
  # Actual publication/private-mode contracts, including public 0644/0755 outputs.
  # Fixtures that chmod their inputs retain coverage in the full suite above.
  bash "$ROOT/tests/helpers/go-permission-umasks.sh" "$ROOT" \
    './internal/testkit:TestWriteFileSetsExactModeOnCreateAndReplace|TestTempDirIsPrivate' \
    './internal/state:TestProjectStoreConformance' \
    './internal/config:TestWritePersistentAssignmentPreservesUnrelatedRecords|TestCreatePersistentFileRefusesExistingTarget|TestCreatePersistentFileCreatesMissingConfigurationRoot|TestYardRegistrationRepairMovesFlatRegistrationToRecovery|TestYardResetMarkerModeDoesNotDependOnUmask|TestLocalSettingsCASCreatesExactPrivateModesAndResumesUnpublishedCreation|TestLocalSettingsCASPreservesModeAndRefusesConcurrentFileOrSymlink' \
    './internal/configsync:TestConfigurationSourceRecordIsProtectedAndIdempotent|TestVersionedConfigSyncAppliesOnlyTypedSelectedHostSettings|TestVersionedConfigSyncDefaultYardAssets' \
    './internal/releasetransition:TestPOSIXV2StoreCASPersistsProtectedLedgerAndRejectsStaleSnapshot|TestPOSIXV2StoreCheckpointEvidenceIsWriteOnceAndIdempotentForExactBytes|TestPOSIXV2StoreRecoversDeterministicPendingCreate|TestPOSIXV2StorePinsParentDirectoryAcrossSymlinkSwap|TestPOSIXV2StoreUsesSharedMigrationUpdateLock' \
    './internal/adapters/credentialruntime:TestProtectedJSONAtomicWriteAndCounter|TestSetupCredentialImportMaterializeAndResume' \
    './internal/adapters/codexdesktop:TestProtectedCreationModes' \
    './internal/adapters/projectruntime:TestPatchStorePublishesProtectedArtifact' \
    './internal/adapters/reconcileruntime:TestPreparedProjectMetadataRepair' \
    './internal/adapters/remotecontrol:TestTransactionalRestoresExistingFilesAndRemovesNewFiles' \
    './internal/adapters/networkruntime:TestEnsureHostLockCreatesAndPreservesValidatedInode' \
    './internal/adapters/testvmsruntime:TestBackendApplyInstallsCurrentEngineAndPublishesRoute|TestBrokerInputPublicationAndDirectory' \
    './internal/adapters/configmaterial:TestTOMLMaterializationPreservesRuntimeFields' \
    './internal/ownerinventory:TestCacheUsesPrivateAtomicFile' \
    './internal/yardstate:TestStoreRoundTripCountersAndPrune' \
    './internal/ownerservice:TestRegistryInterruptedPublicationAndGenerationCAS' \
    './internal/sshtrust:TestFirstTrustConsentAndVerification' \
    './internal/audit:TestUpdateHistoryPersistsStructuredAttemptWithPrivateModes'
}

check_checkout_unchanged() {
  [ "$CHECKOUT_TRACKED" = 1 ] || { printf 'checkout is not a Git work tree root; skipped\n'; return 0; }
  bash "$ROOT/tests/helpers/checkout-guard.sh" check "$ROOT" "$RUN_DIR"
}

selected_test() {
  [ "${#requested[@]}" -eq 0 ] || [ -n "${requested[$1]:-}" ]
}

if [ "$selection" != go ] && [ "$part" -eq 1 ]; then
  run_check syntax check_syntax
  while IFS= read -r test_name; do
    case "$test_name" in '' | '# '*) continue ;; esac
    selected_test "$test_name" || continue
    run_check "tests/$test_name" python3 "$ROOT/dev/test-processes.py" bash "$ROOT/tests/$test_name"
  done < "$ROOT/tests/suites/preflight.list"
fi
run_check go-toolchain command -v go
if [ "$selection" != shell ]; then
  CURRENT_SUITE=go
  printf 'SUITE go\n'
  run_check gofmt check_format
  run_check go-vet go -C "$ROOT" vet ./cmd/... ./internal/... github.com/Subyard/Subyard/keyanswer/...
fi
run_check build make -C "$ROOT" build VERSION="${SUBYARD_TEST_BUILD_VERSION:-0.42.0-test}"
export SUBYARD_TEST_BUILD_ENGINE="$ROOT/.build/yard"
if [ "$selection" != shell ]; then
  run_check build-layout check_build_layout
fi
if [ "$selection" != shell ]; then
  run_check go-race check_go_race
  run_check go-long-tmpdir bash "$ROOT/tests/helpers/long-tmpdir.sh" \
    './internal/cli:TestInitPathFactsKeepShortTextAndBindLongPaths|TestInitPersistsCommandPowerPathsForReadiness|TestDeadSettingsTransitionResumesAfterAtomicRemoval' \
    './internal/application/setup:TestInitProfileFactKeepsSettingLabelsWhenValuesAreLong' \
    './internal/adapters/reconcileruntime:TestObserveProfileRuntimeBatchBoundsOrdersAndDrainsNativeProcesses' \
    './internal/config:TestIgnoredProfileOnlyAssignmentsStillRequireLiterals|TestLongMetadataPathKeepsBothEndsAndValidUTF8' \
    './dev/telemetry-compare/minimal:TestMinimalCollectorCommitsOfficialOTLP' \
    './internal/uninstall:TestProducerArtifactEnvelopeFitsGuardTransport' \
    './internal/testkit:TestUseHostTempDirPreservesRunRootAndRefusesWorkspacePlacement'
  run_check go-fuzz go -C "$ROOT" test ./internal/command -run '^$' -fuzz '^FuzzParseDoesNotPanic$' -fuzztime=1000x
  run_check observation-fuzz go -C "$ROOT" test ./internal/observation -run '^$' -fuzz '^FuzzValidateJSON$' -fuzztime=1000x
fi
[ "$selection" != go ] || { run_check checkout-unchanged check_checkout_unchanged; exit 0; }
[ "$part" -ne 1 ] || run_check manifests check_manifests

shell_plan() {
  local suite test_name
  for suite in unit contract integration; do
    while IFS= read -r test_name; do
      case "$test_name" in '' | '# '*) continue ;; esac
      selected_test "$test_name" || continue
      printf '%s\t%s\n' "$suite" "$test_name"
    done < "$ROOT/tests/suites/$suite.list"
  done
}

# Every line goes to exactly one part, the longest first to the least loaded one.
part_plan() {
  python3 -c 'import sys
part, parts = int(sys.argv[1]), int(sys.argv[2])
seconds = {}
with open(sys.argv[3], encoding="utf-8") as source:
    for line in source:
        if line.strip() and not line.startswith("#"):
            value, name = line.split()
            seconds[name] = int(value)
checks = sys.stdin.read().splitlines()
weight = {check: seconds.get(check.split("\t")[1], 5) for check in checks}
loads = [seconds.get("part-1", 0)] + [0] * (parts - 1)
owner = {}
for check in sorted(checks, key=lambda check: (-weight[check], check)):
    owner[check] = loads.index(min(loads))
    loads[owner[check]] += weight[check]
print("\n".join(check for check in checks if owner[check] == part - 1))' \
    "$part" "$parts" "$ROOT/tests/suites/shell-seconds.txt"
}

plan="$(shell_plan)"
[ "$parts" -eq 1 ] || plan="$(part_plan <<< "$plan")"
if [ -n "$seed" ] && [ -n "$plan" ]; then
  plan="$(python3 -c 'import random, sys
checks = sys.stdin.read().splitlines()
random.Random(int(sys.argv[1])).shuffle(checks)
print("\n".join(checks))' "$seed" <<< "$plan")"
fi
while IFS=$'\t' read -r suite test_name; do
  [ -n "$test_name" ] || continue
  if [ "$suite" != "$CURRENT_SUITE" ]; then
    CURRENT_SUITE="$suite"
    printf 'SUITE %s\n' "$suite"
  fi
  run_check "tests/$test_name" python3 "$ROOT/dev/test-processes.py" bash "$ROOT/tests/$test_name"
done <<< "$plan"
run_check checkout-unchanged check_checkout_unchanged
