#!/usr/bin/env bash
# Run a container yard's Herdr Core for this computer's Herdr Desktop and tailnet clients.
# Usage: yard herdr <up|connect|status|is-up|pair|sync|update|restart|logs|down>
#   connect [--all] [--check]  Add yards to Herdr Desktop on this computer
#   pair --key PUBKEY [--name LABEL] | --from-host [--all | FINGERPRINT...] | --list | --revoke FINGERPRINT
#   sync [--restore]  Reconcile project spaces, optionally restoring closed ones
#   update [--force]  Upgrade or restore the pinned release
#   logs [--follow]   Read Herdr logs
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
profile="$(cd "$here/../.." && pwd)"
root="$(cd "$profile/../../.." && pwd)"
# shellcheck source=scripts/lib/engine-context.sh
. "$root/scripts/lib/engine-context.sh"
subyard_require_engine_context
# shellcheck source=scripts/lib/ui.sh
. "$root/scripts/lib/ui.sh"
# shellcheck source=scripts/lib/host.sh
. "$root/scripts/lib/host.sh"
# shellcheck source=scripts/lib-service.sh
. "$root/scripts/lib-service.sh"
# shellcheck source=config/profiles/herdr/release.env
. "$profile/release.env"

PROJ=(--project "$INCUS_PROJECT")
helper=/usr/local/libexec/subyard/herdr-profile
project_hook=/usr/local/libexec/subyard/projects-changed.d/herdr
login=/usr/local/libexec/subyard/herdr-login
unit=subyard-herdr-core.service
discovery_unit=subyard-herdr-discovery.service
discovery_timer=subyard-herdr-discovery.timer
discovery_dir=/usr/local/libexec/subyard/herdr-discovery
library="$root/scripts/lib/checkout-discovery"
library_files=(checkouts.py discovery.py)
native="$profile/bin/herdr-profile"
[ -x "$native" ] || native="$root/.build/profiles/herdr/bin/herdr-profile"
# connect runs on the computer with Herdr Desktop, not on the yard's owner. The
# yard is reached through its SSH alias, so the owner's session wire is unused.
if [ "${1:-}" = connect ]; then
  [ -x "$native" ] || die 'Herdr profile helper is missing from the built runtime'
  case "${SUBYARD_RESOURCE_MODE:-}" in
    prepare|apply) exec "$native" connect "$SUBYARD_RESOURCE_MODE" "${@:2}" ;;
    *) die 'unsupported Herdr execution mode' ;;
  esac
fi
yexec() { incus exec "$YARD_INSTANCE_NAME" "${PROJ[@]}" -- "$@"; }
as_dev() { yexec runuser -u "$DEV_USER" -- "$@"; }
guest_ssh() { cat "$root/scripts/lib/sshd.sh" "$profile/guest-ssh.sh" | yexec sh -eu -s -- "$1" "$DEV_USER"; }
# shellcheck source=config/profiles/herdr/resources/herdr/route.sh
. "$here/route.sh"
# shellcheck source=config/profiles/herdr/resources/herdr/pair.sh
. "$here/pair.sh"
yard_unread='Herdr could not read the yard state from Incus'
# The power state, empty for a yard that does not exist: before init its project, or Incus itself,
# is missing too. A failed read fails, and so does a project list without the default project.
yard_power() {
  local projects
  command -v incus >/dev/null || return 0
  power_state "$INCUS_PROJECT" "$YARD_INSTANCE_NAME" && return
  projects=$(incus query /1.0/projects) &&
    jq -en --arg project "/1.0/projects/$INCUS_PROJECT" 'input | index("/1.0/projects/default") != null and index($project) == null' <<< "$projects" >/dev/null
}
yard_running() {
  local power
  power=$(yard_power) || die "$yard_unread"
  [ "$power" = RUNNING ]
}
allowed_refusals() {
  [ "$YARD_KIND" = container ] || printf '%s\n' 'Herdr supports container yards only'
  [ "$NESTED_E2E_VMS" != 1 ] || printf '%s\n' 'Herdr is unavailable in nested E2E mode'
}
allowed() {
  local refusals
  refusals=$(allowed_refusals)
  [ -z "$refusals" ] || die "$refusals"
}
observe() {
  if yexec test -x "$helper"; then
    as_dev "$helper" observe
  else
    printf 'null\n'
  fi
}
running() {
  local result
  result=$(observe) || return 1
  jq -e '. != null' <<< "$result" >/dev/null
}
enabled() { yexec systemctl is-enabled --quiet "$unit"; }
selected() {
  case " $(printf '%s' "${ENVIRONMENT_PROFILES:-}" | tr '[:space:]' ' ') " in *' herdr '*) ;; *) return 1 ;; esac
}
discovery_enabled() { yexec systemctl is-enabled --quiet "$discovery_timer"; }
discovery_scheduled() { discovery_enabled && yexec systemctl is-active --quiet "$discovery_timer"; }
schedule_discovery() { yexec systemctl enable --now --quiet "$discovery_timer"; }
disable_units() {
  if discovery_enabled; then yexec systemctl disable --now --quiet "$discovery_timer"; fi
  # A running oneshot is activating, not active; stop it whenever the unit is loaded.
  if [ "$(yexec systemctl show -p LoadState --value "$discovery_unit")" = loaded ]; then
    yexec systemctl stop "$discovery_unit"
  fi
  if enabled; then yexec systemctl disable --now "$unit"; fi
}
# A deselected Herdr is down once nothing it owns runs or publishes ingress.
downed() {
  local route=0
  owned_route || route=$?
  [ "$route" = 1 ] && [ "$(observe 2>/dev/null)" = null ] && ! enabled && ! discovery_enabled && ! guest_ssh owned
}
# Closed ingress does not stop a machine added with connect: its client starts
# Core again within a second over the yard's own SSH access.
reconnected='a connected Herdr client can start Core again; close Herdr Desktop there or remove the machine with hc machine rm, then'
# Refuses a teardown because Core runs. In a deselected yard that Core concerns
# only the yard, whose init repeats the teardown: the typed record lets a release
# activation continue with its other yards. A Core that cannot be observed, and
# any other failure, reports nothing and stops the activation.
core_kept() { # <reason> <deselected>
  local core
  [ -n "$2" ] || die "$1; $reconnected retry"
  if [[ "${SUBYARD_PROFILE_RUNTIME_DIAGNOSTIC_NONCE:-}" =~ ^[0-9a-f]{32}$ ]] &&
    core=$(observe 2>/dev/null) && jq -e 'type == "object"' <<< "$core" >/dev/null 2>&1; then
    printf '\nsubyard-profile-runtime-diagnostic-v1 %s apply yard-local\n' "$SUBYARD_PROFILE_RUNTIME_DIAGNOSTIC_NONCE" >&2
  fi
  die "$1; $reconnected run '${PROG:-yard} -Y ${YARD_NAME:-default} init'"
}
# Close ingress first, so no client can start Core again while it stops. A
# deselected Herdr, which no command can repair, leaves foreign ingress alone.
teardown() {
  local result state route=0 deselected="${1:-}"
  if [ -n "$deselected" ]; then
    owned_route || route=$?
    [ "$route" != 2 ] || die 'Herdr proxy state is unavailable'
  fi
  if [ "$route" = 0 ]; then
    state=$(route_state)
    remove_route "$state" "$(route_orphan "$state")"
  fi
  disable_units
  if yexec test -x "$helper"; then
    as_dev "$helper" stop || core_kept 'Herdr ingress is closed, but Core shutdown could not be verified' "$deselected"
  fi
  result=$(observe) || die 'Herdr ingress is closed, but Core status could not be verified'
  if [ "$result" != null ]; then core_kept 'Herdr Core is still running or was started by another client' "$deselected"; fi
  if [ -z "$deselected" ] || guest_ssh owned; then guest_ssh remove; fi
  sleep 3
  if result=$(observe) && [ "$result" != null ]; then core_kept 'Herdr Core was started again' "$deselected"; fi
}
core_release() {
  local arch digest
  arch=$(yexec uname -m)
  case "$arch" in
    x86_64) digest="$HERDR_X86_64_SHA256" ;;
    aarch64) digest="$HERDR_AARCH64_SHA256" ;;
    *) die 'Herdr Core has no release for this guest architecture' ;;
  esac
  as_dev bash -s -- "$HERDR_VERSION" "$HERDR_GENERATION" "$digest" "$1" "$login" \
    < <(cat "$root/scripts/lib/download.sh" "$here/install-core.sh")
}
digest() {
  [ -x "$native" ] || die 'Herdr profile helper is missing from the built runtime'
  # The units name the login: a DEV_USER rename leaves the runtime stale, and
  # the refresh after it installs them for the new login.
  local sums
  sums=$(sha256sum "$native" "$here/login.sh" "$here/handler.sh" "$here/install-core.sh" \
    "$here/projects-changed.sh" "$profile/release.env" "$profile/guest-ssh.sh" \
    "${library_files[@]/#/$library/}" | awk '{print $1}') || die 'Herdr runtime assets are unreadable'
  # Deselected installed files stay current with their units disabled.
  { printf '%s\nDEV_USER=%s\n' "$sums" "$DEV_USER"; selected || printf 'deselected\n'; } | sha256sum | cut -d ' ' -f1
}
guest_file() {
  yexec sh -eu -c '
    path="$1"; mode="$2"
    [ ! -L "$path" ] && { [ ! -e "$path" ] || [ -f "$path" ]; }
    stage=$(mktemp "${path}.XXXXXX")
    trap '\''rm -f -- "$stage"'\'' EXIT
    cat > "$stage"
    chmod "$mode" "$stage"
    if ! cmp -s "$stage" "$path" || [ "$(stat -c "%u:%a" "$path")" != "0:${mode#0}" ]; then
      mv -fT -- "$stage" "$path"
    fi
  ' herdr "$1" "$2"
}
install_assets() {
  [ -x "$native" ] || die 'Herdr profile helper is missing from the built runtime'
  yexec install -d -m 0755 /usr/local/libexec/subyard/projects-changed.d
  guest_file "$helper" 0755 < "$native"
  guest_file "$login" 0755 < "$here/login.sh"
  guest_file "$project_hook" 0755 < "$here/projects-changed.sh"
  yexec install -d -m 0755 "$discovery_dir"
  local name
  for name in "${library_files[@]}"; do
    guest_file "$discovery_dir/$name" 0644 < "$library/$name"
  done
  # Earlier releases searched with this module and database and create both again after a rollback.
  yexec rm -f -- "$discovery_dir/inventory.py"
  as_dev rm -rf -- "/home/$DEV_USER/.local/state/subyard-herdr/discovery"
  # Orca's intervals. The pause starts when a run ends, so runs never overlap.
  guest_file "/etc/systemd/system/$discovery_unit" 0644 <<EOF
[Unit]
Description=Discover Herdr project checkouts and reconcile their spaces
After=user@$DEV_UID.service
RequiresMountsFor=/srv/workspaces

[Service]
Type=oneshot
User=$DEV_USER
# An earlier helper restored by a rollback fails the condition, which skips the run.
ExecCondition=$helper discover --supported
ExecStart=$helper discover
# The search may take 60 s and two verifications 20 s each; the rest is for the lock and Core.
TimeoutStartSec=150
UMask=0077
Nice=10
EOF
  guest_file "/etc/systemd/system/$discovery_timer" 0644 <<EOF
[Unit]
Description=Periodically discover Herdr project checkouts

[Timer]
OnBootSec=15s
OnUnitInactiveSec=60s
AccuracySec=1s
Unit=$discovery_unit

[Install]
WantedBy=timers.target
EOF
  guest_file "/etc/systemd/system/$unit" 0644 <<EOF
[Unit]
Description=Start Herdr Core in the developer login environment
Wants=user@$DEV_UID.service
After=user@$DEV_UID.service

[Service]
Type=oneshot
User=$DEV_USER
ExecStart=$login server start

[Install]
WantedBy=multi-user.target
EOF
  yexec systemctl daemon-reload
}
wait_core() {
  local old="${1:-0}" pid attempt
  for ((attempt=0; attempt<20; attempt++)); do
    if pid=$(core_pid) && [ "$pid" != "$old" ]; then return 0; fi
    sleep 0.5
  done
  if [ "$old" = 0 ]; then die 'Herdr Core did not become ready'; fi
  die "Herdr Core did not become ready with a new PID after $old"
}
core_pid() {
  observe | jq -er '.PID | select(type == "number" and . > 0 and . == floor)'
}
up() {
  install_assets
  core_release minimum
  yexec loginctl enable-linger "$DEV_USER"
  yexec systemctl enable --quiet "$unit"
  if ! running; then yexec systemctl start "$unit"; fi
  wait_core
  # A sync problem, such as an unverifiable checkout, must not leave ingress unpublished.
  as_dev "$helper" sync || sync_failed=1
  schedule_discovery
  digest | guest_file "$helper.sha256" 0644
}
up_ready() {
  yard_running && enabled && core_release check && running &&
    [ "$(yexec loginctl show-user "$DEV_USER" -p Linger --value)" = yes ] &&
    [ "$(yexec cat "$helper.sha256" 2>/dev/null)" = "$(digest)" ] &&
    yexec test -x "$project_hook" && yexec cmp -s - "$project_hook" < "$here/projects-changed.sh" &&
    discovery_scheduled && as_dev "$helper" registration-ready 2>/dev/null
}

# Silent readiness for yard status: one JSON object of findings, each with its
# repair. A Herdr that is not installed is absent, and one that is not enabled
# has nothing to repair.
# Every check runs, and a guest read that fails counts as its finding; a yard
# that is stopped, before or after the checks, or an unreadable unit state is
# no answer. Checks that need a running Core run only while Core answers.
readiness() {
  local core clean state installed=0
  local -a findings=()
  finding() { findings+=("$(jq -cn --arg id "$1" --arg reason "$2" --arg repair "$3" '{id:$id,reason:$reason,repair:$repair}')"); }
  yard_running || exit 1
  yexec test -x "$helper" || installed=$?
  # A guest that could not be asked is no answer.
  [ "$installed" -le 1 ] || exit 1
  if [ -n "$(allowed_refusals)" ] || [ "$installed" = 1 ]; then
    printf '{"state":"absent"}\n'
    return
  fi
  state=$(yexec systemctl show -p UnitFileState --value "$unit") || exit 1
  case "$state" in
    enabled|enabled-runtime|linked|linked-runtime|alias) ;;
    *) printf '{"state":"ready"}\n'; return ;;
  esac
  core=$(observe 2>/dev/null) || core=unavailable
  if [ "$core" = null ]; then
    # After a DEV_USER rename the runtime is stale and init starts Core again.
    if [ "$(yexec cat "$helper.sha256" 2>/dev/null)" = "$( (digest) 2>/dev/null)" ]; then
      finding core-stopped 'Herdr Core is enabled but stopped' 'herdr up'
    else
      finding core-stopped 'Herdr Core is enabled but stopped and its runtime is stale' init
    fi
  fi
  ( core_release check ) >/dev/null 2>&1 || finding core-release 'Herdr Core is missing or below the supported minimum release' 'herdr up'
  [ "$(yexec loginctl show-user "$DEV_USER" -p Linger --value 2>/dev/null)" = yes ] ||
    finding linger 'Lingering is disabled for the developer, so Core stops after the last logout' 'herdr up'
  discovery_scheduled >/dev/null 2>&1 || finding discovery-timer 'Checkout discovery timer is inactive' 'herdr up'
  { yexec test -x "$project_hook" && yexec cmp -s - "$project_hook" < "$here/projects-changed.sh"; } >/dev/null 2>&1 ||
    finding project-hook 'Herdr project hook is missing or stale' 'herdr up'
  ( route_settled ) >/dev/null 2>&1 || finding route 'Herdr SSH route is unpublished or unreachable' 'herdr up'
  if [ "$core" != null ] && [ "$core" != unavailable ]; then
    clean=$(jq -r '.CleanStart // empty' <<< "$core" 2>/dev/null) || clean=''
    [ "$clean" != absent ] || finding clean-start 'Herdr Core runs without the clean startup marker' 'herdr restart'
    as_dev "$helper" registration-ready >/dev/null 2>&1 || finding registration 'Herdr project registration is not ready' 'herdr sync'
  fi
  # A yard that stopped while the checks ran fails them all: no answer.
  yard_running || exit 1
  if [ "${#findings[@]}" -eq 0 ]; then
    printf '{"state":"ready"}\n'
  else
    printf '%s\n' "${findings[@]}" | jq -cs '{state:"drift",findings:.}'
  fi
}

# A DEV_USER rename only stops Herdr: the runtime refresh after it reinstalls
# the units for the new login and starts an enabled Core. Core runs in the
# developer's user manager, so an installed Herdr claims its executable there.
# Without the Subyard helper Herdr owns nothing: it claims and stops nothing,
# so a Core the developer runs by hand still refuses the rename. A stop whose
# rename does not finish lasts until the next init refreshes Herdr.
identity_recipe() {
  local entry gid claim=false
  entry=$(yexec getent passwd "$DEV_UID" 2>/dev/null) || entry=''
  gid=$(cut -d: -f4 <<< "$entry")
  if ! [[ "$gid" =~ ^[0-9]+$ ]]; then
    printf 'Herdr identity: the developer account is unavailable; check DEV_UID, then retry yard init\n' >&2
    exit 1
  fi
  if yexec test -x "$helper"; then claim=true; fi
  jq -cn --arg old "$DEV_USER" --arg new "$1" --arg source "$2" --argjson uid "$DEV_UID" --argjson gid "$gid" --argjson claim "$claim" '
    def account($name): {user:$name, uid:$uid, gid:$gid, home:("/home/"+$name), group:$name};
    {schema:1, source:$source, original:account($old), target:account($new),
     user_service_executables:(if $claim then ["/home/"+$old+"/.local/bin/herdr-core"] else [] end)}'
}
identity_stop() {
  yexec sh -c '
    [ -x "$5" ] || exit 0
    systemctl stop "$1" "$2" "$3" 2>/dev/null
    login=$(getent passwd "$4" | cut -d: -f1)
    [ -n "$login" ] && runuser -u "$login" -- "$5" stop
    exit 0
  ' herdr "$discovery_timer" "$discovery_unit" "$unit" "$DEV_UID" "$helper" || true
}
runtime() {
  local mode="${1:-}" state=absent actual='' desired='' installed=false consequence=''
  [ "$#" -gt 0 ] || die 'Herdr runtime mode is required'
  shift
  case "$mode" in
    identity-observe) [ "$#" -eq 2 ] || die 'invalid Herdr identity observation arguments'; identity_recipe "$@"; return ;;
    identity-apply) [ "$#" -eq 1 ] || die 'invalid Herdr identity apply arguments'; identity_stop; return ;;
  esac
  if [ "$YARD_KIND" = container ] && [ "$NESTED_E2E_VMS" != 1 ] && yard_running; then
    if yexec test -x "$helper"; then
      installed=true
      desired=$(digest)
      actual=$(yexec cat "$helper.sha256" 2>/dev/null) || actual=''
      # A missing or corrupted record is stale: apply reinstalls the assets and rewrites it.
      [[ "$actual" =~ ^[a-f0-9]{64}$ ]] || actual=$(printf '' | sha256sum | cut -d ' ' -f1)
      # A deselected Herdr is current only while it is down.
      if ! selected && ! downed; then
        actual=$(printf '' | sha256sum | cut -d ' ' -f1)
        consequence='take Herdr down: remove its tailnet proxy and SSH drop-in, stop Core and all its terminals'
      fi
      state=stale
      if [ "$actual" = "$desired" ]; then state=current; fi
    fi
  elif [ "$YARD_KIND" = container ] && [ "$NESTED_E2E_VMS" != 1 ]; then
    state=deferred
  fi
  if [ "$mode" = apply ]; then
    [ "$#" -eq 3 ] && [ "$installed" = true ] && [ "$actual" = "$2" ] && [ "$desired" = "$3" ] || die 'Herdr runtime plan is stale'
    install_assets >&2
    if ! selected; then
      # Deselected installed files remain release consumers; Herdr itself goes down.
      teardown deselected >&2
    elif enabled; then
      # An enabled Herdr keeps discovery and Core across a runtime refresh,
      # including the one after a DEV_USER rename stopped them.
      schedule_discovery >&2
      running || yexec systemctl start --no-block "$unit" >&2 || true
      # A published drop-in follows the SSH policy revision; a refusal leaves
      # the route drift that herdr up reports and repairs.
      if guest_ssh owned && ! guest_ssh check; then guest_ssh ensure >&2 || true; fi
    fi
    printf '%s\n' "$desired" | guest_file "$helper.sha256" 0644 >&2
    actual="$desired"
    state=current
  elif [ "$mode" != observe ] || [ "$#" -ne 0 ]; then
    die 'invalid Herdr runtime observation arguments'
  fi
  jq -cn --arg state "$state" --arg actual "$actual" --arg desired "$desired" --arg consequence "$consequence" \
    '{state:$state} + (if $actual == "" then {} else {actual:$actual,desired:$desired} end) +
     (if $state == "stale" and $consequence != "" then {consequence:$consequence} else {} end)'
}

usage() {
  cat <<EOF
Usage: ${PROG:-yard} herdr <up|connect|status|is-up|pair|sync|update|restart|logs|down>
  up                Start Core, and publish it to the tailnet when the owner host uses Tailscale
  connect [--all] [--check]
                    Add the selected yard, or every yard, to Herdr Desktop on this computer
  pair --key PUBKEY [--name LABEL] | --list | --revoke FINGERPRINT
  pair --from-host [--all | FINGERPRINT...]
                    Preview or pair keys from the host account's authorized_keys
  sync [--restore]  Reconcile project spaces, optionally restoring closed ones
  update [--force]  Upgrade to the latest compatible release, or restore the pin
  logs [--follow]   Read Herdr logs
  down              Stop Core and its running terminals
EOF
}

action="${1:-}"
if [ "$action" = _runtime ]; then shift; runtime "$@"; exit; fi
case "$action" in ''|--help|-h|help) usage; exit ;; esac
shift
if [ "$action" = pair ]; then
  parse_pair "$@"
else
  case "$action:$#:${1:-}" in
    update:1:--force|logs:1:--follow|sync:1:--restore|up:0:|status:0:|is-up:0:|readiness:0:|sync:0:|update:0:|restart:0:|logs:0:|down:0:) ;;
    *) svc_usage_error 'invalid Herdr command or arguments' ;;
  esac
fi

assessment() {
  local mode="$1" ready=false consequence desired target old result count observed=unknown installed version power
  target="incus:$INCUS_PROJECT/$YARD_INSTANCE_NAME/herdr"
  case "$action" in
    status|is-up|logs)
      jq -cn --arg action "$action" '{schema:"yard.resource-action-assessment.v1",action:$action,changed:false,consequences:[]}'
      return ;;
    pair) pair_assessment; return ;;
    sync)
      result=$(allowed_refusals)
      power=$(yard_power) || power=unread
      if [ "$power" = unread ]; then
        result+="${result:+$'\n'}$yard_unread"
      elif [ "$power" = RUNNING ]; then
        running || result+="${result:+$'\n'}Herdr Core is stopped; run '${PROG:-yard} herdr up'"
      else
        [ -n "$result" ] || svc_require_yard_running
        result+="${result:+$'\n'}yard is not running — start it: $(yard_cmd_hint) start"
      fi
      [ -z "$result" ] || die "$result"
      # Spaces change at any time, so only the verifier reports them converged.
      if [ "$mode" = verify ] && as_dev "$helper" registration-ready 2>/dev/null; then ready=true; fi
      jq -cn --arg target "$target" --argjson ready "$ready" '
        {schema:"yard.resource-action-assessment.v2",action:"sync",changed:($ready|not),
         consequences:(if $ready then [] else ["reconcile Herdr project spaces"] end),
         steps:[{id:"registration",target:$target,observed:(if $ready then "registered" else "requested" end),
         desired:"registered",decision:(if $ready then "skip" else "apply" end),preconditions:["Herdr Core is running"],
         verify:"project spaces match the checkouts",consequence:"reconcile Herdr project spaces"}]}'
      return ;;
    up)
      allowed
      if yard_running && route_settled && up_ready; then ready=true; fi
      if route_expected; then
        desired='core ready, kick enabled and proxy published'
        consequence='install or refresh Herdr Core and publish its tailnet proxy with password and keyboard-interactive SSH disabled'
      else
        desired='core ready and kick enabled without a tailnet proxy'
        consequence='install or refresh Herdr Core without a tailnet proxy, because the owner host has no Tailscale'
      fi ;;
    update)
      allowed
      svc_require_yard_running
      running || die "Herdr Core is stopped; run '${PROG:-yard} herdr up'"
      desired='core is running the installed release'
      if [ "$mode" = verify ]; then
        installed=$(core_release installed)
        version=$(observe | jq -er '.Version')
        if [ "$installed" = "$version" ]; then ready=true; fi
      fi
      if [ "$#" -eq 2 ]; then
        consequence='restore the pinned Herdr Core release, keeping its terminals'
      else
        consequence='update to the latest compatible Herdr Core, keeping its terminals'
      fi ;;
    restart)
      allowed
      svc_require_yard_running
      result=$(core_pid) || die "Herdr Core is stopped or its PID is unavailable; run '${PROG:-yard} herdr up'"
      old="$result"
      if [ -n "${SUBYARD_RESOURCE_STEPS:-}" ]; then
        old=$(jq -er '.[0].desired | capture("^running-after:(?<pid>[1-9][0-9]*)$").pid' <<< "$SUBYARD_RESOURCE_STEPS") ||
          die 'Herdr approved Core PID is unavailable'
      fi
      if [ "$mode" = verify ] && [ "$result" != "$old" ]; then ready=true; fi
      desired="running-after:$old"
      observed="running:$result"
      consequence='restart Herdr Core in a clean login environment, keeping its terminals' ;;
    down)
      svc_require_yard_running
      result=$(observe) || result=unknown
      if [ "$result" = null ] && ! enabled && ! discovery_enabled && route_absent && guest_ssh absent; then ready=true; fi
      desired='core stopped, kick and checkout discovery disabled, proxy and SSH drop-in absent'
      count=unavailable
      if [ "$result" != unknown ]; then count=$(jq -r '.Live // 0' <<< "$result"); fi
      consequence="remove the Herdr proxy and SSH drop-in and stop all Herdr terminals, including arrivals. Observed live terminals: $count"
      if [ -n "${SUBYARD_RESOURCE_STEPS:-}" ]; then
        old=$(jq -er '.[0].consequence' <<< "$SUBYARD_RESOURCE_STEPS")
        consequence="$old"
      fi ;;
  esac
  jq -cn --arg action "$action" --arg target "$target" --arg desired "$desired" \
    --arg consequence "$consequence" --arg observed "$observed" --argjson ready "$ready" '
    {schema:"yard.resource-action-assessment.v2",action:$action,changed:($ready|not),
     consequences:(if $ready then [] else [$consequence] end),steps:[{id:"core",target:$target,
     observed:(if $ready then $desired else $observed end),desired:$desired,
     decision:(if $ready then "skip" elif $observed == "unknown" then "conditional" else "apply" end),
     preconditions:["selected yard and Herdr runtime"],verify:$desired,consequence:$consequence}]}'
}

case "${SUBYARD_RESOURCE_MODE:-}" in
  prepare|verify) assessment "$SUBYARD_RESOURCE_MODE" "$@" ;;
  apply)
    [ -n "${SUBYARD_OPERATION_ID:-}" ] || die 'typed resource apply required'
    if [ "$action" = pair ]; then pair_apply; exit; fi
    [ "${SUBYARD_RESOURCE_ACTION:-}" = "$action" ] || die 'typed resource apply action mismatch'
    case "$action" in
      up)
        allowed
        svc_require_yard_running
        sync_failed=0
        up
        if route_expected; then
          guest_ssh ensure
          if ! route_ready; then ensure_route; fi
        fi
        [ "$sync_failed" = 0 ] || die 'Herdr is up, but project sync failed; see the error above, then run yard herdr sync' ;;
      is-up) yard_running && running && route_settled ;;
      status)
        if ! (yard_running) 2>/dev/null; then printf 'Herdr: yard is stopped or unavailable\n'; exit; fi
        if ! yexec test -x "$helper"; then printf 'Herdr: not installed\n'; exit; fi
        printf 'Minimum Core release: %s\n' "$HERDR_VERSION"
        if route_ready 2>/dev/null; then
          printf 'SSH endpoint: %s@%s:%s\n' "$DEV_USER" "$HERDR_ADVERTISE_HOST" "$HERDR_HOST_PORT"
          machine_instructions
        elif route_expected; then
          printf 'SSH endpoint: unpublished or unavailable\n'
        else
          printf 'SSH endpoint: not published; yard herdr connect needs none\n'
        fi
        as_dev env "SUBYARD_HERDR_MINIMUM=$HERDR_VERSION" "$helper" status ;;
      sync) allowed; svc_require_yard_running; as_dev "$helper" sync "$@" ;;
      logs) svc_require_yard_running; yexec journalctl --no-pager -n 100 "_SYSTEMD_UNIT=$unit" + "_UID=$DEV_UID" "_COMM=herdr-core" "$@" ;;
      update)
        allowed
        old=$(core_pid) || die 'Herdr Core must be running to update'
        if [ "$#" -eq 1 ]; then changed=$(core_release force); else changed=$(core_release latest); fi
        case "$changed" in
          true) wait_core "$old" ;;
          false)
            # A Core still running an older binary than the installed release needs the handover.
            if [ "$(observe | jq -er '.Version')" != "$(core_release installed)" ]; then
              as_dev "$login" server restart
              wait_core "$old"
            fi ;;
          *) die 'Herdr Core update did not report whether it replaced the release' ;;
        esac ;;
      restart)
        allowed
        old=$(core_pid) || die 'Herdr Core must be running to restart'
        as_dev "$login" server restart --fresh
        wait_core "$old" ;;
      down)
        teardown ;;
    esac ;;
  '')
    if [ "$action" = readiness ]; then readiness; exit; fi
    [ "$action" = is-up ] && yard_running && running && route_settled ;;
  *) die 'unsupported Herdr execution mode' ;;
esac
