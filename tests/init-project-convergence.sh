#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=tests/helpers/test-lib.sh
. "$ROOT/tests/helpers/test-lib.sh"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/subyard-init-project.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT

# shellcheck source=tests/helpers/test-context.sh
. "$ROOT/tests/helpers/test-context.sh"
setup_test_context "$TMP"
export SRV_POOL=default SRV_VOLUME=yard-srv STORAGE_POOL=default
export HOME="$TMP/home"
export PATH="$TMP/bin:$PATH"
export MOCK_INCUS_LOG="$TMP/incus.log"
export MOCK_PROJECT="$TMP/project"
export MOCK_PROJECT_OWNER="$TMP/project-owner"
export MOCK_RAW_EFFECTIVE=''
export MOCK_RAW_LOCAL=''
export MOCK_PROFILE_RAW=''
export MOCK_GUEST_RULE_INPUT="$TMP/page-reporting-rule"
export MOCK_QEMU_LOG="$TMP/qemu.log"
export MOCK_PROFILE_DEVICES="$TMP/profile-devices"
: > "$MOCK_PROFILE_DEVICES"
mkdir -p "$HOME" "$TMP/bin"

cat > "$TMP/bin/incus" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
printf '%s|%s\n' "${INCUS_PROJECT:-}" "$*" >>"$MOCK_INCUS_LOG"
case "${1:-} ${2:-}" in
  'info ') exit 0 ;;
  'query /1.0/projects')
    [ "${MOCK_PROJECTS_UNREADABLE:-0}" = 0 ] || exit 1
    if [ -e "$MOCK_PROJECT" ]; then printf '["/1.0/projects/subyard"]\n'; else printf '["/1.0/projects/subyard-other"]\n'; fi ;;
  'project create')
    [ "${INCUS_PROJECT:-}" = default ]
    if IFS= read -r unexpected; then
      printf 'project create consumed stdin: %s\n' "$unexpected" >&2
      exit 91
    fi
    touch "$MOCK_PROJECT"
    shift 3
    while [ "${1:-}" = -c ]; do printf '%s\n' "$2"; shift 2; done > "$MOCK_PROJECT_OWNER"
    [ "${MOCK_PROJECT_CREATE_STOPS:-0}" = 0 ] || exit 130
    ;;
  'project set')
    if [[ "${4:-}" = user.subyard.installation=* ]]; then
      printf '%s\n' "${@:4}" > "$MOCK_PROJECT_OWNER"
      chmod 0600 "$MOCK_PROJECT_OWNER"
    fi
    ;;
  'project unset') ;;
  'project get')
    if [ -e "$MOCK_PROJECT_OWNER" ]; then
      awk -F= -v key="${4:-}" '$1==key {sub(/^[^=]*=/, ""); print}' "$MOCK_PROJECT_OWNER"
    fi
    ;;
  'profile get')
    [ "${4:-}" != raw.qemu.conf ] || printf '%s\n' "$MOCK_PROFILE_RAW"
    ;;
  'config get')
    if [ "${4:-}" = raw.qemu.conf ]; then
      case "${5:-}" in
        --expanded) printf '%s\n' "$MOCK_RAW_EFFECTIVE" ;;
        --project) printf '%s\n' "$MOCK_RAW_LOCAL" ;;
        *) exit 90 ;;
      esac
    fi
    ;;
  'exec '*)
    [ "${MOCK_GUEST_EXEC_FAIL:-0}" = 0 ] || exit 1
    case "$*" in
      *'count=0'*) printf '%s\n' "${MOCK_GUEST_BITS:-000001}" ;;
      *'systemd-tmpfiles --create'*) cat > "$MOCK_GUEST_RULE_INPUT" ;;
      *'expected=$1'*) printf '%s\n' "${MOCK_GUEST_STATE:-ready}" ;;
      *) exit 90 ;;
    esac
    ;;
  'query /1.0/profiles/default?project=subyard')
    [ "${MOCK_PROFILE_UNREADABLE:-0}" = 0 ] || exit 1
    jq -Rn '{devices: ([inputs | {key: ., value: {}}] | from_entries)}' < "$MOCK_PROFILE_DEVICES"
    ;;
  'profile device')
    [ "${3:-}" = add ] && ! grep -Fxq -- "$5" "$MOCK_PROFILE_DEVICES" || { printf 'Error: The device already exists\n' >&2; exit 1; }
    printf '%s\n' "$5" >> "$MOCK_PROFILE_DEVICES"
    ;;
  *) printf 'unexpected incus call: %s\n' "$*" >&2; exit 90 ;;
esac
MOCK
chmod +x "$TMP/bin/incus"

if MOCK_PROJECTS_UNREADABLE=1 "$ROOT/scripts/02-create-project.sh" --yes >"$TMP/output" 2>&1; then fail 'an unreadable project list was accepted'; fi
grep -Fq "could not read whether project 'subyard' exists" "$TMP/output" || fail 'the failed project read was not reported'
[ ! -e "$MOCK_PROJECT" ] || fail 'an unreadable project was taken for an absent one'

# Interrupted right after Incus created the project: it must already be this installation's.
if MOCK_PROJECT_CREATE_STOPS=1 "$ROOT/scripts/02-create-project.sh" --yes >/dev/null; then fail 'interrupted creation succeeded'; fi
"$ROOT/scripts/02-create-project.sh" --yes >/dev/null || fail 'a repeat refused the project that an interrupted one created'
rm "$MOCK_PROJECT" "$MOCK_PROJECT_OWNER" "$MOCK_INCUS_LOG"
: > "$MOCK_PROFILE_DEVICES"
"$ROOT/scripts/02-create-project.sh" --yes >/dev/null <<<'must-not-reach-incus'
"$ROOT/scripts/02-create-project.sh" --yes >/dev/null

[ "$(grep -Fc 'default|project create subyard' "$MOCK_INCUS_LOG")" = 1 ] \
  || fail 'project creation did not use the default Incus context exactly once'
[ "$(cat "$MOCK_PROFILE_DEVICES")" = $'root\neth0' ] || fail 'default profile devices did not converge on a repeat'
: > "$MOCK_INCUS_LOG"
if MOCK_PROFILE_UNREADABLE=1 "$ROOT/scripts/02-create-project.sh" --yes >"$TMP/unreadable.out" 2>&1; then
  fail 'an unreadable profile was taken for one without devices'
fi
! grep -Fq 'profile device add' "$MOCK_INCUS_LOG" || fail 'a failed profile read added devices'
printf 'ok: project creation closes stdin and is independent of its absent context\n'

cp "$MOCK_PROJECT_OWNER" "$TMP/owned-project"
rm "$MOCK_PROJECT_OWNER"
: > "$MOCK_INCUS_LOG"
if "$ROOT/scripts/02-create-project.sh" --yes > "$TMP/unmarked.out" 2>&1; then
  fail 'existing unmarked project was claimed'
fi
! grep -Eq 'project (set|unset)|profile device add' "$MOCK_INCUS_LOG" || fail 'unmarked project changed before ownership refusal'
grep -Fq 'no proven installation ownership' "$TMP/unmarked.out" || fail 'unmarked legacy project lacked continuation diagnostic'
cp "$TMP/owned-project" "$MOCK_PROJECT_OWNER"
sed -i "s|^user.subyard.data_home=.*|user.subyard.data_home=$TMP/another-installation|" "$MOCK_PROJECT_OWNER"
: > "$MOCK_INCUS_LOG"
if "$ROOT/scripts/02-create-project.sh" --yes > "$TMP/foreign.out" 2>&1; then
  fail 'another installation project was claimed'
fi
! grep -Eq 'project (set|unset)|profile device add' "$MOCK_INCUS_LOG" || fail 'foreign project changed before refusal'
cp "$TMP/owned-project" "$MOCK_PROJECT_OWNER"

# The native CLI supplies canonical SRV_POOL; STORAGE_POOL is a physical alias.
env -u STORAGE_POOL SRV_POOL=custom-approved-pool "$ROOT/scripts/02-create-project.sh" --yes >/dev/null
grep -F 'user.subyard.srv_pool=custom-approved-pool' "$MOCK_INCUS_LOG" | grep -F >/dev/null 'user.subyard.storage_pool=custom-approved-pool' \
  || fail 'project ownership did not retain the approved canonical custom pool without an alias'

cat > "$TMP/bin/qemu-system-x86_64" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >>"$MOCK_QEMU_LOG"
case "$*" in
  --version) printf 'QEMU emulator version %s\n' "${MOCK_QEMU_VERSION:-8.2.0}" ;;
  '-device virtio-balloon-pci,help')
    [ "${MOCK_QEMU_PROBE_FAIL:-0}" = 0 ] || exit 1
    printf '%s\n' "${MOCK_QEMU_PROPERTY:-free-page-reporting=<bool>}"
    ;;
  *) exit 90 ;;
esac
MOCK
chmod +x "$TMP/bin/qemu-system-x86_64"

: > "$MOCK_INCUS_LOG"
VM_FREE_PAGE_REPORTING=1 YARD_KIND=vm "$ROOT/scripts/02-create-project.sh" --yes >/dev/null
grep -Fxq 'subyard|project set subyard restricted.virtual-machines.lowlevel allow' "$MOCK_INCUS_LOG" \
  || fail 'opted-in VM project did not authorize the fixed VM override'

# shellcheck source=scripts/lib-vm-page-reporting.sh
. "$ROOT/scripts/lib-vm-page-reporting.sh"
vm_page_reporting_check_host || fail 'tested QEMU reporting property was rejected'
MOCK_QEMU_VERSION=7.2.0
export MOCK_QEMU_VERSION
vm_page_reporting_check_host || fail 'QEMU reporting property outside the former version list was rejected'
! grep -Fxq -- --version "$MOCK_QEMU_LOG" || fail 'reporting queried the QEMU version'
MOCK_QEMU_PROPERTY=other-property
export MOCK_QEMU_PROPERTY
if vm_page_reporting_check_host >/dev/null 2>"$TMP/host-error"; then fail 'missing QEMU reporting property accepted'; fi
grep -Fq 'has no free-page-reporting property' "$TMP/host-error" || fail 'missing QEMU property lacked a precise diagnostic'
MOCK_QEMU_PROBE_FAIL=1
export MOCK_QEMU_PROBE_FAIL
if vm_page_reporting_check_host >/dev/null 2>"$TMP/host-error"; then fail 'failed QEMU property probe accepted'; fi
grep -Fq 'cannot inspect QEMU virtio-balloon-pci reporting capability' "$TMP/host-error" || fail 'failed QEMU probe lacked a precise diagnostic'
: > "$MOCK_QEMU_LOG"
: > "$MOCK_INCUS_LOG"
VM_FREE_PAGE_REPORTING=0 "$ROOT/scripts/02-create-project.sh" --yes >/dev/null
[ ! -s "$MOCK_QEMU_LOG" ] || fail 'ordinary project probed QEMU reporting'
! grep -Fq 'restricted.virtual-machines.lowlevel' "$MOCK_INCUS_LOG" \
  || fail 'container project gained the VM low-level grant'
: > "$MOCK_INCUS_LOG"
VM_FREE_PAGE_REPORTING=0 YARD_KIND=vm "$ROOT/scripts/02-create-project.sh" --yes >/dev/null
grep -Fxq 'subyard|project set subyard restricted.virtual-machines.lowlevel allow' "$MOCK_INCUS_LOG" \
  || fail 'VM project did not authorize the fixed VM device policy'
[ ! -s "$MOCK_QEMU_LOG" ] || fail 'VM project without reporting probed QEMU reporting'
unset MOCK_QEMU_PROBE_FAIL MOCK_QEMU_PROPERTY

for MOCK_RAW_EFFECTIVE in "$VM_PAGE_REPORTING_CONF" "$VM_NO_DISPLAY_CONF" "$VM_NO_DISPLAY_CONF"$'\n'"$VM_PAGE_REPORTING_CONF"; do
  MOCK_RAW_LOCAL="$MOCK_RAW_EFFECTIVE"
  vm_page_reporting_check_raw subyard-vpn yard-vpn true || fail 'owner local override rejected'
done
for previous in '' "$VM_NO_DISPLAY_CONF"; do
  [ "$(VM_FREE_PAGE_REPORTING=0 vm_raw_qemu_target "$previous")" = "$VM_NO_DISPLAY_CONF" ] || fail 'headless target changed'
  [ "$(VM_FREE_PAGE_REPORTING=1 vm_raw_qemu_target "$previous")" = "$VM_NO_DISPLAY_CONF"$'\n'"$VM_PAGE_REPORTING_CONF" ] \
    || fail 'reporting target lost the display removal or the balloon property'
done
[ "$(VM_FREE_PAGE_REPORTING=0 vm_raw_qemu_target "$VM_PAGE_REPORTING_CONF")" = "$VM_NO_DISPLAY_CONF"$'\n'"$VM_PAGE_REPORTING_CONF" ] \
  || fail 'disabling reporting removed an installed override'
MOCK_RAW_EFFECTIVE="$VM_NO_DISPLAY_CONF"$'\n[device "qemu_balloon"]\ndeflate-on-oom = "on"'
MOCK_RAW_LOCAL="$MOCK_RAW_EFFECTIVE"
if vm_page_reporting_check_raw subyard-vpn yard-vpn true >/dev/null 2>&1; then
  fail 'foreign owner-like raw QEMU override accepted'
fi
MOCK_RAW_EFFECTIVE="$VM_PAGE_REPORTING_CONF"
MOCK_RAW_LOCAL=''
if vm_page_reporting_check_raw subyard-vpn yard-vpn true >/dev/null 2>&1; then
  fail 'inherited raw QEMU override accepted'
fi
MOCK_RAW_EFFECTIVE='-device virtio-balloon-pci'
if vm_page_reporting_check_raw subyard-vpn yard-vpn true >/dev/null 2>&1; then
  fail 'foreign raw QEMU override accepted'
fi
MOCK_PROFILE_RAW="$VM_PAGE_REPORTING_CONF"
if vm_page_reporting_check_profile subyard-vpn >/dev/null 2>&1; then
  fail 'raw QEMU override inherited from project profile was accepted'
fi
MOCK_GUEST_BITS=000001
export MOCK_GUEST_BITS
vm_page_reporting_check_guest subyard-vpn yard-vpn || fail 'negotiated guest reporting bit was rejected'
vm_page_reporting_prepare_guest subyard-vpn yard-vpn || fail 'fixed guest reporting order was not installed'
printf '%s\n' "$VM_PAGE_REPORTING_TMPFILES_RULE" | cmp -s - "$MOCK_GUEST_RULE_INPUT" \
  || fail 'guest reporting order rule differed from fixed content'
MOCK_GUEST_STATE=rule-mode
export MOCK_GUEST_STATE
guest_check_rc=0
vm_page_reporting_check_guest subyard-vpn yard-vpn >/dev/null 2>"$TMP/guest-error" || guest_check_rc=$?
[ "$guest_check_rc" = 10 ] || fail 'guest reporting rule ownership drift did not return 10'
grep -Fq 'ownership or mode drifted' "$TMP/guest-error" \
  || fail 'guest reporting rule ownership drift lacked a precise diagnostic'
MOCK_GUEST_STATE=order-value
guest_check_rc=0
vm_page_reporting_check_guest subyard-vpn yard-vpn >/dev/null 2>"$TMP/guest-error" || guest_check_rc=$?
[ "$guest_check_rc" = 10 ] || fail 'guest reporting order drift did not return 10'
grep -Fq 'page_reporting_order is not 1' "$TMP/guest-error" \
  || fail 'guest reporting order drift lacked a precise diagnostic'
MOCK_GUEST_STATE=ready
MOCK_GUEST_BITS=100000
if vm_page_reporting_check_guest subyard-vpn yard-vpn > /dev/null 2> "$TMP/guest-error"; then
  fail 'guest feature bit 0 was mistaken for negotiated reporting bit 5'
fi
grep -Fq 'feature bit 5 was not negotiated' "$TMP/guest-error" \
  || fail 'missing negotiated bit did not give a precise diagnostic'
MOCK_GUEST_BITS=missing
if vm_page_reporting_check_guest subyard-vpn yard-vpn >/dev/null 2>&1; then
  fail 'missing guest balloon device was accepted'
fi
MOCK_GUEST_BITS=invalid
if vm_page_reporting_check_guest subyard-vpn yard-vpn >/dev/null 2>&1; then
  fail 'malformed guest feature bits were accepted'
fi
MOCK_GUEST_EXEC_FAIL=1
export MOCK_GUEST_EXEC_FAIL
if vm_page_reporting_check_guest subyard-vpn yard-vpn >/dev/null 2>&1; then
  fail 'unavailable guest agent was accepted'
fi
unset MOCK_GUEST_EXEC_FAIL
MOCK_GUEST_BITS=000001
VM_FREE_PAGE_REPORTING=1 YARD_KIND=vm \
  "$ROOT/scripts/03-create-subyard.sh" --check-page-reporting-guest >/dev/null \
  || fail 'read-only guest reporting check rejected the negotiated feature'
MOCK_GUEST_BITS=000000
guest_check_rc=0
VM_FREE_PAGE_REPORTING=1 YARD_KIND=vm \
  "$ROOT/scripts/03-create-subyard.sh" --check-page-reporting-guest >/dev/null 2>&1 \
  || guest_check_rc=$?
[ "$guest_check_rc" = 10 ] || fail 'read-only guest reporting check did not return drift 10'
printf 'ok: owner VM reporting preflight rejects unsupported and inherited raw QEMU settings\n'

# shellcheck source=scripts/lib-vm-storage.sh
. "$ROOT/scripts/lib-vm-storage.sh"
# shellcheck source=scripts/lib/host.sh
. "$ROOT/scripts/lib/host.sh"
SRV_VOLUME_SIZE=2GiB
[ "$(vm_storage_size_bytes)" = 2147483648 ] || fail 'VM block volume size was not converted exactly'
SRV_VOLUME_SIZE=2GB
if vm_storage_size_bytes >/dev/null 2>&1; then fail 'ambiguous block volume size accepted'; fi
SRV_VOLUME_SIZE=2GiB
YARD_KIND=vm
SRV_VOLUME_TYPE=block
SRV_POOL=default
SRV_VOLUME=yard-srv
vm_storage_volume_exists() { return 0; }
vm_storage_volume() { printf '%s\n' '{"content_type":"filesystem","config":{"size":"2GiB","user.subyard.storage":"v1"}}'; }
storage_result=0
( die() { exit 77; }; vm_storage_attach >/dev/null 2>&1 ) || storage_result=$?
[ "$storage_result" = 77 ] || fail 'foreign VM volume was accepted for block attachment'
MOCK_STORAGE_FORMAT=pending
MOCK_MOUNT_UUID=11111111-1111-1111-1111-111111111111
vm_storage_volume() {
  printf '{"content_type":"block","config":{"size":"2GiB","user.subyard.storage":"v1","user.subyard.format":"%s","user.subyard.uuid":"11111111-1111-1111-1111-111111111111"}}\n' "$MOCK_STORAGE_FORMAT"
}
power_state() { printf 'RUNNING\n'; }
incus() {
  case "$1" in
    exec) printf '%s\n' "$MOCK_MOUNT_UUID" ;;
    query) printf '{"devices":{"srv":{"type":"disk","pool":"default","source":"yard-srv","io.bus":"virtio-scsi"}}}\n' ;;
    *) return 1 ;;
  esac
}
if vm_storage_check; then fail 'pending VM state volume was considered converged'; fi
MOCK_STORAGE_FORMAT=ready
MOCK_MOUNT_UUID=22222222-2222-2222-2222-222222222222
if vm_storage_check; then fail 'wrong guest /srv mount was considered converged'; fi
MOCK_MOUNT_UUID=11111111-1111-1111-1111-111111111111
vm_storage_check || fail 'ready VM state volume with matching guest mount was rejected'

ROOT_DISK_SIZE=10GiB
# Without a prior limit, only a yard that provably does not exist gets one.
root_limit() ( # <yard rows, or unread>
  YARD_KIND=vm limited="$TMP/root-limited"
  rm -f "$limited"
  incus() {
    case "$1 $2 ${3:-}" in
      'profile device get') ;;
      'profile device set') : > "$limited" ;;
      'list '*) [ "$listed" != unread ] && printf '%s' "$listed" ;;
      *) return 1 ;;
    esac
  }
  listed="$1"
  (vm_storage_prepare) >/dev/null 2>&1 || :
  [ -e "$limited" ]
)
root_limit '' || fail 'a new VM got no root disk limit'
! root_limit $'yard,RUNNING\n' || fail 'an existing VM got a root disk limit'
! root_limit unread || fail 'an unreadable VM got a root disk limit'
ALLOWS_HOST_ACCESS=false
MOCK_PROFILE='{"devices":{"root":{"type":"disk","pool":"default","path":"/","size":"10GiB"},"eth0":{"type":"nic","network":"incusbr0"}}}'
MOCK_INSTANCE='{"devices":{"srv":{"type":"disk","pool":"default","source":"yard-srv","io.bus":"virtio-scsi"}},"expanded_devices":{"root":{"type":"disk","pool":"default","path":"/","size":"10GiB"},"eth0":{"type":"nic","network":"incusbr0"},"srv":{"type":"disk","pool":"default","source":"yard-srv","io.bus":"virtio-scsi"}}}'
incus() {
  [ "$1" = query ] || return 90
  case "$2" in
    /1.0/instances/*) printf '%s\n' "$MOCK_INSTANCE" ;;
    /1.0/profiles/default*) printf '%s\n' "$MOCK_PROFILE" ;;
    *) return 90 ;;
  esac
}
vm_storage_check_device_boundary false || fail 'managed effective VM devices were rejected'
baseline="$MOCK_INSTANCE"
MOCK_INSTANCE="$(jq -c '.devices.eth0=(.expanded_devices.eth0 + {"ipv4.address":"10.0.0.2"}) | .expanded_devices.eth0=.devices.eth0' <<<"$baseline")"
vm_storage_check_device_boundary false || fail 'managed local NIC address was rejected by host access boundary'
MOCK_INSTANCE="$(jq -c '.expanded_devices.eth0.network="foreign"' <<<"$MOCK_INSTANCE")"
if vm_storage_check_device_boundary false >/dev/null 2>&1; then fail 'foreign primary NIC was accepted'; fi
MOCK_INSTANCE="$(jq -c '.expanded_devices["host-cache"]={"type":"disk","source":"/srv/cache","path":"/mnt/cache"}' <<<"$baseline")"
if vm_storage_check_device_boundary false >/dev/null 2>&1; then fail 'inherited host disk was accepted'; fi
MOCK_INSTANCE="$(jq -c '.expanded_devices["host-kvm"]={"type":"unix-char","source":"/dev/kvm","path":"/dev/kvm"}' <<<"$baseline")"
if vm_storage_check_device_boundary false >/dev/null 2>&1; then fail 'inherited host device was accepted'; fi
MOCK_INSTANCE="$(jq -c '.devices.root={"type":"disk","pool":"other","path":"/","size":"20GiB"} | .expanded_devices.root=.devices.root' <<<"$baseline")"
if vm_storage_check_device_boundary false >/dev/null 2>&1; then fail 'local root override was accepted'; fi
MOCK_INSTANCE="$(jq -c '.expanded_devices.root.size="20GiB"' <<<"$baseline")"
if vm_storage_check_device_boundary false >/dev/null 2>&1; then fail 'effective root size drift was accepted'; fi
MOCK_INSTANCE="$(jq -c --arg source "$SUBYARD_HOME/e2e/routes" '
  .devices["subyard-e2e-routes"]={"type":"disk","source":$source,"path":"/var/lib/subyard/e2e-routes","readonly":"true"} |
  .expanded_devices["subyard-e2e-routes"]=.devices["subyard-e2e-routes"]' <<<"$baseline")"
vm_storage_check_device_boundary true || fail 'exact old Subyard route mount cannot be removed safely'
if vm_storage_check_device_boundary false >/dev/null 2>&1; then fail 'old Subyard route mount remained after removal boundary'; fi
MOCK_INSTANCE="$baseline"
printf 'ok: effective VM root and host-device boundary rejects inherited and local overrides\n'
