#!/usr/bin/env bash
# Host-free contracts for the L1 physical provisioner.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
[ "${SUBYARD_TEST_PROCESS_OWNER:-}" = "$PPID" ] \
  || exec python3 "$ROOT/dev/test-processes.py" bash "$0" "$@"
# shellcheck source=tests/helpers/test-lib.sh
. "$ROOT/tests/helpers/test-lib.sh"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/subyard-test-vms.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT
PROVISION="$ROOT/scripts/e2e-lab/provision.sh"

# Never invoke a function being tested in an if/! condition: Bash would suppress errexit
# throughout its body and hide failed intermediate commands.
expect_failure() {
  local rc
  set +e
  ( set -e; "$@" ) > "$TMP/refusal" 2>&1
  rc=$?
  set -e
  [ "$rc" -ne 0 ] || fail "accepted: $*"
}
(
  id() { fail 'sourcing queried the host account'; }
  install() { fail 'sourcing installed files'; }
  systemctl() { fail 'sourcing changed services'; }
  # shellcheck source=scripts/e2e-lab/provision.sh
  . "$PROVISION"
  declare -F prepare_test_vm_config >/dev/null
)
(
  subyard_download_https_atomic() { fail 'streamed execution downloaded before root guard'; }
  id() { printf '1000\n'; }
  export -f subyard_download_https_atomic id
  expect_failure bash -u -s < "$PROVISION"
  grep -Fxq 'test-vms provision requires root inside the yard' "$TMP/refusal" \
    || fail 'streamed provisioner did not reach its root guard'
)
# shellcheck source=scripts/e2e-lab/provision.sh
. "$PROVISION"

# The package function calls the real progress helper and bounded native command fixtures.
(
  package_calls="$TMP/package-calls"
  apt-get() { [ "$1" = -s ] || printf '%s\n' "$*" >> "$package_calls"; }
  version_ok() { return 0; }
  sleep() { return 1; }
  mkdir "$TMP/metadata-bin"
  printf '#!/bin/sh\nexit 0\n' > "$TMP/metadata-bin/mkisofs"
  chmod 0700 "$TMP/metadata-bin/mkisofs"
  packages='-y -qq --no-install-recommends incus qemu-system-x86 qemu-utils ovmf openssh-client nftables genisoimage'
  # The install step after a finished download needs no package source.
  for step in all install; do
    : > "$package_calls"
    E2E_PROVISION_STEP="$step" PATH="$TMP/metadata-bin:$PATH" reconcile_inner_packages
    { [ "$step" = install ] || printf 'update -qq\ninstall --download-only %s\n' "$packages"
      printf 'install %s\nclean\n' "$packages"; } > "$TMP/package-expected"
    cmp "$TMP/package-expected" "$package_calls" || fail "package requests changed: $step"
  done
  # A package change refuses new leases and waits for a running acquire. The lease
  # store is not locked while the packages install.
  (
    export SUBYARD_INNER_INCUS_APPARMOR_DROPIN="$TMP/pool-unit"
    inner_apparmor_unit > "$TMP/pool-unit"
    E2E_VM_STATE_DIR="$TMP/pool"; mkdir "$E2E_VM_STATE_DIR"; store="$E2E_VM_STATE_DIR/leases.json"
    printf '{"slots":[{"state": "provisioning"}]}\n' > "$store"
    apt-get() {
      if [ "$1" = -s ]; then printf 'Inst incus\n'; return; fi
      left=$(($(cat "$store.update-until") - $(date +%s)))
      [ "$left" -gt 780 ] && [ "$left" -lt 900 ] || fail "new leases are refused for $left seconds"
      grep -q '"held"' "$store" || fail 'packages changed under a running acquire'
      flock -n "$store.lock" true || fail 'the lease store is locked while the packages install'
      : > "$TMP/pool-installed"
    }
    sleep() { [ "$1" = 2 ] && sed -i s/provisioning/held/ "$store"; }
    E2E_PROVISION_STEP=install PATH="$TMP/metadata-bin:$PATH" reconcile_inner_packages
    [ -e "$TMP/pool-installed" ] || fail 'the packages were not installed'
    open_test_vm_pool
    [ ! -e "$store.update-until" ] || fail 'new leases stayed refused after the package change'
    # A changed unit restarts Incus without a package change.
    printf '{"slots":[{"state":"provisioning"}]}\n' > "$store"
    (
      SUBYARD_INNER_INCUS_APPARMOR_DROPIN="$TMP/changed-unit"
      apt-get() { :; }
      E2E_PROVISION_STEP=install PATH="$TMP/metadata-bin:$PATH" reconcile_inner_packages
    )
    grep -q '"held"' "$store" || fail 'Incus restarts for its unit under a running acquire'
    open_test_vm_pool

    pool_refusal() {
      if E2E_POOL_WAIT_SECONDS=0 await_test_vm_acquires 2> "$TMP/pool-refusal"; then fail "the wait passed: $1"; fi
      grep -Fq "$2" "$TMP/pool-refusal" || fail "refusal of the wait: $1"
      [ ! -e "$store.update-until" ] || fail "new leases stayed refused: $1"
    }
    # An acquire that holds the lock may be about to create its VMs.
    command flock "$store.lock" sh -c 'touch "$1/pool-locked"; sleep 2; sed -i s/held/provisioning/ "$2"' sh "$TMP" "$store" &
    until [ -e "$TMP/pool-locked" ]; do command sleep 0.05; done
    flock() { shift 2; command flock -w 0 "$@"; }
    pool_refusal 'a busy lock' 'repeat yard update'
    unset -f flock
    pool_refusal 'an acquire that began before the refusal' 'repeat yard update'
    wait
    sed -i s/provisioning/held/ "$store"
    flock() { return 66; }
    pool_refusal 'a failed lock' 'cannot be checked'
  )
  # Only a package or a unit that restarts Incus is reported.
  (
    export SUBYARD_INNER_INCUS_APPARMOR_DROPIN="$TMP/report-unit"
    [ "$(report_inner_incus_restart)" = inner-incus=restarts ] || fail 'a changed unit was not reported'
    inner_apparmor_unit > "$TMP/report-unit"
    [ -z "$(report_inner_incus_restart)" ] || fail 'a restart was reported without a change'
    for answer in "printf 'Inst incus\\n'" "printf 'Conf incus\\n'" false; do
      apt-get() { eval "$answer"; }
      [ "$(report_inner_incus_restart)" = inner-incus=restarts ] || fail "a package change was not reported: $answer"
    done
  )
  # A dead source ends the download step before anything is installed.
  apt-get() { printf '%s\n' "$*" >> "$package_calls"; [ "$2" != --download-only ]; }
  : > "$package_calls"
  expect_failure download_inner_packages
  ! grep -q '^install -y' "$package_calls" || fail 'a failed download installed packages'
  # Isolate command lookup from any system mkisofs, leaving only the tested shell functions.
  expect_failure env PATH="$TMP/missing" /bin/bash -c '
    subyard_download_https_atomic() { :; }
    . "$1"
    apt-get() { :; }; version_ok() { return 0; }; sleep() { return 1; }
    reconcile_inner_packages
  ' bash "$PROVISION"
  grep -Fxq 'mkisofs is required for VM cloud-init metadata disks' "$TMP/refusal" \
    || fail 'missing metadata prerequisite diagnostic'
)
(
  sleep() { command sleep 0.02; }
  printf() {
    command printf "$@"
    case "$1" in *'still working,'*) touch "$TMP/progress-seen";; esac
  }
  run_with_progress 'fixture success' timeout 5 bash -c '
    until [ -e "$1" ]; do sleep 0.01; done
  ' bash "$TMP/progress-seen" > "$TMP/progress"
  set +e
  run_with_progress 'fixture failure' bash -c 'exit 23' >> "$TMP/progress"
  rc=$?
  set -e
  [ "$rc" = 23 ] || fail 'progress helper lost command failure status'
  grep -Fq 'fixture success (still working,' "$TMP/progress" \
    || fail 'progress helper did not report a slow operation'
  [ -z "$(jobs -pr)" ] || fail 'progress helper left its ticker running'
)

budget_fixture=(NESTED_E2E_VMS=1 DEV_USER=dev E2E_DISK_BUDGET=120GiB
  E2E_CACHE_BUDGET=20GiB E2E_DISK_RESERVE=6GiB E2E_MEMORY_RESERVE=3GiB E2E_VM_OVERHEAD=768MiB
  E2E_VM_IMAGE=images:debian/13/cloud E2E_VM_CPU=4 E2E_VM_MEMORY=4GiB E2E_VM_DISK=20GiB
  E2E_VM_SLOT_COUNT=2 E2E_VM_BOOT_TIMEOUT=300 E2E_VM_MAX_CPU=6 E2E_VM_MAX_MEMORY=16GiB E2E_VM_STATE_DIR=/var/lib/subyard/test-vms
  E2E_BROKER_SOURCE=test-yard E2E_AGENT_USER=subyard-e2e-agent E2E_AGENT_HOME=/var/lib/subyard/e2e-agent
  E2E_AGENT_PUBLIC_KEY=)
config_command='. "$1"; prepare_test_vm_config "$2"; cat "$config_candidate"'
env "${budget_fixture[@]}" bash -c "$config_command" bash "$PROVISION" "$TMP/config" > "$TMP/config-output"
# The ticker of a step that returns at once is killed before it drops the EXIT trap.
env "${budget_fixture[@]}" bash -s "$PROVISION" "$TMP/config" > "$TMP/ticker-output" <<'EOF' \
  || fail 'a killed ticker deleted the settings of the broker'
. "$1"
prepare_test_vm_config "$2"
sleep() { command sleep 0.1; }
for _ in {1..100}; do run_with_progress step true; [ -s "$config_candidate" ]; done
EOF
[ -z "$(find "$TMP/config" -name '.test-vms.env.*' -print)" ] || fail 'the streamed provisioner left its settings candidate'
cat > "$TMP/config-expected" <<'EOF'
NESTED_E2E_VMS=1
DEV_USER=dev
E2E_DISK_BUDGET=120GiB
E2E_CACHE_BUDGET=20GiB
E2E_DISK_RESERVE=6GiB
E2E_MEMORY_RESERVE=3GiB
E2E_VM_OVERHEAD=768MiB
E2E_RECIPE_ROOT=/usr/local/libexec/subyard/e2e-recipes
E2E_VM_IMAGE=images:debian/13/cloud
E2E_VM_CPU=4
E2E_VM_MEMORY=4GiB
E2E_VM_DISK=20GiB
E2E_VM_SLOT_COUNT=2
E2E_VM_BOOT_TIMEOUT=300
E2E_VM_MAX_CPU=6
E2E_VM_MAX_MEMORY=16GiB
E2E_VM_MAX_DISK=100GiB
E2E_VM_STATE_DIR=/var/lib/subyard/test-vms
E2E_BROKER_SOURCE=test-yard
E2E_AGENT_USER=subyard-e2e-agent
E2E_AGENT_HOME=/var/lib/subyard/e2e-agent
E2E_AGENT_PUBLIC_KEY=''
EOF
cmp "$TMP/config-expected" "$TMP/config-output" || fail 'config serialization changed'
env "${budget_fixture[@]}" E2E_DISK_BUDGET=0GiB bash -c "$config_command" \
  bash "$PROVISION" "$TMP/config" > "$TMP/unlimited-config"
grep -Fxq E2E_DISK_BUDGET=0GiB "$TMP/unlimited-config" || fail 'unlimited disk budget was lost'
for ceiling in E2E_VM_MAX_CPU=0 E2E_VM_MAX_CPU=many E2E_VM_MAX_MEMORY=16G E2E_VM_MAX_DISK=0GiB; do
  expect_failure env "${budget_fixture[@]}" "$ceiling" bash -c "$config_command" bash "$PROVISION" "$TMP/config"
  grep -Fxq "invalid ${ceiling%%=*}" "$TMP/refusal" || fail "wrong shape ceiling refusal: $ceiling"
done
env "${budget_fixture[@]}" E2E_VM_MAX_CPU= bash -c "$config_command" bash "$PROVISION" "$TMP/config" > "$TMP/auto-config"
grep -Fxq E2E_VM_MAX_CPU=auto "$TMP/auto-config" || fail 'unset CPU ceiling did not default to auto'
for budget_name in E2E_CACHE_BUDGET E2E_DISK_RESERVE E2E_MEMORY_RESERVE E2E_VM_OVERHEAD; do
  expect_failure env "${budget_fixture[@]}" "$budget_name=0GiB" bash -c "$config_command" bash "$PROVISION" "$TMP/config"
  grep -Fxq "invalid $budget_name" "$TMP/refusal" || fail "wrong zero-budget refusal: $budget_name"
done
for budget_name in E2E_DISK_BUDGET E2E_CACHE_BUDGET E2E_DISK_RESERVE E2E_MEMORY_RESERVE E2E_VM_OVERHEAD; do
  expect_failure env "${budget_fixture[@]}" "$budget_name=" bash -c "$config_command" bash "$PROVISION" "$TMP/config"
  grep -Fxq "missing $budget_name" "$TMP/refusal" || fail "wrong missing-budget refusal: $budget_name"
done

# Verify the installed workers use the candidate while the published config is still old.
mkdir "$TMP/broker-units"
cat > "$TMP/worker" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
[ "$*" = '_test-vms-worker reconcile-pool --yes' ]
[ "$(cat "$PUBLISHED_CONFIG")" = old-config ]
[ "$SUBYARD_TEST_VMS_CONFIG" != "$PUBLISHED_CONFIG" ]
cmp "$EXPECTED_CONFIG" "$SUBYARD_TEST_VMS_CONFIG"
printf 'reconcile\n' >> "$BROKER_CALLS"
exit "$RECONCILE_RC"
EOF
chmod 0700 "$TMP/worker"
for reconcile_rc in 19 0; do
  printf 'old-config\n' > "$TMP/config/test-vms.env"
  : > "$TMP/broker-calls"
  set +e
  env "${budget_fixture[@]}" RECONCILE_RC="$reconcile_rc" PUBLISHED_CONFIG="$TMP/config/test-vms.env" \
    EXPECTED_CONFIG="$TMP/config-expected" BROKER_CALLS="$TMP/broker-calls" \
    bash -c '
      . "$1"
      systemctl() { printf "%s\n" "$*" >> "$BROKER_CALLS"; }
      prepare_test_vm_config "$2"
      write_test_vm_broker_units "$3"
      reconcile_test_vm_broker "$2/test-vms.env" "$4"
    ' bash "$PROVISION" "$TMP/config" "$TMP/broker-units" "$TMP/worker"
  rc=$?
  set -e
  [ "$rc" = "$reconcile_rc" ] || fail 'broker reconciliation lost its failure status'
  [ -z "$(find "$TMP/config" -name '.test-vms.env.*' -print)" ] || fail 'config candidate leaked'
  if [ "$reconcile_rc" = 19 ]; then
    [ "$(cat "$TMP/config/test-vms.env")" = old-config ] || fail 'failed pool reconciliation published config'
    ! grep -q '^enable ' "$TMP/broker-calls" || fail 'failed pool reconciliation enabled broker'
  else
    cmp "$TMP/config-expected" "$TMP/config/test-vms.env" || fail 'successful pool reconciliation lost config'
    [ "$(stat -c '%a' "$TMP/config/test-vms.env")" = 644 ] || fail 'config mode changed'
    cat > "$TMP/broker-expected" <<'EOF'
disable --now subyard-test-vms-gc.timer
daemon-reload
start subyardtestvms.slice
set-property --runtime subyardtestvms.slice MemoryMax=2G MemorySwapMax=2G
reconcile
enable --now subyard-test-vms-lease-reaper.timer
enable --now subyard-test-vms-broker.service
EOF
    cmp "$TMP/broker-expected" "$TMP/broker-calls" || fail 'broker startup order changed'
  fi
done
for expected in 'MemoryMax=2G' 'MemorySwapMax=2G'; do
  grep -Fxq "$expected" "$TMP/broker-units/subyardtestvms.slice" || fail "missing worker limit: $expected"
done
grep -Fxq 'LoadCredential=subyard-broker-request:/run/subyard-test-vms-workers/%N.json' \
  "$TMP/broker-units/subyard-test-vms-worker-.service.d/zzzz-subyard-credentials.conf" || fail 'worker credential binding lost'
grep -Fxq 'ExecStart=/usr/local/libexec/subyard/test-vms-inner _test-vms-worker gc' \
  "$TMP/broker-units/subyard-test-vms-lease-reaper.service" || fail 'reaper lost worker entrypoint'
for expected in 'OnBootSec=1min' 'OnUnitActiveSec=1min' 'Persistent=true'; do
  grep -Fxq "$expected" "$TMP/broker-units/subyard-test-vms-lease-reaper.timer" || fail "missing reaper timing: $expected"
done
for expected in 'ExecStart=/usr/local/libexec/subyard/test-vms-inner _test-vms-worker broker-start' \
  'ExecStart=/usr/local/libexec/subyard/test-vms-inner _test-vms-worker gc' \
  'ExecStop=/usr/local/libexec/subyard/test-vms-inner _test-vms-worker drain-all'; do
  grep -Fxq "$expected" "$TMP/broker-units/subyard-test-vms-broker.service" || fail "missing broker lifecycle: $expected"
done
# A package upgrade restarts Incus; a unit that requires it would drain every lease.
! grep -q '^\(Requires\|BindsTo\|PartOf\|Requisite\)=.*incus' "$TMP/broker-units/subyard-test-vms-broker.service" \
  || fail 'an Incus restart stops the broker'

(
  mkdir "$TMP/policy"
  export E2E_AGENT_USER=subyard-e2e-agent
  visudo() { [ "$*" = "-cf $TMP/policy/sudoers" ]; }
  sshd() { [ "$*" = -t ]; }
  systemctl() { [ "$*" = 'reload ssh.service' ]; }
  reconcile_agent_sshd_policy "$TMP/policy/helper" "$TMP/policy/sudoers" "$TMP/policy/ssh.conf" "$TMP/policy/grants"
  # Without a grant list no key authenticates.
  [ -z "$("$TMP/policy/helper" subyard-e2e-agent ssh-ed25519 AAAA+/==)" ] || fail 'controller helper admitted a key without grants'
  printf '%s\n' 'alpha ssh-ed25519 AAAA+/==' '- ssh-ed25519 BBBB' > "$TMP/policy/grants"
  expected='restrict,command="sudo -n /usr/local/libexec/subyard/test-vms-inner _test-vms-facade alpha" ssh-ed25519 AAAA+/=='
  [ "$("$TMP/policy/helper" subyard-e2e-agent ssh-ed25519 AAAA+/==)" = "$expected" ] || fail 'controller helper lost granted facade'
  expected='restrict,command="sudo -n /usr/local/libexec/subyard/test-vms-inner _test-vms-facade -" ssh-ed25519 BBBB'
  [ "$("$TMP/policy/helper" subyard-e2e-agent ssh-ed25519 BBBB)" = "$expected" ] || fail 'controller helper lost owner grant'
  for arguments in 'dev ssh-ed25519 AAAA+/==' 'subyard-e2e-agent ssh-rsa AAAA+/==' 'subyard-e2e-agent ssh-ed25519 CCCC' \
    'subyard-e2e-agent ssh-ed25519 bad;blob' 'subyard-e2e-agent ssh-ed25519'; do
    read -r -a helper_arguments <<< "$arguments"
    [ -z "$("$TMP/policy/helper" "${helper_arguments[@]}")" ] || fail 'controller helper admitted invalid key'
  done
  grep -Fxq 'subyard-e2e-agent ALL=(root) NOPASSWD: /usr/local/libexec/subyard/test-vms-inner _test-vms-facade *' "$TMP/policy/sudoers" || fail 'facade sudo admission changed'
  for expected in 'PasswordAuthentication no' 'KbdInteractiveAuthentication no' '    AuthorizedKeysFile none' \
    '    AuthorizedKeysCommand /usr/local/libexec/subyard/test-vms-authorized-key %u %t %k' \
    '    AuthorizedKeysCommandUser nobody'; do
    grep -Fxq "$expected" "$TMP/policy/ssh.conf" || fail "SSH policy lost: $expected"
  done
  [ "$(stat -c '%a' "$TMP/policy/helper")" = 755 ] \
    && [ "$(stat -c '%a' "$TMP/policy/sudoers")" = 440 ] \
    && [ "$(stat -c '%a' "$TMP/policy/ssh.conf")" = 644 ] || fail 'controller policy modes changed'
  # Root can replace a 0440 file; the ownership fixture runs as the unprivileged test user.
  chmod u+w "$TMP/policy/sudoers"
  reconcile_agent_sshd_policy "$TMP/policy/helper" "$TMP/policy/sudoers" "$TMP/policy/ssh.conf"
  [ -x "$TMP/policy/helper" ] || fail 'controller helper disappeared on reconciliation'
)
(
  DEV_USER=dev
  getent() { [ "$1" = group ]; }
  id() { case "$1" in -u) printf '1000\n';; -nG) printf 'dev incus-admin yard\n';; esac; }
  gpasswd() { printf '%s\n' "$*" >> "$TMP/access-calls"; }
  usermod() { printf 'usermod %s\n' "$*" >> "$TMP/access-calls"; }
  groupadd() { printf 'groupadd %s\n' "$*" >> "$TMP/access-calls"; }
  reconcile_test_vm_state_directory() { :; }
  reconcile_agent_account() { :; }
  reconcile_slot_accounts() { :; }
  reconcile_agent_sshd_policy() { printf 'policy\n' >> "$TMP/access-calls"; return "${POLICY_RC:-0}"; }
  retire_agent_static_keys() { printf 'retire\n' >> "$TMP/access-calls"; }
  reconcile_test_vm_access
  [ "$(cat "$TMP/access-calls")" = $'-d dev incus-admin\n-d dev yard\npolicy\nretire' ] || fail 'controller migration order or privileged groups changed'
  : > "$TMP/access-calls"
  POLICY_RC=1 expect_failure reconcile_test_vm_access
  ! grep -q '^retire$' "$TMP/access-calls" || fail 'static key retired after policy failure'
)

# Model ownership only; file types, modes, link counts and replacement are native filesystem checks.
account_fixture() {
  fixture_primary="$(command id -gn)"
  id() { case "$1" in -u) printf '1001\n';; -gn|-nG) printf '%s\n' "$fixture_primary";; esac; }
  usermod() { printf '%s\n' "$*" >> "$TMP/account-calls"; }
  useradd() { printf '%s\n' "$*" >> "$TMP/account-calls"; }
  gpasswd() { printf '%s\n' "$*" >> "$TMP/account-calls"; }
  chown() { printf '%s\n' "$*" >> "$TMP/account-calls"; }
  install() {
    printf 'install %s\n' "$*" >> "$TMP/account-calls"
    local -a arguments=()
    while [ "$#" -gt 0 ]; do
      case "$1" in -o|-g) shift 2;; *) arguments+=("$1"); shift;; esac
    done
    command install "${arguments[@]}"
  }
  stat() {
    local mode links target="${!#}"
    mode="$(command stat -c '%a' "$target")"
    links="$(command stat -c '%h' "$target")"
    case "$2" in
      %u:%h) printf '%s:%s\n' "${FIXTURE_UID:-0}" "$links";;
      %U:%G:%a:%h) printf '%s:%s:%s:%s\n' "${FIXTURE_OWNER:-root}" "$fixture_primary" "$mode" "$links";;
      %u:%g:%a) printf '%s:%s:%s\n' "${FIXTURE_UID:-0}" "${FIXTURE_GID:-0}" "$mode";;
      %u:%a) printf '%s:%s\n' "${FIXTURE_UID:-0}" "$mode";;
      %g)
        if [[ "$target" = */authorized_keys ]]; then
          printf '%s\n' "${FIXTURE_KEYS_GID:-${FIXTURE_SSH_GID:-1001}}"
        else printf '%s\n' "${FIXTURE_SSH_GID:-1001}"; fi;;
      *) command stat "$@";;
    esac
  }
}
(
  account_fixture
  E2E_AGENT_USER=subyard-e2e-agent E2E_AGENT_HOME="$TMP/account"
  reconcile_agent_account
  grep -Fxq "install -d -m 0750 -o root -g $fixture_primary $E2E_AGENT_HOME/.ssh" "$TMP/account-calls" || fail 'SSH directory lost root ownership'
  printf 'legacy static key\n' > "$E2E_AGENT_HOME/.ssh/authorized_keys"
  old_inode="$(command stat -c '%i' "$E2E_AGENT_HOME/.ssh/authorized_keys")"
  retire_agent_static_keys
  grep -Fq "root:$fixture_primary $E2E_AGENT_HOME/.ssh/.authorized_keys." "$TMP/account-calls" || fail 'retirement candidate lost root ownership'
  [ ! -s "$E2E_AGENT_HOME/.ssh/authorized_keys" ] \
    && [ "$(command stat -c '%i' "$E2E_AGENT_HOME/.ssh/authorized_keys")" != "$old_inode" ] || fail 'static key was not atomically retired'
  [ "$(command stat -c '%a' "$E2E_AGENT_HOME/.ssh/authorized_keys")" = 640 ] || fail 'retired keys lost protected mode'
  printf 'legacy static key\n' > "$E2E_AGENT_HOME/.ssh/authorized_keys"
  mv() { return 17; }
  expect_failure retire_agent_static_keys
  [ "$(cat "$E2E_AGENT_HOME/.ssh/authorized_keys")" = 'legacy static key' ] || fail 'failed key rename changed admission'
  [ -z "$(find "$E2E_AGENT_HOME/.ssh" -name '.authorized_keys.*' -print)" ] || fail 'failed key rename leaked candidate'
  unset -f mv
  FIXTURE_OWNER=foreign expect_failure retire_agent_static_keys
  FIXTURE_UID=1001 expect_failure reconcile_agent_account
  ln "$E2E_AGENT_HOME/.ssh/authorized_keys" "$TMP/key-hardlink"
  expect_failure reconcile_agent_account
  expect_failure retire_agent_static_keys
  rm "$TMP/key-hardlink" "$E2E_AGENT_HOME/.ssh/authorized_keys"
  ln -s "$TMP/config-output" "$E2E_AGENT_HOME/.ssh/authorized_keys"
  expect_failure reconcile_agent_account
  expect_failure retire_agent_static_keys
  rm "$E2E_AGENT_HOME/.ssh/authorized_keys"
  mkdir "$E2E_AGENT_HOME/.ssh/authorized_keys"
  expect_failure reconcile_agent_account
  rm -r "$E2E_AGENT_HOME/.ssh"
  ln -s "$TMP/policy" "$E2E_AGENT_HOME/.ssh"
  expect_failure reconcile_agent_account
)
(
  account_fixture
  E2E_VM_SLOT_COUNT=1
  homes="$TMP/slots" home="$TMP/slots/1"
  getent() { printf 'subyard-e2e-slot-1:x:1001:1001::%s:%s\n' "${SLOT_ACCOUNT_HOME:-$home}" "${SLOT_ACCOUNT_SHELL:-/bin/sh}"; }
  mkdir -p "$home/.ssh"
  chmod 0755 "$home"; chmod 0750 "$home/.ssh"
  : > "$home/.ssh/authorized_keys"; chmod 0640 "$home/.ssh/authorized_keys"
  legacy_slot_home_is_recognizable "$home"
  reconcile_slot_accounts "$homes"
  [ "$(cat "$home/.subyard-managed")" = test-vms-v1 ] || fail 'slot marker was not written exactly'
  slot_home_has_managed_marker "$home"
  chmod 0600 "$home/.subyard-managed"
  expect_failure reconcile_slot_accounts "$homes"
  chmod 0644 "$home/.subyard-managed"
  FIXTURE_UID=1001 expect_failure reconcile_slot_accounts "$homes"
  FIXTURE_GID=1001 expect_failure reconcile_slot_accounts "$homes"
  SLOT_ACCOUNT_HOME=/foreign expect_failure reconcile_slot_accounts "$homes"
  SLOT_ACCOUNT_SHELL=/bin/bash expect_failure reconcile_slot_accounts "$homes"
  printf 'foreign\n' > "$home/.subyard-managed"
  expect_failure reconcile_slot_accounts "$homes"
  # Even a recognizable legacy home must not override a present invalid marker.
  rm "$home/.subyard-managed"; ln -s "$TMP/config-output" "$home/.subyard-managed"
  expect_failure reconcile_slot_accounts "$homes"
  rm "$home/.subyard-managed"
  FIXTURE_SSH_GID=0 expect_failure reconcile_slot_accounts "$homes"
  FIXTURE_KEYS_GID=1002 expect_failure reconcile_slot_accounts "$homes"
  printf 'foreign key\n' > "$home/.ssh/authorized_keys"
  expect_failure reconcile_slot_accounts "$homes"
  : > "$home/.ssh/authorized_keys"; chmod 0660 "$home/.ssh/authorized_keys"
  expect_failure reconcile_slot_accounts "$homes"
  # A preexisting home without an account is subject to the same refusal.
  id() { case "$1" in -u) return 1;; -gn) printf '%s\n' "$fixture_primary";; *) return 64;; esac; }
  expect_failure reconcile_slot_accounts "$homes"
)

(
  mkdir "$TMP/firewall-bin"
  cat > "$TMP/firewall-bin/nft" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> "$NFT_CALLS"
[ "$*" != '-f -' ] || cat > "$NFT_RULES"
EOF
  chmod 0700 "$TMP/firewall-bin/nft"
  export PATH="$TMP/firewall-bin:$PATH" NFT_CALLS="$TMP/nft-calls" NFT_RULES="$TMP/nft-rules"
  systemctl() { printf '%s\n' "$*" >> "$TMP/firewall-systemctl"; }
  install_inner_firewall "$TMP/firewall" "$TMP/firewall.service"
  [ "$(stat -c '%a' "$TMP/firewall")" = 755 ] || fail 'firewall helper is not executable'
  for expected in '    iifname "e2e-vm-net-*" drop' \
    '    iifname "e2e-vm-net-*" oifname "e2e-vm-net-*" drop' \
    '    iifname "e2e-vm-net-*" ct direction reply ct state established,related accept' \
    '    iifname "e2e-vm-net-*" udp dport { 53, 67 } accept' \
    '    iifname "e2e-vm-net-*" tcp dport 53 accept'; do
    grep -Fxq "$expected" "$NFT_RULES" || fail "firewall lost rule: $expected"
  done
  [ "$(cat "$TMP/firewall-systemctl")" = $'daemon-reload\nenable --now subyard-test-vms-firewall.service' ] || fail 'firewall activation changed'
  "$TMP/firewall" remove
  expect_failure "$TMP/firewall" unknown
  [ "$(cat "$NFT_CALLS")" = $'delete table inet subyard_e2e\n-f -\ndelete table inet subyard_e2e' ] || fail 'firewall native requests changed'
)

# Execute the host sink installer with its existing output-path contract.
(
  # shellcheck source=tests/helpers/test-context.sh
  . "$ROOT/tests/helpers/test-context.sh"
  setup_test_context "$TMP/sink"
  account_fixture
  operator="$(command id -un)"
  id() { case "$1" in -u) printf '0\n';; -g) command id "$@";; *) return 64;; esac; }
  systemctl() { printf '%s\n' "$*" >> "$TMP/sink-calls"; }
  export -f id install systemctl
  export TMP ASSUME_YES=1 SUBYARD_USER="$operator"
  export SUBYARD_TEST_VMS_SINK_LIBEXEC_DIR="$TMP/sink/libexec"
  export SUBYARD_TEST_VMS_SINK_PATH="$TMP/sink/libexec/sink"
  export SUBYARD_TEST_VMS_SINK_SERVICE_PATH="$TMP/sink/host-sink.service"
  export SUBYARD_TEST_VMS_SINK_TIMER_PATH="$TMP/sink/host-sink.timer"
  export SUBYARD_TEST_VMS_SINK_ENGINE_SOURCE="$TMP/worker"
  bash "$ROOT/scripts/install-test-vms-host-sink.sh" --yes > "$TMP/sink-output"
  [ "$(cat "$TMP/sink-calls")" = $'daemon-reload\nenable --now host-sink.timer' ] || fail 'sink installer started a collection before producer rollout'
  cmp "$TMP/worker" "$SUBYARD_TEST_VMS_SINK_PATH" || fail 'sink lost selected engine'
  [ "$(stat -c '%a' "$SUBYARD_TEST_VMS_SINK_PATH")" = 755 ] \
    && [ "$(stat -c '%a' "$SUBYARD_TEST_VMS_SINK_SERVICE_PATH")" = 644 ] \
    && [ "$(stat -c '%a' "$SUBYARD_TEST_VMS_SINK_TIMER_PATH")" = 644 ] || fail 'sink installation modes changed'
  grep -Fxq "ExecStart=$SUBYARD_TEST_VMS_SINK_PATH _test-vms-host-sink sync" "$SUBYARD_TEST_VMS_SINK_SERVICE_PATH" || fail 'sink service lost engine entrypoint'
  grep -Fxq "Environment=\"SUBYARD_CONFIG_HOME=$SUBYARD_CONFIG_HOME\"" "$SUBYARD_TEST_VMS_SINK_SERVICE_PATH" || fail 'sink service lacks the grant root'
)

mkdir -p "$TMP/invoke-bin"
cat > "$TMP/invoke-bin/incus" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
joined="$*"
case "$joined" in
  *' test -x /usr/local/libexec/subyard/test-vms-inner') exit 0 ;;
  *' sh -c '*)
    [ "${TEST_VMS_WORKER_KIND:?}" = go ]
    exit
    ;;
esac
printf '%s\n' "$joined" > "$TEST_VMS_INVOKE_LOG"
SH
chmod 0700 "$TMP/invoke-bin/incus"
for worker_kind in legacy go; do
  (
    # shellcheck source=tests/helpers/test-context.sh
    . "$ROOT/tests/helpers/test-context.sh"
    setup_test_context "$TMP/invoke-$worker_kind"
    export PATH="$TMP/invoke-bin:$PATH"
    export TEST_VMS_WORKER_KIND="$worker_kind"
    export TEST_VMS_INVOKE_LOG="$TMP/invoke-$worker_kind.log"
    bash "$ROOT/scripts/e2e-lab/invoke.sh" status
  )
done
grep -Fq '/usr/local/libexec/subyard/test-vms-inner status' "$TMP/invoke-legacy.log" \
  || fail "current invoke cannot inspect a legacy Shell worker"
grep -Fq '/usr/local/libexec/subyard/test-vms-inner _test-vms-worker status' "$TMP/invoke-go.log" \
  || fail "current invoke omitted the Go worker entrypoint"

if SUBYARD_E2E_LEGACY_FIXTURE=1 \
  bash "$ROOT/dev/e2e/seed-test-vms-legacy-state.sh" fixture-project fixture-instance \
  >/dev/null 2>&1; then
  fail "legacy upgrade fixture ran outside disposable VM1"
fi
# Refuse unmanaged and non-container candidates without ever executing in them.
(
  incus() {
    case "$1" in
      config) printf '%s\n' "$FIXTURE_MANAGED" ;;
      list) printf '%s\n' "$FIXTURE_TYPE" ;;
      exec) : > "$TMP/seed-executed"; return 99 ;;
      *) return 64 ;;
    esac
  }
  export -f incus
  export TMP SUBYARD_E2E_VM=1 SUBYARD_E2E_LEGACY_FIXTURE=1
  FIXTURE_MANAGED=false FIXTURE_TYPE=CONTAINER
  export FIXTURE_MANAGED FIXTURE_TYPE
  expect_failure bash "$ROOT/dev/e2e/seed-test-vms-legacy-state.sh" fixture-project fixture-instance
  FIXTURE_MANAGED=true FIXTURE_TYPE=VIRTUAL-MACHINE
  expect_failure bash "$ROOT/dev/e2e/seed-test-vms-legacy-state.sh" fixture-project fixture-instance
  [ ! -e "$TMP/seed-executed" ] || fail 'legacy fixture executed in an unowned target'
)

E2E_VM_STATE_DIR="$TMP/legacy-test-vms-state"
mkdir -p "$E2E_VM_STATE_DIR"
chmod 2770 "$E2E_VM_STATE_DIR"
printf 'legacy\n' > "$E2E_VM_STATE_DIR/worker-key"
chmod 0660 "$E2E_VM_STATE_DIR/worker-key"
printf 'transient\n' > "$E2E_VM_STATE_DIR/.lease-state.123"
mkdir "$TMP/state-permission-bin"
cat > "$TMP/state-permission-bin/chmod" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
case " $* " in
  *'/worker-key '*) rm -f -- "$TRANSIENT_LEASE_STATE" ;;
esac
exec "$REAL_CHMOD" "$@"
SH
chmod 0700 "$TMP/state-permission-bin/chmod"
real_chmod="$(command -v chmod)"
REAL_CHMOD="$real_chmod" \
TRANSIENT_LEASE_STATE="$E2E_VM_STATE_DIR/.lease-state.123" \
PATH="$TMP/state-permission-bin:$PATH" \
  reconcile_test_vm_state_directory
[ "$(stat -c '%a' "$E2E_VM_STATE_DIR")" = 700 ] \
  || fail "legacy test-vms state directory retained its setgid boundary"
[ "$(stat -c '%a' "$E2E_VM_STATE_DIR/worker-key")" = 600 ] \
  || fail "legacy test-vms state file retained group access"
[ ! -e "$E2E_VM_STATE_DIR/.lease-state.123" ] \
  || fail "test-vms state repair did not tolerate an atomic lease temp disappearing"

export SUBYARD_INNER_INCUS_APPARMOR_DROPIN="$TMP/incus.service.d/subyard-nested-e2e.conf"
systemctl() {
  printf '%s\n' "$*" >> "$TMP/systemctl-calls"
  case "$*" in 'is-active --quiet incus.service') return 0 ;; esac
}
reconcile_inner_apparmor_compat
reconcile_inner_apparmor_compat
grep -Fxq 'Environment=INCUS_SECURITY_APPARMOR=false' "$SUBYARD_INNER_INCUS_APPARMOR_DROPIN" \
  || fail "inner Incus AppArmor compatibility drop-in was not installed"
grep -Fxq 'TimeoutStartSec=45s' "$SUBYARD_INNER_INCUS_APPARMOR_DROPIN" \
  || fail "inner Incus start can wait for its ten-minute default"
[ "$(grep -c '^restart incus.service$' "$TMP/systemctl-calls")" -eq 1 ] \
  || fail "idempotent AppArmor reconciliation restarted Incus more than once"
unset -f systemctl

rm -f "$SUBYARD_INNER_INCUS_APPARMOR_DROPIN"
: > "$TMP/systemctl-calls"
: > "$TMP/systemctl-active-calls"
sleep() { :; }
systemctl() {
  local active_calls
  printf '%s\n' "$*" >> "$TMP/systemctl-calls"
  case "$*" in
    'restart incus.service') return 1 ;;
    'is-active --quiet incus.service')
      active_calls="$(wc -l < "$TMP/systemctl-active-calls")"
      printf '.\n' >> "$TMP/systemctl-active-calls"
      [ "$active_calls" -eq 0 ] && return 0
      [ "$active_calls" -ge 31 ]
      ;;
    'start incus.service') return 0 ;;
  esac
}
reconcile_inner_apparmor_compat
[ "$(grep -c '^restart incus.service$' "$TMP/systemctl-calls")" -eq 1 ] \
  && [ "$(grep -c '^start incus.service$' "$TMP/systemctl-calls")" -eq 1 ] \
  && [ "$(grep -c '^reset-failed incus.service$' "$TMP/systemctl-calls")" -eq 1 ] \
  || fail "inner Incus transient restart was not retried through bounded start"
unset -f systemctl sleep

INNER_FIXTURE="$TMP/inner-incus"
mkdir -p "$INNER_FIXTURE"
# The production stale-pool cleanup runs below against a fixture path; keep this host's /srv out.
STALE_POOL_CLEANUP="$(declare -f remove_stale_inner_pool)"
remove_stale_inner_pool() { printf 'stale-pool-cleanup\n' >> "$INNER_FIXTURE/calls"; }
# One fixture network: NAME MARKER FIREWALL STATE [ROUTING].
inner_fixture_net() {
  mkdir -p "$INNER_FIXTURE/nets/$1"
  printf '%s\n' "$2" > "$INNER_FIXTURE/nets/$1/user.subyard.managed"
  printf '%s\n' "$3" > "$INNER_FIXTURE/nets/$1/ipv4.firewall"
  printf '%s\n' "$4" > "$INNER_FIXTURE/nets/$1/state"
  printf '%s\n' "${5:-}" > "$INNER_FIXTURE/nets/$1/ipv4.routing"
}
reconcile_inner_incus_service() { printf 'service %s\n' "$1" >> "$INNER_FIXTURE/calls"; }
# Incus' own once-a-minute retry starts every bridge unless the fixture marks it as failing again.
sleep() {
  local net
  printf 'sleep %s\n' "$1" >> "$INNER_FIXTURE/calls"
  [ ! -e "$INNER_FIXTURE/retry-fails" ] || return 0
  # retry-after N: the daemon starts the bridges only on the Nth wait.
  [ ! -e "$INNER_FIXTURE/retry-after" ] \
    || [ "$(grep -c '^sleep ' "$INNER_FIXTURE/calls")" -ge "$(cat "$INNER_FIXTURE/retry-after")" ] \
    || return 0
  for net in "$INNER_FIXTURE"/nets/*; do printf 'CREATED\n' > "$net/state"; done
}
incus() {
  local leaked
  if IFS= read -r leaked; then
    printf '%s\n' "$leaked" > "$INNER_FIXTURE/consumed-stdin"
    return 65
  fi
  printf '%s\n' "$*" >> "$INNER_FIXTURE/calls"
  case "$*" in
    'storage show default --project default') [ -f "$INNER_FIXTURE/storage" ] ;;
    'storage create default dir --project default')
      : > "$INNER_FIXTURE/storage" ;;
    'network show incusbr0 --project default') [ -d "$INNER_FIXTURE/nets/incusbr0" ] ;;
    'network create incusbr0 ipv4.address=auto ipv6.address=none ipv4.firewall=false --project default')
      printf 'dnsmasq: cannot open log : Permission denied\n'; return 3 ;;
    'network create incusbr0 ipv4.address=auto ipv6.address=none ipv4.firewall=false raw.dnsmasq=log-facility=/var/lib/incus/networks/incusbr0/dnsmasq.log --project default')
      inner_fixture_net incusbr0 '' false CREATED ;;
    'network list --project default --format csv -c n')
      printf 'eth0\n'; ls "$INNER_FIXTURE/nets" ;;
    'network list --project default --format csv -c ns')
      [ ! -e "$INNER_FIXTURE/status-fails" ] || return 42
      printf 'eth0,\n'
      for net in "$INNER_FIXTURE"/nets/*; do printf '%s,%s\n' "${net##*/}" "$(cat "$net/state")"; done ;;
    'network get '*' --project default')
      read -r _ _ net key _ <<<"$*"
      [ -d "$INNER_FIXTURE/nets/$net" ] || return 1
      cat "$INNER_FIXTURE/nets/$net/$key" 2>/dev/null || printf '\n' ;;
    'network set '*' ipv4.firewall=false --project default')
      read -r _ _ net _ <<<"$*"
      printf 'false\n' > "$INNER_FIXTURE/nets/$net/ipv4.firewall" ;;
    'profile show default --project default') [ -f "$INNER_FIXTURE/profile" ] ;;
    'profile create default --project default') : > "$INNER_FIXTURE/profile" ;;
    'query /1.0/profiles/default?project=default')
      [ ! -e "$INNER_FIXTURE/profile-unreadable" ] || return 1
      printf '{"devices":{"fixture-unrelated":{}'
      [ ! -f "$INNER_FIXTURE/root" ] || printf ',"root":{}'
      [ ! -f "$INNER_FIXTURE/eth0" ] || printf ',"eth0":{}'
      printf '}}\n' ;;
    'profile device add default root disk pool=default path=/ --project default')
      : > "$INNER_FIXTURE/root" ;;
    'profile device add default eth0 nic network=incusbr0 --project default')
      : > "$INNER_FIXTURE/eth0" ;;
    *) return 64 ;;
  esac
}
reconcile_inner_incus <<<'cat > /etc/systemd/system/subyard-test-vms-gc.service'
reconcile_inner_incus
[ ! -e "$INNER_FIXTURE/consumed-stdin" ] \
  || fail "inner Incus CLI consumed the remaining streamed provisioner"
[ "$(grep -c '^storage create ' "$INNER_FIXTURE/calls")" -eq 1 ] \
  || fail "inner storage bootstrap was not idempotent"
[ "$(grep -c '^network create ' "$INNER_FIXTURE/calls")" -eq 2 ] \
  || fail "inner network bootstrap did not perform one file-log fallback"
[ "$(grep -c '^network set ' "$INNER_FIXTURE/calls")" -eq 0 ] \
  || fail "inner network bootstrap rewrote the bridge it created without Incus filter rules"
[ "$(grep -c '^profile device add ' "$INNER_FIXTURE/calls")" -eq 2 ] \
  || fail "inner default profile bootstrap was not idempotent"
[ "$(grep -c '^stale-pool-cleanup$' "$INNER_FIXTURE/calls")" -eq 2 ] \
  && [ "$(grep -nm1 '^storage create ' "$INNER_FIXTURE/calls" | cut -d: -f1)" -lt \
    "$(grep -nm1 '^stale-pool-cleanup$' "$INNER_FIXTURE/calls" | cut -d: -f1)" ] \
  || fail "inner storage bootstrap skipped the stale pool cleanup or ran it before the pool exists"
[ "$(grep -c '^sleep ' "$INNER_FIXTURE/calls")" -eq 0 ] \
  || fail "inner network bootstrap waited for bridges that are up"
touch "$INNER_FIXTURE/profile-unreadable"
if reconcile_inner_incus; then fail "an unreadable inner profile was taken for one without devices"; fi
rm "$INNER_FIXTURE/profile-unreadable"
[ "$(grep -c '^profile device add ' "$INNER_FIXTURE/calls")" -eq 2 ] \
  || fail "a failed inner profile read added devices"
# Bridges from an older provisioner or broker still have Incus' filter rules, whose UDP checksum
# rewrite a user namespace cannot load on newer kernels, so they failed to start. Repair incusbr0
# and the broker's marked slot networks once, wait for Incus to start them without restarting it,
# and leave other networks alone.
inner_fixture_net incusbr0 '' '' UNAVAILABLE
inner_fixture_net e2e-vm-net-1 test-vms-v1 '' UNAVAILABLE
inner_fixture_net e2e-vm-net-9 foreign '' CREATED
: > "$INNER_FIXTURE/calls"
reconcile_inner_incus
reconcile_inner_incus
[ "$(cat "$INNER_FIXTURE/nets/incusbr0/ipv4.firewall")" = false ] \
  && [ "$(cat "$INNER_FIXTURE/nets/e2e-vm-net-1/ipv4.firewall")" = false ] \
  && [ -z "$(cat "$INNER_FIXTURE/nets/e2e-vm-net-9/ipv4.firewall")" ] \
  && [ "$(grep -c '^network set ' "$INNER_FIXTURE/calls")" -eq 2 ] \
  && [ "$(grep -c '^sleep ' "$INNER_FIXTURE/calls")" -eq 1 ] \
  && [ "$(grep -c '^service ' "$INNER_FIXTURE/calls")" -eq 0 ] \
  && [ "$(grep -c '^network create ' "$INNER_FIXTURE/calls")" -eq 0 ] \
  || fail "older inner bridges were not repaired once and awaited without a daemon restart"
# An interrupted earlier repair already set the key; the bridge still has to come up.
inner_fixture_net e2e-vm-net-1 test-vms-v1 false UNAVAILABLE
: > "$INNER_FIXTURE/calls"
reconcile_inner_incus
[ "$(grep -c '^sleep ' "$INNER_FIXTURE/calls")" -eq 1 ] \
  && [ "$(grep -c '^network set ' "$INNER_FIXTURE/calls")" -eq 0 ] \
  || fail "an unavailable bridge with the repaired key was not awaited"
# A bridge that never comes up is reported, not left for the first lease.
inner_fixture_net e2e-vm-net-1 test-vms-v1 false UNAVAILABLE
: > "$INNER_FIXTURE/retry-fails"
: > "$INNER_FIXTURE/calls"
if reconcile_inner_incus 2>"$INNER_FIXTURE/stderr"; then
  fail "inner bridges that did not start were accepted"
fi
grep -Fq 'inner Incus bridges did not start: e2e-vm-net-1' "$INNER_FIXTURE/stderr" \
  && [ "$(grep -c '^sleep ' "$INNER_FIXTURE/calls")" -eq 36 ] \
  || fail "inner bridge start failure was not reported after the bounded wait"
rm -f -- "$INNER_FIXTURE/retry-fails"
# A bridge that comes up during the last wait is accepted on that observation.
inner_fixture_net e2e-vm-net-1 test-vms-v1 false UNAVAILABLE
printf '36\n' > "$INNER_FIXTURE/retry-after"
: > "$INNER_FIXTURE/calls"
reconcile_inner_incus \
  && [ "$(grep -c '^sleep ' "$INNER_FIXTURE/calls")" -eq 36 ] \
  || fail "a bridge that came up during the last wait was refused"
rm -f -- "$INNER_FIXTURE/retry-after"
# Unreadable bridge states fail setup instead of being waited on.
: > "$INNER_FIXTURE/status-fails"
: > "$INNER_FIXTURE/calls"
if reconcile_inner_incus 2>/dev/null; then
  fail "unreadable inner bridge states were accepted"
fi
[ "$(grep -c '^sleep ' "$INNER_FIXTURE/calls")" -eq 0 ] \
  || fail "unreadable inner bridge states were waited on"
rm -f -- "$INNER_FIXTURE/status-fails"
# A filter already turned off in another spelling Incus accepts is left as it is.
inner_fixture_net e2e-vm-net-1 test-vms-v1 OFF CREATED no
: > "$INNER_FIXTURE/calls"
reconcile_inner_incus \
  && [ "$(grep -c '^network set ' "$INNER_FIXTURE/calls")" -eq 0 ] \
  || fail "an inner bridge with its filter already off was refused or rewritten"
# Without the filter Incus would stop rejecting forwarding when routing is off, in any spelling
# Incus accepts: refuse such a bridge.
inner_fixture_net e2e-vm-net-1 test-vms-v1 false CREATED
inner_fixture_net incusbr0 '' '' CREATED no
: > "$INNER_FIXTURE/calls"
if reconcile_inner_incus 2>"$INNER_FIXTURE/stderr"; then
  fail "an inner bridge with ipv4.routing=no lost its forwarding filter"
fi
grep -Fq 'incusbr0 turns ipv4.routing off' "$INNER_FIXTURE/stderr" \
  && [ "$(grep -c '^network set ' "$INNER_FIXTURE/calls")" -eq 0 ] \
  && [ -z "$(cat "$INNER_FIXTURE/nets/incusbr0/ipv4.firewall")" ] \
  || fail "an inner bridge with ipv4.routing=no was changed"
unset -f sleep

# A /srv volume kept across yard recreation may still hold the pre-move pool. Only a plain
# directory that no inner pool uses is removed; a failed pool query keeps it.
STALE="$TMP/stale-srv"
STALE_POOL_CLEANUP="${STALE_POOL_CLEANUP//\/srv\/incus-e2e/"$STALE/incus-e2e"}"
[[ "$STALE_POOL_CLEANUP" != */srv/incus-e2e* ]] || fail "stale cleanup fixture kept the host path"
eval "$STALE_POOL_CLEANUP"
stale_case() {
  local sources="$1" layout="$2"
  rm -rf -- "$STALE"
  mkdir -p "$STALE/keep"
  case "$layout" in
    directory) mkdir -p "$STALE/incus-e2e/storage/virtual-machines" ;;
    symlink) ln -s keep "$STALE/incus-e2e" ;;
    absent) : ;;
  esac
  : > "$STALE/keep/data"
  : > "$INNER_FIXTURE/stale-calls"
  incus() {
    printf '%s\n' "$*" >> "$INNER_FIXTURE/stale-calls"
    case "$*" in
      'storage list --format csv -c n') [ "$sources" != fail ] || return 7; printf 'default\nextra\n' ;;
      'storage get default source') printf '/var/lib/incus/storage-pools/default\n' ;;
      'storage get extra source') [ "$sources" != fail-get ] || return 7; printf '%s\n' "$sources" ;;
      *) return 64 ;;
    esac
  }
  remove_stale_inner_pool > "$INNER_FIXTURE/stale-output"
}
stale_case /var/lib/incus/storage-pools/extra directory
[ ! -e "$STALE/incus-e2e" ] && [ -e "$STALE/keep/data" ] \
  && grep -Fq 'removed the stale inner pool' "$INNER_FIXTURE/stale-output" \
  || fail "unused stale inner pool directory was not removed"
for live in "$STALE/incus-e2e/storage" "$STALE/./incus-e2e/storage/" "$STALE/keep/../incus-e2e/storage" ''; do
  stale_case "$live" directory
  [ -d "$STALE/incus-e2e/storage/virtual-machines" ] || fail "stale cleanup removed a live inner pool: $live"
done
stale_case /var/lib/incus/storage-pools/extra symlink
[ -L "$STALE/incus-e2e" ] && [ -e "$STALE/keep/data" ] && [ ! -s "$INNER_FIXTURE/stale-calls" ] \
  || fail "stale cleanup followed a symlinked pool path"
stale_case /var/lib/incus/storage-pools/extra absent
[ ! -s "$INNER_FIXTURE/stale-calls" ] || fail "stale cleanup queried Incus without a stale directory"
for query in fail fail-get; do
  expect_failure stale_case "$query" directory
  [ -d "$STALE/incus-e2e/storage/virtual-machines" ] || fail "stale cleanup removed data after a failed pool query"
  # Callers in a condition disable errexit; the cleanup must still refuse.
  if stale_case "$query" directory; then fail "stale cleanup accepted a failed pool query"; fi
  [ -d "$STALE/incus-e2e/storage/virtual-machines" ] || fail "stale cleanup removed data in a condition"
done
unset -f incus stale_case

printf 'ok: test-vms physical bootstrap is bounded and idempotent\n'
