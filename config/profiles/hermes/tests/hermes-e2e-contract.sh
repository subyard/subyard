#!/usr/bin/env bash
# Contracts for the real-VM Hermes substrate lane.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../../" && pwd)"
PROFILE="$ROOT/config/profiles/hermes"
E2E="$ROOT/config/profiles/hermes/tests/e2e/hermes-profile.sh"
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

if grep -Eiq 'hermes[^|;&]*(doctor|setup|model|gateway|cron|update)|hermes-agent\.git|scripts/install\.sh|release_tag|faster[_-]whisper|telegram|config\.yaml|/srv/hermes|HERMES_DASHBOARD_BASIC|HERMES_PROVIDER' \
  "$E2E"; then
  fail 'real lane validates or configures Hermes application behavior'
fi
if grep -Eq 'write_yard_config|cat >.*yards/.*/config\.env' "$E2E"; then
  fail 'Hermes E2E writes a named-yard definition directly'
fi
if grep -Eq '(^|[;&|[:space:]])((export|env|declare)[[:space:]]+.*)?(ENVIRONMENT_PROFILES|CODING_TOOL_INTEGRATIONS|DEV_SUDO|FORWARD_SSH_AGENT|NESTED_E2E_VMS)=' \
  "$E2E"; then
  fail 'Hermes E2E masks the shipped preset with command environment values'
fi


# Execute the owning setup with native effects replaced at their boundary.
fixture="$(mktemp -d "${TMPDIR:-/tmp}/subyard-hermes-bootstrap.XXXXXX")"
trap 'find "$fixture" -depth -delete' EXIT
# An image publish failure must still run cleanup with the fixture paths set.
(
  real_root="$ROOT"
  ROOT="$fixture/seed-cleanup"
  mkdir -p "$ROOT/tests/helpers"
  cat > "$ROOT/tests/helpers/incus-seed-remote.bash" <<'SEED'
e2e_seed_open() { : > "$STATE/listener-open"; return 23; }
e2e_seed_close() { [ -f "$STATE/listener-open" ] && : > "$STATE/listener-closed"; }
SEED
  STATE="$ROOT/state"
  # The extracted fixture setup below uses token to derive the yard name.
  # shellcheck disable=SC2034
  token=fixture TAILSCALE_IP='' SUBYARD_E2E_TYPE=system-container
  unset SUBYARD_CONFIG_HOME STORAGE_PATH
  # shellcheck source=config/profiles/hermes/tests/e2e/failure-capture.sh
  . "$real_root/config/profiles/hermes/tests/e2e/failure-capture.sh"
  hermes_capture_failure() { :; }
  cleanup_fixture_pool() { [ "$STORAGE_PATH" = "$STATE/storage" ]; }
  die() { exit 23; }
  setup="$(sed -n '/^YARD="hermes-e2e-\$token"/,/^export YARD_RUNTIME_ROOT/p' "$E2E")"
  rc=0
  set +e
  (set -e; trap hermes_cleanup EXIT; eval "$setup") || rc=$?
  set -e
  [ "$rc" = 23 ] && [ -f "$STATE/listener-closed" ] || fail 'early seed failure did not run cleanup'
)
bootstrap="$(sed -n '/^octet=/,/^hermes_repeat_init$/p' "$E2E")"
fault="$(sed -n '/^cat >.*faultbin\/timeout/,/^rm -f -- .*faultbin\/timeout/p' "$E2E")"
[ -n "$bootstrap" ] && [ -n "$fault" ] || fail 'missing fixture setup or fault operation'
for scenario in free busy occupied-address container-seeded container-first-init-fails; do
  (
    STATE="$fixture/$scenario"
    install -d -m 0700 "$STATE/config"
    SUBYARD_CONFIG_HOME="$STATE/config"
    YARD=fixture
    # Consumed by the actual fixture sections evaluated below.
    # shellcheck disable=SC2034
    instance=fixture project=fixture ssh_port=32123
    TAILSCALE_IP=''
    # shellcheck source=config/profiles/hermes/tests/e2e/failure-capture.sh
    . "$PROFILE/tests/e2e/failure-capture.sh"
    native_timeout="$(command -v timeout)"
    native_sleep="$(command -v sleep)"
    die() { fail "$@"; }
    ip() {
      if [ "$1" = -4 ] && [ "$scenario" = occupied-address ]; then
        printf 'lo 100.127.254.%s/32\n' "$((20 + ($$ % 200)))"
      elif [ "$1" = address ]; then
        [ "$2" = add ] || fail 'unexpected address operation'
        : >"$STATE/address-added"
      fi
    }
    sudo() { [ "$1" = -n ]; shift; "$@"; }
    ss() { if [ "$scenario" = busy ]; then printf 'LISTEN\n'; fi; }
    incus() {
      case "$*" in
        'project show fixture'|'config show fixture --project fixture'|\
        'list fixture --project fixture --format csv -c s'|\
        'config get fixture user.subyard.resource.hermes-dashboard --project fixture') : ;;
        'query /1.0/instances/fixture?project=fixture') printf '{"devices":{}}\n' ;;
        *) fail "unexpected Incus operation: $*" ;;
      esac
    }
    setting() { printf fixture; }
    yard() {
      shift
      [ -f "$STATE/address-added" ] || fail 'init ran before the owner address existed'
      [ "$(tailscale ip -4)" = "$TAILSCALE_IP" ] || fail 'owner address changed'
      case "$1" in
        config)
          [ ! -e "$STATE/initialized" ] || fail 'SSH port changed after initialization'
          [ "$2 $3 $4" = 'set SSH_PORT 32123' ] || fail 'wrong collision fallback'
          : >"$STATE/port-selected" ;;
        init)
          if [ "$2" = --profile ]; then
            [ "$3" = hermes ] || fail 'init did not select the shipped Hermes preset'
            install -d -m 0700 "$SUBYARD_CONFIG_HOME/yards/$YARD"
            install -m 0600 "$PROFILE/yard.env" "$SUBYARD_CONFIG_HOME/yards/$YARD/config.env"
          fi
          printf 'init\n' >> "$STATE/init-calls"
          if [ "$scenario" = container-first-init-fails ] && [ ! -e "$STATE/native-project" ]; then
            : > "$STATE/native-project"
            return 23
          fi
          : >"$STATE/initialized" ;;
        start) [ -f "$STATE/initialized" ] ;;
        dashboard) timeout 10 true ;;
        *) fail 'unexpected fixture operation' ;;
      esac
    }
    if [ "$scenario" = occupied-address ]; then
      if (trap '[ -z "$TAILSCALE_IP" ] || touch "$STATE/foreign-address-owned"' EXIT
          eval "$bootstrap") >"$STATE/collision.log" 2>&1; then
        fail 'an existing address was claimed'
      fi
      [ ! -e "$STATE/address-added" ] && [ ! -e "$STATE/foreign-address-owned" ]
    elif [ "$scenario" = container-first-init-fails ]; then
      set +e
      (set -e; eval "$bootstrap") >"$STATE/refusal.log" 2>&1
      rc=$?
      set -e
      [ "$rc" = 23 ] && [ "$(cat "$STATE/init-calls")" = init ] && [ ! -e "$STATE/initialized" ] \
        || fail 'a failed first init was retried or lost its original status'
    else
      eval "$bootstrap" >/dev/null
      [ "$scenario" != busy ] || [ -f "$STATE/port-selected" ]
      [ "$(grep -c '^init$' "$STATE/init-calls")" = 2 ]
      eval "$fault"
      [ "$(command -v timeout)" = "$native_timeout" ] && [ "$(command -v sleep)" = "$native_sleep" ] \
        || fail 'fault tools leaked into capture or cleanup'
      [ "$(tailscale ip -4)" = "$TAILSCALE_IP" ] || fail 'fault changed the owner address'
    fi
  )
done

# A substrate-only yard may have no workspace project store to remove.
teardown="$(sed -n '/^definition_before_teardown=/,$p' "$E2E")"
cat > "$fixture/teardown-contract.sh" <<'CONTRACT'
set -euo pipefail
STATE="$1" scenario="$2"
SUBYARD_CONFIG_HOME="$STATE/config" YARD=fixture project=native
definition="$SUBYARD_CONFIG_HOME/yards/$YARD/config.env"
state_dir="$SUBYARD_CONFIG_HOME/yards/$YARD/projects"
install -d -m 0700 "${definition%/*}"
printf 'fixture definition\n' > "$definition"
chmod 0600 "$definition"
case "$scenario" in
  present|teardown-failure) install -d -m 0700 "$state_dir" ;;
  symlink) install -d -m 0700 "$STATE/target"; ln -s "$STATE/target" "$state_dir" ;;
  dangling) ln -s "$STATE/missing" "$state_dir" ;;
  file) printf 'foreign\n' > "$state_dir" ;;
esac
: > "$STATE/native-project"
die() { printf '%s\n' "$*" >&2; exit 2; }
yard() {
  [ "$*" = 'fixture teardown --yes' ] || exit 99
  : > "$STATE/teardown-called"
  [ "$scenario" != teardown-failure ] || return 23
  [ ! -d "$state_dir" ] || rmdir "$state_dir"
  rm -- "$STATE/native-project"
}
incus() {
  [ "$*" = 'project show native' ] || exit 99
  [ -e "$STATE/native-project" ]
}
CONTRACT
printf '%s\n' "$teardown" >> "$fixture/teardown-contract.sh"
for scenario in absent present symlink dangling file teardown-failure; do
  state="$fixture/teardown-$scenario"
  install -d -m 0700 "$state"
  rc=0
  bash "$fixture/teardown-contract.sh" "$state" "$scenario" > "$state/output" 2>&1 || rc=$?
  case "$scenario" in
    absent|present)
      [ "$rc" = 0 ] && [ -e "$state/teardown-called" ] \
        || { cat "$state/output" >&2; fail "teardown rejected valid $scenario project state"; } ;;
    teardown-failure)
      [ "$rc" = 23 ] && [ -e "$state/teardown-called" ] \
        && [ -d "$state/config/yards/fixture/projects" ] \
        || fail 'fixture masked ordinary teardown failure' ;;
    *)
      [ "$rc" = 2 ] && [ ! -e "$state/teardown-called" ] \
        || fail "unsafe $scenario project state reached teardown" ;;
  esac
done

# Execute the disabled-components baseline setup with native effects replaced.
# A ready anchor has local listener settings; Git only supplies integration selection.
(
  STATE_ROOT="$fixture/disabled-baseline"
  OPERATOR_HOME="$STATE_ROOT/operator"
  CONFIG_HOME="$OPERATOR_HOME/.config/subyard"
  GIT_ROOT="$STATE_ROOT/git"
  # Consumed by the actual fixture functions evaluated below.
  # shellcheck disable=SC2034
  TOKEN=123 MARKER=disabled-baseline OPERATOR="$(id -un)"
  PROJECT_MUTATION_ARMED="$STATE_ROOT/default-armed"
  EXTRA_PROJECT_ARMED="$STATE_ROOT/hermes-armed"
  install -d -m 0700 "$CONFIG_HOME" "$OPERATOR_HOME/.subyard/runtime"
  ln -s "$ROOT" "$OPERATOR_HOME/.subyard/runtime/current"
  printf 'AGENTS=none\n' > "$CONFIG_HOME/config.env"
  chmod 0600 "$CONFIG_HOME/config.env"
  die() { fail "$@"; }
  operator_env() { "$@"; }
  sudo() {
    [ "$1 $2" = '-n install' ] || fail 'unexpected privileged baseline setup'
    install -d -m 0700 "$GIT_ROOT"
  }
  operator_yard() {
    if [ "$1 $2 $3" = 'config sync connect' ]; then
      ! grep -rEq '^SSH_PORT=' "$GIT_ROOT/source/hosts" || fail 'baseline authors SSH ports in Git'
      (
        unset SSH_PORT ENVIRONMENT_PROFILES CODING_TOOL_INTEGRATIONS
        # shellcheck disable=SC1091
        . "$CONFIG_HOME/yards/default/config.env"
        [ "${SSH_PORT:-}" = 2222 ] || fail 'default SSH port is not local'
        unset SSH_PORT ENVIRONMENT_PROFILES CODING_TOOL_INTEGRATIONS
        # shellcheck disable=SC1091
        . "$CONFIG_HOME/yards/hermes/config.env"
        [ "${SSH_PORT:-}" = 2233 ] || fail 'Hermes SSH port is not local'
        read -r -a profiles <<< "${ENVIRONMENT_PROFILES:-}"
        [ "${#profiles[@]}" = 2 ] && [[ " ${profiles[*]} " = *' hermes '* && " ${profiles[*]} " = *' github '* ]] \
          || fail 'baseline did not select Hermes and GitHub'
        [ ! -v CODING_TOOL_INTEGRATIONS ] || fail 'baseline masks inherited integration selection'
      ) || return
      : > "$STATE_ROOT/sync-connected"
      return
    fi
    [ -f "$STATE_ROOT/sync-connected" ] || fail 'init preceded config sync'
    local name="$2" project=subyard
    [ "$name" = default ] || project=subyard-hermes
    case "$3" in
      init)
        [ ! -e "$STATE_ROOT/$project-marked" ] || fail 'project was precreated before published init'
        : > "$STATE_ROOT/$project"
        # The named yard exercises the same cached-image retry as the VM lane.
        if [ "$name" = hermes ] && [ ! -f "$STATE_ROOT/$project-images" ]; then return 1; fi
        : > "$STATE_ROOT/$project-ready" ;;
      start) [ -f "$STATE_ROOT/$project-ready" ] && [ -f "$STATE_ROOT/$project-marked" ] ;;
      *) fail 'unexpected baseline yard operation' ;;
    esac
  }
  incus() {
    case "$1 $2" in
      'project show') [ -f "$STATE_ROOT/$3" ] ;;
      'project set')
        [ -f "$STATE_ROOT/$3" ] || fail 'project mutation preceded published init'
        case "$4" in
          features.images=false) : > "$STATE_ROOT/$3-images" ;;
          user.p0-power-systemd=*) [ -f "$STATE_ROOT/$3-ready" ]; : > "$STATE_ROOT/$3-marked" ;;
          *) fail 'unexpected project setting' ;;
        esac ;;
      'list --project') return 0 ;;
      *) fail 'baseline precreated a native project' ;;
    esac
  }
  setup="$(sed -n '/^seed_sources()/,/^assert_disabled()/p' "$PROFILE/tests/e2e/disabled-components-release.sh" | sed '$d')"
  [ -n "$setup" ] || fail 'disabled baseline setup is missing'
  eval "$setup"
  seed_sources
  create_yards
  sha256sum -c "$STATE_ROOT/source.before" >/dev/null
  [ "$(cat "$PROJECT_MUTATION_ARMED")" = "$MARKER" ] && [ "$(cat "$EXTRA_PROJECT_ARMED")" = "$MARKER" ]
  [ -f "$STATE_ROOT/subyard-marked" ] && [ -f "$STATE_ROOT/subyard-hermes-marked" ]
)

# Execute the disabled-resource setup with stale preview admission at the CLI boundary.
# Model currentReport (not internal Inspection): the public JSON has no plan token.
cat > "$fixture/disabled-resource-contract.sh" <<'CONTRACT'
set -euo pipefail
STATE_ROOT="$1"
scenario="$2"
PROFILE="$3"
TOKEN=123
OPERATOR_HOME="$STATE_ROOT/operator"
install -d -m 0700 "$OPERATOR_HOME/.local/bin"
printf baseline > "$STATE_ROOT/owner-host"
printf baseline > "$STATE_ROOT/preview-host"
die() { printf '%s\n' "$*" >&2; exit 1; }
ip() {
  case "$1 $2" in
    '-4 address') return 0 ;;
    'address add') printf synthetic > "$STATE_ROOT/owner-host" ;;
    'address del') printf baseline > "$STATE_ROOT/owner-host" ;;
    *) die 'unexpected native address operation' ;;
  esac
}
sudo() { [ "$1" = -n ]; shift; "$@"; }
operator_env() { "$@"; }
guest_yard() { :; }
curl() { test -f "$STATE_ROOT/dashboard-up"; }
incus() { printf '%s\n' '{"status":"Running","devices":{},"expanded_devices":{},"config":{},"expanded_config":{}}'; }
operator_yard() {
  local resource=activation.core-guest-runtime scope=activation blocker='[]'
  if [ "$1" = migrate ]; then
    if [ "$2" = --check ]; then
      if cmp -s "$STATE_ROOT/owner-host" "$STATE_ROOT/preview-host"; then
        jq -n '{schemaVersion:1,current:"candidate",owner:"candidate",
          outcome:{status:"ready",code:"ready",reachedGoal:true,active:"candidate",target:"candidate"},
          domains:[],journal:{transaction:"completed",checkpoint:"complete",from:"candidate",target:"candidate",steps:[]}}'
      else
        printf 'inspect\n' >> "$STATE_ROOT/events"
        [ "$scenario" != unexpected-drift ] || resource=activation.materialized-config
        [ "$scenario" != wrong-scope ] || scope=settings
        [ "$scenario" != blocker ] || blocker='[{"code":"precondition-blocked"}]'
        jq -n --arg resource "$resource" --arg scope "$scope" --argjson blockers "$blocker" \
          '{schemaVersion:1,current:"candidate",owner:"candidate",
            outcome:{status:"migration-required",code:"transition-required",reachedGoal:false,active:"candidate",target:"candidate"},
            domains:[],journal:{transaction:"completed",checkpoint:"complete",from:"candidate",target:"candidate",steps:[]},
            next:"run yard migrate",consequences:["reconcile the installed runtime"],
            blockers:$blockers,decisions:[{resource:"source-metadata",decision:"preserve"},
              {resource:$resource,scope:$scope,decision:"canonicalize",result:"converged"}]}'
      fi
    elif [ "$2" = --yes ]; then
      printf 'repair\n' >> "$STATE_ROOT/events"
      [ "$scenario" != refused-repair ] || return 74
      if [ "$scenario" = second-transition-fails ] && [ -f "$STATE_ROOT/first-setter" ]; then return 75; fi
      [ "$scenario" = not-converged ] || cp "$STATE_ROOT/owner-host" "$STATE_ROOT/preview-host"
    else
      die 'migration did not request fresh explicit authorization'
    fi
    return
  fi
  [ "$1 $2" = '-Y hermes' ] || die 'wrong resource target'
  shift 2
  cmp -s "$STATE_ROOT/owner-host" "$STATE_ROOT/preview-host" || die 'mutation refused: preview owner host is stale'
  case "$1 $2" in
    'config set') : > "$STATE_ROOT/first-setter" ;;
    'dashboard up') : > "$STATE_ROOT/dashboard-up" ;;
    'dashboard down') printf '  [skip] native.route: incus:subyard-hermes/yard-hermes/hermes-dashboard\n' ;;
    *) die 'unexpected resource mutation' ;;
  esac
}
# shellcheck source=config/profiles/hermes/tests/e2e/disabled-release-resource.sh
. "$PROFILE/tests/e2e/disabled-release-resource.sh"
hermes_disabled_resource_prepare
cmp "$STATE_ROOT/owner-host" "$STATE_ROOT/preview-host"
[ ! -e "$OPERATOR_HOME/.local/bin/tailscale" ] && [ ! -e "$STATE_ROOT/dashboard-address" ]
[ "$(grep -c '^repair$' "$STATE_ROOT/events")" = 2 ]
: > "$STATE_ROOT/continued"
CONTRACT
chmod 0600 "$fixture/disabled-resource-contract.sh"
for scenario in success unexpected-drift wrong-scope blocker refused-repair not-converged second-transition-fails; do
  state="$fixture/disabled-$scenario"
  install -d -m 0700 "$state"
  if bash "$fixture/disabled-resource-contract.sh" "$state" "$scenario" "$PROFILE" > "$state/output" 2>&1; then
    [ "$scenario" = success ] || fail "disabled-resource setup accepted $scenario"
    [ -f "$state/continued" ] || fail 'disabled-resource setup did not continue after both repairs'
  else
    if [ "$scenario" = success ]; then
      cat "$state/output" >&2
      fail 'disabled-resource setup did not repair both preview host transitions'
    fi
    [ ! -e "$state/continued" ] || fail 'disabled-resource setup continued after a refused repair'
    if [ "$scenario" != second-transition-fails ]; then
      [ ! -e "$state/first-setter" ] || fail 'disabled-resource setup mutated before scoped readiness'
    else
      [ -f "$state/first-setter" ] || fail 'second transition was not exercised'
    fi
    case "$scenario" in
      unexpected-drift|wrong-scope|blocker)
        ! grep -q '^repair$' "$state/events" || fail 'unexpected activation plan was authorized' ;;
    esac
  fi
done

printf 'ok: Hermes VM lane stays inside the substrate boundary\n'
