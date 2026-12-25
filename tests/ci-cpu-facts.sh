#!/usr/bin/env bash
# Host-free contract for the diagnostics of nested VM failures: dev/e2e/cpu-facts.sh and
# dev/e2e/kernel-faults.sh print bounded, parsed facts without other QEMU arguments or log text,
# never activate a dormant Incus, and never change the status of the check they explain.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
TMP="$(mktemp -d -t subyard-ci-cpu-facts.XXXXXX)"
trap 'rm -rf -- "$TMP"' EXIT
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
function_source() { sed -n "/^$2() {/,/^}$/p" "$1"; }
FACTS="$ROOT/dev/e2e/cpu-facts.sh"
FAULTS="$ROOT/dev/e2e/kernel-faults.sh"
unset SUBYARD_E2E_CPU_FACTS

fixture="$TMP/root" bin="$TMP/bin"
mkdir -p "$fixture/proc/4242" "$bin"
printf 'vendor_id\t: GenuineIntel\nmodel name\t: Fixture CPU\nflags\t\t: %s\n\n' "$(printf 'f%.0s' {1..5000})" \
  > "$fixture/proc/cpuinfo"
printf '%s\0' /opt/incus/bin/qemu-system-x86_64 -name private-guest-name -cpu 'host,+invtsc' \
  -readconfig /run/incus/private.conf > "$fixture/proc/4242/cmdline"
cat > "$bin/incus" <<'EOF'
#!/bin/bash
printf '%s\n' "$1" >> "$INCUS_CALLS"
[ "$1" = list ] || exit 1
printf '[{"project":"p","name":"p0-vm","type":"virtual-machine","status":"Running","state":{"pid":4242}}]\n'
EOF
cat > "$bin/systemctl" <<'EOF'
#!/bin/bash
[ "$*" = 'is-active --quiet incus.service' ] && [ "${INCUS_ACTIVE:-1}" = 1 ]
EOF
chmod 0700 "$bin/incus" "$bin/systemctl"
export INCUS_CALLS="$TMP/incus-calls"
facts() { PATH="$bin:$PATH" SUBYARD_CPU_FACTS_ROOT="$fixture" bash "$FACTS" lease; }

output="$(facts)" || fail "cpu facts failed: $output"
grep -Fxq 'cpu-facts host=lease model_name: Fixture CPU' <<<"$output" &&
  grep -Fxq 'cpu-facts host=lease vm=p/p0-vm qemu_cpu: host,+invtsc' <<<"$output" || fail "facts are missing: $output"
! grep -Fq private <<<"$output" || fail 'printed QEMU arguments other than -cpu'
flags="$(sed -n 's/^cpu-facts host=lease flags: //p' <<<"$output")"
[ "${#flags}" = 4096 ] || fail "flags were not bounded: ${#flags}"

# A dormant daemon stays dormant: no Incus client call can activate it through its socket.
: > "$INCUS_CALLS"
INCUS_ACTIVE=0 facts >/dev/null || fail 'cpu facts with an inactive daemon failed'
[ ! -s "$INCUS_CALLS" ] || fail "called Incus with an inactive daemon: $(cat "$INCUS_CALLS")"

# Kernel faults print the kind and parsed fields only, never message text, for the newest 40.
kernel_log="$TMP/kernel.log"
faults() { SUBYARD_KERNEL_FAULTS_LOG="$kernel_log" bash "$FAULTS" lease; }
printf '%s\n' '[  251.200000] lease-host kernel: bash[4243]: segfault at 10 ip 000055d0 sp 00007ffd error 4 in bash[5000+e8000]' \
  '[  251.300000] quote"name[78]: segfault at 10 ip 1 sp 1 error 4' \
  '[  253.500000] WARNING: CPU: 2 PID: 9 at drivers/x.c:1 x_probe+0x5/0x9 authorization: fixture-canary' \
  '[  253.600000] BUG: kernel NULL pointer dereference, authorization: fixture-canary' \
  '[  253.700000] Oops: authorization fixture-canary' \
  '[  254.000000] audit: token=fixture-canary bash[123]: segfault at 10 ip 1 sp 1 error 4' \
  '[  260.000000] driver: DEBUG: password=fixture-canary' > "$kernel_log"
output="$(faults)" || fail "kernel faults failed: $output"
[ "$output" = 'kernel-faults host=lease: [  251.200000] kind=segfault comm="bash" pid=4243 at=10 error=4
kernel-faults host=lease: [  251.300000] kind=segfault pid=78 at=10 error=4
kernel-faults host=lease: [  253.500000] kind=warning cpu=2 pid=9 at=x_probe+0x5/0x9
kernel-faults host=lease: [  253.600000] kind=bug
kernel-faults host=lease: [  253.700000] kind=oops' ] || fail "unexpected kernel faults: $output"
for index in {1..60}; do printf '[ %d.0] BUG: x\n' "$index"; done > "$kernel_log"
[ "$(faults | wc -l)" = 40 ] || fail 'kernel faults were not bounded'
# An unreadable log or a failing filter is not a clean log.
printf '[ 1.0] systemd[1]: Started ssh.service\n' > "$kernel_log"
[ "$(faults)" = 'kernel-faults host=lease: none' ] || fail 'a clean kernel log did not print none'
printf '#!/bin/sh\ncat >/dev/null\nexit 2\n' > "$bin/awk"
chmod 0700 "$bin/awk"
[ "$(PATH="$bin:$PATH" faults)" = 'kernel-faults host=lease: unavailable' ] || fail 'a failing filter printed a clean log'
kernel_log="$TMP/missing.log"
[ "$(faults)" = 'kernel-faults host=lease: unavailable' ] || fail 'an unreadable kernel log printed a clean log'

# Only hosted runs ask the leased VM for them, and an unavailable answer does not fail the run.
for name in show_guest_cpu_facts show_guest_kernel_faults run_guest; do
  eval "$(function_source "$ROOT/dev/agent-e2e.sh" "$name")"
done
# shellcheck disable=SC2034 # read by the evaluated show_guest_cpu_facts
declare -A GUEST_CPU_FACTS=()
guest() { : > "$TMP/guest-called"; return 1; }
for show in show_guest_cpu_facts show_guest_kernel_faults; do
  "$show" 1 /var/tmp/subyard-worktree.a
  [ ! -e "$TMP/guest-called" ] || fail "$show ran outside hosted runs"
done
for show in show_guest_cpu_facts show_guest_kernel_faults; do
  SUBYARD_E2E_CPU_FACTS=1 "$show" 1 /var/tmp/subyard-worktree.a >/dev/null || fail "$show failed the run"
done
[ -e "$TMP/guest-called" ] || fail 'hosted runs did not ask the leased VM'

# A guest check keeps its exit status with its diagnostics on.
phase_start() { :; }
phase_end() { :; }
# shellcheck disable=SC2034 # read by the evaluated run_guest
prepare_guest() { PREPARED_DIRECTORY=/var/tmp/subyard-worktree.d; }
write_guest_command() { :; }
normalize_terminal_progress() { cat; }
guest() { case "$2" in */run.sh) return "$CHECK_RC" ;; esac; }
export SUBYARD_E2E_CPU_FACTS=1
CHECK_RC=0 run_guest 1 bundle hash check >/dev/null || fail 'a passing guest check failed'
rc=0
CHECK_RC=7 run_guest 1 bundle hash check >/dev/null || rc=$?
[ "$rc" = 7 ] || fail "a failed guest check returned $rc"
printf 'ok: nested failure diagnostics are bounded, private and keep the check status\n'
