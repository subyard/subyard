#!/usr/bin/env bash
# Last-yard teardown never recursively removes a shared Subyard data root.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=tests/helpers/test-lib.sh
. "$ROOT/tests/helpers/test-lib.sh"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/subyard-teardown-runtime-preservation.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT

SUBYARD_OPERATOR_HOME="$TMP/operator"
# shellcheck source=scripts/lib/engine-context.sh
. "$ROOT/scripts/lib/engine-context.sh"
# shellcheck source=scripts/lib/host.sh
. "$ROOT/scripts/lib/host.sh"

incus() {
  [ "$*" = "project get fixture features.images" ] || return 1
  printf '%s\n' "$INCUS_FEATURES_IMAGES"
}
INCUS_FEATURES_IMAGES=false
! incus_project_has_isolated_images fixture \
  || fail 'shared default-project images were treated as yard-owned'
INCUS_FEATURES_IMAGES=true
incus_project_has_isolated_images fixture \
  || fail 'isolated project images were not treated as yard-owned'

(
  # Run the real teardown leaf up to the yard's SSH access. A run that stops after it
  # deleted the bridge leaves the firewall rules to the next one, which no longer plans
  # the bridge. Stub profile services and refuse all unrelated native operations.
  # shellcheck source=tests/helpers/test-context.sh
  . "$ROOT/tests/helpers/test-context.sh"
  setup_test_context "$TMP/pool-context"
  mkdir "$TMP/pool-scripts"
  cp "$ROOT/scripts/teardown-physical.sh" "$TMP/pool-scripts/"
  ln -s "$ROOT/scripts/lib" "$ROOT/scripts/lib-power.sh" "$TMP/pool-scripts/"
  printf '#!/bin/sh\nexit 0\n' > "$TMP/pool-scripts/profile-services.sh"
  cat > "$TMP/pool-engine" <<'MOCK'
#!/bin/sh
case "$*" in
  "_teardown-guard validate"|"_teardown-guard guard-all "*|"_teardown-guard guard-artifacts") exit 0 ;;
  "_teardown-guard remove-shared --selected") exit "${MOCK_REMOVE_SHARED:-0}" ;;
  *) exit 74 ;;
esac
MOCK
  chmod 0700 "$TMP/pool-scripts/profile-services.sh" "$TMP/pool-engine"
  export SUBYARD_DISPATCHER_PATH="$TMP/pool-engine" POOL_TRACE="$TMP/pool-trace"
  export SUBYARD_TEARDOWN_KEEP_DATA=0 SUBYARD_TEARDOWN_KEEP_SHARED=0 SUBYARD_TEARDOWN_FULL=1
  id() { if [ "$*" = -u ]; then printf '0\n'; else command id "$@"; fi; }
  incus() {
    case "$1:${2:-}" in
      info:) return 0 ;;
      list:* | network:list) printf '[]\n' ;;
      query:/1.0/projects) printf '["/1.0/projects/default"]\n' ;;
      query:/1.0/storage-pools) [ -n "${MOCK_POOLS:-}" ] && printf '%s\n' "$MOCK_POOLS" ;;
      query:/1.0/networks) printf '%s\n' "${MOCK_NETWORKS:-[]}" ;;
      *) return 1 ;;
    esac
  }
  timeout() { shift; "$@"; }
  ufw() { printf '%s\n' "$*" >> "$POOL_TRACE.ufw"; }
  export SUBYARD_UFW_RULES_FILE="$TMP/no-rules"
  export -f id incus timeout ufw
  physical_teardown() {
    rc=0; rm -f "$POOL_TRACE.ufw"
    bash "$TMP/pool-scripts/teardown-physical.sh" >/dev/null 2>"$POOL_TRACE" || rc=$?
  }
  for setting in '' explicit-pool; do
    export STORAGE_POOL="$setting" SRV_POOL=yard-pool
    MOCK_REMOVE_SHARED=70 physical_teardown
    [ "$rc" = 70 ] && [ ! -e "$POOL_TRACE.ufw" ] || fail "a failed removal of shared resources did not stop teardown: $rc"
    physical_teardown
    [ "$rc" = 1 ] && grep -Fq "whether storage pool '${setting:-yard-pool}' exists" "$POOL_TRACE" \
      || fail "teardown did not report an unreadable configured storage pool: $rc"
    MOCK_POOLS='[]' physical_teardown
    [ "$rc" = 75 ] && grep -q '^--force delete allow in' "$POOL_TRACE.ufw" \
      || fail "a repeated teardown left the firewall rules of the deleted bridge: $rc"
    SUBYARD_TEARDOWN_KEEP_SHARED=1 physical_teardown
    [ "$rc" = 75 ] && grep -q '^--force delete allow in' "$POOL_TRACE.ufw" \
      || fail "a full uninstall left the firewall rules of a bridge deleted before: $rc"
    MOCK_POOLS='[]' MOCK_NETWORKS='["/1.0/networks/incusbr0"]' physical_teardown
    [ "$rc" = 75 ] && [ ! -e "$POOL_TRACE.ufw" ] || fail "an existing bridge lost its firewall rules: $rc"
  done
)

(
  # A project that Incus keeps stops the real leaf with Incus's reason, before
  # it touches shared resources, and with the project's default profile intact.
  # shellcheck source=tests/helpers/test-context.sh
  . "$ROOT/tests/helpers/test-context.sh"
  setup_test_context "$TMP/project-context"
  cat > "$TMP/project-engine" <<'MOCK'
#!/bin/sh
case "$*" in
  "_teardown-guard list profile") echo default ;;
  "_teardown-guard remove-shared "*) echo shared >> "$PROJECT_TRACE" ;;
  *) exit 0 ;;
esac
MOCK
  chmod 0700 "$TMP/project-engine"
  export SUBYARD_DISPATCHER_PATH="$TMP/project-engine" PROJECT_TRACE="$TMP/project-trace"
  export SUBYARD_TEARDOWN_KEEP_DATA=0 SUBYARD_TEARDOWN_KEEP_SHARED=0 SUBYARD_TEARDOWN_FULL=1
  id() { if [ "$*" = -u ]; then printf '0\n'; else command id "$@"; fi; }
  incus() {
    case "$1:${2:-}" in
      info:) return 0 ;;
      list:*) [ "$2" != --all-projects ] || printf '[]\n' ;;
      query:/1.0/projects) printf '["/1.0/projects/%s"]\n' "$INCUS_PROJECT" ;;
      project:get) printf 'false\n' ;;
      project:delete) printf 'Error: Only empty projects can be removed.\n' >&2; return 1 ;;
      profile:*|network:*|storage:*) printf '%s\n' "$*" >> "$PROJECT_TRACE"; return 1 ;;
      *) return 1 ;;
    esac
  }
  timeout() { shift; "$@"; }
  export -f id incus timeout
  rc=0
  bash "$TMP/pool-scripts/teardown-physical.sh" >/dev/null 2> "$TMP/project-error" || rc=$?
  [ "$rc" = 1 ] && grep -Fq "project '$INCUS_PROJECT': Error: Only empty projects can be removed." "$TMP/project-error" \
    || fail 'teardown did not report the project that Incus kept'
  [ ! -e "$PROJECT_TRACE" ] || fail "teardown went on around the remaining project: $(cat "$PROJECT_TRACE")"

  # An instance that Incus keeps stops it before the yard's access and state go,
  # also when the data stays. A repeat that deletes the instance goes on.
  cat > "$TMP/project-engine" <<'MOCK'
#!/bin/sh
case "$*" in
  "_teardown-guard list instance") echo yard ;;
  "_teardown-guard remove-artifact-as "*) echo access >> "$PROJECT_TRACE"; exit 1 ;;
  *) exit 0 ;;
esac
MOCK
  incus() {
    case "$1:${2:-}" in
      info:|list:*) return 0 ;;
      query:/1.0/projects)
        case "$MOCK_PROJECTS" in
          unread) return 1 ;;
          absent) printf '["/1.0/projects/default"]\n' ;;
          *) printf '["/1.0/projects/%s"]\n' "$INCUS_PROJECT" ;;
        esac ;;
      delete:-f) printf 'delete\n' >> "$PROJECT_TRACE.deleted"; [ "$INSTANCE_STAYS" = 0 ] || { printf 'Error: Instance is busy\n' >&2; return 1; } ;;
      *) return 1 ;;
    esac
  }
  export -f incus
  export SUBYARD_TEARDOWN_KEEP_DATA=1 INSTANCE_STAYS=1 MOCK_PROJECTS=present
  install -d "$SUBYARD_STATE_DIR"
  rc=0
  bash "$TMP/pool-scripts/teardown-physical.sh" >/dev/null 2> "$TMP/project-error" || rc=$?
  [ "$rc" = 1 ] && grep -Fq "instance 'yard' in project '$INCUS_PROJECT': Error: Instance is busy" "$TMP/project-error" \
    || fail 'teardown did not report the instance that Incus kept'
  [ ! -e "$PROJECT_TRACE" ] && [ -d "$SUBYARD_STATE_DIR" ] || fail 'teardown removed the access or state of a living yard'
  INSTANCE_STAYS=0 bash "$TMP/pool-scripts/teardown-physical.sh" >/dev/null 2>&1 || true
  [ "$(cat "$PROJECT_TRACE")" = access ] || fail 'a repeated teardown did not go on after the instance was deleted'

  # Only a proven absent project has nothing to delete.
  rm "$PROJECT_TRACE" "$PROJECT_TRACE.deleted"
  export INSTANCE_STAYS=0
  if MOCK_PROJECTS=unread bash "$TMP/pool-scripts/teardown-physical.sh" >/dev/null 2> "$TMP/project-error"; then
    fail 'teardown accepted an unreadable project'
  fi
  grep -Fq "could not read whether project '$INCUS_PROJECT' exists" "$TMP/project-error" || fail 'teardown did not report the unread project'
  [ ! -e "$PROJECT_TRACE" ] && [ -d "$SUBYARD_STATE_DIR" ] || fail 'teardown removed the access of a yard it could not read'
  MOCK_PROJECTS=absent bash "$TMP/pool-scripts/teardown-physical.sh" >/dev/null 2>&1 || true
  [ "$(cat "$PROJECT_TRACE")" = access ] && [ ! -e "$PROJECT_TRACE.deleted" ] || fail 'a resumed teardown did not go on without its project'

  # An unreadable list of the other instances leaves the shared resources alone.
  rm "$PROJECT_TRACE"
  incus() {
    case "$1:${2:-}" in
      info:) return 0 ;;
      query:/1.0/projects) printf '[]\n' ;;
      query:/1.0/networks) printf '["/1.0/networks/%s"]\n' "${INCUS_BRIDGE:-incusbr0}" ;;
      list:--all-projects) [ "$MOCK_INSTANCES" != unread ] && printf '[]\n' ;;
      list:*) return 0 ;;
      *) return 1 ;;
    esac
  }
  export -f incus
  sed -i 's/remove-artifact-as "/remove-"/' "$TMP/project-engine"
  export MOCK_INSTANCES=unread
  if SUBYARD_TEARDOWN_KEEP_DATA=0 bash "$TMP/pool-scripts/teardown-physical.sh" >/dev/null 2> "$TMP/project-error"; then
    fail 'teardown accepted an unreadable instance list'
  fi
  grep -Fq 'could not read the remaining Incus instances' "$TMP/project-error" || fail 'teardown did not report the unread instances'
  [ ! -e "$PROJECT_TRACE" ] || fail 'teardown removed shared resources beside unread instances'
  # The list is not needed to keep them, and a repeat with a readable list goes on.
  for keep in 1 0; do
    rm -f "$PROJECT_TRACE"
    [ "$keep" = 1 ] || MOCK_INSTANCES=readable
    SUBYARD_TEARDOWN_KEEP_SHARED="$keep" SUBYARD_TEARDOWN_KEEP_DATA=0 \
      bash "$TMP/pool-scripts/teardown-physical.sh" >/dev/null 2>&1 || true
    [ -s "$PROJECT_TRACE" ] || fail "teardown did not go on past the instance list (keep shared: $keep)"
  done
)

(
  # Without Incus its bridge is gone too, so its firewall rules can go.
  ufw() { printf 'ufw\n' >> "$TMP/ufw"; }
  incus() { return 1; }
  export SUBYARD_UFW_RULES_FILE="$TMP/no-rules"
  if ufw_yard_rules_remove incusbr0; then fail 'rules of an unread bridge were removed'; fi
  [ ! -e "$TMP/ufw" ] || fail 'an unread bridge lost its rules'
  unset -f incus
  command() { [ "$1 $2" != '-v incus' ] && builtin command "$@"; }
  ufw_yard_rules_remove incusbr0 && [ -s "$TMP/ufw" ] || fail 'teardown without Incus kept the firewall rules'
)

data_home="$TMP/shared-home"
install -d "$data_home/workspaces" "$data_home/runtime/current/bin" "$data_home/logs"
printf 'outer workspace\n' > "$data_home/workspaces/active.code-workspace"
printf 'outer log\n' > "$data_home/logs/yard.log"

[ "$(subyard_home_remove_if_empty "$data_home")" = retained ] || fail 'shared data-root cleanup failed'
[ -f "$data_home/workspaces/active.code-workspace" ] || fail 'outer workspace descriptor was removed'
[ -f "$data_home/logs/yard.log" ] || fail 'outer log was removed'

(
  mask="$data_home/docker-apparmor-disabled"
  SUBYARD_TEARDOWN_ARTIFACTS="$(jq -nc --arg path "$mask" '[{Path:$path}]')"
  incus() { [ "$*" = 'list --all-projects --format json' ] && printf '%s' "$instances"; }
  teardown_guard() { [ "$1" = remove-artifact ] && [ "$2" = "$mask" ] && unlink "$mask"; }
  touch "$mask"
  instances="$(jq -nc --arg path "$mask" '[{status:"Stopped",expanded_devices:{disk:{source:$path}}}]')"
  if subyard_remove_unused_docker_mask "$mask" 1; then fail 'removed a mask attached to a stopped instance'; fi
  instances=''
  if subyard_remove_unused_docker_mask "$mask" 1; then fail 'removed a mask with unreadable Incus inventory'; fi
  instances='[]'
  SUBYARD_TEARDOWN_ARTIFACTS='[]' subyard_remove_unused_docker_mask "$mask" 1
  [ -f "$mask" ] || fail 'removed an unapproved mask'
  subyard_remove_unused_docker_mask "$mask" 1
  [ ! -e "$mask" ] || fail 'last yard left its approved mask behind'
)

empty_home="$TMP/empty-home"
install -d "$empty_home"
[ "$(subyard_home_remove_if_empty "$empty_home")" = removed ] && [ ! -e "$empty_home" ] \
  || fail 'empty data root was not removed'

absent_home="$TMP/absent-home"
[ "$(subyard_home_remove_if_empty "$absent_home")" = absent ] \
  || fail 'absent data root was reported as retained'

outside="$TMP/outside"
link="$TMP/data-link"
install -d "$outside"
ln -s "$outside" "$link"
if subyard_home_remove_if_empty "$link"; then
  fail 'symlink data root was accepted'
fi
[ -d "$outside" ] || fail 'symlink target was removed'

if subyard_home_remove_if_empty /; then
  fail 'broad data root was accepted'
fi

config_home="$TMP/config"
default_state="$config_home/projects"
named_state="$config_home/yards/demo/projects"
custom_state="$TMP/custom-state"
install -d "$default_state" "$named_state" "$custom_state"
printf 'default\n' > "$default_state/demo.json"
printf 'named\n' > "$named_state/demo.json"
printf 'custom\n' > "$custom_state/demo.json"

[ "$(subyard_state_remove_canonical "$default_state" "$config_home" '')" = removed ] \
  || fail 'canonical default-yard state was not removed'
[ ! -e "$default_state" ] || fail 'canonical default-yard state remained'
[ "$(subyard_state_remove_canonical "$named_state" "$config_home" demo)" = removed ] \
  || fail 'canonical named-yard state was not removed'
[ ! -e "$named_state" ] || fail 'canonical named-yard state remained'
[ "$(subyard_state_remove_canonical "$custom_state" "$config_home" '')" = preserved ] \
  || fail 'custom state path was not preserved'
[ -f "$custom_state/demo.json" ] || fail 'custom state was removed'

state_target="$TMP/state-target"
state_link="$config_home/projects"
install -d "$state_target" "$(dirname "$state_link")"
printf 'foreign\n' > "$state_target/foreign.json"
ln -s "$state_target" "$state_link"
[ "$(subyard_state_remove_canonical "$state_link" "$config_home" '')" = preserved ] \
  || fail 'symlink state path was not preserved'
[ -f "$state_target/foreign.json" ] || fail 'symlink state target was removed'

if grep -RE 'rm -rf.*SUBYARD_HOME|subyard_home_remove_preserving_runtime' \
  "$ROOT/scripts" >/dev/null; then
  fail 'production teardown still contains broad Subyard-home cleanup'
fi

printf 'ok: last-yard teardown preserves every non-empty shared data root\n'
