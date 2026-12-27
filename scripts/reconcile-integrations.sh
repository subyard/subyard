#!/usr/bin/env bash
# Bounded integration package and project-hook adapter. Core substrate is a precondition.
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/lib/runtime.sh
. "$SCRIPT_DIR/lib/runtime.sh"
# shellcheck source=scripts/lib/engine-context.sh
. "$SCRIPT_DIR/lib/engine-context.sh"
subyard_require_engine_context
# shellcheck source=scripts/lib/native-installed-stage.sh
. "$SCRIPT_DIR/lib/native-installed-stage.sh"
# shellcheck source=scripts/lib/ui.sh
. "$SCRIPT_DIR/lib/ui.sh"
# shellcheck source=scripts/lib-power.sh
. "$SCRIPT_DIR/lib-power.sh"
PROJ=(--project "$INCUS_PROJECT")
[ "$(power_state "$INCUS_PROJECT" "$YARD_INSTANCE_NAME")" = RUNNING ] \
  || die "integration reconcile requires a running yard"
[ "${ALLOWS_CODING_TOOLS:-true}" != false ] || [ -z "${CODING_TOOL_INTEGRATIONS:-}" ] \
  || die "coding integrations are forbidden by the yard role"
# The special role retires the owned reporter in Go before clearing its old marker.
if [ "${ALLOWS_CODING_TOOLS:-true}" = false ]; then
  _ccusage_marker="$(incus config get "$YARD_INSTANCE_NAME" user.subyard.ccusage_version "${PROJ[@]}")"
  [ -z "$_ccusage_marker" ] || incus config unset "$YARD_INSTANCE_NAME" user.subyard.ccusage_version "${PROJ[@]}"
  unset _ccusage_marker
fi

# Explicit operator links stay outside integration ownership and survive selection changes.
if [ -z "${INTEGRATION_HOST_LINKS:-}" ] && [ -n "${HOST_LINKS:-}" ]; then
  incus exec "$YARD_INSTANCE_NAME" "${PROJ[@]}" --env DEV_USER="$DEV_USER" \
    --env HOST_LINKS="$HOST_LINKS" -- bash -euo pipefail -s <<'EOS'
home="$(getent passwd "$DEV_USER" | cut -d: -f6)"
for entry in $HOST_LINKS; do
  IFS=: read -r name target kind <<<"$entry"
  case "$name" in ''|/*|..|../*|*/../*) exit 1 ;; esac
  case "$target" in /*) ;; *) exit 1 ;; esac
  mount="/$(printf '%s' "$target" | cut -d/ -f2-4)"
  [ -d "$mount" ] || continue
  link="$home/$name"
  [ ! -e "$link" ] && [ ! -L "$link" ] || continue
  if [ "${kind:-}" = file ]; then directory="$(dirname "$target")"; else directory="$target"; fi
  runuser -u "$DEV_USER" -- mkdir -p "$directory" "$(dirname "$link")"
  runuser -u "$DEV_USER" -- ln -s "$target" "$link"
done
EOS
fi

# --- 3. provision enabled agent CLIs ----------------------------------------
# Hooks live under config/agents/<name> and run as root in the yard.
# Resolve the Git approval default here so installed prompt package hashes stay valid.
echo "Coding integrations:"
subyard_guest_work_prefix
for _agent in ${CODING_TOOL_INTEGRATIONS:-}; do
  _provision_var="AGENT_${_agent}_PROVISION"
  _provision="${!_provision_var:-}"
  [ -n "$_provision" ] || continue
  [ -r "$_provision" ] || die "$_agent provision hook missing: $_provision"
  info "provisioning $_agent integration in $YARD_INSTANCE_NAME"
  _agent_env=(
    --env DEV_USER="$DEV_USER"
    --env CODING_TOOL_INTEGRATIONS="${CODING_TOOL_INTEGRATIONS:-}"
    --env CODING_TOOL_GIT_APPROVAL="${CODING_TOOL_GIT_APPROVAL:-off}"
    --env DEV_SUDO="${DEV_SUDO:-prompt}"
    --env YARD_VERSION="${YARD_VERSION:-}"
  )
  incus exec "$YARD_INSTANCE_NAME" "${PROJ[@]}" "${_agent_env[@]}" \
    -- "${SUBYARD_GUEST_WORK[@]}" bash -euo pipefail -s < <(cat "$SCRIPT_DIR/lib/download.sh" "$_provision") \
    || die "$_agent CLI provisioning failed"
  _check_var="AGENT_${_agent}_CHECK"
  _check="${!_check_var:-}"
  if [ -n "$_check" ]; then
    case "$_check" in *[!A-Za-z0-9._/-]*|'') die "$_agent check command is invalid" ;; esac
    incus exec "$YARD_INSTANCE_NAME" "${PROJ[@]}" -- timeout 90 "$_check" \
      || die "$_agent package check failed"
  fi
  _health_var="AGENT_${_agent}_HEALTH"
  if [ -n "${!_health_var:-}" ]; then
    ok "$_agent package installed; service health is reported by yard status"
  else
    ok "$_agent integration ready"
  fi
done
unset _agent _agent_env _check_var _check _health_var _provision_var _provision
