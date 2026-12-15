#!/usr/bin/env bash
# Published supported predecessor -> candidate -> reboot -> rollback on a disposable VM.
set -euo pipefail

# Reuse the existing fixture's durable state, operator and guarded cleanup.
# shellcheck source=dev/e2e/power-reconciler-upgrade.sh
. "$(dirname "${BASH_SOURCE[0]}")/power-reconciler-upgrade.sh"

# The shared fixture reads the TSV anchor baseline.
CANDIDATE_VERSION="0.29.0-p0.smoke.$TOKEN"
if [ -e "$ROOT/.subyard-acceptance/candidate.json" ]; then
  CANDIDATE_VERSION="$(jq -er '.version' "$ROOT/.subyard-acceptance/candidate.json")"
fi
COMPATIBLE_VERSION="$CANDIDATE_VERSION-p0.compatible.$TOKEN"
COMPATIBLE_RELEASE_ROOT="$STATE_ROOT/compatible-release"
RETIRED_VERSION="$CANDIDATE_VERSION-p0.retired.$TOKEN"
RETIRED_RELEASE_ROOT="$STATE_ROOT/retired-release"
RETIRED_REGISTRY="$STATE_ROOT/retired-release-transition.json"
RETIRED_DECLARATION="$STATE_ROOT/retired-release-rollback.json"
INSTALLER="$STATE_ROOT/subyard-install-baseline.sh"
SMOKE_PROJECT=ReleaseSmoke
# An older unreferenced publication with the installer's identity and shape.
PLANTED_RELEASE=0.0.1-000000000000
SMOKE_SOURCE="$OPERATOR_HOME/$SMOKE_PROJECT"

verify_smoke_state() {
  local version="$1"
  [ "$(operator_yard --version)" = "yard $version" ] \
    || die "unexpected active release, expected $version"
  if [ "$version" != "$OLD_VERSION" ]; then assert_registered_ownership; fi
  # Published baselines predate check --host: their bare check is the host preflight.
  if [ "$version" = "$OLD_VERSION" ]; then operator_yard check; else operator_yard check --host; fi
  [ "$(incus list "$INSTANCE" --project "$PROJECT" --format csv -c s)" = RUNNING ] \
    || die 'release smoke yard is not running'
  operator_yard shell "$SMOKE_PROJECT" --yes -- grep -Fxq "$MARKER" retained.txt
  operator_yard shell "$SMOKE_PROJECT" --yes -- grep -Fxq guest-change retained.txt
  operator_env grep -Fxq '# Release smoke retained operator setting' \
    "$OPERATOR_HOME/.config/subyard/config.env"

}

capture_smoke_release_state() {
  local state="$1" runtime="$OPERATOR_HOME/.subyard/runtime"
  {
    sudo -n stat -c '%n:%f:%u:%g:%N' "$runtime/current" "$runtime/previous" &&
      sudo -n find "$V2_STATE_ROOT" -printf '%P:%y:%m:%U:%G:%l\n'
  } | LC_ALL=C sort > "$state.metadata" || return
  sudo -n find "$V2_STATE_ROOT" -type f -exec sha256sum -- {} + \
    | LC_ALL=C sort > "$state.sha256"
}

establish_smoke_ownership() {
  local state="$STATE_ROOT/ownership-enrollment"
  assert_runtime_links "$CANDIDATE_RELEASE_TARGET" "$OLD_RELEASE_TARGET"
  assert_registered_ownership
  # Historical public installers predate the runtime ownership inventory.
  # Stage the same verified release through the current public installer only
  # after the authentic update is ready; this changes no yard ownership.
  capture_smoke_release_state "$state.before"
  operator_env env YARD_RELEASE_BASE_URL="file://$RELEASE_ROOT" \
    "$RELEASE_ROOT/subyard-install.sh" --version "$CANDIDATE_VERSION" --publish-only --yes
  capture_smoke_release_state "$state.after"
  assert_runtime_links "$CANDIDATE_RELEASE_TARGET" "$OLD_RELEASE_TARGET"
  cmp -s "$state.before.metadata" "$state.after.metadata" \
    && cmp -s "$state.before.sha256" "$state.after.sha256" \
    || die 'release smoke ownership enrollment changed protected history or runtime links'
  establish_registered_ownership
}

# The candidate registry with the definition-free project-state prefix retired,
# and a declaration naming the candidate registry as its predecessor. The
# engine's own registry code derives both.
write_retired_release_inputs() {
  local registry="$STATE_ROOT/candidate-release-transition.json" fixture="$STATE_ROOT/registry-fixture" bundle arch
  # Prepared releases contain both architectures; select this worker VM's exact asset.
  case "$(uname -m)" in
    x86_64) arch=amd64 ;;
    aarch64|arm64) arch=arm64 ;;
    *) die 'release smoke candidate bundle architecture is unsupported' ;;
  esac
  bundle="$RELEASE_ROOT/subyard-$CANDIDATE_VERSION-linux-$arch.tar.gz"
  [ -f "$bundle" ] && [ ! -L "$bundle" ] \
    || die "release smoke cannot find a regular candidate bundle for $arch: $bundle"
  tar -xzOf "$bundle" --wildcards '*config/release-transition.json' > "$registry"
  go build -buildvcs=false -o "$fixture" "$ROOT/tests/helpers/registry-fixture"
  "$fixture" retire "$registry" project-state=1 > "$RETIRED_REGISTRY" \
    || die 'release smoke cannot retire the candidate project-state prefix'
  "$fixture" declare "$registry" > "$RETIRED_DECLARATION"
}

# Print the verdict of the active release's engine for a published release.
history_verdict() {
  operator_env "$OPERATOR_HOME/.subyard/runtime/current/bin/yard-engine" _history-compatibility \
    "$OPERATOR_HOME/.subyard/runtime" "$OPERATOR_HOME/.config/subyard" "$(basename "$1")" || true
}

# A release whose registry retires a completed prefix of its declared
# predecessor rolls back to it and forward again without rewriting history.
verify_retired_prefix_rollback() {
  local retired_target verdict
  retention_checked operator_env env YARD_RELEASE_BASE_URL="file://$RETIRED_RELEASE_ROOT" \
    "$OPERATOR_HOME/.local/bin/yard" update --version "$RETIRED_VERSION" --yes
  retired_target="$(operator_env readlink "$OPERATOR_HOME/.subyard/runtime/current")"
  assert_runtime_links "$retired_target" "$CANDIDATE_RELEASE_TARGET"
  verify_smoke_state "$RETIRED_VERSION"
  verdict="$(history_verdict "$CANDIDATE_RELEASE_TARGET")"
  jq -e '.admitted and .kind == "equivalent" and .registry == "differs" and .declaredPredecessor and (.successor | not)' \
    <<<"$verdict" >/dev/null || die "release smoke retired-prefix verdict is not a declared predecessor: $verdict"
  retention_checked operator_yard update --rollback --yes
  assert_runtime_links "$CANDIDATE_RELEASE_TARGET" "$retired_target"
  verify_smoke_state "$CANDIDATE_VERSION"
  verdict="$(history_verdict "$retired_target")"
  jq -e '.admitted and .kind == "equivalent" and .successor and .declaredSuccessor' \
    <<<"$verdict" >/dev/null || die "release smoke candidate does not admit its retired successor: $verdict"
  retention_checked operator_env env YARD_RELEASE_BASE_URL="file://$RETIRED_RELEASE_ROOT" \
    "$OPERATOR_HOME/.local/bin/yard" update --version "$RETIRED_VERSION" --yes
  assert_runtime_links "$retired_target" "$CANDIDATE_RELEASE_TARGET"
  verify_smoke_state "$RETIRED_VERSION"
  retention_checked operator_yard update --rollback --yes
  assert_runtime_links "$CANDIDATE_RELEASE_TARGET" "$retired_target"
  verify_smoke_state "$CANDIDATE_VERSION"
  ok 'retired-prefix release rolled back to its declared predecessor and forward again'
}

verify_predecessor_rollback_refusal() {
  local state="$STATE_ROOT/rollback-refusal" path missing=0
  for path in "$V2_STATE_ROOT/history-checkpoint.json" "$V2_LEDGER" "$V2_JOURNAL"; do
    if ! sudo -n test -f "$path"; then
      printf 'release smoke: required V2 rollback file %s is missing or is not a regular file\n' "${path##*/}" >&2
      missing=1
    fi
  done
  [ "$missing" = 0 ] || die 'release smoke cannot verify predecessor rollback state'
  capture_smoke_release_state "$state.before"
  if operator_yard update --rollback --yes > "$STATE_ROOT/predecessor-rollback.log" 2>&1; then
    die 'release smoke allowed incompatible published predecessor rollback'
  fi
  classify_epoch_rollback_refusal "$STATE_ROOT/predecessor-rollback.log" 'release smoke predecessor rollback'
  capture_smoke_release_state "$state.after"
  assert_runtime_links "$CANDIDATE_RELEASE_TARGET" "$OLD_RELEASE_TARGET"
  cmp -s "$state.before.metadata" "$state.after.metadata" \
    && cmp -s "$state.before.sha256" "$state.after.sha256" \
    || die 'refused predecessor rollback changed protected history or runtime links'
  ok 'incompatible published predecessor rollback refused without mutation'
}

# Run one candidate update or rollback whose ready outcome finished release retention.
retention_checked() {
  local log status=0
  RETENTION_UPDATES=$((RETENTION_UPDATES + 1))
  log="$STATE_ROOT/$MODE-update-$RETENTION_UPDATES.log"
  "$@" > "$log" 2>&1 || status=$?
  cat "$log"
  if [ "$status" != 0 ]; then
    printf 'release smoke update failed (exit %s); see %s\n' "$status" "$log" >&2
    return "$status"
  fi
  ! grep -qF 'release retention is pending' "$log" || die "release smoke update left release retention pending; see $log"
}
RETENTION_UPDATES=0

plant_older_release() {
  local release="$OPERATOR_HOME/.subyard/runtime/releases/$PLANTED_RELEASE"
  operator_env install -d -m 0700 "$release"
  operator_env bash -c 'printf "%s\n" "$2" > "$1"' _ "$release/runtime-files.sha256" "$MARKER"
}

assert_planted_release_retired() {
  ! operator_env test -e "$OPERATOR_HOME/.subyard/runtime/releases/$PLANTED_RELEASE" \
    || die "release smoke kept the unreferenced older release $PLANTED_RELEASE"
}

prepare_smoke() {
  local phase=smoke-ready
  prepare_fixture
  p0_capacity_reset_build_cache
  if [ -e "$ROOT/.subyard-acceptance/candidate.json" ]; then
    # shellcheck source=tests/helpers/release-candidate.sh
    . "$ROOT/tests/helpers/release-candidate.sh"
    release_candidate_prepare "$ROOT" >/dev/null
    mkdir -p "$RELEASE_ROOT"
    cp -a "$ROOT/.subyard-acceptance/release/." "$RELEASE_ROOT/"
  else
    "$ROOT/dev/package-engine.sh" --output-dir "$RELEASE_ROOT" \
      --version "$CANDIDATE_VERSION" >/dev/null
  fi
  chmod -R a+rX "$RELEASE_ROOT"
  # A separate standard package retains the same current activation owners.
  # The authentic predecessor remains the upgrade/checkpoint baseline only.
  "$ROOT/dev/package-engine.sh" --output-dir "$COMPATIBLE_RELEASE_ROOT" \
    --version "$COMPATIBLE_VERSION" >/dev/null
  chmod -R a+rX "$COMPATIBLE_RELEASE_ROOT"
  write_retired_release_inputs
  "$ROOT/dev/package-engine.sh" --output-dir "$RETIRED_RELEASE_ROOT" --version "$RETIRED_VERSION" \
    --release-transition-registry "$RETIRED_REGISTRY" --release-rollback-declaration "$RETIRED_DECLARATION" >/dev/null
  chmod -R a+rX "$RETIRED_RELEASE_ROOT"
  # Earlier phases of this run ran the first yard init of a new host, which
  # enabled isolation. The published baseline predates their ID-keyed network
  # policy, so it starts from a host without the policy or the host egress
  # rules, as a host it was published for. The smoke clears only policy this
  # run created: the host had none when the run's preflight recorded its
  # baseline, and no yard can still depend on it, with no Incus instance in
  # any project and no yard bound or pending.
  local leftover key value baseline tables instances egress=0
  baseline="$(cat "$P0_CAPACITY_STATE_ROOT/network-baseline" 2>/dev/null || true)"
  leftover="$(incus project get default user.subyard.network_policy)" \
    || die 'read the host network policy left by earlier phases'
  tables="$(sudo -n nft list tables inet)" || die 'read the host nft tables'
  ! grep -Fxq 'table inet subyard_egress' <<<"$tables" || egress=1
  if [ -n "$leftover" ] || [ "$egress" = 1 ]; then
    [ "$baseline" = new ] \
      || die "the host had yard network policy before this run (baseline ${baseline:-unrecorded}); the release smoke clears only policy this run created; use a fresh VM"
    instances="$(incus list --all-projects --format csv -c n)" || die 'list Incus instances'
    [ -z "$instances" ] \
      || die 'the release smoke needs a host without Incus instances to clear the network policy earlier phases left; use a fresh VM'
    [ -z "$leftover" ] || jq -e '((.bindings // []) | length == 0) and ((.pendingStart // []) | length == 0) and ((.removing // []) | length == 0)' \
      <<<"$leftover" >/dev/null \
      || die 'the host network policy binds a yard; the release smoke does not clear it; use a fresh VM'
    info "clearing the host network policy earlier phases left: ${leftover:-none}"
    [ -z "$leftover" ] || incus project unset default user.subyard.network_policy
    for key in network_pairs network_services; do
      value="$(incus project get default "user.subyard.$key")" || die "read user.subyard.$key"
      [ -z "$value" ] || incus project unset default "user.subyard.$key"
    done
    if [ "$egress" = 1 ]; then
      info 'removing the host egress rules earlier phases left'
      sudo -n nft delete table inet subyard_egress
    fi
    sudo -n rm -f /run/lock/subyard-network/egress.json
  fi
  info "installing published baseline $OLD_VERSION"
  curl -fsSL --proto '=https' --tlsv1.2 --retry 5 --retry-delay 5 --connect-timeout 15 --max-time 180 \
    "https://github.com/Subyard/Subyard/releases/download/v$OLD_VERSION/subyard-install.sh" \
    -o "$INSTALLER"
  [ "$(sha256sum "$INSTALLER" | awk '{print $1}')" = "$OLD_INSTALLER_SHA256" ] \
    || die 'release smoke baseline installer checksum changed'
  chmod 0755 "$INSTALLER"
  operator_env "$INSTALLER" --version "$OLD_VERSION" --yes
  printf '%s\n' "$MARKER" > "$PROJECT_MUTATION_ARMED"
  if ! published_baseline_init "$STATE_ROOT/baseline-init.log"; then
    incus project show "$PROJECT" >/dev/null 2>&1 \
      && [ -z "$(incus list --project "$PROJECT" --format csv -c n)" ] \
      || die 'baseline init failed'
    incus project set "$PROJECT" features.images=false
    published_baseline_init "$STATE_ROOT/baseline-init-shared-images.log"
  fi
  incus project set "$PROJECT" user.p0-power-systemd="$MARKER"
  operator_yard start --yes
  OLD_RELEASE_TARGET="$(operator_env readlink "$OPERATOR_HOME/.subyard/runtime/current")"
  write_fixture_value "$OLD_RELEASE_TARGET_STATE" "$OLD_RELEASE_TARGET"
  operator_env mkdir -p "$SMOKE_SOURCE"
  operator_env bash -c 'printf "%s\n" "$2" > "$1"' _ "$SMOKE_SOURCE/retained.txt" "$MARKER"
  operator_env bash -c 'printf "\n# Release smoke retained operator setting\n" >> "$1"' _ \
    "$OPERATOR_HOME/.config/subyard/config.env"
  operator_yard sync "$SMOKE_SOURCE" --name "$SMOKE_PROJECT" --yes
  operator_yard list --live | grep -F "$SMOKE_PROJECT" >/dev/null \
    || die 'release smoke project is absent from live inventory'
  operator_yard shell "$SMOKE_PROJECT" --yes -- sh -c 'printf "guest-change\n" >> retained.txt'
  verify_smoke_state "$OLD_VERSION"

  plant_older_release

  info 'upgrading through the published updater'
  # The anchor already owns a compact checkpoint. Its reader/projection is
  # preserved; publication-cut contracts remain in the host-free reader tests.
  retention_checked operator_env env YARD_RELEASE_BASE_URL="file://$RELEASE_ROOT" \
    "$OPERATOR_HOME/.local/bin/yard" update --version "$CANDIDATE_VERSION" --yes
  assert_planted_release_retired
  ok 'the first candidate update retired the unreferenced older release'
  CANDIDATE_RELEASE_TARGET="$(operator_env readlink "$OPERATOR_HOME/.subyard/runtime/current")"
  write_fixture_value "$CANDIDATE_RELEASE_TARGET_STATE" "$CANDIDATE_RELEASE_TARGET"
  assert_runtime_links "$CANDIDATE_RELEASE_TARGET" "$OLD_RELEASE_TARGET"
  if [ "$phase" = smoke-ready ]; then
    establish_smoke_ownership
    operator_yard init --yes
    verify_smoke_state "$CANDIDATE_VERSION"
  fi
  record_reboot_baseline
  write_fixture_value "$PHASE_STATE" "$phase"
  PRESERVE_FIXTURE=1
  ok 'release smoke candidate is ready for one reboot'
}

finish_smoke() {
  local route="$STATE_ROOT/route-after" exported phase compatible_target
  assert_state_root
  CLEANUP_ARMED=1
  phase="$(read_fixture_value "$PHASE_STATE")"
  case "$phase" in
    smoke-ready) ;;
    *) die 'release smoke was not prepared' ;;
  esac
  [ "$(cat /proc/sys/kernel/random/boot_id)" != "$(read_fixture_value "$BOOT_ID_STATE")" ] \
    || die 'release smoke did not cross a reboot'
  ip -4 route show default > "$route"
  cmp -s "$DEFAULT_ROUTE_STATE" "$route" || die 'release smoke changed the host default route'
  load_release_targets
  assert_runtime_links "$CANDIDATE_RELEASE_TARGET" "$OLD_RELEASE_TARGET"

  verify_smoke_state "$CANDIDATE_VERSION"
  operator_yard export "$SMOKE_PROJECT" --yes
  exported="$(operator_env grep -Rl guest-change "$OPERATOR_HOME/.subyard/exports")"
  [ -n "$exported" ] || die 'release smoke export lost the guest change'
  # The published predecessor is still the rollback target here: its refusal comes first.
  verify_predecessor_rollback_refusal
  # Establish current=A/previous=B using only verified public update operations.
  # This leaves the exact candidate active for its compatible rollback cycle.
  retention_checked operator_env env YARD_RELEASE_BASE_URL="file://$COMPATIBLE_RELEASE_ROOT" \
    "$OPERATOR_HOME/.local/bin/yard" update --version "$COMPATIBLE_VERSION" --yes
  compatible_target="$(operator_env readlink "$OPERATOR_HOME/.subyard/runtime/current")"
  assert_runtime_links "$compatible_target" "$CANDIDATE_RELEASE_TARGET"
  verify_smoke_state "$COMPATIBLE_VERSION"
  retention_checked operator_env env YARD_RELEASE_BASE_URL="file://$RELEASE_ROOT" \
    "$OPERATOR_HOME/.local/bin/yard" update --version "$CANDIDATE_VERSION" --yes
  assert_runtime_links "$CANDIDATE_RELEASE_TARGET" "$compatible_target"
  verify_smoke_state "$CANDIDATE_VERSION"
  retention_checked operator_yard update --rollback --yes
  assert_runtime_links "$compatible_target" "$CANDIDATE_RELEASE_TARGET"
  verify_smoke_state "$COMPATIBLE_VERSION"
  retention_checked operator_env env YARD_RELEASE_BASE_URL="file://$RELEASE_ROOT" \
    "$OPERATOR_HOME/.local/bin/yard" update --version "$CANDIDATE_VERSION" --yes
  assert_runtime_links "$CANDIDATE_RELEASE_TARGET" "$compatible_target"
  verify_smoke_state "$CANDIDATE_VERSION"
  verify_retired_prefix_rollback
  verify_release_retention
  operator_yard remove "$SMOKE_PROJECT" --yes
  operator_yard teardown --yes
  ! incus project show "$PROJECT" >/dev/null 2>&1 || die 'release smoke teardown left its project'
  [ "$(operator_yard version)" = "yard $CANDIDATE_VERSION" ] \
    || die 'last-yard teardown removed the installed runtime'
  ok 'release smoke upgrade, reboot, data preservation, rollback refusal, compatible and retired-prefix rollback cycles and teardown passed'
}

# After the update and rollback cycles, no retirement is left unfinished.
verify_release_retention() {
  local releases
  releases="$(operator_env find "$OPERATOR_HOME/.subyard/runtime/releases" -mindepth 1 -maxdepth 1 -printf '%f\n' | LC_ALL=C sort)"
  info "published releases: $(tr '\n' ' ' <<<"$releases")"
  ! grep -q '^\.retired-' <<<"$releases" || die 'release smoke left an unfinished release retirement'
  assert_planted_release_retired
  ok 'release retention finished after every update and rollback'
}

for command in sudo systemctl timeout cmp curl go incus ip jq rg sha256sum; do
  command -v "$command" >/dev/null 2>&1 || die "$command is required"
done
sudo -n true || die 'passwordless sudo is required on the disposable VM'
incus info >/dev/null || die 'initialized Incus is required'

case "$MODE" in
  prepare) prepare_smoke ;;
  finish) finish_smoke ;;
  *) die 'expected prepare or finish mode' ;;
esac
