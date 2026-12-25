#!/usr/bin/env bash
# Shared test-VM broker client: trusted route, forced facade, leases and guest transport.
# dev/agent-e2e.sh sources it; agents run the installed copy for session lease handles.

CLIENT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
CLIENT_SELF="$CLIENT_DIR/$(basename "${BASH_SOURCE[0]}")"
E2E_PROGRAM="${E2E_PROGRAM:-subyard-test-vms}"
E2E_ERRORS_HINT="${E2E_ERRORS_HINT:-subyard-test-vms errors}"

client_operator_home() {
  if declare -F subyard_operator_home >/dev/null; then
    subyard_operator_home
  else
    printf '%s\n' "${HOME:?}"
  fi
}

# Callers may replace these hooks after sourcing.
telemetry_correlation() { :; }
lease_attribution() { client_attribution; }

E2E_ROUTE_CAPTURED=0
# process: keeper bound to the calling process; handle: detached keeper bound to a handle.
LEASE_KEEPER_MODE=process
CLIENT_PROJECT=""

E2E_YARD="${SUBYARD_E2E_YARD:-test-yard}"
E2E_LEGACY_ROUTE=0
E2E_OWNER=""
E2E_POOL=""
E2E_SERVICE_GENERATION=""
E2E_CAPTURED_ROUTE_DIRECTORY=""
BASTION_USER="${SUBYARD_E2E_BASTION_USER:-subyard-e2e-agent}"
STATE_BASE="${SUBYARD_E2E_STATE_DIR:-${SUBYARD_HOME:-$(client_operator_home)/.subyard}/e2e}"
BASTION_ROUTE=""
STATE_ROOT=""
IDENTITY=""
CLIENT_CONFIG=""
GUEST_KNOWN_HOSTS=""
BASTION_HOSTNAME=""
BASTION_PORT=""
BASTION_HOST_KEY_ALIAS=""
BASTION_KNOWN_HOSTS=""
LOCAL_TEMP=""
GUEST_IDENTITY=""
GUEST_USER=root
DATA_USER=""
LEASE_SLOT=""
LEASE_GENERATION=""
LEASE_ID=""
LEASE_EPOCH=""
LEASE_CAPABILITY=""
LEASE_KEEPER_PID=""
LEASE_ACQUIRE_PID=""
LEASE_ACQUIRE_ACK=""
LEASE_ACQUIRE_REPLY=""
LEASE_ACQUIRE_FAILURE=""
LEASE_ACQUIRE_GUARD_RC=""
LEASE_ACQUIRE_PROTOCOL=acquire-v3
LEASE_KEEPER_LOG=""
LEASE_YARD=""
LEASE_PROJECT=""
LEASE_RUN=""
LEASE_PURPOSE=""
LEASE_REQUESTED_SLOT=""
ENVIRONMENT_TYPE=subyard-pair
VM_COUNT=2
VM_COUNT_REQUESTED=''
DISK_REQUESTED=''
IMAGE_REQUESTED=''
CPU_REQUESTED=''
MEMORY_REQUESTED=''
BASE_FINGERPRINT=""
GRANT_CPU_PER_VM=""
GRANT_MEMORY_PER_VM=""
GRANT_DISK_PER_VM=""
WAIT_SECONDS=0
declare -A VM_IP=()
declare -A VM_HOST_KEY=()

die() { printf '%s: %s\n' "$E2E_PROGRAM" "$*" >&2; exit 2; }
# Log parsers match the fixed refusal line; the preceding cause line names the die point.
die_acquire_unknown() {
  printf '%s: lease acquire unknown-outcome cause=%s\n' "$E2E_PROGRAM" "$1" >&2
  die "lease acquire outcome is unknown; refusing a second allocation"
}
info() { printf '  [ .. ] %s\n' "$*"; }
ok() { printf '  [ ok ] %s\n' "$*"; }

configure_yard_scope() {
  case "$E2E_YARD" in
    '' | *[!a-z0-9_-]* | _* | -*) die "unsafe yard selector '$E2E_YARD'" ;;
  esac
  BASTION_ROUTE="${SUBYARD_E2E_BASTION_ROUTE:-yard-$E2E_YARD}"
  if [ -n "$E2E_SERVICE_GENERATION" ]; then
    STATE_ROOT="$STATE_BASE/services/$E2E_OWNER/$E2E_POOL/$E2E_SERVICE_GENERATION"
  else
    STATE_ROOT="${SUBYARD_E2E_YARD_STATE_DIR:-$STATE_BASE/yards/$E2E_YARD}"
  fi
  IDENTITY="${SUBYARD_E2E_IDENTITY:-$STATE_BASE/id_ed25519}"
  CLIENT_CONFIG="$STATE_ROOT/ssh_config"
  GUEST_KNOWN_HOSTS="$STATE_ROOT/guest_known_hosts"
}

configure_yard_scope

ensure_state_root() {
  umask 077
  install -d -m 0700 "$STATE_ROOT"
}

normalized_public_key_file() {
  local file="$1" type blob _rest
  [ -r "$file" ] || return 1
  read -r type blob _rest < "$file"
  [ "$type" = ssh-ed25519 ] && [[ "$blob" =~ ^[A-Za-z0-9+/=]+$ ]] || return 1
  printf '%s %s\n' "$type" "$blob"
}

ensure_identity() {
  local derived recorded type blob _rest
  ensure_state_root
  if [ ! -e "$IDENTITY" ] && [ ! -e "$IDENTITY.pub" ]; then
    ssh-keygen -q -t ed25519 -N '' -C subyard-e2e-agent -f "$IDENTITY"
  fi
  [ -s "$IDENTITY" ] && [ -s "$IDENTITY.pub" ] \
    || die "incomplete agent identity at $IDENTITY (both private and .pub files are required)"
  [ "$(stat -c '%a' "$IDENTITY")" = 600 ] || chmod 0600 "$IDENTITY"
  [ "$(stat -c '%a' "$IDENTITY.pub")" = 644 ] || chmod 0644 "$IDENTITY.pub"
  recorded="$(normalized_public_key_file "$IDENTITY.pub")" \
    || die "agent identity must use Ed25519"
  derived="$(ssh-keygen -y -f "$IDENTITY" 2>/dev/null)" \
    || die "cannot read the agent private identity"
  read -r type blob _rest <<<"$derived"
  derived="$type $blob"
  [ "$derived" = "$recorded" ] || die "agent identity public and private halves do not match"
}

prepare_identity() {
  ensure_identity
  ok "private controller identity ready at $IDENTITY"
  info "the operator-owned outer test yard and its yard-to-yard route must already be available"
}

valid_route_word() { [[ "$1" =~ ^[A-Za-z0-9._:%-]+$ ]]; }

known_host_lookup_name() {
  if [ -n "$BASTION_HOST_KEY_ALIAS" ] && [ "$BASTION_HOST_KEY_ALIAS" != none ]; then
    printf '%s\n' "$BASTION_HOST_KEY_ALIAS"
  elif [ "$BASTION_PORT" = 22 ]; then
    printf '%s\n' "$BASTION_HOSTNAME"
  else
    printf '[%s]:%s\n' "$BASTION_HOSTNAME" "$BASTION_PORT"
  fi
}

resolve_bastion_route() {
  # A held lease and its keeper retain the exact pinned endpoint captured before acquire.
  [ -z "$E2E_SERVICE_GENERATION" ] || [ -z "$BASTION_KNOWN_HOSTS" ] || return 0
  # A session handle carries its own captured route and never re-resolves it.
  [ "$E2E_ROUTE_CAPTURED" = 0 ] || return 0
  if [ -n "$E2E_SERVICE_GENERATION" ] && [ -n "${SUBYARD_E2E_BASTION_HOSTNAME:-}" ]; then
    die 'service routes require the trusted publication; explicit transport overrides require --yard'
  fi
  local rendered key value rest lookup candidate route_config="${SUBYARD_E2E_ROUTE_CONFIG:-${HOME:?}/.ssh/config}"
  local explicit_known="${SUBYARD_E2E_BASTION_KNOWN_HOSTS:-}"
  local registry="${SUBYARD_E2E_ROUTE_REGISTRY:-/var/lib/subyard/e2e-routes}"
  local route_file="$registry/$E2E_YARD/current/route.tsv"
  local known_file="$registry/$E2E_YARD/current/known_hosts"
  if [ -n "$E2E_CAPTURED_ROUTE_DIRECTORY" ]; then
    route_file="$E2E_CAPTURED_ROUTE_DIRECTORY/route.tsv"
    known_file="$E2E_CAPTURED_ROUTE_DIRECTORY/known_hosts"
  fi
  local header route_key route_value route_extra hostname_seen=0 port_seen=0 alias_seen=0
  local -a known_candidates=()
  local -a extra_known_candidates=()
  case "$BASTION_USER" in '' | -* | *[!a-z0-9_-]*) die "unsafe bastion user '$BASTION_USER'" ;; esac
  if [ -n "${SUBYARD_E2E_BASTION_HOSTNAME:-}" ]; then
    BASTION_HOSTNAME="$SUBYARD_E2E_BASTION_HOSTNAME"
    BASTION_PORT="${SUBYARD_E2E_BASTION_PORT:-22}"
    BASTION_HOST_KEY_ALIAS="${SUBYARD_E2E_BASTION_HOST_KEY_ALIAS:-}"
  elif [ -r "$route_file" ] && [ -r "$known_file" ]; then
    IFS= read -r header < "$route_file"
    [ "$header" = subyard-e2e-route-v1 ] || die "test environment route has an unknown format"
    while IFS=$'\t' read -r route_key route_value route_extra; do
      [ -z "$route_extra" ] || die "test environment route contains an invalid record"
      case "$route_key" in
        subyard-e2e-route-v1 | '') ;;
        hostname)
          [ "$hostname_seen" = 0 ] || die "duplicate test environment hostname"
          BASTION_HOSTNAME="$route_value"; hostname_seen=1 ;;
        port)
          [ "$port_seen" = 0 ] || die "duplicate test environment port"
          BASTION_PORT="$route_value"; port_seen=1 ;;
        host_key_alias)
          [ "$alias_seen" = 0 ] || die "duplicate test environment host-key alias"
          BASTION_HOST_KEY_ALIAS="$route_value"; alias_seen=1 ;;
        *) die "test environment route contains an unexpected record '$route_key'" ;;
      esac
    done < "$route_file"
    [ "$hostname_seen$port_seen$alias_seen" = 111 ] || die "test environment route is incomplete"
    known_candidates=("$known_file")
  else
    [ -z "$E2E_SERVICE_GENERATION" ] || die 'test environment unavailable: service_unavailable (published route absent)'
    [ -r "$route_config" ] || route_config=/dev/null
    rendered="$(ssh -G -F "$route_config" "$BASTION_ROUTE" 2>/dev/null)" \
      || die "cannot resolve SSH route '$BASTION_ROUTE'"
    while read -r key value rest; do
      case "$key" in
        hostname) [ -n "$BASTION_HOSTNAME" ] || BASTION_HOSTNAME="$value" ;;
        port) [ -n "$BASTION_PORT" ] || BASTION_PORT="$value" ;;
        hostkeyalias) [ -n "$BASTION_HOST_KEY_ALIAS" ] || BASTION_HOST_KEY_ALIAS="$value" ;;
        userknownhostsfile)
          known_candidates+=("$value")
          read -r -a extra_known_candidates <<<"$rest"
          known_candidates+=("${extra_known_candidates[@]}")
          ;;
      esac
    done <<<"$rendered"
  fi
  [ -n "$BASTION_HOSTNAME" ] && valid_route_word "$BASTION_HOSTNAME" \
    || die "resolved bastion hostname is missing or unsafe"
  [[ "$BASTION_PORT" =~ ^[0-9]+$ ]] && [ "$BASTION_PORT" -ge 1 ] && [ "$BASTION_PORT" -le 65535 ] \
    || die "resolved bastion port is invalid"
  [ -z "$BASTION_HOST_KEY_ALIAS" ] || valid_route_word "$BASTION_HOST_KEY_ALIAS" \
    || die "resolved bastion host-key alias is unsafe"
  lookup="$(known_host_lookup_name)"
  if [ -n "$explicit_known" ]; then known_candidates=("$explicit_known"); fi
  for candidate in "${known_candidates[@]}"; do
    case "$candidate" in \~/*) candidate="${HOME:?}/${candidate#\~/}" ;; esac
    [ -r "$candidate" ] || continue
    if ssh-keygen -F "$lookup" -f "$candidate" >/dev/null 2>&1; then
      BASTION_KNOWN_HOSTS="$candidate"
      break
    fi
  done
  [ -n "$BASTION_KNOWN_HOSTS" ] || die "test environment unavailable: no pinned host key for $lookup"
  if [ -n "$E2E_SERVICE_GENERATION" ]; then
    local captured_known
    captured_known="$(mktemp "$STATE_ROOT/.bastion-known.XXXXXX")"
    cat -- "$BASTION_KNOWN_HOSTS" > "$captured_known"
    chmod 0600 "$captured_known"
    mv -f -- "$captured_known" "$STATE_ROOT/bastion_known_hosts"
    BASTION_KNOWN_HOSTS="$STATE_ROOT/bastion_known_hosts"
  fi
}

ssh_config_value() {
  local value="$1"
  value="${value//\\/\\\\}"
  value="${value//\"/\\\"}"
  printf '"%s"' "$value"
}

render_facade_host() {
  local host="$1" user="$2" identity="$3"
  printf 'Host %s\n' "$host"
  printf '    HostName %s\n' "$BASTION_HOSTNAME"
  printf '    Port %s\n' "$BASTION_PORT"
  printf '    User %s\n' "$user"
  printf '    IdentityFile '; ssh_config_value "$identity"; printf '\n'
  printf '    IdentitiesOnly yes\n'
  printf '    BatchMode yes\n'
  printf '    ForwardAgent no\n'
  printf '    RequestTTY no\n'
  printf '    StrictHostKeyChecking yes\n'
  printf '    UserKnownHostsFile '; ssh_config_value "$BASTION_KNOWN_HOSTS"; printf '\n'
  [ -z "$BASTION_HOST_KEY_ALIAS" ] || [ "$BASTION_HOST_KEY_ALIAS" = none ] \
    || printf '    HostKeyAlias %s\n' "$BASTION_HOST_KEY_ALIAS"
}

# The broker admits a granted key: the yard's (or owner host's) default client
# identity. A per-client state directory keeps its own controller identity;
# SUBYARD_E2E_BASTION_IDENTITY then names the granted key that authenticates it.
bastion_identity() { printf '%s\n' "${SUBYARD_E2E_BASTION_IDENTITY:-$IDENTITY}"; }

render_client_config() {
  local selector alias
  render_facade_host subyard-e2e-bastion "$BASTION_USER" "$(bastion_identity)"
  if [ -n "$DATA_USER" ]; then
    printf '\n'
    render_facade_host subyard-e2e-data "$DATA_USER" "$GUEST_IDENTITY"
  fi
  for ((selector=1; selector<=${#VM_IP[@]}; selector++)); do
    alias="e2e-vm-$selector"
    printf '\nHost %s\n' "$alias"
    printf '    HostName %s\n' "${VM_IP[$selector]}"
    printf '    Port 22\n'
    printf '    User %s\n' "$GUEST_USER"
    printf '    IdentityFile '; ssh_config_value "${GUEST_IDENTITY:-$IDENTITY}"; printf '\n'
    printf '    IdentitiesOnly yes\n'
    printf '    BatchMode yes\n'
    printf '    ForwardAgent no\n'
    printf '    ProxyJump subyard-e2e-data\n'
    printf '    ConnectTimeout 10\n'
    printf '    ConnectionAttempts 1\n'
    printf '    ServerAliveInterval 15\n'
    printf '    ServerAliveCountMax 3\n'
    printf '    HostKeyAlias %s\n' "$alias"
    printf '    StrictHostKeyChecking yes\n'
    printf '    UserKnownHostsFile '; ssh_config_value "$GUEST_KNOWN_HOSTS"; printf '\n'
  done
}

ensure_client_id() {
  local path="$STATE_ROOT/client-id" temp value
  ensure_state_root
  # Parallel controllers must retain the same private diagnostic read capability.
  (
  flock -x 9
  if [ -r "$path" ]; then
    read -r value < "$path"
  else
    value="$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')"
    temp="$(mktemp "$STATE_ROOT/.client-id.XXXXXX")"
    printf '%s\n' "$value" > "$temp"
    chmod 0600 "$temp"
    mv -f "$temp" "$path"
  fi
  [[ "$value" =~ ^[0-9a-f]{32}$ ]] || die "invalid persistent E2E client id"
  printf '%s\n' "$value"
  ) 9>"$STATE_ROOT/.client-id.lock"
}

# One non-fatal owned diagnostic read: OPERATION ARGS [TIMEOUT]. Prints the ok reply.
# Returns 2 no lease history, 3 invalid identity, 4 unreachable, 5 unsupported, 6 refused.
agent_log_request() {
  local operation="$1" arguments="$2" budget="${3:-}" client status response
  # A read must not manufacture a new identity with no ownership history.
  [ -f "$STATE_ROOT/client-id" ] && [ ! -L "$STATE_ROOT/client-id" ] || return 2
  read -r client < "$STATE_ROOT/client-id" || return 3
  [[ "$client" =~ ^[0-9a-f]{32}$ ]] || return 3
  status="$(facade_request status "$budget")" || return 4
  jq -e '.schema_version == 1 and .status == "ok" and
    ((.capabilities // []) | index("lease-logs-v1") != null)' <<<"$status" >/dev/null 2>&1 || return 5
  response="$(facade_request "$operation $client $arguments" "$budget")" || return 4
  jq -e '.schema_version == 1 and .status == "ok"' <<<"$response" >/dev/null 2>&1 || return 6
  printf '%s\n' "$response"
}

read_agent_logs() {
  local mode="$1" count="$2" json_output="$3" incident_id="$4" response rc=0
  command -v jq >/dev/null 2>&1 || die 'jq is required'
  if [ "$mode" = incident ]; then
    response="$(agent_log_request incident-v1 "$incident_id")" || rc=$?
  else
    response="$(agent_log_request logs-v1 "${LEASE_REQUESTED_SLOT:--} $count")" || rc=$?
  fi
  case "$rc" in
    0) ;;
    2) die 'no controller lease history; acquire a lease with this controller first' ;;
    3) die 'invalid persistent E2E client id' ;;
    4) die 'test environment unavailable' ;;
    5) die 'broker does not support lease logs (lease-logs-v1); operator runtime update required' ;;
    *) die 'diagnostics are unavailable for this controller' ;;
  esac
  if [ "$mode" = incident ]; then
    jq -e '.incident | type == "object"' <<<"$response" >/dev/null \
      || die 'invalid incident response'
    jq '.incident' <<<"$response"
  elif [ "$json_output" = 1 ]; then
    jq -ce '.events | select(type == "array")' <<<"$response" \
      || die 'invalid lease log response'
  else
    jq -ce '.events | select(type == "array") | .[]' <<<"$response" \
      || { [ "$(jq -c '.events' <<<"$response")" = '[]' ] || die 'invalid lease log response'; }
  fi
}

read_agent_observations() {
  local cursor="$1" client status
  [[ "$cursor" = - || "$cursor" =~ ^[0-9]{20}-[0-9a-f]{16}$ ]] || die 'invalid observer cursor'
  [ -f "$STATE_ROOT/client-id" ] && [ ! -L "$STATE_ROOT/client-id" ] || die 'no controller lease history'
  [ "$(stat -c '%u' "$STATE_ROOT/client-id")" = "$(id -u)" ] || die 'unsafe controller identity owner'
  [ "$(stat -c '%a' "$STATE_ROOT/client-id")" = 600 ] || chmod 0600 "$STATE_ROOT/client-id" || true
  [ "$(stat -c '%a' "$STATE_ROOT/client-id")" = 600 ] || die 'unsafe controller identity mode'
  read -r client < "$STATE_ROOT/client-id"
  [[ "$client" =~ ^[0-9a-f]{32}$ ]] || die 'invalid controller identity'
  status="$(facade_request status)" || die 'test environment unavailable'
  jq -e '.schema_version == 1 and .status == "ok" and ((.capabilities // []) | index("resource-observe-v1") != null)' <<<"$status" >/dev/null || die 'resource observations unsupported'
  facade_request "observe-v1 $client $cursor 100"
}

bounded_context_label() {
  local raw="$1" maximum="$2" value digest keep
  value="$(printf '%s' "$raw" | LC_ALL=C tr -cs 'A-Za-z0-9._/+-:' '-')"
  value="${value#-}"
  value="${value%-}"
  [ -n "$value" ] || value=unknown
  if [ "${#value}" -gt "$maximum" ]; then
    digest="$(printf '%s' "$value" | sha256sum | awk '{print substr($1, 1, 8)}')"
    keep=$((maximum - 9))
    value="${value:0:keep}-$digest"
  fi
  printf '%s\n' "$value"
}

safe_project_name() {
  local value="$1"
  [ -n "$value" ] && [ "${#value}" -le 50 ] &&
    [[ "$value" =~ ^[A-Za-z0-9._-]+$ ]] &&
    [ "$value" != . ] && [ "$value" != .. ] && [[ "$value" != -* ]]
}

safe_attribution_yard() {
  local value="$1"
  [ -n "$value" ] && [ "${#value}" -le 32 ] &&
    [[ "$value" =~ ^[a-z0-9][a-z0-9_-]*$ ]]
}

new_run_id() {
  od -An -N4 -tx1 /dev/urandom | tr -d ' \n'
}

# Release acceptance counts a lane's leases only from records with its own random lane ID.
# Guests never receive SUBYARD_E2E_LANE, so nested clients print none.
lane_record() {
  local slot="$1" event="$2" record
  shift 2
  [[ "${SUBYARD_E2E_LANE:-}" =~ ^[0-9a-f]{32}$ ]] || return 0
  printf -v record 'E2E_LEASE lane=%s run=%s slot=%s event=%s' "$SUBYARD_E2E_LANE" "$LEASE_RUN" "$slot" "$event"
  [ "$#" = 0 ] || printf -v record '%s %s' "$record" "$*"
  # One write: concurrent VM output cannot split the record.
  printf '%s\n' "$record" >&2 || true
}

lease_acquire_request() {
  local client="$1" fingerprint="$2" key_type="$3" key_blob="$4"
  [ -n "$LEASE_REQUESTED_SLOT" ] || die "an exact --slot is required before acquiring an E2E lease"
  printf '%s %s %s %s %s %s %s %s %s %s %s' \
    "$LEASE_ACQUIRE_PROTOCOL" \
    "$ENVIRONMENT_TYPE" "$client" "$fingerprint" "$LEASE_YARD" "$LEASE_PROJECT" "$LEASE_RUN" \
    "$LEASE_PURPOSE" "$key_type" "$key_blob" "$LEASE_REQUESTED_SLOT"
  if [ -n "$CPU_REQUESTED$MEMORY_REQUESTED" ]; then
    printf ' %s %s %s %s %s' "$VM_COUNT" "${DISK_REQUESTED:--}" "${IMAGE_REQUESTED:--}" \
      "${CPU_REQUESTED:--}" "${MEMORY_REQUESTED:--}"
  elif [ -n "$IMAGE_REQUESTED" ]; then
    printf ' %s %s %s' "$VM_COUNT" "${DISK_REQUESTED:--}" "$IMAGE_REQUESTED"
  elif [ -n "$DISK_REQUESTED" ]; then
    printf ' %s %s' "$VM_COUNT" "$DISK_REQUESTED"
  elif [ -n "$VM_COUNT_REQUESTED" ]; then
    printf ' %s' "$VM_COUNT_REQUESTED"
  fi
  printf '\n'
}

resolve_vm_count() {
  case "$ENVIRONMENT_TYPE" in
    subyard-pair|system-container) VM_COUNT=2 ;;
    android-test) VM_COUNT=1 ;;
    *) die "--type must be subyard-pair, system-container or android-test" ;;
  esac
  [ "$ENVIRONMENT_TYPE" != system-container ] || [ -z "$DISK_REQUESTED$CPU_REQUESTED$MEMORY_REQUESTED" ] \
    || die "system-container accepts no --cpu, --memory or --disk"
  if [ -n "$VM_COUNT_REQUESTED" ]; then
    case "$VM_COUNT_REQUESTED" in 1|2) ;; *) die '--vm-count must be 1 or 2' ;; esac
    [ "$ENVIRONMENT_TYPE" != android-test ] || [ "$VM_COUNT_REQUESTED" = 1 ] \
      || die 'android-test supports only --vm-count 1'
    VM_COUNT="$VM_COUNT_REQUESTED"
  fi
}

facade_request() {
  local command="$1" bootstrap rc=0
  ensure_identity
  [ -z "${SUBYARD_E2E_BASTION_IDENTITY:-}" ] || [ -s "$SUBYARD_E2E_BASTION_IDENTITY" ] \
    || die "SUBYARD_E2E_BASTION_IDENTITY names no client identity: $SUBYARD_E2E_BASTION_IDENTITY"
  resolve_bastion_route
  bootstrap="$(mktemp "$STATE_ROOT/.facade-config.XXXXXX")"
  VM_IP=(); VM_HOST_KEY=()
  render_client_config > "$bootstrap"
  chmod 0600 "$bootstrap"
  if [ "${3:-}" = stream ]; then
    ssh -F "$bootstrap" -T subyard-e2e-bastion -- "$command" || rc=$?
  elif [ -n "${2:-}" ]; then
    timeout --signal=TERM --kill-after=5 "$2" ssh -F "$bootstrap" -T subyard-e2e-bastion -- "$command" </dev/null || rc=$?
  else
    ssh -F "$bootstrap" -T subyard-e2e-bastion -- "$command" </dev/null || rc=$?
  fi
  rm -f "$bootstrap"
  [ "$rc" != 255 ] || facade_access_hint
  return "$rc"
}

# SSH exits 255 for transport and authentication failures alike. The profile
# installs the client, so a yard with the installed client selects the profile
# but has no grant yet, such as one stopped during the update: init grants it.
facade_access_hint() {
  local yard fix installed=/usr/local/share/subyard/skills/subyard-test-vms/client.sh
  [ "${SUBYARD_E2E_TEST_MODE:-0}" != 1 ] || installed="${SUBYARD_E2E_TEST_INSTALLED_CLIENT:-$installed}"
  yard="$(client_attribution 2>/dev/null | cut -f1)" || yard=''
  case "$yard" in '' | unknown) yard=NAME ;; esac
  fix="yard -Y $yard profile enable test-vms-client"
  [ ! -e "$installed" ] || fix="yard -Y $yard init"
  printf '%s\n' "test-vms: if SSH reported 'Permission denied', this yard has no access to the test-VM pool;" \
    "  on the owner host run: $fix (a new grant reaches the pool within a minute)" >&2
}


# One owned acquire session publishes credentials before its long provisioning work.
# The existing PID/start watcher also closes this session when the wrapper is killed.
lease_acquire_input() {
  while lease_keeper_owner_alive; do
    if [ -e "$LEASE_ACQUIRE_ACK" ]; then printf 'ack\n'; return; fi
    printf 'keepalive\n' || return
    sleep 1
  done
}


# Call only in the keeper or acquire-guard background subshell: `jobs -p` is its own job table.
lease_keeper_stop_jobs() {
  local pid listed
  local -a pids=("$keeper_timer_pid" "$keeper_job_pid")
  # A trapped signal during cleanup could be misparsed in `jobs -p` or cut cleanup short.
  trap '' INT TERM
  # A signal between a fork and its PID assignment leaves the job only in the job table;
  # an orphaned timer would hold the caller's captured streams until it expires.
  listed="$(jobs -p)"
  [ -z "$listed" ] || mapfile -t -O "${#pids[@]}" pids <<<"$listed"
  # Kill every group before waiting: when TERM interrupts `wait` as a timer exits, Bash can
  # block on that reaped PID until another child changes state.
  for pid in "${pids[@]}"; do
    [ -z "$pid" ] || kill -KILL -- "-$pid" >/dev/null 2>&1 || true
  done
  for pid in "${pids[@]}"; do
    [ -z "$pid" ] || wait "$pid" >/dev/null 2>&1 || true
  done
}

lease_acquire_guard() {
  local owner_pid="$1" owner_identity="$2" requester_pid="$3" requester_identity="$4" request="$5"
  local keeper_timer_pid='' keeper_job_pid='' rc=0 reservation
  set -m
  trap lease_keeper_stop_jobs EXIT
  trap 'exit 0' INT TERM
  # A refusal closes stdin before the next heartbeat; keep the SSH exit status.
  (set +m; set +o pipefail; lease_acquire_input | facade_request "$request" '' stream) > "$LEASE_ACQUIRE_REPLY" &
  keeper_job_pid=$!
  if lease_keeper_wait; then
    wait "$keeper_job_pid" || rc=$?
    keeper_job_pid=''
    return "$rc"
  fi
  : > "$LEASE_ACQUIRE_REPLY.owner-lost" 2>/dev/null || true
  kill -KILL -- "-$keeper_job_pid" >/dev/null 2>&1 || true
  wait "$keeper_job_pid" >/dev/null 2>&1 || true
  keeper_job_pid=''
  # No job is left to stop; the release below may be interrupted by the default action.
  trap - INT TERM
  # EOF already asks the server to drain. Confirm cleanup when early credentials arrived.
  if IFS= read -r reservation < "$LEASE_ACQUIRE_REPLY" && parse_lease_reservation "$reservation"; then
    release_lease || printf '%s: interrupted acquire cleanup remains unconfirmed: slot=%s run=%s\n' "$E2E_PROGRAM" "$LEASE_SLOT" "$LEASE_RUN" >&2
  fi
  return 1
}

parse_lease_reservation() {
  local response="$1"
  jq -e '.schema_version == 1 and .status == "reserved" and
    (.grant.slot_id | type == "string" and test("^slot-[0-9]{3}$")) and
    (.grant.lease_id | type == "string" and test("^[0-9a-f]+$")) and
    (.grant.lease_epoch | type == "number" and . >= 1 and . == floor) and
    (.grant.capability | type == "string" and test("^[0-9a-f]+$"))' <<<"$response" >/dev/null 2>&1 || return 1
  LEASE_SLOT="$(jq -r '.grant.slot_id' <<<"$response")"
  LEASE_ID="$(jq -r '.grant.lease_id' <<<"$response")"
  LEASE_EPOCH="$(jq -r '.grant.lease_epoch' <<<"$response")"
  LEASE_CAPABILITY="$(jq -r '.grant.capability' <<<"$response")"
}

lease_acquire_stream() {
  local request="$1" owner_pid="$BASHPID" owner_identity requester_pid requester_identity response fd partial=''
  local guard_rc='' frame_rc
  LEASE_ACQUIRE_FAILURE='identity-unreadable'
  LEASE_ACQUIRE_GUARD_RC=''
  owner_identity="$(lease_process_identity "$owner_pid")" || return 1
  requester_pid="${owner_identity#*:}"
  [ "$requester_pid" -gt 1 ] && requester_identity="$(lease_process_identity "$requester_pid")" || return 1
  LEASE_ACQUIRE_FAILURE=''
  LEASE_ACQUIRE_REPLY="$LOCAL_TEMP/acquire-replies"
  LEASE_ACQUIRE_ACK="$LOCAL_TEMP/acquire-ack"
  : > "$LEASE_ACQUIRE_REPLY"
  rm -f "$LEASE_ACQUIRE_REPLY.owner-lost"
  chmod 0600 "$LEASE_ACQUIRE_REPLY"
  lease_acquire_guard "$owner_pid" "$owner_identity" "$requester_pid" "$requester_identity" "$request" &
  LEASE_ACQUIRE_PID=$!
  exec {fd}< "$LEASE_ACQUIRE_REPLY"
  while true; do
    if IFS= read -r response <&"$fd"; then
      response="$partial$response"
      partial=''
    else
      partial+="$response"
      [ "${#partial}" -le 65536 ] || { LEASE_ACQUIRE_FAILURE='oversized-frame'; exec {fd}<&-; return 1; }
      if [ -n "$guard_rc" ]; then
        # The guard exited before the final read, so this EOF is final; an unterminated
        # last frame is still complete. Only a stream without a terminal frame is unknown.
        if [ -z "$partial" ]; then
          LEASE_ACQUIRE_FAILURE="stream-ended-no-frame guard-rc=$guard_rc"
          [ ! -e "$LEASE_ACQUIRE_REPLY.owner-lost" ] || LEASE_ACQUIRE_FAILURE+=' owner-or-requester-lost'
          exec {fd}<&-
          return 1
        fi
        response="$partial"
        partial=''
      elif ! kill -0 "$LEASE_ACQUIRE_PID" >/dev/null 2>&1; then
        # Frames may land between the EOF read and this check; drain once more.
        guard_rc=0
        wait "$LEASE_ACQUIRE_PID" 2>/dev/null || guard_rc=$?
        LEASE_ACQUIRE_PID=''
        LEASE_ACQUIRE_GUARD_RC="$guard_rc"
        continue
      else
        sleep 0.1
        continue
      fi
    fi
    frame_rc=0
    lease_acquire_frame "$response" || frame_rc=$?
    [ "$frame_rc" = 2 ] && continue
    exec {fd}<&-
    return "$frame_rc"
  done
}

# Returns 0 for a terminal frame, 1 for an invalid reservation and 2 to keep reading.
lease_acquire_frame() {
  local response="$1"
  if [ "$(jq -r '.status // empty' <<<"$response")" = reserved ]; then
    parse_lease_reservation "$response" || { LEASE_ACQUIRE_FAILURE='invalid-reservation'; return 1; }
    [ "$LEASE_SLOT" = "$LEASE_REQUESTED_SLOT" ] || { LEASE_ACQUIRE_FAILURE='reservation-slot-mismatch'; return 1; }
    return 2
  fi
  ACQUIRE_RESPONSE="$response"
}

finish_acquire_session() {
  # Handoff needs the ack; a guard reaped while draining the grant could not send it.
  [ -n "$LEASE_ACQUIRE_PID" ] || return 1
  : > "$LEASE_ACQUIRE_ACK"
  local rc=0
  wait "$LEASE_ACQUIRE_PID" || rc=$?
  LEASE_ACQUIRE_PID=''
  return "$rc"
}

format_duration() {
  local seconds="$1"
  [ "$seconds" -ge 0 ] 2>/dev/null || seconds=0
  if [ "$seconds" -ge 3600 ]; then
    printf '%dh%02dm' "$((seconds / 3600))" "$(((seconds % 3600) / 60))"
  elif [ "$seconds" -ge 60 ]; then
    printf '%dm%02ds' "$((seconds / 60))" "$((seconds % 60))"
  else
    printf '%ds' "$seconds"
  fi
}

render_pool_status() {
  local response="$1" now slot state yard project run purpose acquired expires reference
  local reference_epoch age detail environment resources
  now="$(date -u +%s)"
  printf '%-8s %-12s %-16s %-32s %-10s %-24s %-8s %-14s %-14s %s\n' \
    SLOT STATE YARD PROJECT RUN PURPOSE AGE EXPIRES TYPE RESOURCES
  while IFS=$'\t' read -r slot state yard project run purpose acquired expires environment resources; do
    age=-
    detail=-
    if [ "$state" != available ]; then
      reference="$acquired"
      if [ "$reference" != "-" ]; then
        reference_epoch="$(date -u -d "$reference" +%s 2>/dev/null || true)"
        if [[ "$reference_epoch" =~ ^[0-9]+$ ]]; then
          age="$(format_duration "$((now - reference_epoch))")"
        fi
      fi
      if [ "$expires" != "-" ]; then
        reference_epoch="$(date -u -d "$expires" +%s 2>/dev/null || true)"
        if [[ "$reference_epoch" =~ ^[0-9]+$ ]]; then
          detail="in $(format_duration "$((reference_epoch - now))")"
        fi
      fi
    fi
    printf '%-8s %-12s %-16s %-32s %-10s %-24s %-8s %-14s %-14s %s\n' \
      "$slot" "$state" "$yard" "$project" "$run" "$purpose" "$age" "$detail" "$environment" "$resources"
  done < <(jq -r '
    .pool.slots[] |
    [
      .slot_id, .state,
      (if .state == "available" then "-" else (.yard // "unknown") end),
      (if .state == "available" then "-" else (.project // .display_label // "-") end),
      (if .state == "available" then "-" else (.run // "-") end),
      (if .state == "available" then "-" else (.purpose // "-") end),
      (if (.acquired_at // "") | startswith("0001-") then "-"
       else (.acquired_at // "-") end),
      (if (.expires_at // "") | startswith("0001-") then "-"
       else (.expires_at // "-") end),
      (.environment.type // "-"),
      (if .environment then
         "\(.environment.vm_count)x cpu=\(.environment.cpu_per_vm) ram=\(.environment.memory_per_vm) disk=\(.environment.disk_per_vm) image=\(.environment.image // "debian-13")"
       else "-" end)
    ] | @tsv
  ' <<<"$response")
  jq -r '.pool.slots[] | select(.failure_reason != null) | "\(.slot_id): \(.failure_reason)"' <<<"$response"
  jq -r '
    select(.resources != null) | .resources |
    "Memory: available=\(.memory.available_bytes // "unknown") reserved=\(.reserved_vm_memory_bytes) bytes; L0=\(.outer_host_evidence)",
    "Storage: driver=\(.storage.driver // "unknown") physical_used=\(.storage.physical_used_bytes // "unknown") physical_free=\(.storage.physical_free_bytes // "unknown") virtual_reserved=\(.reserved_vm_virtual_disk_bytes) bytes",
    "Budgets: disk=\(if .budgets.disk_bytes == 0 then "unlimited" else (.budgets.disk_bytes | tostring) end) cache=\(.budgets.cache_bytes) bytes",
    (.bases[] | "Base: type=\(.type) image=\(.image // "debian-13") fingerprint=\(.fingerprint) age=\(.age_seconds)s current=\(.current) expired=\(.expired)"),
    (if .builder then "Builder: type=\(.builder.type) image=\(.builder.image // "debian-13") reserved_memory=\(.builder.reserved_memory_bytes) reserved_disk_peak=\(.builder.reserved_disk_peak_bytes) bytes; observed_peak=\(.builder.observed_peak)" else empty end),
    (if .upstream_refresh_deferred then "Base refresh deferred (\(.upstream_refresh_deferred)), serving cached base" else empty end),
    (if .last_build_error then "Base failure: \(.last_build_error)" else empty end),
    (.errors[]? | "Telemetry gap: " + .)
  ' <<<"$response"

}

validate_exact_busy_response() {
  local response="$1"
  jq -e '
    def safe_label($maximum):
      type == "string" and length >= 1 and length <= $maximum and
      (startswith("/") | not) and (endswith("/") | not) and
      (contains("//") | not) and
      (split("/") | all(. != "." and . != "..")) and
      test("^[A-Za-z0-9._/+:-]+$");
    def safe_project:
      type == "string" and length >= 1 and length <= 50 and
      test("^[A-Za-z0-9._-]+$") and . != "." and . != ".." and
      (startswith("-") | not);
    def safe_time:
      type == "string" and
      test("^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\\.[0-9]{1,9})?Z$");
    .schema_version == 1 and .status == "error" and .code == "busy" and
    .message == "requested slot is unavailable" and
    if .state == "held" and .reason == "busy" then
      ((keys | sort) ==
        ["code", "message", "owner", "reason", "schema_version", "state", "status"]) and
      (.owner | type == "object") and
      ((.owner | keys | sort) ==
        ["acquired_at", "display_label", "expires_at", "project", "purpose", "run", "yard"]) and
      (.owner.display_label | type == "string" and length >= 1 and length <= 80) and
      (.owner.yard | type == "string" and length >= 1 and length <= 32 and
        test("^[a-z0-9][a-z0-9_-]*$")) and
      (.owner.project | safe_project) and
      (.owner.run | safe_label(24)) and
      (.owner.purpose | safe_label(80)) and
      (.owner.display_label == (.owner.project + "#" + .owner.run)) and
      (.owner.acquired_at | safe_time) and (.owner.expires_at | safe_time)
    else
      (((keys | sort) ==
         ["code", "message", "reason", "schema_version", "state", "status"]) and
       ((.state == "provisioning" and .reason == "provisioning") or
        (.state == "draining" and .reason == "draining") or
        (.state == "quarantined" and .reason == "quarantined") or
        (.state == "recovering" and .reason == "recovering") or
        (.state == "unavailable" and .reason == "unavailable")) and
       (has("owner") | not))
    end
  ' <<<"$response" >/dev/null 2>&1
}

report_exact_slot_wait() {
  local started="$1" state="$2" reason="$3" owner_summary="$4" budget="$5" elapsed remaining
  elapsed=$((SECONDS - started))
  remaining=$((budget - elapsed))
  [ "$remaining" -ge 0 ] || remaining=0
  printf '%s: requested slot %s unavailable: state=%s reason=%s; waited %s, deadline in %s\n' "$E2E_PROGRAM" \
    "$LEASE_REQUESTED_SLOT" "$state" "$reason" \
    "$(format_duration "$elapsed")" "$(format_duration "$remaining")" >&2
  [ -z "$owner_summary" ] || printf '%s: %s\n' "$E2E_PROGRAM" "$owner_summary" >&2
}

parse_lease_grant() {
  local response="$1" count selector name address key_type key_blob
  local response_yard response_project response_run response_purpose
  [ "$(jq -r '.status // empty' <<<"$response")" = ok ] || return 1
  LEASE_SLOT="$(jq -r '.grant.slot_id // empty' <<<"$response")"
  LEASE_GENERATION="$(jq -r '.grant.resource_generation // empty' <<<"$response")"
  LEASE_ID="$(jq -r '.grant.lease_id // empty' <<<"$response")"
  LEASE_EPOCH="$(jq -r '.grant.lease_epoch // empty' <<<"$response")"
  LEASE_CAPABILITY="$(jq -r '.grant.capability // empty' <<<"$response")"
  DATA_USER="$(jq -r '.grant.data_user // empty' <<<"$response")"
  case "$DATA_USER" in subyard-e2e-slot-[1-9]* ) ;; *) die "facade returned an invalid data user" ;; esac
  [[ "$LEASE_SLOT" =~ ^slot-[0-9]{3}$ && "$LEASE_ID" =~ ^[0-9a-f]+$ \
    && "$LEASE_EPOCH" =~ ^[1-9][0-9]*$ && "$LEASE_CAPABILITY" =~ ^[0-9a-f]+$ ]] \
    || die "facade returned invalid lease credentials"
  jq -e '
    (.grant.context | type == "object") and
    ((.grant.context | keys | sort) ==
      ["project", "purpose", "run", "schema_version", "yard"]) and
    .grant.context.schema_version == 2
  ' <<<"$response" >/dev/null 2>&1 \
    || die "facade returned invalid or missing v2 lease attribution"
  response_yard="$(jq -r '.grant.context.yard // empty' <<<"$response")"
  response_project="$(jq -r '.grant.context.project // empty' <<<"$response")"
  response_run="$(jq -r '.grant.context.run // empty' <<<"$response")"
  response_purpose="$(jq -r '.grant.context.purpose // empty' <<<"$response")"
  [ "$response_yard" = "$LEASE_YARD" ] \
    && [ "$response_project" = "$LEASE_PROJECT" ] \
    && [ "$response_run" = "$LEASE_RUN" ] \
    && [ "$response_purpose" = "$LEASE_PURPOSE" ] \
    || die "facade changed the requested lease attribution"
  jq -e --arg environment "$ENVIRONMENT_TYPE" --arg image "${IMAGE_REQUESTED:-debian-13}" --argjson count "$VM_COUNT" '
    (.grant.environment | del(.image) | keys | sort) ==
      ["cpu_per_vm", "disk_per_vm", "lifecycle", "memory_per_vm", "type", "vm_count"] and
    (.grant.environment.image // "debian-13") == $image and
    .grant.environment.type == $environment and .grant.environment.vm_count == $count and
    .grant.environment.lifecycle == "disposable-v1" and
    (.grant.environment.cpu_per_vm | type == "number" and . >= 1 and . == floor) and
    (if $environment == "system-container" then
       .grant.environment.memory_per_vm == "" and .grant.environment.disk_per_vm == ""
     else
       (.grant.environment.memory_per_vm | type == "string" and test("^[1-9][0-9]*(MiB|GiB|MB|GB)$")) and
       (.grant.environment.disk_per_vm | type == "string" and test("^[1-9][0-9]*(MiB|GiB|MB|GB)$"))
     end) and
    (.grant.base_fingerprint | type == "string" and test("^[a-f0-9]{64}$")) and
    (.grant.targets | type == "array" and length == $count)
  ' <<<"$response" >/dev/null 2>&1 \
    || die "facade returned an invalid disposable environment grant"
  GRANT_CPU_PER_VM="$(jq -r '.grant.environment.cpu_per_vm' <<<"$response")"
  GRANT_MEMORY_PER_VM="$(jq -r '.grant.environment.memory_per_vm' <<<"$response")"
  GRANT_DISK_PER_VM="$(jq -r '.grant.environment.disk_per_vm' <<<"$response")"
  [ -z "$DISK_REQUESTED" ] || [ "$GRANT_DISK_PER_VM" = "$DISK_REQUESTED" ] \
    || die "facade changed the requested disk size"
  [ -z "$CPU_REQUESTED" ] || [ "$GRANT_CPU_PER_VM" = "$CPU_REQUESTED" ] \
    || die "facade changed the requested CPU count"
  [ -z "$MEMORY_REQUESTED" ] || [ "$GRANT_MEMORY_PER_VM" = "$MEMORY_REQUESTED" ] \
    || die "facade changed the requested memory size"
  BASE_FINGERPRINT="$(jq -r '.grant.base_fingerprint' <<<"$response")"
  count="$VM_COUNT"
  VM_IP=(); VM_HOST_KEY=()
  for ((selector=1; selector<=count; selector++)); do
    name="$(jq -r --argjson selector "$selector" \
      '.grant.targets[] | select(.selector == $selector) | .name' <<<"$response")"
    address="$(jq -r --argjson selector "$selector" \
      '.grant.targets[] | select(.selector == $selector) | .address' <<<"$response")"
    key_type="$(jq -r --argjson selector "$selector" \
      '.grant.targets[] | select(.selector == $selector) | .host_key_type' <<<"$response")"
    key_blob="$(jq -r --argjson selector "$selector" \
      '.grant.targets[] | select(.selector == $selector) | .host_key_blob' <<<"$response")"
    [[ "$name" =~ ^e2e-vm-[a-z0-9-]+$ ]] || die "facade returned an unsafe VM name"
    valid_ipv4 "$address" || die "facade returned an invalid VM address"
    [ "$key_type" = ssh-ed25519 ] && [[ "$key_blob" =~ ^[A-Za-z0-9+/=]+$ ]] \
      || die "facade returned an invalid VM host key"
    VM_IP[$selector]="$address"
    VM_HOST_KEY[$selector]="$key_type $key_blob"
  done
  for ((selector=1; selector<=count; selector++)); do
    printf 'e2e-vm-%s %s\n' "$selector" "${VM_HOST_KEY[$selector]}"
  done > "$GUEST_KNOWN_HOSTS"
  chmod 0600 "$GUEST_KNOWN_HOSTS"
}

resolve_lease_generation() {
  local response
  if [[ "$LEASE_GENERATION" =~ ^[1-9][0-9]*$ ]]; then
    return 0
  fi
  response="$(facade_request status)" || die "lease generation query failed"
  LEASE_GENERATION="$(jq -r --arg slot "$LEASE_SLOT" --argjson epoch "$LEASE_EPOCH" '
    .pool.slots[] |
    select(.slot_id == $slot and .lease_epoch == $epoch and .state == "held") |
    .resource_generation
  ' <<<"$response")"
  [[ "$LEASE_GENERATION" =~ ^[1-9][0-9]*$ ]] \
    || die "facade returned no resource generation for the held lease"
}

lease_grant_matches_request() {
  [ -z "$LEASE_REQUESTED_SLOT" ] || [ "$LEASE_SLOT" = "$LEASE_REQUESTED_SLOT" ]
}

capacity_refusal_snapshot() {
  # Render only the bounded numeric contract; arbitrary backend error text stays private.
  jq -ce '
    (.message | split("; admission=")) as $parts | select($parts | length == 2) |
    ($parts[1] | fromjson) as $snapshot |
    ["effective_available_bytes", "reserve_bytes", "pending_vm_bytes", "pending_builder_bytes",
     "headroom_bytes", "required_bytes", "visible_available_bytes", "physical_available_bytes",
     "cgroup_headroom_bytes"] as $numbers |
    ($numbers + ["physical_available_known", "cgroup_limit_available", "limiting_source",
                 "type", "vm_count", "slot_state"]) as $allowed |
    select($snapshot | type == "object") |
    select(($snapshot | keys) - $allowed | length == 0) |
    select(all($numbers[]; . as $key | $snapshot[$key] |
      type == "number" and . >= 0 and . <= 18446744073709551615 and floor == .)) |
    select($snapshot.physical_available_known | type == "boolean") |
    select($snapshot.cgroup_limit_available | type == "boolean") |
    select($snapshot.limiting_source == "visible_meminfo" or
           $snapshot.limiting_source == "visible_cgroup" or
           $snapshot.limiting_source == "verified_physical_meminfo") |
    select(($snapshot | has("type") | not) or
           $snapshot.type == "subyard-pair" or $snapshot.type == "android-test" or $snapshot.type == "system-container") |
    select(($snapshot | has("vm_count") | not) or
           $snapshot.vm_count == 1 or $snapshot.vm_count == 2) |
    select(($snapshot | has("slot_state") | not) or $snapshot.slot_state == "provisioning") |
    $snapshot
  ' <<<"$1" 2>/dev/null
}

acquire_lease() {
  case "${SUBYARD_E2E_TIER:-}" in
    system-container)
      case "$ENVIRONMENT_TYPE" in subyard-pair|system-container) ENVIRONMENT_TYPE=system-container ;; *) die "unsupported environment on container tier" ;; esac ;;
    vm) [ "$ENVIRONMENT_TYPE" != system-container ] || die "VM tier requires a VM environment" ;;
    '') ;;
    *) die "unsupported local lease tier" ;;
  esac
  resolve_vm_count
  local client fingerprint type blob response code reason state started last_report request
  local status_response workspace_context elapsed sleep_seconds capacity_wait attempt=0 last_state='' last_reason=''
  local owner_acquired_epoch owner_expires_epoch owner_summary='' last_owner_summary=''
  local transport_rc guard_rc
  [ -n "$LEASE_REQUESTED_SLOT" ] \
    || die "an exact --slot is required before acquiring an E2E lease"
  command -v jq >/dev/null 2>&1 || die "jq is required"
  [ -n "$LOCAL_TEMP" ] || die "lease temporary directory is not initialized"
  # Periodic E2E sets a default for controllers that acquire through this client.
  local hosted_image="${SUBYARD_E2E_LEASE_IMAGE:-debian-13}"
  if [ -z "$IMAGE_REQUESTED" ] && [ "$hosted_image" != debian-13 ]; then
    allocation_option --image "$hosted_image"
  fi
  ensure_identity
  CLIENT_CONFIG="$LOCAL_TEMP/ssh_config"
  GUEST_KNOWN_HOSTS="$LOCAL_TEMP/guest_known_hosts"
  resolve_bastion_route
  GUEST_IDENTITY="$LOCAL_TEMP/lease_id_ed25519"
  ssh-keygen -q -t ed25519 -N '' -C subyard-e2e-lease -f "$GUEST_IDENTITY"
  read -r type blob _ < "$GUEST_IDENTITY.pub"
  client="$(ensure_client_id)"
  fingerprint="$(ssh-keygen -lf "$IDENTITY.pub" -E sha256 | awk '{print $2}')"
  workspace_context="$(lease_attribution)"
  IFS=$'\t' read -r LEASE_YARD LEASE_PROJECT <<<"$workspace_context"
  [ -n "$LEASE_RUN" ] || LEASE_RUN="$(new_run_id)"
  [[ "$LEASE_RUN" =~ ^[0-9a-f]{8}$ ]] || die "invalid E2E run identity"
  lane_record "$LEASE_REQUESTED_SLOT" request
  [ -n "$LEASE_PURPOSE" ] || LEASE_PURPOSE=agent-e2e
  telemetry_correlation request
  if ! status_response="$(facade_request status)"; then
    die "broker capability probe failed"
  fi
  jq -e 'type == "object" and .schema_version == 1 and .status == "ok" and
    (.capabilities | type == "array" and index("attribution-v2") != null and
      index("environment-acquire-v3") != null and index("disposable-v1") != null)' \
    <<<"$status_response" >/dev/null \
    || die "broker does not support required attribution-v2/environment-acquire-v3/disposable-v1 acquire"
  if [ -n "$VM_COUNT_REQUESTED" ]; then
    jq -e '(.capabilities // []) | index("vm-count-v1") != null' <<<"$status_response" >/dev/null \
      || die 'broker does not support explicit VM counts (vm-count-v1)'
  fi
  if [ -n "$DISK_REQUESTED" ]; then
    jq -e '(.capabilities // []) | index("disk-size-v1") != null' <<<"$status_response" >/dev/null \
      || die 'broker does not support explicit disk size (disk-size-v1)'
  fi
  # Older brokers accept only the 50GiB disk preset and no CPU or memory request.
  if [ -n "$CPU_REQUESTED$MEMORY_REQUESTED" ] || { [ -n "$DISK_REQUESTED" ] && [ "$DISK_REQUESTED" != 50GiB ]; }; then
    jq -e '(.capabilities // []) | index("shape-v1") != null' <<<"$status_response" >/dev/null \
      || die 'broker does not support custom --cpu, --memory or --disk sizes (shape-v1); update the test-vms service'
  fi
  if [ -n "$IMAGE_REQUESTED" ]; then
    jq -e '(.capabilities // []) | index("image-v1") != null' <<<"$status_response" >/dev/null \
      || die 'broker does not support explicit images (image-v1)'
  fi
  LEASE_ACQUIRE_PROTOCOL=acquire-v3
  if jq -e '(.capabilities // []) | index("process-acquire-v4") != null' <<<"$status_response" >/dev/null; then
    LEASE_ACQUIRE_PROTOCOL=acquire-v4
  fi
  # Slot contention and resource shortages share one deadline: another allocator
  # can reserve the exact slot while this caller waits for memory or disk.
  capacity_wait=$WAIT_SECONDS
  if [ "$capacity_wait" -eq 0 ] && [ -n "${SUBYARD_E2E_CAPACITY_WAIT:-}" ]; then
    [[ "$SUBYARD_E2E_CAPACITY_WAIT" =~ ^([0-9]{1,6})([sm])$ ]] || die 'SUBYARD_E2E_CAPACITY_WAIT must be a duration such as 30m or 90s'
    capacity_wait=$((10#${BASH_REMATCH[1]}))
    [ "${BASH_REMATCH[2]}" = s ] || capacity_wait=$((capacity_wait * 60))
  fi
  request="$(lease_acquire_request "$client" "$fingerprint" "$type" "$blob")"
  started=$SECONDS
  last_report=-30
  while true; do
    elapsed=$((SECONDS - started))
    if [ "$attempt" -gt 0 ] && [ "$last_state" != capacity ] && [ "$elapsed" -ge "$capacity_wait" ]; then
      printf '%s: timed out waiting for %s: state=%s reason=%s\n' "$E2E_PROGRAM" \
        "$LEASE_REQUESTED_SLOT" "$last_state" "$last_reason" >&2
      [ -z "$last_owner_summary" ] || printf '%s: %s\n' "$E2E_PROGRAM" "$last_owner_summary" >&2
      lane_record "$LEASE_REQUESTED_SLOT" refused "resource=slot" "state=$last_state"
      return 4
    fi
    attempt=$((attempt + 1))
    if [ "$LEASE_ACQUIRE_PROTOCOL" = acquire-v4 ]; then
      lease_acquire_stream "$request" || die_acquire_unknown "${LEASE_ACQUIRE_FAILURE:-stream-failed}"
      response="$ACQUIRE_RESPONSE"
    else
      transport_rc=0
      response="$(facade_request "$request")" || transport_rc=$?
      [ "$transport_rc" = 0 ] || die_acquire_unknown "transport-rc=$transport_rc"
    fi
    jq -e 'type == "object" and .schema_version == 1 and
      (.status == "ok" or .status == "error")' \
      <<<"$response" >/dev/null 2>&1 \
      || die_acquire_unknown invalid-envelope
    code="$(jq -r '.code // empty' <<<"$response")"
    if parse_lease_grant "$response"; then
      elapsed=$((SECONDS - started))
      if [ "$capacity_wait" -gt 0 ] && [ "$elapsed" -ge "$capacity_wait" ]; then
        printf '%s: deadline elapsed before the lease grant arrived; releasing %s without guest access\n' "$E2E_PROGRAM" \
          "$LEASE_REQUESTED_SLOT" >&2
        release_lease \
          || die "late lease grant could not be released safely"
        return 4
      fi
      if ! lease_grant_matches_request; then
        printf '%s: broker granted %s instead of requested %s; releasing without guest access\n' "$E2E_PROGRAM" \
          "$LEASE_SLOT" "$LEASE_REQUESTED_SLOT" >&2
        release_lease \
          || die "broker returned the wrong slot and its lease could not be released"
        die "broker returned a slot other than the exact requested slot"
      fi
      resolve_lease_generation
      telemetry_correlation held
      write_client_config
      if [ "$LEASE_ACQUIRE_PROTOCOL" = acquire-v4 ]; then
        start_lease_keeper
        finish_acquire_session || die "lease acquire handoff is unknown; cleanup required"
      fi
      printf 'E2E lease: yard=%s project=%s run=%s purpose=%s slot=%s' \
        "$LEASE_YARD" "$LEASE_PROJECT" "$LEASE_RUN" "$LEASE_PURPOSE" "$LEASE_SLOT" >&2
      printf ' type=%s vms=%s base=%s\n' "$ENVIRONMENT_TYPE" "$VM_COUNT" "$BASE_FINGERPRINT" >&2
      # The typed grant carries the lane's environment; untagged lease lines never count.
      if [[ "${SUBYARD_E2E_LANE:-}" =~ ^[0-9a-f]{32}$ ]]; then
        local measured facts='' selector
        for ((selector=1; selector<=VM_COUNT; selector++)); do
          measured="$(E2E_GUEST_TIMEOUT=30 guest "$selector" sh -ec '. /etc/os-release; printf "image=%s-%s arch=%s" "$ID" "$VERSION_ID" "$(dpkg --print-architecture)"' </dev/null)" \
            || die "could not identify the leased guest"
          [[ "$measured" =~ ^image=(debian-13|ubuntu-24\.04|ubuntu-26\.04)' arch='(amd64|arm64)$ ]] \
            && { [ -z "$facts" ] || [ "$facts" = "$measured" ]; } || die "unsupported or inconsistent leased guest identity"
          facts="$measured"
        done
        lane_record "$LEASE_SLOT" grant "type=$ENVIRONMENT_TYPE" "vms=$VM_COUNT" "base=$BASE_FINGERPRINT" "$facts"
      fi
      return 0
    fi
    if [ -n "$LEASE_ACQUIRE_PID" ]; then
      guard_rc=0
      wait "$LEASE_ACQUIRE_PID" || guard_rc=$?
      [ "$guard_rc" = 0 ] || die_acquire_unknown "refusal-guard-rc=$guard_rc"
      LEASE_ACQUIRE_PID=''
    elif [ "${LEASE_ACQUIRE_GUARD_RC:-0}" != 0 ]; then
      die_acquire_unknown "refusal-guard-rc=$LEASE_ACQUIRE_GUARD_RC"
    fi
    reason="$(jq -r '.reason // empty' <<<"$response")"
    state="$(jq -r '.state // empty' <<<"$response")"
    if [ "$code" = capacity ]; then
      jq -e '
        (keys | sort) == ["code", "message", "reason", "schema_version", "status"] and
        .schema_version == 1 and .status == "error" and .code == "capacity" and
        (.reason == "memory" or .reason == "disk") and
        (.message | type == "string" and length > 0 and length <= 1024 and test("^[^\\x00-\\x1f\\x7f]+$"))
      ' <<<"$response" >/dev/null 2>&1 \
        || die_acquire_unknown invalid-capacity-refusal
      # A validated capacity refusal confirms the broker aborted before creating guests.
      [ "$LEASE_ACQUIRE_PROTOCOL" != acquire-v4 ] || LEASE_ID=''
      elapsed=$((SECONDS - started))
      # Retry only while another request can still start before the deadline, so a
      # grant never arrives after it and the final refusal stays typed.
      if [ $((capacity_wait - elapsed)) -gt 1 ]; then
        last_state=capacity
        last_reason="$reason"
        last_owner_summary=''
        if [ "$((SECONDS - last_report))" -ge 30 ]; then
          printf '%s: waiting for %s capacity for %s; waited %s, deadline in %s\n' "$E2E_PROGRAM" \
            "$reason" "$LEASE_REQUESTED_SLOT" "$(format_duration "$elapsed")" \
            "$(format_duration $((capacity_wait - elapsed)))" >&2
          [ "$reason" != disk ] || printf '%s: reason: %s\n' "$E2E_PROGRAM" "$(jq -r .message <<<"$response")" >&2
          last_report=$SECONDS
        fi
        sleep_seconds=$((capacity_wait - elapsed - 1))
        [ "$sleep_seconds" -le 5 ] || sleep_seconds=5
        sleep "$sleep_seconds"
        continue
      fi
      printf '%s: retryable capacity refusal for %s: resource=%s; retry after resources become available\n' "$E2E_PROGRAM" \
        "$LEASE_REQUESTED_SLOT" "$reason" >&2
      lane_record "$LEASE_REQUESTED_SLOT" refused "resource=$reason"
      local admission_snapshot
      if [ "$reason" = memory ] && admission_snapshot="$(capacity_refusal_snapshot "$response")"; then
        printf '%s: memory admission=%s\n' "$E2E_PROGRAM" "$admission_snapshot" >&2
      elif [ "$reason" = disk ]; then
        printf '%s: reason: %s\n' "$E2E_PROGRAM" "$(jq -r .message <<<"$response")" >&2
      fi
      return 4
    fi
    if [ "$code" != busy ]; then
      reason="$(jq -r '.reason // .message // empty' <<<"$response")"
      # Shape refusals name every out-of-policy value and the broker's ceilings.
      [ "$reason" != invalid_shape ] || reason="$reason: $(jq -r '.message // empty' <<<"$response")"
      [ "$code" != quarantined ] || report_quarantine "$LEASE_REQUESTED_SLOT" provisioning "$LEASE_RUN" "${LEASE_EPOCH:-}"
      die "lease acquire failed (${code:-invalid_response}: ${reason:-unspecified})"
    fi
    validate_exact_busy_response "$response" \
      || die_acquire_unknown invalid-busy-refusal
    case "$state" in
      provisioning|held|draining|recovering) ;;
      *)
        [ "$state" != quarantined ] || report_quarantine "$LEASE_REQUESTED_SLOT" busy
        die "requested E2E slot $LEASE_REQUESTED_SLOT is unavailable: state=$state reason=$reason; operator action required" ;;
    esac
    owner_summary=''
    if [ "$state" = held ]; then
      owner_acquired_epoch="$(date -u -d "$(jq -r '.owner.acquired_at' <<<"$response")" +%s 2>/dev/null)" \
        || die_acquire_unknown invalid-busy-owner-acquired
      owner_expires_epoch="$(date -u -d "$(jq -r '.owner.expires_at' <<<"$response")" +%s 2>/dev/null)" \
        || die_acquire_unknown invalid-busy-owner-expires
      [ "$owner_acquired_epoch" -le "$owner_expires_epoch" ] \
        || die_acquire_unknown invalid-busy-owner-window
      owner_summary="$(jq -r '.owner | "owner=\(.yard)/\(.project) run=\(.run) purpose=\(.purpose) acquired=\(.acquired_at) expires=\(.expires_at) label=\(.display_label)"' <<<"$response")"
    fi
    last_state="$state"
    last_reason="$reason"
    last_owner_summary="$owner_summary"
    if [ "$capacity_wait" -eq 0 ]; then
      printf '%s: requested E2E slot %s is unavailable: state=%s reason=%s%s\n' "$E2E_PROGRAM" \
        "$LEASE_REQUESTED_SLOT" "$state" "$reason" "${owner_summary:+; $owner_summary}" >&2
      lane_record "$LEASE_REQUESTED_SLOT" refused "resource=slot" "state=$state"
      return 4
    fi
    elapsed=$((SECONDS - started))
    # The loop head reports an elapsed deadline with this refusal.
    [ "$elapsed" -lt "$capacity_wait" ] || continue
    if [ "$((SECONDS - last_report))" -ge 30 ]; then
      report_exact_slot_wait "$started" "$state" "$reason" "$owner_summary" "$capacity_wait"
      last_report=$SECONDS
    fi
    sleep_seconds=$((capacity_wait - elapsed))
    [ "$sleep_seconds" -le 5 ] || sleep_seconds=5
    sleep "$sleep_seconds"
  done
}

# One read of the pool error journal: SLOT|- COUNT [TIMEOUT]. Prints the ok reply.
# Any controller may read it; an existing private client ID only marks its own
# records. Returns 4 unreachable, 5 unsupported, 6 refused.
error_journal_request() {
  local slot="$1" count="$2" budget="${3:-}" client=- status response
  if [ -f "$STATE_ROOT/client-id" ] && [ ! -L "$STATE_ROOT/client-id" ]; then
    read -r client < "$STATE_ROOT/client-id" || client=-
    [[ "$client" =~ ^[0-9a-f]{32}$ ]] || client=-
  fi
  status="$(facade_request status "$budget")" || return 4
  jq -e '.schema_version == 1 and .status == "ok" and
    ((.capabilities // []) | index("error-journal-v1") != null)' <<<"$status" >/dev/null 2>&1 || return 5
  response="$(facade_request "errors-v1 $client $slot $count" "$budget")" || return 4
  jq -e '.schema_version == 1 and .status == "ok" and (.errors | type == "array")' \
    <<<"$response" >/dev/null 2>&1 || return 6
  printf '%s\n' "$response"
}

render_error_journal() {
  jq -r '.errors[] | "\(.timestamp) \(.slot_id // "-") \(.kind)"
    + (if .step then " step=\(.step)" else "" end)
    + (if .outcome then " outcome=\(.outcome)" else "" end)
    + (if .operation then " operation=\(.operation)" else "" end)
    + (if .duration_ms then " duration_ms=\(.duration_ms)" else "" end)
    + (if .recovery_attempt then " recovery_attempt=\(.recovery_attempt)" else "" end)
    + (if .incident_id then " incident_id=\(.incident_id)" else "" end)
    + (if .hold_level then " hold_level=\(.hold_level)" else "" end)
    + (if .hold_until then " hold_until=\(.hold_until)" else "" end)
    + (if .hold_reason then " hold_reason=\(.hold_reason)" else "" end)
    + (if .own then " own" else "" end)' | tr -d '\000-\010\013-\037\177'
}

# One line per slot that loop protection holds, with the operator's lift command.
render_hold_status() {
  jq -r --arg now "$(date -u +%Y-%m-%dT%H:%M:%SZ)" '
    .pool.slots[] | select((.hold_until // "") > $now) |
    "\(.slot_id) is held by loop protection until \(.hold_until) (level \(.hold_level // 0)); the operator can lift it: yard test-vms recover --slot \(.slot_id | ltrimstr("slot-") | tonumber)"' \
    <<<"$1" 2>/dev/null | tr -d '\000-\010\013-\037\177' || true
}

read_error_journal() {
  local count="$1" json_output="$2" response rc=0
  command -v jq >/dev/null 2>&1 || die 'jq is required'
  response="$(error_journal_request "${LEASE_REQUESTED_SLOT:--}" "$count")" || rc=$?
  case "$rc" in
    0) ;;
    4) die 'test environment unavailable; ask the operator to run: yard test-vms status and yard test-vms logs -n 50' ;;
    5) die 'broker does not support the error journal (error-journal-v1); operator runtime update required' ;;
    *) die 'error journal is unavailable' ;;
  esac
  if [ "$json_output" = 1 ]; then
    jq -c '.errors' <<<"$response"
  else
    render_error_journal <<<"$response"
  fi
}

# One status line about recent pool failures; never fails the status command.
render_error_summary() {
  local status="$1" response since
  jq -e '((.capabilities // []) | index("error-journal-v1") != null)' <<<"$status" >/dev/null 2>&1 || return 0
  since="$(date -u -d '24 hours ago' +%Y-%m-%dT%H:%M:%SZ)"
  if response="$(facade_request 'errors-v1 - - 200' 30)" &&
    jq -e '.status == "ok" and (.errors | type == "array")' <<<"$response" >/dev/null 2>&1; then
    jq -r --arg since "$since" --arg hint "$E2E_ERRORS_HINT" '
      [.errors[] | select(.timestamp >= $since)] as $recent |
      if ($recent | length) == 0 then "broker errors in the last 24 h: none"
      else "broker errors in the last 24 h: \($recent | length)\(if ($recent | length) >= 200 then "+" else "" end); latest: \($recent[-1].timestamp) \($recent[-1].slot_id // "-") \($recent[-1].kind); details: \($hint)"
      end' <<<"$response" | tr -d '\000-\010\013-\037\177'
  else
    printf 'broker errors: unavailable\n'
  fi
}

# Tell the agent which slot was quarantined, with which incident, and the
# command the operator runs. The incident comes from this controller's own
# journal records (the quarantine and the recovery records that follow it);
# another holder's run is never printed. Never fails.
report_quarantine() {
  local slot="$1" context="$2" run="${3:-}" epoch="${4:-}" response incident=unavailable number hold
  [[ "$slot" =~ ^slot-[0-9]{3}$ ]] || return 0
  number="$((10#${slot#slot-}))"
  if response="$(error_journal_request "$slot" 20 30 2>/dev/null)"; then
    incident="$(jq -r --arg own "${run:+1}" --arg epoch "$epoch" '
      [.errors[] | select(.incident_id) |
        select($own == "" or (.own == true and ($epoch == "" or (.lease_epoch | tostring) == $epoch)))]
      | last | .incident_id // "unavailable"' <<<"$response" 2>/dev/null)" || incident=unavailable
    # A loop-protection hold is public: the latest record that names one.
    hold="$(jq -r --arg now "$(date -u +%Y-%m-%dT%H:%M:%SZ)" '
      [.errors[] | select(.hold_until or .kind == "slot.hold_ended")] | last |
      if . != null and (.hold_until // "") > $now then .hold_until else "" end' <<<"$response" 2>/dev/null)" || hold=
  fi
  [[ "$incident" =~ ^[0-9]{20}-[0-9a-f]{16}$ ]] || incident=unavailable
  [[ "${hold:-}" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9:.]+Z$ ]] || hold=
  printf 'E2E_QUARANTINE slot=%s run=%s incident_id=%s%s\n' "$slot" "${run:--}" "$incident" "${hold:+ hold_until=$hold}" >&2
  if [ -n "$run" ]; then
    printf '%s: %s was quarantined during %s of run %s (incident %s); the broker recovers it automatically.\n' \
      "$E2E_PROGRAM" "$slot" "$context" "$run" "$incident" >&2
  else
    printf '%s: %s is quarantined (incident %s).\n' "$E2E_PROGRAM" "$slot" "$incident" >&2
  fi
  if [ -n "$hold" ]; then
    printf '%s: %s failed repeatedly and is held until %s; the operator can lift the hold with: yard test-vms recover --slot %s\n' \
      "$E2E_PROGRAM" "$slot" "$hold" "$number" >&2
  fi
  printf '%s: tell the operator and ask them to run: yard test-vms logs --slot %s\n' "$E2E_PROGRAM" "$number" >&2
}

lease_command() {
  printf '%s %s %s %s %s\n' "$1" "$LEASE_SLOT" "$LEASE_ID" "$LEASE_EPOCH" "$LEASE_CAPABILITY"
}

# One bounded release with its E2E_RELEASE evidence. Sets RELEASE_STATE to released,
# refused (RELEASE_CODE then holds the broker's refusal code) or failed (no reply).
# Only the reply's status decides success; a refusal code is display text.
RELEASE_STATE='' RELEASE_CODE=''
lease_release_request() {
  local response started=$SECONDS rc=0 message
  RELEASE_STATE=failed RELEASE_CODE=''
  printf 'E2E_RELEASE state=start duration_seconds=0 budget_seconds=180 grace_seconds=5 exit_code=0\n' >&2 || true
  if response="$(facade_request "$(lease_command release)" 180)"; then
    if jq -e 'type == "object" and .status == "ok"' <<<"$response" >/dev/null 2>&1; then
      RELEASE_STATE=released
    else
      RELEASE_STATE=refused rc=1
      RELEASE_CODE="$(jq -r '.code | strings' <<<"$response" 2>/dev/null)" || RELEASE_CODE=''
      [ -n "$RELEASE_CODE" ] || RELEASE_CODE=invalid_response
      message="$(jq -j '.message | strings' <<<"$response" 2>/dev/null | tr -c '[:print:]' ' ' | cut -c1-200)" || message=''
      printf 'E2E_RELEASE_REFUSAL code=%s message=%s\n' "$RELEASE_CODE" "${message:-unspecified}" >&2 || true
    fi
  else
    rc=$?
  fi
  printf 'E2E_RELEASE state=end duration_seconds=%s budget_seconds=180 grace_seconds=5 exit_code=%s\n' \
    "$((SECONDS - started))" "$rc" >&2 || true
  lane_record "$LEASE_SLOT" release "exit_code=$rc"
}

# Diagnostics only: after a foreground refused release, print this lease's own broker
# events (the failing step, its error and timing) into the caller's log. Never changes
# the outcome; each read is bounded.
release_refusal_events() {
  local response generation=null
  [ "$RELEASE_STATE" = refused ] && [ "$RELEASE_CODE" != lease_lost ] || return 0
  [[ "$LEASE_SLOT" =~ ^slot-[0-9]+$ && "$LEASE_EPOCH" =~ ^[0-9]+$ ]] || return 1
  [[ ! "$LEASE_GENERATION" =~ ^[1-9][0-9]*$ ]] || generation="$LEASE_GENERATION"
  response="$(agent_log_request logs-v1 "$LEASE_SLOT 30" 30)" \
    && jq -e '.events | type == "array"' <<<"$response" >/dev/null 2>&1 \
    || { printf 'E2E_RELEASE_EVENT unavailable slot=%s\n' "$LEASE_SLOT" >&2; return 1; }
  # Only this lease: its epoch, and its generation when both sides carry one.
  jq -r --argjson epoch "$LEASE_EPOCH" --argjson generation "$generation" '
    [.events[] | select(.lease_epoch == $epoch and
      ($generation == null or .resource_generation == null or .resource_generation == $generation))] as $own
    | if ($own | length) == 0 then "E2E_RELEASE_EVENT none lease_epoch=\($epoch)" else
        $own[] | "E2E_RELEASE_EVENT kind=\(.kind) at=\(.timestamp)"
          + (if .duration_ms then " duration_ms=\(.duration_ms)" else "" end)
          + (if .incident_id then " incident_id=\(.incident_id)" else "" end)
          + (if .error then "\n" + (.error | split("\n") | map("  | " + .) | join("\n")) else "" end)
      end' <<<"$response" | tr -d '\000-\010\013-\037\177' >&2
}

release_lease() {
  local released_slot="$LEASE_SLOT" released_run="$LEASE_RUN"
  [ -n "$LEASE_ID" ] || return 0
  lease_release_request
  case "$RELEASE_STATE" in
    released) ;;
    failed)
      printf '%s: release failed for slot=%s run=%s\n' "$E2E_PROGRAM" "$released_slot" "$released_run" >&2
      return 1 ;;
    *)
      printf '%s: release rejected for slot=%s run=%s (%s)\n' "$E2E_PROGRAM" \
        "$released_slot" "$released_run" "$RELEASE_CODE" >&2
      release_refusal_events || true
      [ "$RELEASE_CODE" != quarantined ] || report_quarantine "$released_slot" release "$released_run" "$LEASE_EPOCH"
      return 1 ;;
  esac
  LEASE_ID=""
  printf 'E2E lease released: slot=%s run=%s\n' "$released_slot" "$released_run" >&2
}

# Exit-path cleanup of whatever an acquire reached: a reservation whose grant never
# arrived stays unconfirmed, a held lease is released and the acquire session ends.
abandon_acquired_lease() {
  local failed=0
  if [ -n "$LEASE_ACQUIRE_PID" ] && [ -z "$LEASE_ID" ]; then
    printf '%s: acquire cleanup remains unconfirmed: slot=%s run=%s\n' "$E2E_PROGRAM" "$LEASE_REQUESTED_SLOT" "$LEASE_RUN" >&2
    failed=1
  fi
  release_lease || failed=1
  if [ -n "$LEASE_ACQUIRE_PID" ]; then
    kill "$LEASE_ACQUIRE_PID" >/dev/null 2>&1 || true
    wait "$LEASE_ACQUIRE_PID" >/dev/null 2>&1 || true
    LEASE_ACQUIRE_PID=''
  fi
  return "$failed"
}

lease_process_identity() {
  local stat
  local -a fields=()
  [[ "$1" =~ ^[1-9][0-9]*$ ]] || return 1
  IFS= read -r stat 2>/dev/null < "/proc/$1/stat" || return 1
  # The command name may contain spaces and ')'; fields after its last ')' are fixed.
  read -r -a fields <<<"${stat##*) }"
  [ "${fields[0]:-Z}" != Z ] && [ "${fields[0]:-X}" != X ] \
    && [[ "${fields[19]:-}" =~ ^[0-9]+$ && "${fields[1]:-}" =~ ^[0-9]+$ ]] || return 1
  if [ "$#" = 2 ]; then
    printf -v "$2" '%s:%s' "${fields[19]}" "${fields[1]}"
  else
    printf '%s:%s\n' "${fields[19]}" "${fields[1]}"
  fi
}

lease_keeper_owner_alive() {
  local current_identity
  # Keeper loops run under a TERM trap; Bash can lose or misparse that trap when TERM
  # lands in a command substitution, so these loops read state without substitutions.
  lease_process_identity "$owner_pid" current_identity \
    && [ "$current_identity" = "$owner_identity" ] \
    && lease_process_identity "$requester_pid" current_identity \
    && [ "$current_identity" = "$requester_identity" ]
}

lease_keeper_wait() {
  while kill -0 "$keeper_job_pid" >/dev/null 2>&1; do
    lease_keeper_owner_alive || return 1
    sleep 1 &
    keeper_timer_pid=$!
    wait "$keeper_timer_pid" 2>/dev/null || return 1
    keeper_timer_pid=''
  done
  lease_keeper_owner_alive
}

lease_keeper() {
  local owner_pid="$1" owner_identity="$2" requester_pid="$3" requester_identity="$4"
  local response_file keeper_timer_pid='' keeper_job_pid='' renew_rc=0
  # Separate background process groups let cleanup close every transport descendant's streams.
  set -m
  response_file="$(mktemp "${LOCAL_TEMP:?lease keeper requires local temporary storage}/.subyard-lease-renew.XXXXXX")"
  trap 'lease_keeper_stop_jobs; rm -f "$response_file"' EXIT
  trap 'exit 0' INT TERM
  # Exit the background child directly, keeping local PIDs in scope for its EXIT trap.
  while true; do
    lease_keeper_owner_alive || exit 0
    sleep 300 &
    keeper_job_pid=$!
    lease_keeper_wait || exit 0
    wait "$keeper_job_pid" 2>/dev/null || exit 0
    keeper_job_pid=''
    lease_keeper_owner_alive || exit 0
    # SSH toggles inherited stdio flags; renewal must not make payload output nonblocking.
    (set +m; facade_request "$(lease_command renew)" || exit "$?") > "$response_file" 2>/dev/null &
    keeper_job_pid=$!
    lease_keeper_wait || exit 0
    renew_rc=0
    wait "$keeper_job_pid" 2>/dev/null || renew_rc=$?
    keeper_job_pid=''
    if [ "$renew_rc" != 0 ] ||
      ! jq -es 'map(.status // empty) == ["ok"]' "$response_file" >/dev/null; then
      [ -z "$LEASE_KEEPER_LOG" ] \
        || printf '%(%s)T\tfailure\n' -1 >> "$LEASE_KEEPER_LOG"
      printf '%s: lease lost; stopping payload transport\n' "$E2E_PROGRAM" >&2
      lease_keeper_owner_alive && kill -TERM "$owner_pid" >/dev/null 2>&1 || true
      exit 1
    fi
    [ -z "$LEASE_KEEPER_LOG" ] \
      || printf '%(%s)T\tok\n' -1 >> "$LEASE_KEEPER_LOG"
  done
}

start_lease_keeper() {
  [ -z "$LEASE_KEEPER_PID" ] || return 0
  if [ "$LEASE_KEEPER_MODE" = handle ]; then
    start_handle_keeper
    return
  fi
  local owner_pid="$BASHPID" owner_identity requester_pid requester_identity
  owner_identity="$(lease_process_identity "$owner_pid")" \
    || die 'cannot identify lease-owning wrapper'
  requester_pid="${owner_identity#*:}"
  [ "$requester_pid" -gt 1 ] \
    && requester_identity="$(lease_process_identity "$requester_pid")" \
    || die 'cannot identify lease requester'
  if [ -n "$LOCAL_TEMP" ]; then
    LEASE_KEEPER_LOG="$LOCAL_TEMP/lease-keeper.tsv"
    : > "$LEASE_KEEPER_LOG"
    chmod 0600 "$LEASE_KEEPER_LOG"
    printf '%s\tstarted\n' "$(date +%s)" >> "$LEASE_KEEPER_LOG"
  fi
  lease_keeper "$owner_pid" "$owner_identity" "$requester_pid" "$requester_identity" &
  LEASE_KEEPER_PID=$!
}

write_client_config() {
  local temp
  temp="$(mktemp "$STATE_ROOT/.ssh-config.XXXXXX")"
  render_client_config > "$temp"
  chmod 0600 "$temp"
  mv -f "$temp" "$CLIENT_CONFIG"
}

valid_ipv4() {
  local address="$1" octet
  local -a octets=()
  IFS=. read -r -a octets <<<"$address"
  [ "${#octets[@]}" -eq 4 ] || return 1
  for octet in "${octets[@]}"; do
    [[ "$octet" =~ ^[0-9]+$ ]] && [ "$octet" -le 255 ] || return 1
  done
}

verify_boundary() {
  [ "$ENVIRONMENT_TYPE" = subyard-pair ] || die "--verify-boundary requires subyard-pair"
  local before after output vm pty_log transfer_log probe expected_hash actual_hash rc
  local -a requested=()
  before="$(facade_request status | jq -c --arg slot "$LEASE_SLOT" '
    [.pool.slots[] | select(.slot_id == $slot) |
      {slot_id, resource_generation, lease_epoch, state, display_label, purpose}]
  ')" || die "cannot read lease pool status"
  [ "$(jq 'length' <<<"$before")" = 1 ] \
    || die "current lease slot is absent from pool status"

  for probe in id 'sudo -n id' 'incus list' \
    'cat /var/lib/subyard/test-vms/worker-key' \
    '/usr/local/libexec/subyard/test-vms-worker arbitrary-command'; do
    read -r -a requested <<<"$probe"
    output="$(ssh -F "$CLIENT_CONFIG" -T subyard-e2e-bastion -- "${requested[@]}" </dev/null)" \
      || die "forced facade probe failed"
    [ "$(jq -r '.code // empty' <<<"$output")" = invalid_request ] \
      || { printf '%s: bastion did not reject a requested L1 command\n' "$E2E_PROGRAM" >&2; return 1; }
  done

  pty_log="$(mktemp "$STATE_ROOT/.pty-probe.XXXXXX")"
  LC_ALL=C ssh -vv -F "$CLIENT_CONFIG" -tt subyard-e2e-bastion -- id </dev/null \
    > /dev/null 2> "$pty_log" || true
  grep -Fq 'PTY allocation request failed' "$pty_log" \
    || { rm -f "$pty_log"; printf '%s: bastion did not reject a PTY request\n' "$E2E_PROGRAM" >&2; return 1; }
  rm -f "$pty_log"

  for probe in sftp scp; do command -v "$probe" >/dev/null 2>&1 || die "$probe is required"; done
  transfer_log="$(mktemp "$STATE_ROOT/.transfer-probe.XXXXXX")"
  if sftp -F "$CLIENT_CONFIG" -b /dev/null subyard-e2e-bastion \
    </dev/null > /dev/null 2> "$transfer_log"; then
    rm -f "$transfer_log"
    printf '%s: bastion allowed SFTP\n' "$E2E_PROGRAM" >&2
    return 1
  fi
  probe="$(mktemp "$STATE_ROOT/.scp-probe.XXXXXX")"
  printf 'synthetic transfer probe\n' > "$probe"
  if scp -F "$CLIENT_CONFIG" -q "$probe" subyard-e2e-bastion:/tmp/subyard-e2e-agent-forbidden \
    </dev/null > /dev/null 2> "$transfer_log"; then
    rm -f "$probe" "$transfer_log"
    printf '%s: bastion allowed SCP\n' "$E2E_PROGRAM" >&2
    return 1
  fi
  rm -f "$probe" "$transfer_log"

  if ssh -F "$CLIENT_CONFIG" -T -o User=dev subyard-e2e-bastion -- true \
    </dev/null >/dev/null 2>&1; then
    printf '%s: agent identity unexpectedly logged in as L1 dev\n' "$E2E_PROGRAM" >&2
    return 1
  fi
  if ssh -F "$CLIENT_CONFIG" -T -W 127.0.0.1:22 subyard-e2e-bastion \
    </dev/null >/dev/null 2>&1; then
    printf '%s: bastion allowed an unlisted forwarding target\n' "$E2E_PROGRAM" >&2
    return 1
  fi

  for ((vm=1; vm<=VM_COUNT; vm++)); do
    [ "$(guest "$vm" sudo -n id -u </dev/null)" = 0 ] \
      || { printf '%s: VM%s direct SSH/passwordless sudo failed\n' "$E2E_PROGRAM" "$vm" >&2; return 1; }
    expected_hash="$(printf '\0subyard-binary-stdin\377' | sha256sum | awk '{print $1}')"
    actual_hash="$(printf '\0subyard-binary-stdin\377' | guest "$vm" sha256sum | awk '{print $1}')"
    [ "$actual_hash" = "$expected_hash" ] \
      || { printf '%s: VM%s binary stdin changed in transport\n' "$E2E_PROGRAM" "$vm" >&2; return 1; }
    set +e
    printf 'exit 23\n' | guest "$vm" /bin/sh -s >/dev/null 2>&1
    rc=$?
    set -e
    [ "$rc" = 23 ] \
      || { printf '%s: VM%s SSH exit status changed (%s)\n' "$E2E_PROGRAM" "$vm" "$rc" >&2; return 1; }
    if printf '%s\n' \
      'set -eu' \
      'if timeout 3 bash -c "</dev/tcp/$1/22" 2>/dev/null; then exit 42; fi' \
      | ssh -F "$CLIENT_CONFIG" -T "e2e-vm-$vm" -- sudo -n bash -s -- "$BASTION_HOSTNAME"; then
      :
    else
      case "$?" in
        42) printf '%s: VM%s root can reach L1 SSH management\n' "$E2E_PROGRAM" "$vm" >&2; return 1 ;;
        *) printf '%s: VM%s L1-isolation probe failed unexpectedly\n' "$E2E_PROGRAM" "$vm" >&2; return 1 ;;
      esac
    fi
  done

  after="$(facade_request status | jq -c --arg slot "$LEASE_SLOT" '
    [.pool.slots[] | select(.slot_id == $slot) |
      {slot_id, resource_generation, lease_epoch, state, display_label, purpose}]
  ')" || die "post-probe lease pool status failed"
  [ "$after" = "$before" ] \
    || { printf '%s: boundary probes changed allocation state\n' "$E2E_PROGRAM" >&2; return 1; }
  ok "VM SSH works; L1 commands, PTY, transfers, dev login, forwarding and guest return paths are blocked"
}

guest() {
  local vm="$1" command; shift
  [ "$ENVIRONMENT_TYPE" != system-container ] || set -- env SHIFT_MODE=acl "$@"
  command="$(quote_ssh_command "$@")"
  if [ -n "${E2E_GUEST_TIMEOUT:-}" ]; then
    timeout --signal=TERM --kill-after=5 "$E2E_GUEST_TIMEOUT" ssh -F "$CLIENT_CONFIG" -T "e2e-vm-$vm" -- "$command"
  else
    ssh -F "$CLIENT_CONFIG" -T "e2e-vm-$vm" -- "$command"
  fi
}

quote_ssh_command() {
  local argument quoted command=''
  [ "$#" -gt 0 ] || return 1
  for argument in "$@"; do
    printf -v quoted '%q' "$argument"
    command+="${command:+ }$quoted"
  done
  printf '%s\n' "$command"
}

set_requested_slot() {
  local value="$1" source="${2:---slot}"
  [[ "$value" =~ ^[1-9][0-9]{0,2}$ ]] \
    || die "$source needs a number from 1 to 999"
  printf -v LEASE_REQUESTED_SLOT 'slot-%03d' "$((10#$value))"
}

# Route selectors of every command line. The caller shifts two words.
route_option() {
  case "$1" in
    --owner) [ "$#" -ge 2 ] && [ -z "$E2E_OWNER" ] || die '--owner requires one owner ID'; E2E_OWNER="$2" ;;
    --pool) [ "$#" -ge 2 ] && [ -z "$E2E_POOL" ] || die '--pool requires one pool ID'; E2E_POOL="$2" ;;
    --yard) [ "$#" -ge 2 ] || die '--yard needs a yard name'; E2E_YARD="$2"; E2E_LEGACY_ROUTE=1 ;;
  esac
}

# Allocation options of every lease-taking command line. The caller shifts two words.
allocation_option() {
  case "$1" in
    --slot)
      [ "$#" -ge 2 ] || die '--slot needs a number from 1 to 999'
      [ -z "$LEASE_REQUESTED_SLOT" ] || die '--slot may be specified only once'
      set_requested_slot "$2" --slot ;;
    --type) [ "$#" -ge 2 ] || die '--type needs subyard-pair, system-container or android-test'; ENVIRONMENT_TYPE="$2" ;;
    --image)
      [ "$#" -ge 2 ] && [ -z "$IMAGE_REQUESTED" ] || die '--image requires one image'
      case "$2" in debian-13|ubuntu-24.04|ubuntu-26.04) IMAGE_REQUESTED="$2" ;; *) die '--image must be debian-13, ubuntu-24.04 or ubuntu-26.04' ;; esac ;;
    --disk | --memory)
      [ "$#" -ge 2 ] || die "$1 needs a size such as 50GiB"
      [[ "$2" =~ ^[1-9][0-9]*(MiB|GiB)$ ]] || die "$1 must be a size in MiB or GiB, such as 50GiB"
      if [ "$1" = --disk ]; then
        [ -z "$DISK_REQUESTED" ] || die '--disk may be specified only once'
        DISK_REQUESTED="$2"
      else
        [ -z "$MEMORY_REQUESTED" ] || die '--memory may be specified only once'
        MEMORY_REQUESTED="$2"
      fi ;;
    --cpu)
      [ "$#" -ge 2 ] || die '--cpu needs a vCPU count'
      [ -z "$CPU_REQUESTED" ] || die '--cpu may be specified only once'
      [[ "$2" =~ ^[1-9][0-9]*$ ]] || die '--cpu must be a positive integer'
      CPU_REQUESTED="$2" ;;
    --vm-count)
      [ "$#" -ge 2 ] || die '--vm-count needs 1 or 2'
      [ -z "$VM_COUNT_REQUESTED" ] || die '--vm-count may be specified only once'
      case "$2" in 1|2) VM_COUNT_REQUESTED="$2" ;; *) die '--vm-count must be 1 or 2' ;; esac ;;
  esac
}

# Resolve the trusted owner publication unless an explicit rollout route was selected.
resolve_service_selection() {
  local mode="$1" service_route _runtime_uuid route_generation
  # A host whose installed release predates service registration has no owner route yet.
  if [ "$E2E_LEGACY_ROUTE" = 0 ] && [ -n "${SUBYARD_E2E_ROLLOUT_YARD:-}" ] \
    && [ -z "$E2E_OWNER" ] && [ -z "$E2E_POOL" ]; then
    E2E_YARD="$SUBYARD_E2E_ROLLOUT_YARD"
    E2E_LEGACY_ROUTE=1
  fi
  if [ "$E2E_LEGACY_ROUTE" = 0 ] && [ "$mode" != prepare ]; then
    service_route="$(python3 "$CLIENT_DIR/service-route.py" \
      --registry "${SUBYARD_E2E_ROUTE_REGISTRY:-/var/lib/subyard/e2e-routes}" \
      --owner "$E2E_OWNER" --pool "$E2E_POOL")" || die 'test environment unavailable: owner service resolution failed'
    IFS=$'\t' read -r E2E_OWNER E2E_POOL E2E_YARD E2E_SERVICE_GENERATION _runtime_uuid route_generation <<< "$service_route"
    [[ "$route_generation" =~ ^\.route-[A-Za-z0-9_-]+$ ]] || die 'test environment unavailable: unsafe service route generation'
    E2E_CAPTURED_ROUTE_DIRECTORY="${SUBYARD_E2E_ROUTE_REGISTRY:-/var/lib/subyard/e2e-routes}/$E2E_YARD/$route_generation"
  elif [ "$E2E_LEGACY_ROUTE" = 1 ] && { [ -n "$E2E_OWNER" ] || [ -n "$E2E_POOL" ]; }; then
    die '--yard cannot be combined with --owner or --pool'
  fi
}

# Attribution without a Subyard checkout: the yard name from the installed guest facts
# and an explicit or yard-named project label. These are display fields only.
client_attribution() {
  local facts=/etc/subyard/guest-runtime.json yard=unknown name project="$CLIENT_PROJECT"
  if [ "${SUBYARD_E2E_TEST_MODE:-}" = 1 ] && [ -n "${SUBYARD_E2E_GUEST_FACTS:-}" ]; then
    facts="$SUBYARD_E2E_GUEST_FACTS"
  fi
  if [ -f "$facts" ] && [ -r "$facts" ] \
    && name="$(jq -r '.target.yard.name // empty' "$facts" 2>/dev/null)" \
    && safe_attribution_yard "$name"; then
    yard="$name"
  fi
  [ -n "$project" ] || project="$yard"
  safe_project_name "$project" || die "--project must be a safe project label"
  printf '%s\t%s\n' "$yard" "$project"
}

parse_client_duration() {
  local value="$1" option="$2" number
  [[ "$value" =~ ^([0-9]{1,6})([smh])$ ]] || die "$option needs a duration such as 90s, 20m or 2h"
  number=$((10#${BASH_REMATCH[1]}))
  case "${BASH_REMATCH[2]}" in m) number=$((number * 60)) ;; h) number=$((number * 3600)) ;; esac
  printf '%s\n' "$number"
}

# --- Session lease handles ------------------------------------------------------
# A handle keeps one lease across separate client invocations. Its private directory
# holds the captured route, the ephemeral guest key and:
#   lease.json    lease credentials; removing or replacing it ends the handle
#   activity      its mtime is the last exec; active.lock is held shared while one runs
#   keeper.ready  PID and start time of the detached keeper; keeper.log has its events
#   lost          the keeper gave the lease up; only release remains
# The keeper renews only while it is alive and that exact lease.json exists.

HANDLE_BASE="$STATE_BASE/handles"
HANDLE_DIRECTORY=""
HANDLE_IDLE_SECONDS=1200
# A failed idle release is retried this many times before the keeper gives up the
# lease to broker expiry.
HANDLE_IDLE_RELEASE_ATTEMPTS=3

handle_directory() {
  [[ "$1" =~ ^[0-9a-f]{8}$ ]] || die "invalid lease handle '$1'"
  printf '%s/%s\n' "$HANDLE_BASE" "$1"
}

handle_lease_identity() { stat -c '%d:%i' "$1/lease.json" 2>/dev/null; }

# Exit 0 while process $1 is the one that started at $2.
process_started_at() {
  local identity
  identity="$(lease_process_identity "$1")" && [ "${identity%%:*}" = "$2" ]
}

handle_keeper_running() {
  local pid start
  read -r pid start < "$1/keeper.ready" 2>/dev/null && process_started_at "$pid" "$start"
}

# Exit 0 while an exec holds the handle's shared activity lock.
handle_in_use() {
  local fd rc=1
  exec {fd}<"$1/active.lock" || return 1
  flock -x -n "$fd" || rc=0
  exec {fd}>&-
  return "$rc"
}

write_handle_state() {
  local dir="$HANDLE_DIRECTORY" temp
  # The handle keeps its own pin; a later publication cannot change this lease's route.
  cat -- "$BASTION_KNOWN_HOSTS" > "$dir/bastion_known_hosts"
  chmod 0600 "$dir/bastion_known_hosts"
  BASTION_KNOWN_HOSTS="$dir/bastion_known_hosts"
  write_client_config
  touch -- "$dir/activity" "$dir/active.lock" "$dir/release.lock" "$dir/keeper.lock"
  temp="$(mktemp "$dir/.lease.XXXXXX")"
  jq -n \
    --arg handle "$LEASE_RUN" --arg slot "$LEASE_SLOT" --arg generation "$LEASE_GENERATION" \
    --arg lease_id "$LEASE_ID" --arg epoch "$LEASE_EPOCH" --arg capability "$LEASE_CAPABILITY" \
    --arg yard "$LEASE_YARD" --arg project "$LEASE_PROJECT" --arg purpose "$LEASE_PURPOSE" \
    --arg type "$ENVIRONMENT_TYPE" --argjson vm_count "$VM_COUNT" \
    --arg cpu "$GRANT_CPU_PER_VM" --arg memory "$GRANT_MEMORY_PER_VM" --arg disk "$GRANT_DISK_PER_VM" \
    --arg base "$BASE_FINGERPRINT" --argjson idle "$HANDLE_IDLE_SECONDS" \
    --arg acquired "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
    --arg owner "$E2E_OWNER" --arg pool "$E2E_POOL" --arg route_yard "$E2E_YARD" \
    --arg service_generation "$E2E_SERVICE_GENERATION" --arg state_root "$STATE_ROOT" \
    --arg identity "$IDENTITY" --arg hostname "$BASTION_HOSTNAME" --arg port "$BASTION_PORT" \
    --arg alias "$BASTION_HOST_KEY_ALIAS" --arg user "$BASTION_USER" --arg data_user "$DATA_USER" \
    '{schema_version:1, handle:$handle, slot:$slot, resource_generation:$generation,
      lease_id:$lease_id, lease_epoch:$epoch, capability:$capability, yard:$yard, project:$project,
      purpose:$purpose, type:$type, vm_count:$vm_count, cpu_per_vm:$cpu, memory_per_vm:$memory,
      disk_per_vm:$disk, base_fingerprint:$base, idle_seconds:$idle, acquired_at:$acquired,
      route:{owner:$owner, pool:$pool, yard:$route_yard, service_generation:$service_generation,
        state_root:$state_root, identity:$identity, hostname:$hostname, port:$port,
        host_key_alias:$alias, user:$user, data_user:$data_user}}' > "$temp"
  chmod 0600 "$temp"
  mv -f -- "$temp" "$dir/lease.json"
}

load_handle() {
  local dir="$1" fields end=''
  [ -d "$dir" ] && [ ! -L "$dir" ] && [ -f "$dir/lease.json" ] && [ ! -L "$dir/lease.json" ] || return 1
  # The unit separator keeps empty fields, such as an unpublished owner, in place.
  fields="$(jq -r 'select(.schema_version == 1 and (.vm_count == 1 or .vm_count == 2) and
      (.idle_seconds | type == "number" and . >= 1)) |
    [.handle, .slot, .resource_generation, .lease_id, .lease_epoch, .capability, .yard,
     .project, .purpose, .type, (.vm_count | tostring), (.idle_seconds | tostring),
     .route.owner, .route.pool, .route.yard, .route.service_generation, .route.state_root,
     .route.identity, .route.hostname, .route.port, .route.host_key_alias, .route.user,
     .route.data_user, "end"] | map(tostring) | join("\u001f")' "$dir/lease.json" 2>/dev/null)" || return 1
  IFS=$'\x1f' read -r LEASE_RUN LEASE_SLOT LEASE_GENERATION LEASE_ID LEASE_EPOCH LEASE_CAPABILITY \
    LEASE_YARD LEASE_PROJECT LEASE_PURPOSE ENVIRONMENT_TYPE VM_COUNT HANDLE_IDLE_SECONDS \
    E2E_OWNER E2E_POOL E2E_YARD E2E_SERVICE_GENERATION STATE_ROOT IDENTITY BASTION_HOSTNAME \
    BASTION_PORT BASTION_HOST_KEY_ALIAS BASTION_USER DATA_USER end <<<"$fields"
  [ "$end" = end ] || return 1
  [[ "$LEASE_SLOT" =~ ^slot-[0-9]{3}$ && "$LEASE_ID" =~ ^[0-9a-f]+$ \
    && "$LEASE_EPOCH" =~ ^[1-9][0-9]*$ && "$LEASE_CAPABILITY" =~ ^[0-9a-f]+$ \
    && "$LEASE_RUN" = "${dir##*/}" ]] || return 1
  HANDLE_DIRECTORY="$dir"
  LOCAL_TEMP="$dir"
  E2E_ROUTE_CAPTURED=1
  BASTION_KNOWN_HOSTS="$dir/bastion_known_hosts"
  GUEST_IDENTITY="$dir/lease_id_ed25519"
  GUEST_KNOWN_HOSTS="$dir/guest_known_hosts"
  CLIENT_CONFIG="$dir/ssh_config"
}

remove_handle_directory() (
  local dir="$1" reason="${2:-}" fd
  [ "$dir" = "$HANDLE_BASE/${dir##*/}" ] && [[ "${dir##*/}" =~ ^[0-9a-f]{8}$ ]] && [ ! -L "$dir" ] || return 1
  # Retire the credentials first: a keeper treats a missing lease file as the end of its lease.
  rm -f -- "$dir/lease.json" || return 1
  [ -e "$dir" ] || return 0
  # Idle release is run by the keeper itself and already holds this lock.
  if [ "$reason" != idle ] && [ -e "$dir/keeper.lock" ]; then
    exec {fd}<"$dir/keeper.lock" || return 1
    flock -x -w 30 "$fd" || {
      printf '%s: could not wait for the keeper of handle %s to exit (30s lock deadline)\n' \
        "$E2E_PROGRAM" "${dir##*/}" >&2
      return 1
    }
  fi
  if ! find "$dir" -depth -ignore_readdir_race -delete || [ -e "$dir" ] || [ -L "$dir" ]; then
    printf '%s: could not remove the directory for lease handle %s\n' "$E2E_PROGRAM" "${dir##*/}" >&2
    return 1
  fi
)

# Release the loaded handle's lease once. Returns 0 when the broker released it or it
# had already ended; the handle is then removed. A failed release keeps the handle.
release_handle() {
  local dir="$HANDLE_DIRECTORY" reason="$1" fd rc=0
  local -a lock_options=(-x)
  if ! { exec {fd}<"$dir/release.lock"; } 2>/dev/null; then
    # A previous cleanup may already have removed the lock from a retired handle.
    if [ "$reason" = explicit ] && [ ! -e "$dir/lease.json" ]; then
      remove_handle_directory "$dir"
      return
    fi
    printf '%s: cannot open the release lock for handle %s\n' "$E2E_PROGRAM" "${dir##*/}" >&2
    return 1
  fi
  # Foreground release waits for the keeper while holding the release lock.
  [ "$reason" != idle ] || lock_options+=(-n -E 75)
  flock "${lock_options[@]}" "$fd" || rc=$?
  if [ "$rc" = 0 ] && [ -f "$dir/lease.json" ]; then
    lease_release_request
    case "$RELEASE_STATE:$RELEASE_CODE" in
      released:*) printf 'E2E lease released: handle=%s slot=%s reason=%s\n' "$LEASE_RUN" "$LEASE_SLOT" "$reason" >&2 ;;
      refused:lease_lost) printf 'E2E lease had already ended: handle=%s slot=%s\n' "$LEASE_RUN" "$LEASE_SLOT" >&2 ;;
      failed:*)
        printf '%s: release failed for handle=%s slot=%s; the handle is kept, retry release\n' \
          "$E2E_PROGRAM" "$LEASE_RUN" "$LEASE_SLOT" >&2
        rc=1 ;;
      *)
        printf '%s: release rejected for handle=%s slot=%s (%s)\n' \
          "$E2E_PROGRAM" "$LEASE_RUN" "$LEASE_SLOT" "$RELEASE_CODE" >&2
        rc=1 ;;
    esac
  fi
  if [ "$rc" = 0 ]; then
    remove_handle_directory "$dir" "$reason" || rc=1
  fi
  exec {fd}>&-
  return "$rc"
}

# --- Handle keeper ----------------------------------------------------------------
# The handle_keeper_* steps read the locals of handle_keeper_main.

handle_mark_lost() {
  printf '%s\t%s\n' "$(date +%s)" "$1" >> "$dir/keeper.log"
  date -u +%Y-%m-%dT%H:%M:%SZ > "$dir/lost"
}

# Ownership of the lease: this exact handle and this live keeper. An orphaned keeper
# or renewal, whose handle was released or replaced or whose keeper died, has neither.
handle_keeper_owns() {
  [ "$(handle_lease_identity "$dir")" = "$lease_identity" ] && process_started_at "$keeper_pid" "$keeper_start"
}

# One renewal, run as its own process group. It sends only while the keeper owns the
# lease and kills its whole group once that ends or after a minute, so no transport
# outlives the ownership it started with and completes a renewal.
handle_renew_transport() {
  local transport deadline=$((SECONDS + 60))
  handle_keeper_owns || exit 75
  facade_request "$(lease_command renew)" &
  transport=$!
  while kill -0 "$transport" 2>/dev/null; do
    handle_keeper_owns && [ "$SECONDS" -lt "$deadline" ] || kill -KILL 0
    sleep 0.2
  done
  wait "$transport"
}

handle_keeper_renew() {
  local rc=0 status
  (set +m; handle_renew_transport) > "$dir/.renew-response" 2>/dev/null &
  wait "$!" 2>/dev/null || rc=$?
  handle_keeper_owns || exit 0
  status="$(jq -r 'if type == "object" then (.status // "") else "" end' "$dir/.renew-response" 2>/dev/null)"
  if [ "$rc" = 0 ] && [ "$status" = ok ]; then
    printf '%s\tok\n' "$(date +%s)" >> "$dir/keeper.log"
    last_ok=$SECONDS
    next_renew=$((SECONDS + renew_seconds))
  elif [ "$status" = error ]; then
    # An explicit broker rejection: the lease is no longer current.
    handle_mark_lost renew-rejected
    exit 1
  elif [ $((SECONDS - last_ok + retry_seconds)) -lt "$stale_seconds" ]; then
    # A transport failure or timeout: retry while the lease is safely unexpired.
    printf '%s\trenew-retry\n' "$(date +%s)" >> "$dir/keeper.log"
    next_renew=$((SECONDS + retry_seconds))
  else
    handle_mark_lost renew-unconfirmed
    exit 1
  fi
}

# Release the lease once no exec has used the handle for its idle limit.
handle_keeper_idle() {
  local fd now last rc=0
  [ "$SECONDS" -ge "$next_idle_release" ] || return 0
  exec {fd}<"$dir/active.lock" || exit 1
  # A running exec holds this lock shared and counts as activity.
  if flock -x -n "$fd"; then
    now="$(date +%s)"
    last="$(stat -c %Y "$dir/activity" 2>/dev/null || printf 0)"
    if [ $((now - last)) -ge "$HANDLE_IDLE_SECONDS" ]; then
      printf '%s\tidle-release\n' "$now" >> "$dir/keeper.log"
      release_handle idle || rc=$?
      case "$rc" in
        0) exit 0 ;;
        75) ;; # Foreground release is in progress.
        *)
          [ -f "$dir/lease.json" ] || exit "$rc"
          idle_failures=$((idle_failures + 1))
          if [ "$idle_failures" -ge "$HANDLE_IDLE_RELEASE_ATTEMPTS" ]; then
            # Stop renewing; the broker's expiry then reclaims the slot.
            handle_mark_lost idle-release-abandoned
            exit 1
          fi
          # Renewal continues; retry the release after a pause.
          next_idle_release=$((SECONDS + retry_seconds)) ;;
      esac
    fi
  fi
  exec {fd}>&-
}

# The detached keeper of one handle: renews while it owns the lease and releases it
# after the idle limit. Cadence: renewal period, pause before retrying a failed
# transport or idle release, and how long after the last confirmed renewal transport
# failures are retried (below the broker's 20-minute expiry).
handle_keeper_main() {
  local dir="${1:-}" lease_identity keeper_pid="$BASHPID" keeper_start
  local renew_seconds=300 retry_seconds=60 stale_seconds=900
  local next_renew last_ok=$SECONDS next_idle_release=0 idle_failures=0
  [ "$#" -eq 1 ] || exit 2
  set +e
  # Job control gives each renewal its own process group.
  set -m
  # INT and TERM keep their default action: the keeper has no exit cleanup, and a trapped
  # signal that lands in a command substitution can be lost or misparsed by Bash.
  exec 9<"$dir/keeper.lock" || exit 1
  flock -n 9 || exit 0
  load_handle "$dir" || exit 0
  lease_identity="$(handle_lease_identity "$dir")" || exit 0
  keeper_start="$(lease_process_identity "$keeper_pid")" || exit 1
  keeper_start="${keeper_start%%:*}"
  if [ "${SUBYARD_E2E_TEST_MODE:-}" = 1 ]; then
    renew_seconds="${SUBYARD_E2E_TEST_RENEW_SECONDS:-$renew_seconds}"
    retry_seconds="${SUBYARD_E2E_TEST_RENEW_RETRY_SECONDS:-$retry_seconds}"
    stale_seconds="${SUBYARD_E2E_TEST_RENEW_STALE_SECONDS:-$stale_seconds}"
  fi
  next_renew=$((SECONDS + renew_seconds))
  printf '%s %s\n' "$keeper_pid" "$keeper_start" > "$dir/keeper.ready"
  while handle_keeper_owns; do
    handle_keeper_idle
    [ "$SECONDS" -lt "$next_renew" ] || handle_keeper_renew
    sleep 1
  done
  exit 0
}

start_handle_keeper() {
  local dir="$HANDLE_DIRECTORY" waited=0
  write_handle_state
  setsid -f bash "$CLIENT_SELF" _keeper "$dir" </dev/null >>"$dir/keeper.log" 2>&1 \
    || die 'cannot start the lease keeper'
  while [ ! -s "$dir/keeper.ready" ]; do
    [ "$waited" -lt 100 ] || die 'lease keeper did not start'
    sleep 0.1
    waited=$((waited + 1))
  done
  LEASE_KEEPER_PID=detached
}

# --- Client commands ------------------------------------------------------------------

# An acquire that ends before its handle is usable leaves neither a lease nor a handle.
handle_acquire_cleanup() {
  local rc="${1:-$?}" failed=0
  trap - EXIT INT TERM
  set +e
  # Retire the handle first so a started keeper cannot renew while release runs.
  rm -f -- "$HANDLE_DIRECTORY/lease.json"
  abandon_acquired_lease || failed=1
  remove_handle_directory "$HANDLE_DIRECTORY" || failed=1
  [ "$failed" = 0 ] || [ "$rc" != 0 ] || rc=3
  exit "$rc"
}

client_acquire() {
  local purpose='' tool
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --owner | --pool | --yard) route_option "$@"; shift 2 ;;
      --slot | --type | --vm-count | --disk | --image | --cpu | --memory) allocation_option "$@"; shift 2 ;;
      --wait) [ "$#" -ge 2 ] || die '--wait needs a duration'; WAIT_SECONDS="$(parse_client_duration "$2" --wait)"; shift 2 ;;
      --purpose) [ "$#" -ge 2 ] || die '--purpose needs a label'; purpose="$2"; shift 2 ;;
      --project) [ "$#" -ge 2 ] || die '--project needs a label'; CLIENT_PROJECT="$2"; shift 2 ;;
      --idle)
        [ "$#" -ge 2 ] || die '--idle needs a duration'
        HANDLE_IDLE_SECONDS="$(parse_client_duration "$2" --idle)"
        # Tests shorten the limit only in test mode.
        [ "${SUBYARD_E2E_TEST_MODE:-}" = 1 ] \
          || { [ "$HANDLE_IDLE_SECONDS" -ge 60 ] && [ "$HANDLE_IDLE_SECONDS" -le 7200 ]; } \
          || die '--idle must be between 1m and 2h'
        [ "$HANDLE_IDLE_SECONDS" -ge 1 ] || die '--idle must be positive'
        shift 2 ;;
      *) die "unknown acquire option '$1'" ;;
    esac
  done
  [ -n "$LEASE_REQUESTED_SLOT" ] || die 'acquire requires --slot N; choose an available slot from status'
  # A session lease is one standard VM unless a pair is requested explicitly.
  [ -n "$VM_COUNT_REQUESTED" ] || [ "$ENVIRONMENT_TYPE" = android-test ] || VM_COUNT_REQUESTED=1
  resolve_vm_count
  for tool in setsid flock jq ssh ssh-keygen; do
    command -v "$tool" >/dev/null 2>&1 || die "$tool is required"
  done
  resolve_service_selection acquire
  configure_yard_scope
  LEASE_PURPOSE="$(bounded_context_label "${purpose:-agent}" 80)"
  LEASE_RUN="$(new_run_id)"
  LEASE_KEEPER_MODE=handle
  ensure_state_root
  install -d -m 0700 "$HANDLE_BASE"
  HANDLE_DIRECTORY="$(handle_directory "$LEASE_RUN")"
  mkdir -m 0700 -- "$HANDLE_DIRECTORY" || die 'cannot create the lease handle'
  LOCAL_TEMP="$HANDLE_DIRECTORY"
  trap handle_acquire_cleanup EXIT
  trap 'handle_acquire_cleanup 130' INT
  trap 'handle_acquire_cleanup 143' TERM
  # Not a condition: a refusal or any failed step must end the command through the trap.
  acquire_lease
  start_lease_keeper
  trap - EXIT INT TERM
  printf 'E2E handle: %s slot=%s vms=%s idle_release=%ss\n' \
    "$LEASE_RUN" "$LEASE_SLOT" "$VM_COUNT" "$HANDLE_IDLE_SECONDS" >&2
  printf '%s\n' "$LEASE_RUN"
}

# exec (interactive=0) and ssh (interactive=1): root in the handle's VM.
client_exec() {
  local interactive="$1" handle="${2:-}" dir vm=1 stdin=0 fd rc=0
  [ -n "$handle" ] || die 'a lease handle is required'
  shift 2
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --vm) [ "$#" -ge 2 ] || die '--vm needs 1 or 2'; vm="$2"; shift 2 ;;
      --stdin) [ "$interactive" = 0 ] || die '--stdin is valid only with exec'; stdin=1; shift ;;
      --) shift; break ;;
      *) die "unknown option '$1' (put the guest command after --)" ;;
    esac
  done
  dir="$(handle_directory "$handle")"
  load_handle "$dir" || die "no active lease handle '$handle'; list handles with: leases"
  case "$vm" in 1|2) [ "$vm" -le "$VM_COUNT" ] || die "this lease has only $VM_COUNT VM" ;; *) die '--vm must be 1 or 2' ;; esac
  if [ "$interactive" = 0 ]; then
    [ "$#" -gt 0 ] || die 'exec needs a guest command after --'
  else
    [ "$#" -eq 0 ] || die 'ssh opens an interactive root session and takes no command; use exec'
  fi
  # Held shared for the whole command: the keeper's idle release waits for it.
  exec {fd}<"$dir/active.lock" || die 'cannot open the lease handle'
  flock -s -w 30 "$fd" || die "lease $handle is being released"
  [ -f "$dir/lease.json" ] || die "lease $handle was released"
  # Refuse a handle whose lease cannot be current.
  [ ! -e "$dir/lost" ] \
    || die "lease $handle was lost (expired or fenced); run release $handle, then acquire again"
  handle_keeper_running "$dir" \
    || die "lease keeper for $handle is not running; the broker expires the lease within 20 minutes of its last renewal; run release $handle"
  touch -c -- "$dir/activity"
  if [ "$interactive" = 1 ]; then
    ssh -F "$CLIENT_CONFIG" -tt "e2e-vm-$vm" || rc=$?
  elif [ "$stdin" = 1 ]; then
    ssh -F "$CLIENT_CONFIG" -T "e2e-vm-$vm" -- "$(quote_ssh_command "$@")" || rc=$?
  else
    ssh -F "$CLIENT_CONFIG" -T "e2e-vm-$vm" -- "$(quote_ssh_command "$@")" </dev/null || rc=$?
  fi
  touch -c -- "$dir/activity" 2>/dev/null || true
  return "$rc"
}

client_release() {
  local dir
  [ "$#" -eq 1 ] || die 'release needs exactly one handle'
  dir="$(handle_directory "$1")"
  if ! load_handle "$dir"; then
    if [ ! -d "$dir" ] || [ -L "$dir" ] || [ -e "$dir/lease.json" ] || [ -L "$dir/lease.json" ]; then
      printf 'E2E lease handle %s is not active; nothing to release\n' "$1" >&2
      return 0
    fi
    HANDLE_DIRECTORY="$dir"
  fi
  release_handle explicit || {
    release_refusal_events || true
    [ "$RELEASE_CODE" != quarantined ] || report_quarantine "$LEASE_SLOT" release "$LEASE_RUN" "$LEASE_EPOCH"
    exit 1
  }
}

client_leases() {
  local dir now state left countdown
  [ "$#" -eq 0 ] || die 'leases takes no arguments'
  printf '%-10s %-9s %-13s %-4s %-24s %-9s %s\n' HANDLE SLOT TYPE VMS PURPOSE STATE IDLE_RELEASE
  now="$(date +%s)"
  for dir in "$HANDLE_BASE"/*; do
    load_handle "$dir" || continue
    if [ -e "$dir/lost" ]; then state=lost; elif handle_keeper_running "$dir"; then state=active; else state=no-keeper; fi
    if handle_in_use "$dir"; then
      countdown=in-use
    else
      left=$((HANDLE_IDLE_SECONDS - now + $(stat -c %Y "$dir/activity" 2>/dev/null || printf 0)))
      [ "$left" -ge 0 ] || left=0
      countdown="in $(format_duration "$left")"
    fi
    printf '%-10s %-9s %-13s %-4s %-24s %-9s %s\n' "$LEASE_RUN" "$LEASE_SLOT" "$ENVIRONMENT_TYPE" \
      "$VM_COUNT" "$LEASE_PURPOSE" "$state" "$countdown"
  done
}

client_usage() {
  cat <<'EOF'
Usage: subyard-test-vms COMMAND [OPTIONS]

  status [--json]                       show slots, their state and holders
  acquire --slot N [--wait 20m] [--purpose LABEL] [--project NAME] [--idle 20m]
          [--vm-count 1|2] [--type subyard-pair|system-container|android-test] [--image debian-13|ubuntu-24.04|ubuntu-26.04]
          [--cpu N] [--memory SIZE] [--disk SIZE]
                                        take a lease; prints its HANDLE on stdout
  exec HANDLE [--vm 1|2] [--stdin] -- COMMAND [ARG...]
                                        run a command as root in the leased VM
  ssh HANDLE [--vm 1|2]                 interactive root shell (terminals only)
  release HANDLE                        release the lease; the VM disks are deleted
  leases                                list this user's lease handles
  logs [--slot N] [-n 1..200] [--json]  this controller's broker events
  errors [--slot N] [-n 1..200] [--json]
                                        broker failures of the whole pool, without attribution
  incident ID                           one referenced diagnostic artifact
  prepare                               create the controller identity

status, acquire, logs, errors and incident accept --owner ID --pool ID for an exact service.
The type sets the default size. --cpu, --memory and --disk request another size per VM, from
the type default (1 vCPU for --cpu) up to the broker's ceilings; a refusal names them.
A handle keeps one lease across separate commands. A detached keeper renews it every
five minutes while the handle exists and releases it after --idle (default 20m, at
most 2h) without exec use; `exec HANDLE -- true` resets that timer. If the keeper
stops, the broker expires the lease twenty minutes after its last renewal. Nothing in
the VM survives release or expiry.
EOF
}

client_main() {
  local command="${1:-}" json=0 count=50 incident='' response
  [ "$#" -gt 0 ] || { client_usage >&2; exit 2; }
  shift
  case "$command" in
    -h|--help|help) client_usage; return 0 ;;
    _keeper) handle_keeper_main "$@"; return ;;
    acquire) client_acquire "$@"; return ;;
    exec) client_exec 0 "$@"; return ;;
    ssh) client_exec 1 "$@"; return ;;
    release) client_release "$@"; return ;;
    leases) client_leases "$@"; return ;;
    status|logs|errors|incident|prepare) ;;
    *) die "unknown command '$command'; see --help" ;;
  esac
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --owner | --pool | --yard) route_option "$@"; shift 2 ;;
      --json)
        case "$command" in status|logs|errors) ;; *) die '--json is valid only with status, logs or errors' ;; esac
        json=1; shift ;;
      --slot)
        { [ "$command" = logs ] || [ "$command" = errors ]; } && [ "$#" -ge 2 ] || die '--slot is valid only with logs or errors'
        set_requested_slot "$2" --slot; shift 2 ;;
      -n)
        { [ "$command" = logs ] || [ "$command" = errors ]; } && [ "$#" -ge 2 ] && [[ "$2" =~ ^[0-9]{1,3}$ ]] \
          && [ "$((10#$2))" -ge 1 ] && [ "$((10#$2))" -le 200 ] || die '-n needs a number from 1 to 200 with logs or errors'
        count="$((10#$2))"; shift 2 ;;
      *)
        [ "$command" = incident ] && [ -z "$incident" ] || die "unknown option '$1'"
        [[ "$1" =~ ^[0-9]{20}-[0-9a-f]{16}$ ]] || die 'invalid incident ID'
        incident="$1"; shift ;;
    esac
  done
  [ "$command" != incident ] || [ -n "$incident" ] || die 'incident needs an incident ID'
  resolve_service_selection "$command"
  configure_yard_scope
  case "$command" in
    prepare) prepare_identity ;;
    status)
      response="$(facade_request status)" || die 'test environment unavailable'
      if [ "$json" = 1 ]; then printf '%s\n' "$response"; else render_pool_status "$response"; render_hold_status "$response"; render_error_summary "$response"; fi
      ;;
    logs) read_agent_logs logs "$count" "$json" '' ;;
    errors) read_error_journal "$count" "$json" ;;
    incident) read_agent_logs incident "$count" 0 "$incident" ;;
  esac
}

if [ "${BASH_SOURCE[0]}" = "$0" ]; then
  set -euo pipefail
  client_main "$@"
fi
