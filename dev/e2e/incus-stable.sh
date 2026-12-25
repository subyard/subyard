#!/usr/bin/env bash
# The product on the newest Incus of the Zabbly stable channel, which is ahead of the LTS that
# every other lane uses. The version is deliberately not pinned: a client whose output changes
# must fail here. The leased host moves to stable before it has a yard; upgrading a host with a
# running yard is a different contract.
#
# The profile lane named by SUBYARD_E2E_PROFILE_ROUTE_LANE then runs on the same host. It owns a
# real published route and proves with connections that the port opens and closes.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=tests/helpers/release-candidate.sh
. "$ROOT/tests/helpers/release-candidate.sh"
# shellcheck source=tests/helpers/incus-seed-remote.bash
. "$ROOT/tests/helpers/incus-seed-remote.bash"

die() { printf 'incus-stable: %s\n' "$*" >&2; exit 2; }
pass() { printf 'PASS: %s\n' "$*"; }
[ "${SUBYARD_E2E_VM:-}" = 1 ] || die 'run through dev/agent-e2e.sh --vm 1'
profile_lane="${SUBYARD_E2E_PROFILE_ROUTE_LANE:?name the profile lane that owns a published route}"
[ -f "$ROOT/$profile_lane" ] || die "no profile lane at $profile_lane"

if ! incus storage show default --project default >/dev/null 2>&1; then
  platform="$HOME/.cache/subyard-e2e-platform"
  install -d -m 0700 "$platform"
  (
    # shellcheck source=tests/helpers/test-context.sh
    . "$ROOT/tests/helpers/test-context.sh"
    setup_test_context "$platform/bootstrap"
    SUBYARD_USER="$(id -un)"
    export SUBYARD_USER SUBYARD_OPERATOR_HOME="$HOME" SUBYARD_CONFIG_DIR="$ROOT/config"
    export SUBYARD_CONFIG_HOME="$platform/bootstrap-config" SUBYARD_HOME="$platform"
    export STORAGE_PATH="$platform/incus/incus/storage" HOST_BASE="$platform/bootstrap-host-data"
    export RESTRICTED_DISK_PATHS="$HOST_BASE"
    set -a
    # shellcheck source=config/host.env
    . "$ROOT/config/host.env"
    set +a
    prepare_test_incus_dispatcher "$ROOT"
    bash "$ROOT/scripts/01-install-incus.sh" --yes --zabbly
  ) || die 'the product installer did not prepare Incus'
fi
if ! id -nG | tr ' ' '\n' | grep -x >/dev/null incus-admin; then
  printf -v command 'exec env SUBYARD_E2E_VM=1 SUBYARD_E2E_TYPE=%q SUBYARD_E2E_PROFILE_ROUTE_LANE=%q bash %q' \
    "${SUBYARD_E2E_TYPE:-}" "$profile_lane" "$ROOT/dev/e2e/incus-stable.sh"
  exec sg incus-admin -c "$command"
fi

STATE="$(mktemp -d /var/tmp/subyard-incus-stable.XXXXXX)"
name="stable-${STATE##*.}"
name="${name,,}"
project="subyard-$name" instance="yard-$name" launcher=''
# The operator home is private too: the profile lane installs its own release for the real one.
export SUBYARD_OPERATOR_HOME="$STATE/operator" SUBYARD_CONFIG_HOME="$STATE/config" SUBYARD_HOME="$STATE/data"
install -d -m 0700 "$SUBYARD_OPERATOR_HOME" "$SUBYARD_CONFIG_HOME" "$SUBYARD_HOME"
export YARD_RUNTIME_ROOT="$STATE/runtime" SUBYARD_NO_AUDIT=1 SUBYARD_KEYS_SYSTEMD_SKIP_ENABLE=1 MIN_DISK_GIB=1
unset YARD_ENGINE_PATH
yard() { "$launcher" -Y "$name" "$@"; }
remove_yard() {
  [ -n "$launcher" ] || return 0
  # Another registered yard keeps the shared Incus platform out of this teardown.
  install -d -m 0700 "$SUBYARD_CONFIG_HOME/yards/platform-sentinel"
  printf 'SSH_PORT=64996\n' >"$SUBYARD_CONFIG_HOME/yards/platform-sentinel/config.env"
  chmod 0600 "$SUBYARD_CONFIG_HOME/yards/platform-sentinel/config.env"
  yard teardown --yes && ! incus project show "$project" >/dev/null 2>&1 || return 1
  launcher=''
}
cleanup() {
  local original=$? failed=0
  trap - EXIT INT TERM
  set +e
  remove_yard || failed=1
  e2e_seed_close || failed=1
  if [ "$failed" = 0 ]; then sudo -n find "$STATE" -depth -delete || failed=1; fi
  printf 'incus-stable: original_exit=%s cleanup_failed=%s\n' "$original" "$failed"
  [ "$original" != 0 ] || [ "$failed" = 0 ] || original=3
  exit "$original"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

[ -z "$(incus list --all-projects --format csv -c n)" ] || die 'the leased host already has an instance'
server_version() { incus version | sed -n 's/^Server version: //p'; }
before="$(server_version)"
sudo -n env ROOT="$ROOT" bash -euc '
  . "$ROOT/scripts/lib/ui.sh"
  . "$ROOT/scripts/lib/host.sh"
  add_zabbly_lts_repo
  sed "s|/incus/lts-6\.0$|/incus/stable|" /etc/apt/sources.list.d/zabbly-incus-lts-6.0.sources \
    >/etc/apt/sources.list.d/zabbly-incus-stable.sources
  chmod 0644 /etc/apt/sources.list.d/zabbly-incus-stable.sources
  apt-get update -qq
  DEBIAN_FRONTEND=noninteractive apt-get install -y -qq incus incus-client
' || die 'could not move the host to the Zabbly stable channel'
after="$(server_version)"
printf 'evidence: incus_before=%s incus_stable=%s\n' "$before" "$after"
dpkg --compare-versions "$after" ge 7.7 || die "the stable channel served Incus $after"

launcher_path="$(release_candidate_install "$ROOT" "$STATE")"
image=images:debian/13 shift=''
if [ "${SUBYARD_E2E_TYPE:-}" = system-container ]; then
  e2e_seed_open "$STATE" subyard-e2e-debian-13-minimal-container \
    env HOME="$SUBYARD_OPERATOR_HOME" incus || die 'cannot serve the seeded image'
  image="${seed_image:?loopback image unavailable}" shift='SHIFT_MODE=acl'
fi
write_config() { # <memory limit> <mount>...
  local memory="$1" IFS=$'\n'
  shift
  install -d -m 0700 "$SUBYARD_CONFIG_HOME/yards/$name"
  {
    printf 'YARD_IMAGE=%s\nYARD_IMAGE_FALLBACK=%s\nLIMITS_MEMORY=%s\n%s\n' "$image" "$image" "$memory" "$shift"
    printf 'SSH_PORT=32411\nCODING_TOOL_INTEGRATIONS=\nENVIRONMENT_PROFILES=\nFORWARD_SSH_AGENT=0\nHOST_LINKS=\n'
    printf 'HOST_BASE=%s\nRESTRICTED_DISK_PATHS=%s\nHOST_MOUNTS="%s"\n' "$STATE/host" "$STATE/host" "$*"
  } >"$SUBYARD_CONFIG_HOME/yards/$name/config.env"
  chmod 0600 "$SUBYARD_CONFIG_HOME/yards/$name/config.env"
}
mounted() { incus exec "$instance" --project "$project" -- mountpoint -q "$1"; }

write_config 1536MiB host-kept:/mnt/kept:ro:0755 host-dropped:/mnt/dropped:ro:0755
launcher="$launcher_path"
yard init --yes || die 'the first init failed'
yard start --yes
mounted /mnt/kept && mounted /mnt/dropped || die 'the first init did not attach both mounts'
yard init --yes || die 'the repeated init failed'
pass 'init and a repeated init'

write_config 1792MiB host-kept:/mnt/kept:ro:0755
yard init --yes || die 'init with a changed limit and a removed mount failed'
yard start --yes
[ "$(incus config get "$instance" limits.memory --project "$project")" = 1792MiB ] || die 'init did not apply the changed limit'
mounted /mnt/kept || die 'init dropped a declared mount'
if mounted /mnt/dropped; then die 'init left a mount that is no longer declared'; fi
pass 'a changed limit and a removed mount'

remove_yard || die 'teardown failed'
e2e_seed_close || die 'could not close the seeded image remote'
seed_listener=''
unset SUBYARD_OPERATOR_HOME SUBYARD_CONFIG_HOME SUBYARD_HOME YARD_RUNTIME_ROOT
bash "$ROOT/$profile_lane" || die "the profile route lane failed on Incus $after"
# The product installs from the LTS channel; a silent move back would test the wrong Incus.
[ "$(server_version)" = "$after" ] || die "the lane ended on Incus $(server_version), not $after"
pass "the profile route opens and closes on Incus $after"
