#!/usr/bin/env bash
# 04-provision-subyard.sh — Phase 3: provision the yard via `incus exec` (core pkgs,
# Docker Stage 1, user 'dev', /srv layout, ssh/docker) + host-side kvm-gid fix. Idempotent.
# Core provisioning + agent bootstrap hooks; project toolchains stay in Phase 4.
# Config: config/incus.project.env + config/subyard.env + config/host.env + config/agents.env.
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/lib/runtime.sh
. "$SCRIPT_DIR/lib/runtime.sh"
# shellcheck source=scripts/lib/engine-context.sh
. "$SCRIPT_DIR/lib/engine-context.sh"
subyard_require_engine_context
# shellcheck source=scripts/lib/ui.sh
. "$SCRIPT_DIR/lib/ui.sh"
# shellcheck source=scripts/lib/host.sh
. "$SCRIPT_DIR/lib/host.sh"

INCUS_PROJECT="${INCUS_PROJECT:-subyard}"
YARD_INSTANCE_NAME="${YARD_INSTANCE_NAME:-yard}"
DEV_USER="${DEV_USER:-dev}"
DEV_UID="${DEV_UID:-1000}"

PROJ=(--project "$INCUS_PROJECT")

# --- preconditions -----------------------------------------------------------
# incus_preflight distinguishes incus-absent / stale-group-session / unreachable, so a
# shell that predates the incus-admin group gets the right hint, not a false "missing".
incus_preflight "init"
incus info "$YARD_INSTANCE_NAME" "${PROJ[@]}" >/dev/null 2>&1 \
  || die "instance '$YARD_INSTANCE_NAME' missing — run scripts/03-create-subyard.sh first"

PREVIEW_ENDPOINT="${SUBYARD_PREVIEW_ENDPOINT:-}"
[ -n "$PREVIEW_ENDPOINT" ] || die "prepared static preview endpoint is required"

announce_confirm "Subyard Phase 3 — provision the yard ($YARD_INSTANCE_NAME)" \
  "Inside the yard: apt-get install core packages (ssh, git, build tools, python…; Node is per-profile)." \
  "Inside the yard: configure the Docker apt repository via get.docker.com, then install Engine, CLI, containerd, Compose and Buildx." \
  "Inside the yard: create user '$DEV_USER' + groups (yard/kvm/docker), lay out /srv, enable ssh & docker." \
  "Inside the yard: install the pinned native ccusage reporter." \
  "Inside the yard: bootstrap enabled agent CLIs when missing." \
  "On the host: reconcile selected integration services and their owned dashboard routes." \
  "On the host: publish static preview on one active Tailscale or private owner IPv4 address." \
  "On the host: set the /dev/kvm device GID to the in-yard 'kvm' group." \
  "On the host: copy instructions for enabled agents into the yard, if present." \
  "This pulls packages from the network and changes the yard's userspace (not the host system)."

# RUNNING precedes guest-agent readiness for VMs. Wait before the first mutating exec.
info "waiting for $YARD_INSTANCE_NAME agent"
incus_wait_yard_agent "instance '$YARD_INSTANCE_NAME' agent did not become ready" || die "$AGENT_WAIT_ERROR"

# Common base policy, independent of optional profiles. Never unmount or stop a
# running /tmp; readiness reports when the installed policy still needs reboot.
incus exec "$YARD_INSTANCE_NAME" "${PROJ[@]}" -T -- sh -s -- apply \
  < "$SCRIPT_DIR/guest-disk-tmp.sh"
incus config set "$YARD_INSTANCE_NAME" user.subyard.disk_tmp v1 "${PROJ[@]}"

PREVIEW_SOURCE="$SCRIPT_DIR/../config/preview/subyard-preview"
[ -f "$PREVIEW_SOURCE" ] && [ ! -L "$PREVIEW_SOURCE" ] && [ -r "$PREVIEW_SOURCE" ] \
  || die "static preview helper source is unavailable"
incus config set "$YARD_INSTANCE_NAME" user.subyard.preview_sha256 pending "${PROJ[@]}" \
  || die "could not invalidate preview convergence"
incus config set "$YARD_INSTANCE_NAME" user.subyard.preview_endpoint_sha256 pending "${PROJ[@]}" \
  || die "could not invalidate preview endpoint convergence"

if [ "${ALLOWS_CODING_TOOLS:-true}" != false ]; then
incus config set "$YARD_INSTANCE_NAME" user.subyard.ccusage_version pending "${PROJ[@]}" \
  || die "could not invalidate ccusage convergence"
fi

# --- 1. provision inside the yard --------------------------------------------
# Guest output goes to stderr, which yard keeps for a failed run.
# Quoted heredoc: nothing expands on the host; vars arrive via --env.
subyard_guest_work_prefix
info "provisioning inside $YARD_INSTANCE_NAME (packages, Docker, user, /srv, services)"
{
  # Transport the existing download policy as code, without persistent guest files.
  declare -f _subyard_download_retryable subyard_download_https_atomic
  cat <<'EOS'
export DEBIAN_FRONTEND=noninteractive
# Retire the exact legacy Subyard setting. On IPv4-only networks, APT failure
# output may lead with IPv6 "Network is unreachable" before the IPv4 error.
if [ ! -L /etc/apt/apt.conf.d/99force-ipv4 ] && [ -f /etc/apt/apt.conf.d/99force-ipv4 ] &&
    printf "Acquire::ForceIPv4 \"true\";\n" | cmp -s - /etc/apt/apt.conf.d/99force-ipv4; then
  rm -- /etc/apt/apt.conf.d/99force-ipv4
fi
# Apt retries individual downloads, never package installation or profile hooks.
printf '%s\n' 'Acquire::Retries "5";' \
  | install -m 0644 /dev/stdin /etc/apt/apt.conf.d/99subyard-retries
# Provisioning does not reinstall installed packages, and a recreated yard starts
# from a new root filesystem, so kept archives are not reused. Drop downloaded
# archives after each successful install, and those an earlier provisioning kept.
printf 'APT::Keep-Downloaded-Packages "false";\n' > /etc/apt/apt.conf.d/99subyard-no-archive-cache
apt-get clean
apt-get update -qq

# Core packages; project toolchains come from profiles.
apt-get install -y -qq \
  ca-certificates curl gnupg lsb-release sudo \
  openssh-server git git-lfs jq ripgrep rsync make build-essential zip unzip python3
git lfs install --system >/dev/null 2>&1 || true

# A yard may itself host a nested Incus bridge. Keep Docker from changing the yard's global
# FORWARD policy to DROP; Docker's own bridge isolation rules remain in place. Write this before
# first install/start so nested networking is also correct on fresh yards and after reboot.
docker_forwarding_converge() {
  local config_changed="${1:?docker_forwarding_converge needs config state}"
  [ "$config_changed" != 1 ] || systemctl restart docker
  command -v iptables >/dev/null 2>&1 \
    && iptables -S FORWARD | grep -x >/dev/null -- '-P FORWARD DROP' \
    && iptables -P FORWARD ACCEPT
  return 0
}

install -d -m 0755 /etc/docker
docker_config=/etc/docker/daemon.json
docker_config_changed=0
if [ -e "$docker_config" ]; then
  jq -e 'type == "object"' "$docker_config" >/dev/null \
    || { echo "$docker_config must contain a JSON object" >&2; exit 1; }
  if ! jq -e '."ip-forward-no-drop" == true' "$docker_config" >/dev/null; then
    docker_config_tmp="$(mktemp /etc/docker/.daemon.json.XXXXXX)"
    jq '. + {"ip-forward-no-drop": true}' "$docker_config" > "$docker_config_tmp"
    install -m 0644 "$docker_config_tmp" "$docker_config"
    rm -f "$docker_config_tmp"
    docker_config_changed=1
  fi
else
  docker_config_tmp="$(mktemp /etc/docker/.daemon.json.XXXXXX)"
  printf '%s\n' '{"ip-forward-no-drop":true}' > "$docker_config_tmp"
  install -m 0644 "$docker_config_tmp" "$docker_config"
  rm -f "$docker_config_tmp"
  docker_config_changed=1
fi

# Use Docker's installer for distro-aware repository setup and select packages explicitly.
docker_install() (
  installer="$(mktemp /tmp/subyard-docker-install.XXXXXX)"
  trap 'rm -f -- "$installer"' EXIT
  chmod 0600 "$installer"
  subyard_download_https_atomic https://get.docker.com "$installer" 0600 root root
  # The installer fetches Docker's apt key with a single curl. Retry its transport
  # failures as the download helper does; its other failures and timeouts are final.
  attempt=1 delay=1
  until timeout --signal=TERM --kill-after=5 600 sh "$installer" --setup-repo; do
    status=$?
    [ "$status" != 124 ] && [ "$attempt" -lt 4 ] && _subyard_download_retryable "$status" \
      || return "$status"
    printf 'Subyard: Docker repository setup failed (attempt %s/4); retrying in %ss\n' \
      "$attempt" "$delay" >&2
    sleep "$delay"
    delay=$((delay * 2)) attempt=$((attempt + 1))
  done
  # Keep Docker CE's other recommendations, including AppArmor and pigz.
  # Exclude absent extras and the CLI's suggested Model plugin for this transaction.
  packages=(docker-ce docker-ce-cli containerd.io docker-compose-plugin docker-buildx-plugin)
  for package in docker-ce-rootless-extras docker-model-plugin; do
    package_status="$(dpkg-query -W -f='${db:Status-Status}' "$package" 2>/dev/null || true)"
    case "$package_status" in
      ''|not-installed|config-files) packages+=("${package}-") ;;
    esac
  done
  timeout --signal=TERM --kill-after=5 600 apt-get install -y -qq --no-remove "${packages[@]}"
)
if ! command -v docker >/dev/null 2>&1; then
  docker_install
else
  docker_forwarding_converge "$docker_config_changed"
fi

# Groups + unprivileged dev user (Stage 1: dev is in docker group; agents are not).
# dev's uid is pinned to DEV_UID so it lines up with the shift-mapped host-mount owner.
groupadd -f yard
groupadd -f kvm
if ! id -u "$DEV_USER" >/dev/null 2>&1; then
  useradd -u "$DEV_UID" -m -s /bin/bash "$DEV_USER" \
    || { echo "uid $DEV_UID is taken in the yard — set a free DEV_UID in config/subyard.env" >&2; exit 1; }
elif [ "$(id -u "$DEV_USER")" != "$DEV_UID" ]; then
  echo "WARNING: $DEV_USER uid $(id -u "$DEV_USER") != DEV_UID $DEV_UID — host mounts won't map to $DEV_USER" >&2
fi
usermod -aG yard,kvm,docker "$DEV_USER"

# dev sudo: reconcile the developer's managed passwordless grant inside the guest.
reconcile_dev_sudo() {
  local sudoers="$1"
  # prompt keeps an existing grant here; init publishes a new one only after the coding-agent
  # approval policies are installed, so an interrupted init never leaves sudo without prompts.
  if [ "$DEV_SUDO" = prompt ] && [ ! -e "$sudoers" ]; then
    return 0
  fi
  if [ "$DEV_SUDO" = yes ] || [ "$DEV_SUDO" = prompt ]; then
    printf '%s ALL=(ALL) NOPASSWD:ALL\n' "$DEV_USER" > "$sudoers.tmp"
    chmod 0440 "$sudoers.tmp"
    visudo -cf "$sudoers.tmp" >/dev/null && mv -f "$sudoers.tmp" "$sudoers" || { rm -f "$sudoers.tmp"; echo "sudoers validation failed — left dev without sudo" >&2; }
  elif [ "$DEV_SUDO" = no ]; then
    rm -f "$sudoers"
  else
    echo "DEV_SUDO must be yes, no or prompt — left the sudoers grant unchanged" >&2
    exit 1
  fi
}
reconcile_dev_sudo "/etc/sudoers.d/90-subyard-$DEV_USER"

# /srv skeleton (generic core; profile caches like android-sdk come in Phase 4).
# Own + group-share ONLY the skeleton dirs this script creates, NON-recursively. A recursive
# chown/chmod over /srv is destructive here: /srv/workspaces/<id>/src holds shift-mapped bind
# projects (real host files — host uid == container uid under shift), and /srv/env-secrets/<id>
# holds 0600 per-project secrets — a `chown -R root:yard` + `chmod -R g+rwX` would rewrite host
# file ownership and make those secrets group-readable/writable to the yard group. So touch only
# the dirs we own and never descend into per-project data (created later by project-* tooling).
srv_skel=(/srv /srv/cache /srv/workspaces /srv/agents /srv/stacks /srv/images /srv/bin)
mkdir -p "${srv_skel[@]}"
chown root:yard "${srv_skel[@]}"
chmod g+rwXs "${srv_skel[@]}"   # g+rwX + setgid (dirs) so new subdirs inherit the yard group

# Services live in the container's own systemd (does not touch host systemd).
# Report unit results without exposing service output that may contain secrets.
yard_service_failure_diagnostics() {
  local unit result
  for unit in ssh.service docker.service; do
    ! timeout --kill-after=1 3 systemctl is-active --quiet "$unit" || continue
    result="$(timeout --kill-after=1 3 systemctl show "$unit" --property=Result --value 2>/dev/null)" || result=
    [[ "$result" =~ ^[a-z-]{1,32}$ ]] || result=unknown
    printf 'yard service %s failed to start: result=%s\n' "$unit" "$result"
    printf 'inspect journal: journalctl -u %s -b\n' "$unit"
  done
}
if systemctl enable --now ssh docker; then
  :
else
  services_exit=$?
  yard_service_failure_diagnostics >&2 || true
  exit "$services_exit"
fi
# Verify the inventory API used by native callers; provisioning consumes no info fields.
docker_api_started=$EPOCHREALTIME
if timeout --kill-after=1 10 docker container ls -a --format '{{.Names}}' >/dev/null 2>&1; then
  :
else
  docker_api_exit=$?
  docker_api_ended=$EPOCHREALTIME
  # Keep diagnostic interpreter startup off the original readiness boundary.
  if ! python3 - "$docker_api_exit" "$docker_api_started" "$docker_api_ended" >&2 2>/dev/null <<'PY'
from decimal import Decimal
import json
import subprocess
import sys
import time


def emit(**record):
    print(json.dumps(dict(diagnostic="docker-provision-startup", **record)), flush=True)


def run(arguments, stdout=subprocess.DEVNULL):
    try:
        return subprocess.run(arguments, stdout=stdout, stderr=subprocess.DEVNULL)
    except OSError:
        # Report execution failure without exception paths or environment details.
        return subprocess.CompletedProcess(arguments, None, stdout=b"")


elapsed_ms = int((Decimal(sys.argv[3]) - Decimal(sys.argv[2])) * 1000)
emit(probe="container-enumeration", exit=int(sys.argv[1]), elapsed_ms=elapsed_ms,
     clock="realtime", budget_ms=10000, kill_after_ms=1000)

# Failure-only comparisons cannot replace the original readiness failure.
for probe, arguments in (
    ("info", ["info"]),
    ("server-version", ["version", "--format", "{{.Server.Version}}"]),
):
    started = time.monotonic()
    result = run(["timeout", "--kill-after=1", "10", "docker", *arguments])
    emit(probe=probe, exit=result.returncode,
         elapsed_ms=int((time.monotonic() - started) * 1000), budget_ms=10000, kill_after_ms=1000)

enums = {
    "Type": {"simple", "exec", "forking", "oneshot", "dbus", "notify", "notify-reload", "idle"},
    "LoadState": {"loaded", "not-found", "error", "masked", "bad-setting", "merged", "stub"},
    "ActiveState": {"active", "reloading", "inactive", "failed", "activating", "deactivating",
                    "maintenance", "refreshing"},
    "SubState": {"dead", "start-pre", "start", "start-post", "running", "exited", "reload",
                 "stop", "stop-sigterm", "stop-sigkill", "stop-post", "failed", "auto-restart",
                 "auto-restart-queued", "cleaning"},
    "Result": {"success", "resources", "timeout", "exit-code", "signal", "core-dump",
               "watchdog", "start-limit-hit", "oom-kill", "protocol", "exec-condition", "assert"},
}
numbers = {"MainPID", "ControlPID", "ExecMainStatus", "NRestarts",
           "ExecMainStartTimestampMonotonic", "InactiveExitTimestampMonotonic",
           "ActiveEnterTimestampMonotonic"}
properties = ",".join([*enums, *sorted(numbers)])
for unit in ("docker.service", "containerd.service"):
    started = time.monotonic()
    result = run(["timeout", "--kill-after=1", "3", "systemctl", "show", unit,
                  "--property=" + properties], stdout=subprocess.PIPE)
    state = {}
    if result.returncode == 0:
        for line in result.stdout.decode("utf-8", errors="replace").splitlines():
            key, separator, value = line.partition("=")
            if separator and key in enums:
                state[key] = value if value in enums[key] else "unknown"
            elif separator and key in numbers:
                state[key] = value if value.isascii() and value.isdigit() and len(value) <= 20 else "unknown"
    emit(probe="service-state", unit=unit, exit=result.returncode,
         elapsed_ms=int((time.monotonic() - started) * 1000), budget_ms=3000,
         kill_after_ms=1000, state=state)
PY
  then
    echo 'Docker startup diagnostics unavailable' >&2
  fi
  echo 'Docker API is unavailable after service startup' >&2
  exit 1
fi
EOS
} | incus exec "$YARD_INSTANCE_NAME" "${PROJ[@]}" --env DEV_USER="$DEV_USER" --env DEV_UID="$DEV_UID" --env DEV_SUDO="$DEV_SUDO" --env CODING_TOOL_INTEGRATIONS="${CODING_TOOL_INTEGRATIONS:-}" --env HOST_LINKS="${HOST_LINKS:-}" -- "${SUBYARD_GUEST_WORK[@]}" bash -euo pipefail -s >&2
ok "in-yard provisioning complete"

bash "$SCRIPT_DIR/refresh-installed-guest-runtime.sh" --yes

# --- 4. fix /dev/kvm device GID to the in-yard 'kvm' group --------------------
echo "KVM gid:"
if incus_has_device instance "$YARD_INSTANCE_NAME" "$INCUS_PROJECT" kvm; then
  KVM_GID="$(incus exec "$YARD_INSTANCE_NAME" "${PROJ[@]}" -- getent group kvm | cut -d: -f3)"
  if [ -n "${KVM_GID:-}" ]; then
    # Nested hosts reject the gid property on unix-char devices — degrade with a warn
    # (KVM stays root-owned in the yard; the emulator then needs sudo/acl there).
    if err="$(incus config device set "$YARD_INSTANCE_NAME" kvm gid "$KVM_GID" "${PROJ[@]}" 2>&1)"; then
      ok "set kvm device gid=$KVM_GID (matches in-yard 'kvm' group)"
    elif printf '%s' "$err" | grep >/dev/null "nested container"; then
      warn "nested host: kvm device gid not settable — /dev/kvm stays root-owned in the yard"
    else
      printf '%s\n' "$err" >&2
      die "could not set the kvm device gid"
    fi
  else
    warn "could not resolve in-yard 'kvm' GID — skipping gid fix"
  fi
else
  ok "no core kvm device (nested-VM yards only) — nothing to fix"
fi

# --- summary -----------------------------------------------------------------
echo
ok "Phase 3 done."
cat <<MSG

Verify:
  incus exec $YARD_INSTANCE_NAME "${PROJ[@]}" -- systemctl --no-pager status ssh docker
  incus exec $YARD_INSTANCE_NAME "${PROJ[@]}" -- docker compose version
  incus exec $YARD_INSTANCE_NAME "${PROJ[@]}" -- id $DEV_USER          # groups: yard kvm docker
  incus exec $YARD_INSTANCE_NAME "${PROJ[@]}" -- /usr/local/bin/ccusage --version
  incus exec $YARD_INSTANCE_NAME "${PROJ[@]}" -- su - $DEV_USER -c '/usr/local/bin/ccusage --version'
  incus exec $YARD_INSTANCE_NAME "${PROJ[@]}" -- ls -la /srv

Next:
  - Phase 4: dependency profile (e.g. android) — caches into /srv/cache (per profile).
  - Phase 7: VS Code / SSH proxy ports.
MSG
