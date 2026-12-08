#!/usr/bin/env bash
# Shared assertions and state helpers for the power-upgrade and release-smoke fixtures.
# Definitions only: callers own initialization, lease validation and cleanup traps.

published_role() {
  awk -F '\t' -v role="$1" '$4 == role { row=$0; count++ }
    END { if (count != 1) { print "expected exactly one published " role > "/dev/stderr"; exit 1 }; print row }' \
    "$ROOT/dev/e2e/published-upgrade-baselines.tsv"
}
# The oldest accepted direct-update source.
published_anchor() { published_role anchor; }
# The release a below-anchor install steps through on its way to a newer candidate.
published_hop() { published_role hop; }

# Old releases can hit the Incus file server's idle shutdown during a file push.
published_baseline_init() (
  set -o pipefail
  local log="$1"
  local -a statuses
  if operator_yard init --yes 2>&1 | tee "$log"; then
    return 0
  else
    statuses=("${PIPESTATUS[@]}")
  fi
  [ "${statuses[1]}" = 0 ] || return "${statuses[1]}"
  grep -Fq 'error receiving version packet from server: server unexpectedly closed connection' "$log" \
    || return "${statuses[0]}"
  printf '  [warn] retrying published baseline init after the Incus file server disconnected\n' >&2
  operator_yard init --yes
)

operator_env() {
  local uid
  uid="$(operator_uid)"
  sudo -n /usr/sbin/runuser -u "$OPERATOR" -- env \
    -u SUDO_USER -u SUDO_UID -u SUDO_GID -u SUDO_COMMAND \
    HOME="$OPERATOR_HOME" USER="$OPERATOR" LOGNAME="$OPERATOR" SHELL=/bin/bash \
    SUBYARD_CONFIG_HOME="$OPERATOR_HOME/.config/subyard" \
    PATH="$OPERATOR_HOME/.local/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin" \
    GOCACHE="$OPERATOR_HOME/.cache/go-build" GOMODCACHE="$OPERATOR_HOME/go/pkg/mod" \
    XDG_RUNTIME_DIR="/run/user/$uid" \
    DBUS_SESSION_BUS_ADDRESS="unix:path=/run/user/$uid/bus" \
    bash -c 'cd "$HOME" && exec "$@"' _ "$@"
}

materialize_unit() {
  local template="$1" output="$2" runtime_root contracts
  local -a reader=()
  case "$template" in
    "$OPERATOR_HOME/.subyard/runtime/releases/"*/config/systemd/subyard-power-reconcile.service.in)
      reader=(operator_env)
      runtime_root="${template%/config/systemd/subyard-power-reconcile.service.in}" ;;
    "$OLD_UNIT_FIXTURE") runtime_root='' ;;
    "$ROOT/config/systemd/subyard-power-reconcile.service.in")
      runtime_root="$OPERATOR_HOME/.subyard/runtime/${CANDIDATE_RELEASE_TARGET:-}" ;;
    *) die 'unsupported power unit template context' ;;
  esac
  "${reader[@]}" sed "s|@SUBYARD_POWER_RECONCILER@|$RECONCILER|g" "$template" > "$output"
  [ -n "$runtime_root" ] || return 0
  # Current templates bind to the captured immutable candidate, including when
  # the controller-owned source template is used to verify rollback's boot unit.
  case "$runtime_root" in
    "$OPERATOR_HOME/.subyard/runtime/releases/"?*) ;;
    *) die 'candidate power unit runtime is unavailable' ;;
  esac
  operator_env test -f "$runtime_root/bin/yard-engine" \
    && operator_env test ! -L "$runtime_root/bin/yard-engine" \
    && operator_env test -x "$runtime_root/bin/yard-engine" \
    || die 'candidate power unit engine is missing or unsafe'
  contracts="$(operator_env env SUBYARD_REPOSITORY_ROOT="$runtime_root" \
    SUBYARD_CONFIG_HOME="$OPERATOR_HOME/.config/subyard" \
    "$runtime_root/bin/yard-engine" _publication-contracts)" \
    || die 'candidate power unit publication snapshot is unavailable'
  [[ "$contracts" =~ ^[A-Za-z0-9+/]+={0,2}$ ]] || die 'candidate power unit publication snapshot is invalid'
  printf '\n[Service]\nEnvironment=SUBYARD_PUBLICATION_CONTRACTS=%s\n' "$contracts" >> "$output"
}

assert_activation_only_journal() {
  local checkpoint="$1" transaction="$2" authorization="$3"
  local target="${CANDIDATE_RELEASE_TARGET#releases/}"
  operator_env jq -e \
    --arg checkpoint "$checkpoint" \
    --arg transaction "$transaction" \
    --arg authorization "$authorization" \
    --arg target "$target" '
      .schemaVersion == 2 and
      .checkpoint == $checkpoint and
      .transaction == $transaction and
      .authorizationDigest == $authorization and
      .goal == {"target": $target, "direction": "activate-target"} and
      .releases.from == $target and .releases.target == $target and
      (.steps | length) == 0
    ' "$V2_JOURNAL" >/dev/null \
    || die "activation-only journal is not at checkpoint $checkpoint"
}

assert_activation_ledger_unchanged() {
  sudo -n cmp "$ACTIVATION_LEDGER_BASELINE" "$V2_LEDGER" \
    || die 'activation-only repair changed the exact v2 ledger bytes'
}

install_activation_reconcile_fault() {
  local temporary
  temporary="$(mktemp "$STATE_ROOT/.activation-systemctl.XXXXXX")"
  printf '%s\n' \
    '#!/bin/sh' \
    'set -eu' \
    "journal=$V2_JOURNAL" \
    "probe=$ACTIVATION_FAULT_PROBE" \
    "delegate=$ACTIVATION_SYSTEMCTL_DELEGATE" \
    'if [ "${1:-}" = show ] &&' \
    '  [ "${2:-}" = subyard-power-reconcile.service ] &&' \
    '  /usr/bin/jq -e ".schemaVersion == 2 and .checkpoint == \"reconciling\"" "$journal" >/dev/null 2>&1; then' \
    '  failures=0' \
    '  [ ! -r "$probe" ] || failures=$(wc -l < "$probe")' \
    '  if [ "$failures" = 0 ]; then' \
    '    printf "%s\n" "injected activation reconciler post-apply interruption" >&2' \
    '    printf "%s\n" "reconciling post-apply failure" >> "$probe"' \
    '    exit 75' \
    '  fi' \
    'fi' \
    'exec "$delegate" "$@"' \
    > "$temporary"
  sudo -n install -o "$OPERATOR" -g "$OPERATOR" -m 0755 \
    "$temporary" "$ACTIVATION_SYSTEMCTL_WRAPPER"
  find "$temporary" -delete
}

exercise_activation_only_repair() {
  local completed_transaction repair_transaction repair_authorization
  local candidate_unit="$STATE_ROOT/candidate-activation.service"
  local drift_unit="$STATE_ROOT/drifted-activation.service"
  local unconfirmed_output unconfirmed_rc interrupted_output interrupted_rc
  local fault_count resumed_output resumed_rc

  load_release_targets
  completed_transaction="$(operator_env jq -er '.transaction' "$V2_JOURNAL")" \
    || die 'completed candidate transaction is unavailable'
  sudo -n install -m 0600 "$V2_LEDGER" "$ACTIVATION_LEDGER_BASELINE"
  materialize_unit "$OPERATOR_HOME/.subyard/runtime/$CANDIDATE_RELEASE_TARGET/config/systemd/subyard-power-reconcile.service.in" "$candidate_unit"
  # The anchor ships the same unit as the candidate, so derive a minimal drift
  # from the candidate's own unit instead of relying on an older release.
  sed 's/^RestartSec=30s$/RestartSec=31s/' "$candidate_unit" > "$drift_unit"
  sudo -n install -o root -g root -m 0644 "$drift_unit" "$UNIT"
  sudo -n systemctl daemon-reload
  sudo -n cmp "$drift_unit" "$UNIT" >/dev/null \
    || die 'release-owned activation drift was not installed exactly'
  if sudo -n cmp -s "$candidate_unit" "$UNIT"; then
    die 'release-owned activation resource did not enter drift'
  fi

  sudo -n install -m 0600 "$V2_JOURNAL" "$ACTIVATION_JOURNAL_BASELINE"
  unconfirmed_rc=0
  unconfirmed_output="$(
    operator_env env YARD_RELEASE_BASE_URL="file://$RELEASE_ROOT" \
      "$OPERATOR_HOME/.local/bin/yard" update --version "$CANDIDATE_VERSION" \
      </dev/null 2>&1
  )" || unconfirmed_rc=$?
  [ "$unconfirmed_rc" = 1 ] \
    && [ "$(grep -Fc 'confirmation required: interactive terminal required' \
      <<<"$unconfirmed_output")" = 1 ] \
    || die "unconfirmed activation repair did not stop at confirmation: $unconfirmed_output"
  sudo -n cmp "$ACTIVATION_JOURNAL_BASELINE" "$V2_JOURNAL" \
    || die 'unconfirmed activation repair changed the exact journal bytes'
  sudo -n cmp "$drift_unit" "$UNIT" \
    || die 'unconfirmed activation repair changed the release-owned resource'
  assert_activation_ledger_unchanged

  install_activation_reconcile_fault
  interrupted_rc=0
  interrupted_output="$(
    operator_env env YARD_RELEASE_BASE_URL="file://$RELEASE_ROOT" \
      "$OPERATOR_HOME/.local/bin/yard" update --version "$CANDIDATE_VERSION" --yes \
      </dev/null 2>&1
  )" || interrupted_rc=$?
  [ "$interrupted_rc" -ne 0 ] \
    || die 'injected activation reconciliation unexpectedly completed'
  if ! operator_env test -f "$ACTIVATION_FAULT_PROBE"; then
    printf '%s\n' "$interrupted_output" >&2
    die 'activation reconciliation did not reach the injected post-apply checkpoint'
  fi
  fault_count="$(operator_env wc -l "$ACTIVATION_FAULT_PROBE" | awk '{print $1}')"
  [ "$fault_count" = 1 ] \
    || die "activation reconciliation injected failures=$fault_count, want exactly 1"
  ! grep -Fq 'confirmation required: interactive terminal required' <<<"$interrupted_output" \
    || die 'authorized activation reconciliation requested confirmation again'
  operator_env find "$ACTIVATION_SYSTEMCTL_WRAPPER" -delete

  repair_transaction="$(operator_env jq -er '.transaction' "$V2_JOURNAL")" \
    || die 'activation repair transaction is unavailable after interruption'
  repair_authorization="$(operator_env jq -er '.authorizationDigest' "$V2_JOURNAL")" \
    || die 'activation repair authorization is unavailable after interruption'
  [ "$repair_transaction" != "$completed_transaction" ] \
    || die 'activation drift reused the completed migration transaction'
  assert_activation_only_journal reconciling "$repair_transaction" "$repair_authorization"
  assert_activation_ledger_unchanged
  sudo -n cmp "$candidate_unit" "$UNIT" >/dev/null \
    || die 'interrupted reconciler did not restore the exact candidate activation resource'

  if resumed_output="$(
    operator_yard update --version "$CANDIDATE_VERSION" </dev/null 2>&1
  )"; then
    :
  else
    resumed_rc=$?
    printf '%s\n' "$resumed_output" >&2
    die "activation-only same-version update did not resume (exit=$resumed_rc)"
  fi
  ! grep -Eq 'Proceed\?|confirmation required' <<<"$resumed_output" \
    || die 'activation-only resume requested a second confirmation'
  assert_activation_only_journal complete "$repair_transaction" "$repair_authorization"
  assert_activation_ledger_unchanged
  assert_candidate_state
  assert_runtime_links "$CANDIDATE_RELEASE_TARGET" "$OLD_RELEASE_TARGET"
  ok 'same-version activation-only repair resumed without replaying migration history'
}

assert_v2_transition() {
  local direction="$1" target="${2#releases/}" expected_catalog="${3:-}"
  local runtime="$OPERATOR_HOME/.subyard/runtime" artifact_digest registry_digest record
  artifact_digest="$(operator_env sha256sum "$runtime/releases/$target/runtime-files.sha256" | awk '{print $1}')" \
    || die 'target artifact manifest is unavailable'
  registry_digest="$(operator_env sha256sum "$runtime/$CANDIDATE_RELEASE_TARGET/config/release-transition.json" | awk '{print $1}')" \
    || die 'candidate transition owner registry is unavailable'
  operator_env jq -e '
    .schemaVersion == 2 and
    .domains["owner-registration"] == {
      "epoch": 3, "applied": ["canonicalize-test-yard-owner-v2", "register-existing-local-yards-v3"]
    } and
    .domains["power-metadata"] == {"epoch": 3, "applied": ["introduce-owner-publication-state-v1", "complete-registered-guest-disk-tmp-v3"]} and
    .domains["project-state"] == {"epoch": 1, "applied": []} and
    .domains.settings == {
      "epoch": 3, "applied": ["canonicalize-test-vms-settings-v2", "localize-ssh-port-settings-v3"]
    }
  ' "$OPERATOR_HOME/.config/subyard/release-transition/v2/ledger.json" >/dev/null \
    && operator_env jq -e '
      # ledger.json stays the legacy projection for released readers (power-metadata epoch 3);
      # the compacted checkpoint carries the device-guard epoch.
      .legacyProjection.epochs["power-metadata"] == 3 and
      .domains["power-metadata"].epoch == 4
    ' "$OPERATOR_HOME/.config/subyard/release-transition/v2/history-checkpoint.json" >/dev/null \
    || {
      # Capture allowlisted migration facts before marker-owned cleanup removes them.
      for record in ledger.json history-checkpoint.json; do
        printf 'power-reconciler-upgrade: migration record=%s\n' "$record" >&2
        operator_env jq -c '{schemaVersion, registryDigest, legacyProjection, domains}' \
          "$OPERATOR_HOME/.config/subyard/release-transition/v2/$record" >&2 \
          || printf 'power-reconciler-upgrade: migration record unavailable=%s\n' "$record" >&2
      done
      die 'candidate v2 migration ledger is not at its exact per-domain fixed point'
    }
  operator_env jq -e \
    --arg direction "$direction" --arg target "$target" \
    --arg artifact "$artifact_digest" --arg registry "$registry_digest" \
    --arg catalog "$expected_catalog" '
    .schemaVersion == 2 and .checkpoint == "complete" and
    .goal == {"target": $target, "direction": $direction} and
    .releases.target == $target and
    (has("rollbackTarget") | not) and
    .artifactDigest == $artifact and .registryDigest == $registry and
    (.catalogDigest | type == "string" and test("^[a-f0-9]{64}$")) and
    ($direction != "activate-previous" or .catalogDigest == $catalog) and
    (.steps | type == "array") and all(.steps[]; .checkpoint == "verified")
  ' "$OPERATOR_HOME/.config/subyard/release-transition/v2/journal.json" >/dev/null \
    || die 'candidate v2 transition journal is not complete for the exact release goal'
}

write_fixture_value() {
  local path="$1" value="$2" temporary
  case "$path" in
    "$STATE_ROOT"/*) ;;
    *) die "refusing fixture state outside $STATE_ROOT: $path" ;;
  esac
  temporary="$(mktemp "$STATE_ROOT/.state.XXXXXX")"
  printf '%s\n' "$value" > "$temporary"
  chmod 0600 "$temporary"
  mv -f -- "$temporary" "$path"
}

read_fixture_value() {
  local path="$1" value lines
  [ -f "$path" ] && [ ! -L "$path" ] \
    || die "fixture state is missing or unsafe: $path"
  lines="$(wc -l < "$path")"
  [ "$lines" = 1 ] || die "fixture state is not one line: $path"
  IFS= read -r value < "$path"
  [ -n "$value" ] || die "fixture state is empty: $path"
  printf '%s\n' "$value"
}

assert_fixture_phase() {
  local expected="$1" actual
  actual="$(read_fixture_value "$PHASE_STATE")"
  [ "$actual" = "$expected" ] \
    || die "fixture phase is $actual, expected $expected"
}

print_power_reconcile_journal() {
  # Best-effort diagnostics must not hold the failure they explain.
  sudo -n timeout --kill-after=5 30 journalctl --boot --unit subyard-power-reconcile.service \
    --no-pager --output short-monotonic --lines 80 >&2 || true
}

# The unit is Type=exec: its start job completes once the reconciler process runs, so
# `systemctl start` returns, and a boot can finish, before the attempt ends. Wait for
# an attempt of this boot to start and end; a failed attempt parks in auto-restart,
# which the caller's result check reports. The budget covers a boot-time start behind
# network-online.target plus one attempt (RuntimeMaxSec=120); it only guards against
# a stuck unit, and each probe runs within it.
wait_power_reconcile_settled() {
  local deadline=$((SECONDS + 300)) remaining state='' started rc
  while remaining=$((deadline - SECONDS)); (( remaining > 0 )); do
    rc=0
    state="$(sudo -n timeout "$remaining" systemctl show subyard-power-reconcile.service \
      --property=ActiveState --property=SubState --property=ExecMainStartTimestampMonotonic)" \
      || rc=$?
    if [ "$rc" != 0 ]; then
      print_power_reconcile_journal
      die "cannot observe the current power reconciler attempt: systemctl show exited $rc"
    fi
    started="$(sed -n 's/^ExecMainStartTimestampMonotonic=//p' <<<"$state")"
    if grep -Fxq 'SubState=auto-restart' <<<"$state"; then return 0; fi
    if [[ "$started" =~ ^[1-9][0-9]*$ ]] \
      && ! grep -Eqx 'ActiveState=(active|activating|deactivating|reloading)' <<<"$state"; then
      return 0
    fi
    sleep 1
  done
  print_power_reconcile_journal
  die "power reconciler attempt did not end within 300 s: ${state//$'\n'/, }"
}

assert_post_reboot_candidate() {
  local previous_boot current_boot current_route manager_state started instance_state
  previous_boot="$(read_fixture_value "$BOOT_ID_STATE")"
  current_boot="$(cat /proc/sys/kernel/random/boot_id)"
  [ -n "$current_boot" ] && [ "$current_boot" != "$previous_boot" ] \
    || die 'power reconciler fixture did not cross a host reboot'
  [ -f "$DEFAULT_ROUTE_STATE" ] && [ ! -L "$DEFAULT_ROUTE_STATE" ] \
    || die 'pre-reboot default-route state is missing or unsafe'
  current_route="$(mktemp "$STATE_ROOT/.default-route-current.XXXXXX")"
  ip -4 route show default > "$current_route"
  if ! cmp -s "$DEFAULT_ROUTE_STATE" "$current_route"; then
    printf 'power-reconciler-upgrade: default route changed across reboot\n' >&2
    diff -u "$DEFAULT_ROUTE_STATE" "$current_route" >&2 || true
    find "$current_route" -delete
    return 2
  fi
  find "$current_route" -delete

  load_release_targets
  assert_candidate_state
  assert_runtime_links "$CANDIDATE_RELEASE_TARGET" "$OLD_RELEASE_TARGET"
  wait_power_reconcile_settled
  manager_state="$(sudo -n systemctl show subyard-power-reconcile.service \
    --property=LoadState --property=NeedDaemonReload \
    --property=ActiveState --property=SubState --property=Result \
    --property=ExecMainStatus --property=ExecMainStartTimestampMonotonic)" \
    || die 'cannot observe current-boot power reconciler result'
  started="$(sed -n 's/^ExecMainStartTimestampMonotonic=//p' <<<"$manager_state")"
  if ! { grep -Fxq 'LoadState=loaded' <<<"$manager_state" \
    && grep -Fxq 'NeedDaemonReload=no' <<<"$manager_state" \
    && grep -Fxq 'ActiveState=inactive' <<<"$manager_state" \
    && grep -Fxq 'SubState=dead' <<<"$manager_state" \
    && grep -Fxq 'Result=success' <<<"$manager_state" \
    && grep -Fxq 'ExecMainStatus=0' <<<"$manager_state" \
    && [[ "$started" =~ ^[1-9][0-9]*$ ]]; }; then
    print_power_reconcile_journal
    die "candidate did not reconcile successfully in the current boot: ${manager_state//$'\n'/, }"
  fi
  instance_state="$(incus list "$INSTANCE" --project "$PROJECT" --format csv -c s)"
  [ "$instance_state" = RUNNING ] \
    || die "desired-running yard is $instance_state after reboot"
}

project_presence() {
  local projects
  projects="$(incus project list --format csv -c n)" || return 2
  grep -Fxq "$PROJECT" <<<"$projects" && return 0
  return 1
}

capture_legacy_native_policy() {
  local output="$1" revisions
  revisions="$(jq -s '[.[].instance_publication.revision_key // empty]' "$ROOT"/config/profiles/*/profile.json)"
  incus query "/1.0/projects/$PROJECT" > "$output.project"
  incus query "/1.0/profiles/default?project=$PROJECT" > "$output.profile"
  incus query "/1.0/instances/$INSTANCE?project=$PROJECT" > "$output.instance"
  jq -S -n --argjson revisions "$revisions" \
    --slurpfile project "$output.project" --slurpfile profile "$output.profile" \
    --slurpfile instance "$output.instance" '
      def canonical: with_entries(
        if (.key as $key | $revisions | index($key)) != null then
          if (.value | test("^0:[a-f0-9]{64}:")) then .value |= sub("^0:[a-f0-9]{64}:"; "0:RELEASE:")
          else error("invalid disabled publication") end else . end);
      $instance[0].config as $config |
      if ($config["volatile.uuid"] | type != "string" or length == 0) then error("missing native UUID") else
      {project: $project[0].config, profile: {config: $profile[0].config, devices: $profile[0].devices},
       instance: {profiles: $instance[0].profiles, config: ($config | canonical),
         expanded_config: ($instance[0].expanded_config | canonical),
         devices: $instance[0].devices, expanded_devices: $instance[0].expanded_devices}}
      end' > "$output"
  chmod 0600 "$output" "$output.project" "$output.profile" "$output.instance"
}

assert_upgrade_ownership() { assert_registered_ownership; }

assert_legacy_native_policy() {
  capture_legacy_native_policy "$STATE_ROOT/native-policy.current"
  cmp -s "$STATE_ROOT/native-policy.before" "$STATE_ROOT/native-policy.current" \
    || die 'compatible transition changed the exact legacy native policy or identity'
  assert_upgrade_ownership
}

# The device-guard epoch can refuse rollback at the retained registry check,
# the compatibility blocker, or the earlier source provenance check. The
# registry refusal may also report the one installed runtime the retained
# release cannot activate there: github-runtime.
classify_epoch_rollback_refusal() { # <log> <label>
  local registry_reason="the selected release's migration registry differs from the active release's registry"
  local registry_retry='keep the current release active and resolve all reported release compatibility requirements before retrying'
  local binding_reason='the retained release cannot verify installed runtime activation'
  local binding_detail='retained release cannot activate installed profile runtime github-runtime'
  local nl=$'\n' log progress fields registry_refusal
  progress="(Installed version: [^[:space:];]+$nl)?(Inspecting the installed release[.][.][.]$nl)?"
  fields='active=[^[:space:];]+ previous=[^[:space:];]+ target=[^[:space:];]+ transaction=[^[:space:];]+'
  registry_refusal="^${progress}yard: update: release transition operator-action-required: code=rollback-incompatible $fields; $registry_reason(; next: $registry_retry|; $binding_reason; next: $registry_retry; $binding_detail)$"
  if grep -Eq '(^|[[:space:]])code=rollback-incompatible([[:space:];]|$)' "$1" \
    && grep -Eq 'declared rollback boundary for registry through |rollback is blocked by a declared release boundary' "$1"; then
    printf 'evidence: %s refused by the declared registry rollback boundary\n' "$2"
  elif grep -Fq "$registry_reason" "$1"; then
    log="$(<"$1")"
    if [[ ! "$log" =~ $registry_refusal ]]; then
      cat "$1" >&2
      die "$2 did not report a standalone retained-release registry refusal"
    fi
    printf 'evidence: %s refused by the retained-release registry check\n' "$2"
  elif ! grep -Eq '(^|[[:space:]])code=rollback-incompatible([[:space:];]|$)' "$1"; then
    cat "$1" >&2
    die "$2 failed for an unexpected reason"
  elif grep -Fq 'the retained release cannot safely accept the current migration ledger' "$1"; then
    printf 'evidence: %s refused by the rollback-compatibility blocker\n' "$2"
  elif grep -Fq 'source release has invalid or foreign V2 registry provenance' "$1"; then
    printf 'LIMIT: %s refused by the source provenance check before the rollback-compatibility blocker ran\n' "$2"
  else
    cat "$1" >&2
    die "$2 was refused by another rollback-incompatible blocker"
  fi
}

verify_legacy_rollback_refusal() {
  local path index=0
  local -a paths=("$V2_STATE_ROOT/history-checkpoint.json" "$V2_LEDGER" "$V2_JOURNAL"
    "$OPERATOR_HOME/.config/subyard/migrations/state.json")
  capture_legacy_native_policy "$STATE_ROOT/native-policy.before"
  for path in "${paths[@]}"; do
    # V2 predecessors may lack V1 evidence: preserve it when present, never manufacture it.
    if [ "$index" = 3 ] && operator_env test ! -e "$path" && operator_env test ! -L "$path"; then
      printf 'absent\n' > "$STATE_ROOT/refusal-$index.mode"
    else
      operator_env stat -c '%a:%u:%g:%d:%i' "$path" > "$STATE_ROOT/refusal-$index.mode"
      operator_env cat "$path" > "$STATE_ROOT/refusal-$index.bytes"
    fi
    index=$((index + 1))
  done
  if operator_yard update --rollback --yes > "$STATE_ROOT/predecessor-rollback.log" 2>&1; then
    die "incompatible published v$OLD_VERSION rollback unexpectedly succeeded"
  fi
  classify_epoch_rollback_refusal "$STATE_ROOT/predecessor-rollback.log" 'published predecessor rollback'
  assert_runtime_links "$CANDIDATE_RELEASE_TARGET" "$OLD_RELEASE_TARGET"
  index=0
  for path in "${paths[@]}"; do
    if [ "$index" = 3 ]; then
      assert_published_v1_history_unchanged
    else
      [ "$(operator_env stat -c '%a:%u:%g:%d:%i' "$path")" = "$(cat "$STATE_ROOT/refusal-$index.mode")" ] \
        && operator_env cat "$path" | cmp -s "$STATE_ROOT/refusal-$index.bytes" - \
        || die 'refused rollback changed protected history or grant'
    fi
    index=$((index + 1))
  done
  assert_legacy_native_policy
  ok "incompatible published v$OLD_VERSION rollback refused without mutation"
}

# Rollback to the published anchor crosses the candidate's power-metadata epoch and is refused
# without mutation; the rollback cycle then runs against a candidate-built compatible release.
finish_candidate_flow() {
  local rollback_catalog rollback_ledger checked_target runtime="$OPERATOR_HOME/.subyard/runtime"
  load_release_targets
  assert_runtime_links "$CANDIDATE_RELEASE_TARGET" "$OLD_RELEASE_TARGET"
  verify_legacy_rollback_refusal
  info "updating to the candidate-built compatible $COMPATIBLE_VERSION through verified public updates"
  # A same-epoch target: the public inspection names it exactly, with a plan and no blockers.
  operator_env env YARD_RELEASE_BASE_URL="file://$COMPATIBLE_RELEASE_ROOT" \
    "$OPERATOR_HOME/.local/bin/yard" update --version "$COMPATIBLE_VERSION" --check --json \
    > "$STATE_ROOT/compatible-check.json"
  checked_target="$(jq -er --arg version "$COMPATIBLE_VERSION" --arg active "${CANDIDATE_RELEASE_TARGET#releases/}" '
    select(.outcome.active == $active and (.outcome.target | type == "string" and startswith($version + "-")) and
      (.plan | type == "string" and startswith("plan-v1-")) and ((.blockers // []) | length == 0)) | .outcome.target
  ' "$STATE_ROOT/compatible-check.json")" \
    || die 'public update inspection did not name the exact unblocked compatible target'
  operator_env env YARD_RELEASE_BASE_URL="file://$COMPATIBLE_RELEASE_ROOT" \
    "$OPERATOR_HOME/.local/bin/yard" update --version "$COMPATIBLE_VERSION" --yes
  COMPATIBLE_RELEASE_TARGET="$(operator_env readlink "$runtime/current")"
  [ "$COMPATIBLE_RELEASE_TARGET" = "releases/$checked_target" ] \
    || die "the compatible update activated $COMPATIBLE_RELEASE_TARGET, not the inspected releases/$checked_target"
  assert_runtime_links "$COMPATIBLE_RELEASE_TARGET" "$CANDIDATE_RELEASE_TARGET"
  assert_runtime_state "$COMPATIBLE_VERSION" \
    "$runtime/$COMPATIBLE_RELEASE_TARGET/config/systemd/subyard-power-reconcile.service.in" loaded candidate \
    "$COMPATIBLE_RELEASE_TARGET"
  assert_legacy_native_policy
  assert_published_v1_history_unchanged
  operator_env env YARD_RELEASE_BASE_URL="file://$RELEASE_ROOT" \
    "$OPERATOR_HOME/.local/bin/yard" update --version "$CANDIDATE_VERSION" --yes
  assert_runtime_links "$CANDIDATE_RELEASE_TARGET" "$COMPATIBLE_RELEASE_TARGET"
  assert_candidate_state
  assert_legacy_native_policy
  rollback_catalog="$(operator_env jq -er '.catalogDigest | select(type == "string" and test("^[a-f0-9]{64}$"))' "$V2_JOURNAL")"
  rollback_ledger="$(operator_env sha256sum "$V2_LEDGER" | awk '{print $1}')"
  info "rolling back to the compatible $COMPATIBLE_VERSION runtime"
  operator_yard update --rollback --yes
  assert_runtime_links "$COMPATIBLE_RELEASE_TARGET" "$CANDIDATE_RELEASE_TARGET"
  assert_runtime_state "$COMPATIBLE_VERSION" \
    "$runtime/$COMPATIBLE_RELEASE_TARGET/config/systemd/subyard-power-reconcile.service.in" loaded candidate \
    "$COMPATIBLE_RELEASE_TARGET"
  assert_published_v1_history_unchanged
  assert_v2_transition activate-previous "$COMPATIBLE_RELEASE_TARGET" "$rollback_catalog"
  [ "$(operator_env sha256sum "$V2_LEDGER" | awk '{print $1}')" = "$rollback_ledger" ] \
    || die 'rollback changed the exact v2 migration ledger bytes'
  assert_legacy_native_policy
  operator_env env YARD_RELEASE_BASE_URL="file://$RELEASE_ROOT" \
    "$OPERATOR_HOME/.local/bin/yard" update --version "$CANDIDATE_VERSION" --yes
  assert_runtime_links "$CANDIDATE_RELEASE_TARGET" "$COMPATIBLE_RELEASE_TARGET"
  assert_candidate_state
  assert_legacy_native_policy
  operator_yard init --yes
  assert_legacy_native_policy
  assert_published_v1_history_unchanged
  ok 'refused anchor rollback, compatible rollback and candidate roll-forward retained upgrade ownership'
}

