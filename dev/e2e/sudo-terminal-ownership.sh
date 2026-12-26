#!/usr/bin/env bash
# Real sudo/PTY acceptance runs on a disposable leased VM. --check-fixture is host-free.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
LOCAL_RELEASE="$ROOT/.build/sudo-terminal-release"
LOCAL_VERSION=1.0.0-candidate.e2e
TMP=''
FIXTURE_USER=''
SUDOERS=''
REAL_PROJECT=''
REAL_INSTANCE=''
REAL_VOLUME=''
E2E_POOL='subyard-sudo-terminal'
POOL_OWNED=0
SSHD_JOB=''
PAM_ORIGINAL=''
SUDO_PROMPT_PATTERN='\[sudo\] password for|\[sudo: authenticate\] Password:'
SUDO_RETRY_PATTERN='Sorry, try again\.|Authentication failed, try again\.'

die() { printf 'sudo-terminal-ownership: %s\n' "$*" >&2; exit 2; }

cleanup_real_project() {
  local fingerprint profile
  if [ -n "$REAL_PROJECT" ] && command -v incus >/dev/null 2>&1 \
    && incus project show "$REAL_PROJECT" >/dev/null 2>&1; then
    if [ -n "$REAL_INSTANCE" ] \
      && incus info "$REAL_INSTANCE" --project "$REAL_PROJECT" >/dev/null 2>&1; then
      incus delete "$REAL_INSTANCE" --project "$REAL_PROJECT" --force >/dev/null 2>&1
    fi
    if [ -n "$REAL_VOLUME" ]; then
      incus storage volume delete "$E2E_POOL" "$REAL_VOLUME" \
        --project "$REAL_PROJECT" >/dev/null 2>&1
    fi
    while IFS= read -r fingerprint; do
      [ -n "$fingerprint" ] \
        && incus image delete "$fingerprint" --project "$REAL_PROJECT" >/dev/null 2>&1
    done < <(incus image list --project "$REAL_PROJECT" -f csv -c f 2>/dev/null)
    while IFS= read -r profile; do
      [ -n "$profile" ] && [ "$profile" != default ] \
        && incus profile delete "$profile" --project "$REAL_PROJECT" >/dev/null 2>&1
    done < <(incus profile list --project "$REAL_PROJECT" -f csv -c n 2>/dev/null)
    if [ -z "$(incus list --project "$REAL_PROJECT" -f csv -c n 2>/dev/null)" ]; then
      incus profile device remove default eth0 --project "$REAL_PROJECT" >/dev/null 2>&1
      incus profile device remove default root --project "$REAL_PROJECT" >/dev/null 2>&1
      incus project delete "$REAL_PROJECT" >/dev/null 2>&1
    fi
  fi
  if [ "$POOL_OWNED" = 1 ]; then
    incus storage delete "$E2E_POOL" --project default >/dev/null 2>&1 || true
  fi
}

cleanup() {
  local rc=$?
  trap - EXIT INT TERM
  set +e
  if [ -n "$PAM_ORIGINAL" ]; then cat "$PAM_ORIGINAL" > /etc/pam.d/sudo || rc=1; fi
  if [ -n "$SSHD_JOB" ]; then kill "$SSHD_JOB" 2>/dev/null; wait "$SSHD_JOB" 2>/dev/null; fi
  cleanup_real_project
  if [ -n "$SUDOERS" ]; then
    case "$SUDOERS" in
      /etc/sudoers.d/subyard-sudo-terminal-*) rm -f -- "$SUDOERS" || rc=1 ;;
    esac
  fi
  if [ -n "$FIXTURE_USER" ] && getent passwd "$FIXTURE_USER" >/dev/null 2>&1; then
    case "$FIXTURE_USER" in sy-sudo-*) userdel -r "$FIXTURE_USER" || rc=1 ;; esac
  fi
  if [ -n "$TMP" ] && [[ "$TMP" = /tmp/subyard-sudo-terminal.* ]] && [ -d "$TMP" ]; then
    find "$TMP" -depth -delete || rc=1
  fi
  exit "$rc"
}
if [ "${1:-}" = --check-fixture ]; then
  [ "$#" -le 2 ] || die 'usage: --check-fixture [runtime-directory]'
  runtime="${2:-$ROOT/.build/runtime/current}"
else
  [ "${SUBYARD_E2E_VM:-}" = 1 ] || die 'run on VM1 through dev/agent-e2e.sh'
  for command in sg sudo script runuser useradd userdel visudo; do
    command -v "$command" >/dev/null 2>&1 || die "$command is required"
  done
  if [ "$(id -u)" -ne 0 ]; then
    # The controller prepares the platform and candidate as dev before
    # switching to root for fixture user and sudoers management.
    bash "$ROOT/dev/e2e/p0-guest.sh" fixture-platform "$(date +%s)"
    # shellcheck source=tests/helpers/release-candidate.sh
    . "$ROOT/tests/helpers/release-candidate.sh"
    if engine="$(release_candidate_prepare "$ROOT")"; then
      :
    elif [ "$?" = 1 ]; then
      "$ROOT/dev/package-engine.sh" --version "$LOCAL_VERSION" --output-dir "$LOCAL_RELEASE"
      engine=--local-release
    else
      die 'could not verify frozen candidate'
    fi
    exec sudo -n env SUBYARD_E2E_VM="$SUBYARD_E2E_VM" bash "$0" "$engine"
  fi

  case "${1:-}" in
    "$ROOT/.subyard-acceptance/runtime/bin/yard-engine")
      runtime="$ROOT/.subyard-acceptance/runtime"
      release="$ROOT/.subyard-acceptance/release"
      ;;
    --local-release)
      runtime=''
      release="$LOCAL_RELEASE"
      case "$(uname -m)" in
        x86_64) arch=amd64 ;;
        aarch64|arm64) arch=arm64 ;;
        *) die 'unsupported candidate architecture' ;;
      esac
      ;;
    *) die 'candidate runtime is required' ;;
  esac
fi
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
TMP="$(mktemp -d /tmp/subyard-sudo-terminal.XXXXXX)"
chmod 0750 "$TMP"
if [ -z "$runtime" ]; then
  runtime="$TMP/local-runtime"
  install -d -m 0755 "$runtime"
  tar -xzf "$release/subyard-$LOCAL_VERSION-linux-$arch.tar.gz" -C "$runtime"
fi
[ -x "$runtime/bin/yard-engine" ] || die 'candidate engine is missing'
fixture_repo="$TMP/repository"
real_repo="$TMP/real-repository"
fixture_home="$TMP/home"

stage_runtime() {
  local destination="$1"
  cp -a --no-preserve=ownership "$runtime/." "$destination"
  # Frozen-candidate extraction can leave every directory private to its preparer.
  find "$destination" -type d -exec chmod 0755 {} +
  (cd "$destination" && sha256sum --check --quiet --strict runtime-files.sha256) \
    || die 'staged candidate runtime is incomplete or changed'
}

stage_runtime "$fixture_repo"
install -d -m 0755 "$fixture_home"

cat > "$fixture_repo/scripts/teardown-physical.sh" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
. "$SCRIPT_DIR/lib/runtime.sh"
. "$SCRIPT_DIR/lib/engine-context.sh"
subyard_require_engine_context
. "$SCRIPT_DIR/lib/ui.sh"
. "$SCRIPT_DIR/lib/host.sh"
require_root "the PTY fixture records one root-owned proof"
rmdir "$SUBYARD_STATE_DIR"
printf 'root-step=%s\n' "$(id -u)"
SH
chmod 0755 "$fixture_repo/scripts/teardown-physical.sh"

cat > "$TMP/run-teardown" <<SH
#!/usr/bin/env bash
set -e
operator_home='$fixture_home'
[ "\$(id -u)" != 0 ] || operator_home='$TMP/root-home'
install -d -m 0700 "\$operator_home" "\$operator_home/.config" \\
  "\$operator_home/.config/subyard" "\$operator_home/.config/subyard/projects"
if [ "\$#" -eq 0 ]; then
  set -- teardown --yes --keep-data
fi
exec env -i PATH="\$PATH" LANG=C.UTF-8 TERM="\${TERM:-dumb}" \\
  HOME="\$operator_home" \\
  SUBYARD_OPERATOR_HOME="\$operator_home" \\
  SUBYARD_CONFIG_HOME="\$operator_home/.config/subyard" \\
  SUBYARD_HOME="\$operator_home/.subyard" \\
  SUBYARD_NO_AUDIT=1 \\
  SUBYARD_REPOSITORY_ROOT='$fixture_repo' \\
  STORAGE_PATH="\$operator_home/.subyard/storage" \\
  HOST_BASE="\$operator_home/host" \\
  RESTRICTED_DISK_PATHS="\$operator_home/host" \\
  SHIFT_MODE=shift \\
  FORWARD_SSH_AGENT=0 \\
  CODING_TOOL_INTEGRATIONS= \\
  DEV_SUDO=no \\
  DEV_UID=1000 \\
  DEV_USER=dev \\
  SSH_PORT=2222 \\
  '$fixture_repo/bin/yard-engine' "\$@"
SH
chmod 0755 "$TMP/run-teardown"

if [ "${1:-}" = --check-fixture ]; then
  for transcript in $'[sudo] password for fixture: \nSorry, try again.\n[sudo] password for fixture: ' \
    $'[sudo: authenticate] Password: \nsudo: Authentication failed, try again.\n[sudo: authenticate] Password: '; do
    [ "$(grep -Eo "$SUDO_PROMPT_PATTERN" <<<"$transcript" | wc -l)" -eq 2 ] \
      || die 'native sudo prompt count differs'
    grep -Eq "$SUDO_RETRY_PATTERN" <<<"$transcript" || die 'native sudo retry was not recognized'
  done
  ! grep -Eq "$SUDO_PROMPT_PATTERN" <<<'application Password:' || die 'non-sudo prompt was accepted'
  "$TMP/run-teardown" config show CODING_TOOL_INTEGRATIONS >/dev/null
  # Exercise the staged guard used by native teardown planning without Incus or sudo.
  printf '{"Path":"%s"}\n' "$fixture_home" \
    | "$fixture_repo/bin/yard-engine" _teardown-guard capture-artifact \
    | python3 -c 'import json, sys; sys.exit(0 if json.load(sys.stdin)["Binding"] else 1)'
  printf 'ok: complete candidate runtime verified and its teardown guard captures an artifact\n'
  exit 0
fi

token="${TMP##*.}"
fixture_user="sy-sudo-$$"
sudoers="/etc/sudoers.d/subyard-sudo-terminal-$token"
getent passwd "$fixture_user" >/dev/null 2>&1 \
  && die "refusing existing fixture user $fixture_user"
if [[ -e "$sudoers" || -L "$sudoers" ]]; then
  die "refusing existing sudoers fixture $sudoers"
fi
FIXTURE_USER="$fixture_user"
SUDOERS="$sudoers"
useradd --user-group --groups incus-admin --home-dir "$fixture_home" --shell /bin/bash "$FIXTURE_USER"
# The artifact guard opens each ancestor O_RDONLY before inspecting state.
chgrp "$FIXTURE_USER" "$TMP"
chown -R "$FIXTURE_USER:$FIXTURE_USER" "$fixture_home"
password="$(dd if=/dev/urandom bs=32 count=1 status=none | sha256sum | cut -c1-24)"
printf '%s:%s\n' "$FIXTURE_USER" "$password" | chpasswd
printf '%s ALL=(root) ALL\nDefaults:%s timestamp_timeout=5,passwd_tries=3\n' \
  "$FIXTURE_USER" "$FIXTURE_USER" > "$SUDOERS"
chmod 0440 "$SUDOERS"
visudo -cf "$SUDOERS" >/dev/null
printf '  [ ok ] isolated password-required sudo fixture is ready\n'

run_as_fixture() {
  runuser -u "$FIXTURE_USER" -- "$@"
}

# The platform fixture stops short of yard init, which normally provisions this lock.
"$fixture_repo/bin/yard-engine" _network-lock ensure
run_as_fixture "$fixture_repo/bin/yard-engine" _network-lock check

run_prompted_pty() {
  local output="$1" limit="$2" command_line="$3" input pid input_fd count=0 deadline
  shift 3
  pty_child_rc=0
  mkfifo -m 0600 "$output.input" || return
  # Keep the writer open until script exits, with a deadline even after the final input.
  timeout --kill-after=5s "$limit" runuser -u "$FIXTURE_USER" -- \
    script --echo never -qefc "$command_line" /dev/null \
    <"$output.input" >"$output" 2>&1 &
  pid=$!
  exec {input_fd}>"$output.input" || return
  for input in "$@"; do
    count=$((count + 1))
    deadline=$((SECONDS + 30))
    # sudo can discard input during the delay before a retry prompt.
    until [ "$(grep -Ec "$SUDO_PROMPT_PATTERN" "$output" || true)" -ge "$count" ]; do
      if ! kill -0 "$pid" 2>/dev/null || [ "$SECONDS" -ge "$deadline" ]; then
        kill "$pid" 2>/dev/null || true
        exec {input_fd}>&-
        wait "$pid" || true
        printf 'PTY ended or timed out waiting for sudo prompt %s\n' "$count" >&2
        return 1
      fi
      sleep 0.1
    done
    if ! kill -0 "$pid" 2>/dev/null || ! (trap '' PIPE; printf '%s' "$input" >&"$input_fd"); then
      kill "$pid" 2>/dev/null || true
      exec {input_fd}>&-
      wait "$pid" || true
      printf 'could not deliver PTY input for sudo prompt %s\n' "$count" >&2
      return 1
    fi
  done
  wait "$pid" || pty_child_rc=$?
  exec {input_fd}>&-
  case "$pty_child_rc" in
    124|137)
      printf 'PTY session exceeded its %s limit (status %s)\n' "$limit" "$pty_child_rc" >&2
      return 1
      ;;
    125|126|127) return 1 ;;
  esac
}

run_as_fixture sudo -k
pty_output="$TMP/pty.out"
wrong="incorrect-$token"
printf '  [ .. ] checking wrong-password retry, success and cached credential\n'
if ! run_prompted_pty "$pty_output" 90s "sudo -k; '$TMP/run-teardown'; '$TMP/run-teardown'" \
  "$wrong"$'\n' "$password"$'\n' || [ "$pty_child_rc" -ne 0 ]; then
  tr -d '\r' < "$pty_output" \
    | sed "s/$password/[redacted]/g" \
    | tail -n 120 >&2
  die "interactive PTY check failed (child status $pty_child_rc)"
fi
grep -Eq "$SUDO_PROMPT_PATTERN" "$pty_output" \
  || die 'standard sudo password prompt was not visible'
grep -Eq "$SUDO_RETRY_PATTERN" "$pty_output" \
  || die 'standard sudo retry after an incorrect password was not visible'
[ "$(grep -Fc 'root-step=0' "$pty_output")" -eq 2 ] \
  || die 'the authorized command did not continue twice'
[ "$(grep -Eo "$SUDO_PROMPT_PATTERN" "$pty_output" | wc -l)" -eq 2 ] \
  || die 'the cached credential opened an extra password prompt'
grep -Fq "$password" "$pty_output" && die 'password leaked into the PTY transcript'
printf '  [ ok ] standard retry and cached credential verified\n'

run_as_fixture sudo -k
no_tty_output="$TMP/no-tty.out"
printf '  [ .. ] checking no-TTY failure before root mutation\n'
if run_as_fixture "$TMP/run-teardown" </dev/null >"$no_tty_output" 2>&1; then
  die 'no-TTY invocation continued without a cached credential'
fi
grep -Fq 'rerun '\''yard teardown'\'' in an operator terminal' "$no_tty_output" \
  || die 'no-TTY failure was not actionable'
grep -Fq 'root-step=' "$no_tty_output" \
  && die 'no-TTY failure reached the root mutation'
printf '  [ ok ] no-TTY invocation failed before root mutation\n'

run_as_fixture sudo -k
interrupt_output="$TMP/interrupt.out"
printf '  [ .. ] checking Ctrl-C at the standard sudo prompt\n'
run_prompted_pty "$interrupt_output" 90s "sudo -k; '$TMP/run-teardown'" $'\003' \
  || die 'could not complete the Ctrl-C PTY exchange'
[ "$pty_child_rc" -ne 0 ] || die 'Ctrl-C did not cancel sudo authorization'
grep -Eq "$SUDO_PROMPT_PATTERN" "$interrupt_output" \
  || die 'Ctrl-C fixture did not reach the sudo prompt'
grep -Fq 'root-step=' "$interrupt_output" \
  && die 'Ctrl-C reached the root mutation'
printf '  [ ok ] Ctrl-C cancelled before root mutation\n'

fail_sudo_log="$TMP/root-sudo.log"
install -d -m 0755 "$TMP/fail-bin"
cat > "$TMP/fail-bin/sudo" <<SH
#!/usr/bin/env bash
printf 'invoked\n' > '$fail_sudo_log'
exit 99
SH
chmod 0755 "$TMP/fail-bin/sudo"
PATH="$TMP/fail-bin:/usr/sbin:/usr/bin:/sbin:/bin" "$TMP/run-teardown" \
  >"$TMP/root.out" 2>&1
grep -Fq 'root-step=0' "$TMP/root.out" || die 'EUID 0 did not run the root step directly'
[ ! -e "$fail_sudo_log" ] || die 'EUID 0 invoked sudo'
printf '  [ ok ] EUID 0 bypassed sudo\n'

printf '  [ .. ] preparing isolated real-command acceptance\n'
if ! incus storage show default --project default >/dev/null 2>&1; then
  incus storage create default dir --project default >/dev/null \
    || die 'could not restore the disposable VM default storage pool'
fi
if incus storage show "$E2E_POOL" --project default >/dev/null 2>&1; then
  if ! { [ "$(incus storage show "$E2E_POOL" --project default \
    | awk '!found && $1 == "driver:" { print $2; found=1 }')" = dir ] \
    && [ "$(incus storage get "$E2E_POOL" user.subyard.owner --project default)" = \
      sudo-terminal-e2e-v1 ]; }; then
    die "refusing unexpected existing storage pool $E2E_POOL"
  fi
else
  incus storage create "$E2E_POOL" dir user.subyard.owner=sudo-terminal-e2e-v1 \
    --project default >/dev/null \
    || die "could not create marker-owned E2E storage pool"
fi
POOL_OWNED=1
real_token="$(printf '%s' "$token" | tr '[:upper:]' '[:lower:]')"
real_yard="sudo-e2e-$real_token"
real_project="subyard-$real_yard"
incus project show "$real_project" >/dev/null 2>&1 \
  && die "refusing existing real-command project $real_project"
REAL_PROJECT="$real_project"
REAL_INSTANCE="yard-$real_yard"
REAL_VOLUME="yard-srv-$real_yard"
stage_runtime "$real_repo"
real_config="$fixture_home/.config/subyard"
real_data="$fixture_home/.subyard-real"
real_storage_path="$(incus storage get default source)"
# The published runtime commits the metadata required by real init and its boot service.
cp -a --no-preserve=ownership "$release/." "$TMP/release"
chmod -R a+rX "$TMP/release"
candidate_version="$("$real_repo/bin/yard-engine" version)"
candidate_version="${candidate_version##* }"
(
  cd "$fixture_home"
  run_as_fixture env HOME="$fixture_home" SUBYARD_OPERATOR_HOME="$fixture_home" \
    SUBYARD_CONFIG_HOME="$real_config" SUBYARD_HOME="$real_data" \
    SUBYARD_KEYS_SYSTEMD_SKIP_ENABLE=1 YARD_RELEASE_BASE_URL="file://$TMP/release" \
    bash "$TMP/release/subyard-install.sh" --version "$candidate_version" --yes
)
install -d -m 0755 "$real_repo/config/profiles/sudo-smoke"
cat > "$real_repo/config/profiles/sudo-smoke/profile.conf" <<'EOF'
# Empty smoke profile: the provision hook only proves lifecycle and adapter continuation.
EOF
chmod 0644 "$real_repo/config/profiles/sudo-smoke/profile.conf"
cat > "$real_repo/config/profiles/sudo-smoke/provision.sh" <<'SH'
#!/usr/bin/env bash
# subyard-provision-check-v1
set -euo pipefail
marker=/var/lib/subyard-sudo-smoke
if [ "${1:-}" = --check ]; then
  [ -f "$marker" ] || exit 10
  exit 0
fi
touch "$marker"
printf 'sudo-smoke-hook-ok\n'
SH
chmod 0755 "$real_repo/config/profiles/sudo-smoke/provision.sh"

install -d -m 0700 -o "$FIXTURE_USER" -g "$FIXTURE_USER" \
  "$fixture_home/.config" "$real_config" "$real_config/yards"
real_ssh_port=$((30000 + ($$ % 20000)))
while ss -H -ltn "sport = :$real_ssh_port" 2>/dev/null | grep >/dev/null .; do
  real_ssh_port=$((real_ssh_port + 1))
done
install -d -m 0700 "$real_config/yards/$real_yard" "$real_config/yards/sudo-e2e-sentinel"
cat > "$real_config/yards/$real_yard/config.env" <<EOF
SSH_PORT=$real_ssh_port
YARD_KIND=container
YARD_IMAGE=images:debian/13/cloud
YARD_IMAGE_FALLBACK=images:debian/13/cloud
DEV_USER=dev
DEV_UID=1001
ENVIRONMENT_PROFILES=sudo-smoke
CODING_TOOL_INTEGRATIONS=
SRV_POOL=$E2E_POOL
HOST_MOUNTS=sudo-host:/mnt/host/sudo:rw:0700
HOST_BASE=$fixture_home/host-real
RESTRICTED_DISK_PATHS=$fixture_home/host-real
FORWARD_SSH_AGENT=0
DEV_SUDO=no
NESTED_E2E_VMS=0
EOF
cat > "$real_config/yards/sudo-e2e-sentinel/config.env" <<'EOF'
SSH_PORT=29999
FORWARD_SSH_AGENT=0
DEV_SUDO=no
NESTED_E2E_VMS=0
EOF
chmod 0600 "$real_config"/yards/*/config.env
chown -R "$FIXTURE_USER:$FIXTURE_USER" "$real_config"
run_real_as_fixture() {
  run_as_fixture "$@"
}

run_real_checked() {
  local label="$1" output="$2"
  shift 2
  if ! run_real_as_fixture "$TMP/run-real-yard" "$@" >"$output" 2>&1; then
    tail -n 120 "$output" >&2 || true
    die "$label failed"
  fi
}

run_real_as_fixture sg incus-admin -c 'incus info >/dev/null' \
  || die 'fixture user cannot reach Incus through a fresh incus-admin group shell'
printf '  [ ok ] fresh incus-admin group shell reaches the daemon\n'

cat > "$TMP/run-real-yard-inner" <<SH
#!/usr/bin/env bash
exec env -i \\
  PATH='/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin' \\
  LANG='C.UTF-8' \\
  TERM='${TERM:-xterm}' \\
  HOME='$fixture_home' \\
  USER='$FIXTURE_USER' \\
  LOGNAME='$FIXTURE_USER' \\
  SHELL='/bin/bash' \\
  SUBYARD_OPERATOR_HOME='$fixture_home' \\
  SUBYARD_CONFIG_HOME='$real_config' \\
  SUBYARD_HOME='$real_data' \\
  SUBYARD_NO_AUDIT=1 \\
  SUBYARD_KEYS_SYSTEMD_SKIP_ENABLE=1 \\
  SUBYARD_REPOSITORY_ROOT='$real_repo' \\
  \${SSH_CONNECTION:+"SSH_CONNECTION=\$SSH_CONNECTION"} \\
  STORAGE_PATH='$real_storage_path' \\
  MIN_DISK_GIB=1 \\
  SHIFT_MODE=shift \\
  FORWARD_SSH_AGENT=0 \\
  DEV_SUDO=no \\
  DEV_UID=1001 \\
  DEV_USER=dev \\
  NESTED_E2E_VMS=0 \\
  '$real_repo/bin/yard-engine' -Y '$real_yard' "\$@"
SH
cat > "$TMP/run-real-yard" <<SH
#!/usr/bin/env bash
printf -v command_line '%q' '$TMP/run-real-yard-inner'
for argument in "\$@"; do
  printf -v quoted '%q' "\$argument"
  command_line+=" \$quoted"
done
exec sg incus-admin -c "\$command_line"
SH
chmod 0755 "$TMP/run-real-yard-inner"
chmod 0755 "$TMP/run-real-yard"
printf '  [ ok ] real-command names are absent and reserved for this run\n'

run_real_pty() {
  local label="$1" output="$2" command_line argument quoted
  shift 2
  command_line="$(printf '%q' "$TMP/run-real-yard")"
  for argument in "$@"; do
    printf -v quoted '%q' "$argument"
    command_line+=" $quoted"
  done
  run_real_as_fixture sudo -k
  printf '  [ .. ] %s\n' "$label"
  if ! run_prompted_pty "$output" 15m "$command_line" "$password"$'\n' \
    || [ "$pty_child_rc" -ne 0 ]; then
    tr -d '\r' < "$output" \
      | sed "s/$password/[redacted]/g" \
      | tail -n 120 >&2
    if [ -n "$REAL_PROJECT" ] && [ -n "$REAL_INSTANCE" ] \
      && incus info "$REAL_INSTANCE" --project "$REAL_PROJECT" >/dev/null 2>&1; then
      incus info "$REAL_INSTANCE" --project "$REAL_PROJECT" --show-log >&2 || true
    fi
    die "$label failed (child status $pty_child_rc)"
  fi
}

real_init_output="$TMP/real-init.out"
run_real_pty 'running real yard init with password-required sudo' "$real_init_output" \
  init --yes
grep -Eq "$SUDO_PROMPT_PATTERN" "$real_init_output" \
  || die 'real yard init did not show the standard sudo prompt'
grep -Fq 'Subyard initialized' "$real_init_output" \
  || die 'real yard init did not complete'
incus project show "$REAL_PROJECT" >/dev/null 2>&1 \
  || die 'real yard init did not create its isolated project'
incus info "$REAL_INSTANCE" --project "$REAL_PROJECT" >/dev/null 2>&1 \
  || die 'real yard init did not create its isolated instance'
printf '  [ ok ] real yard init accepted the password and completed\n'

# A client without a terminal on another computer: the password goes over SSH to one operation.
printf '  [ .. ] checking the password of a remote client\n'
for command in gcc sshd; do
  PATH="$PATH:/usr/sbin" command -v "$command" >/dev/null 2>&1 && continue
  package="${command/sshd/openssh-server}"
  { apt-get -o Acquire::Retries=5 update -qq \
    && DEBIAN_FRONTEND=noninteractive apt-get -o Acquire::Retries=5 install -y -qq --no-install-recommends "$package"; } \
    >/dev/null || die "could not install $package"
done
ssh_port=$((real_ssh_port + 1))
while ss -H -ltn "sport = :$ssh_port" 2>/dev/null | grep >/dev/null .; do ssh_port=$((ssh_port + 1)); done
for key in host-key client-key; do ssh-keygen -q -t ed25519 -N '' -f "$TMP/$key"; done
install -m 0644 "$TMP/client-key.pub" "$TMP/authorized_keys"
printf '[127.0.0.1]:%s %s\n' "$ssh_port" "$(cat "$TMP/host-key.pub")" > "$TMP/known_hosts"
cat > "$TMP/sshd_config" <<EOF
Port $ssh_port
ListenAddress 127.0.0.1
HostKey $TMP/host-key
PidFile none
AuthorizedKeysFile $TMP/authorized_keys
StrictModes no
PasswordAuthentication no
KbdInteractiveAuthentication no
UsePAM no
AllowUsers $FIXTURE_USER
ForceCommand $TMP/run-real-yard rpc --root-password
LogLevel ERROR
EOF
install -d -m 0755 /run/sshd
/usr/sbin/sshd -D -e -f "$TMP/sshd_config" >"$TMP/sshd.log" 2>&1 &
SSHD_JOB=$!
for _ in $(seq 50); do
  ss -H -ltn "sport = :$ssh_port" | grep >/dev/null . && break
  sleep 0.1
done
power_unit=/etc/systemd/system/subyard-power-reconcile.service
[ -f "$power_unit" ] || die 'real yard init installed no boot reconciler'
rm -f -- "$power_unit" # The next init needs root to install it again.
remote_init() { # LABEL PASSWORD WANT
  local ended
  printf '%s' "$2" > "$TMP/remote-password"
  if ! ended="$(timeout --kill-after=5s 10m python3 "$ROOT/dev/e2e/root-password-client.py" "$TMP/remote-password" -- \
    ssh -F /dev/null -T -p "$ssh_port" -i "$TMP/client-key" -o IdentitiesOnly=yes -o BatchMode=yes \
    -o StrictHostKeyChecking=yes -o UserKnownHostsFile="$TMP/known_hosts" "$FIXTURE_USER@127.0.0.1" \
    2>"$TMP/remote.err")" || [ "$ended" != "$3" ]; then
    sed "s/$password/[redacted]/g" "$TMP/remote.err" "$TMP/sshd.log" | tail -n 120 >&2
    die "$1 ended with '$ended', not with '$3'"
  fi
  cat "$TMP/remote.err" >> "$TMP/remote-all.err"
  if [ "$3" != ok ] && [ -e "$power_unit" ]; then die "$1 changed the host"; fi
}
run_real_as_fixture sudo -k
remote_init 'a wrong remote password' "$wrong" root-authorization-failed
cat > "$TMP/code.c" <<'EOF'
/* A PAM module that asks for a one-time code and accepts any. It creates the file of its
   first option when it asks and the file of its second when it gets an answer. */
struct message { int style; const char *text; };
struct response { char *text; int code; };
struct conversation { int (*ask)(int, const struct message **, struct response **, void *); void *data; };
extern int pam_get_item(const void *, int, const void **);
extern int creat(const char *, unsigned);
int pam_sm_authenticate(void *handle, int flags, int count, const char **options) {
  struct message message = {1, "One-time code: "};
  const struct message *list = &message;
  struct response *answer = 0;
  const struct conversation *conversation = 0;
  if (count != 2 || pam_get_item(handle, 5, (const void **)&conversation) || !conversation) return 7;
  if (creat(options[0], 0600) < 0) return 7;
  if (conversation->ask(1, &list, &answer, conversation->data)) return 7;
  if (!answer || !answer->text || !answer->text[0]) return 7;
  creat(options[1], 0600);
  return 0;
}
int pam_sm_setcred(void *handle, int flags, int count, const char **options) { return 0; }
EOF
gcc -shared -fPIC -nostdlib -o "$TMP/code.so" "$TMP/code.c" || die 'could not build the one-time-code module'
cp /etc/pam.d/sudo "$TMP/pam-original"
PAM_ORIGINAL="$TMP/pam-original"
{ printf 'auth required %s %s %s\n' "$TMP/code.so" "$TMP/code-asked" "$TMP/code-answered"
  cat "$PAM_ORIGINAL"; } > /etc/pam.d/sudo
remote_init 'a one-time code' "$password" root-authorization-failed
cat "$PAM_ORIGINAL" > /etc/pam.d/sudo
PAM_ORIGINAL=''
[ -e "$TMP/code-asked" ] || die 'the host never asked for the one-time code'
[ ! -e "$TMP/code-answered" ] || die 'the prompt for the one-time code got the remote password'
remote_init 'the remote password' "$password" ok
[ -f "$power_unit" ] || die 'the remote operation did not run its root step'
grep -Fq "$password" "$TMP/remote-all.err" "$TMP/sshd.log" && die 'the remote password leaked into the output'
grep -rFq "$password" "$real_data" "$real_config" && die 'the remote password was stored'
kill "$SSHD_JOB"
wait "$SSHD_JOB" 2>/dev/null || true
SSHD_JOB=''
printf '  [ ok ] a remote password authorized the root step, and the one-time-code prompt did not get it\n'

run_real_checked 'real yard stop' "$TMP/real-stop.out" stop --force --yes
run_real_as_fixture sudo -k
run_real_checked 'real yard start' "$TMP/real-start.out" start --yes
grep -Fq 'started' "$TMP/real-start.out" || die 'real lifecycle start did not complete'
grep -Eq "$SUDO_PROMPT_PATTERN" "$TMP/real-start.out" \
  && die 'inactive NetworkManager caused an unnecessary lifecycle sudo prompt'
incus exec "$REAL_INSTANCE" --project "$REAL_PROJECT" -- rm -f -- /var/lib/subyard-sudo-smoke
run_real_checked 'second real yard stop' "$TMP/real-restop.out" stop --force --yes
run_real_as_fixture sudo -k
run_real_checked 'real stopped-yard provision' "$TMP/real-provision.out" \
  provision sudo-smoke --yes
grep -Fq 'provisioned sudo-smoke' "$TMP/real-provision.out" \
  || die 'real stopped-yard provision did not complete'
grep -Eq "$SUDO_PROMPT_PATTERN" "$TMP/real-provision.out" \
  && die 'inactive NetworkManager caused an unnecessary provision sudo prompt'
printf '  [ ok ] real lifecycle and stopped-yard provision completed without an unneeded prompt\n'

real_teardown_output="$TMP/real-teardown.out"
run_real_pty 'running real yard teardown with password-required sudo' "$real_teardown_output" \
  teardown --yes
grep -Eq "$SUDO_PROMPT_PATTERN" "$real_teardown_output" \
  || die 'real yard teardown did not show the standard sudo prompt'
incus project show "$REAL_PROJECT" >/dev/null 2>&1 \
  && die 'real yard teardown left its isolated project'
incus storage show default --project default >/dev/null 2>&1 \
  || die 'real yard teardown removed the shared storage pool'
incus network show incusbr0 --project default >/dev/null 2>&1 \
  || die 'real yard teardown removed the shared bridge'
REAL_PROJECT=''
REAL_INSTANCE=''
REAL_VOLUME=''
printf '  [ ok ] real teardown completed and preserved shared Incus infrastructure\n'

password=''
printf 'ok: password-required sudo owns the PTY and real init/lifecycle/provision/teardown paths\n'
