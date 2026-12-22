#!/usr/bin/env bash
# Host-free contract for the CPU facts of nested VM failures: dev/e2e/cpu-facts.sh prints the
# CPU, KVM nesting, Incus, QEMU and OVMF facts of one level and the CPU of each running VM,
# bounded and without other QEMU arguments; hosted runs print it on the runner and once per
# leased VM, and only when the hosted wrapper asks for it.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
TMP="$(mktemp -d -t subyard-ci-cpu-facts.XXXXXX)"
trap 'rm -rf -- "$TMP"' EXIT
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
function_source() { sed -n "/^$2() {/,/^}$/p" "$1"; }
FACTS="$ROOT/dev/e2e/cpu-facts.sh"
unset SUBYARD_E2E_CPU_FACTS

cpuinfo() { # <model name> <flags>
  printf 'processor\t: %s\nvendor_id\t: GenuineIntel\ncpu family\t: 6\nmodel\t\t: 207\n' "$3"
  printf 'model name\t: %s\nstepping\t: 2\nmicrocode\t: 0xffffffff\ncpu MHz\t\t: 2100.000\n' "$1"
  printf 'flags\t\t: %s\nvmx flags\t: vnmi ept vpid\nbugs\t\t: spectre_v1\n\n' "$2"
}

# The fixture machine: a runner CPU, KVM nesting, two OVMF builds and a QEMU command line.
fixture="$TMP/root"
mkdir -p "$fixture/proc/4242" "$fixture/sys/module/kvm_intel/parameters" "$fixture/opt/incus/share/qemu" "$fixture/usr/share/OVMF"
{ cpuinfo 'INTEL(R) XEON(R) PLATINUM 8573C' 'fpu vme de pse hypervisor' 0
  cpuinfo 'Second CPU' 'second-cpu-flags' 1; } > "$fixture/proc/cpuinfo"
mkdir -p "$fixture/proc/sys/kernel"
printf '|/usr/share/handler %%p\n' > "$fixture/proc/sys/kernel/core_pattern"
printf 'Y\n' > "$fixture/sys/module/kvm_intel/parameters/nested"
printf 'code\n' > "$fixture/opt/incus/share/qemu/OVMF_CODE.4MB.fd"
printf 'vars\n' > "$fixture/opt/incus/share/qemu/OVMF_VARS.4MB.fd"
printf 'debian\n' > "$fixture/usr/share/OVMF/OVMF_CODE_4M.fd"
printf '%s\0' /opt/incus/bin/qemu-system-x86_64 -S -name private-guest-name -cpu 'host,migratable=no,+invtsc' \
  -readconfig /run/incus/private.conf > "$fixture/proc/4242/cmdline"

bin="$TMP/bin"
mkdir "$bin"
cat > "$bin/incus" <<'EOF'
#!/bin/bash
printf '%s\n' "$1" >> "$INCUS_CALLS"
case "$1" in
  query) printf '{"environment":{"driver":"lxc | qemu","driver_version":"6.0.7 | 10.1.2"}}\n' ;;
  list) printf '%s\n' "$VMS" ;;
  exec)
    [ "$2" = p0-vm ] || { printf 'Error: VM agent isn'"'"'t currently running\n' >&2; exit 1; }
    printf 'processor\t: 0\nvendor_id\t: GenuineIntel\nmodel name\t: Guest CPU\nflags\t\t: fpu guest-flag\n\n' ;;
  *) exit 64 ;;
esac
EOF
cat > "$bin/dpkg-query" <<'EOF'
#!/bin/bash
printf 'ii incus=1:6.0.7-debian13-202611270623\nii incus-base=1:6.0.7-debian13-202611270623\nrc incus-old=1\n'
EOF
cat > "$bin/systemctl" <<'EOF'
#!/bin/bash
[ "$*" = 'is-active --quiet incus.service' ] && [ "${INCUS_ACTIVE:-1}" = 1 ]
EOF
chmod 0700 "$bin/incus" "$bin/dpkg-query" "$bin/systemctl"
export INCUS_CALLS="$TMP/incus-calls"
vm() { printf '{"project":"%s","name":"%s","type":"%s","status":"%s","state":{"pid":%s}}' "$@"; }
VMS="[$(vm subyard-p0-real-incus p0-vm virtual-machine Running 4242),$(vm subyard-p0-real-incus p0-container container Running 1),$(vm default stopped virtual-machine Stopped 0),$(vm other silent virtual-machine Running 4343)]"
export VMS

output="$(PATH="$bin:$PATH" SUBYARD_CPU_FACTS_ROOT="$fixture" bash "$FACTS" lease)" || fail "cpu facts failed: $output"
code_sum="$(sha256sum "$fixture/opt/incus/share/qemu/OVMF_CODE.4MB.fd" | awk '{print $1}')"
debian_sum="$(sha256sum "$fixture/usr/share/OVMF/OVMF_CODE_4M.fd" | awk '{print $1}')"
expected="cpu-facts host=lease vendor_id: GenuineIntel
cpu-facts host=lease cpu_family: 6
cpu-facts host=lease model: 207
cpu-facts host=lease model_name: INTEL(R) XEON(R) PLATINUM 8573C
cpu-facts host=lease stepping: 2
cpu-facts host=lease microcode: 0xffffffff
cpu-facts host=lease flags: fpu vme de pse hypervisor
cpu-facts host=lease vmx_flags: vnmi ept vpid
cpu-facts host=lease bugs: spectre_v1
cpu-facts host=lease kvm_intel_nested: Y
cpu-facts host=lease core_pattern: |/usr/share/handler %p
cpu-facts host=lease incus_packages: incus=1:6.0.7-debian13-202611270623 incus-base=1:6.0.7-debian13-202611270623
cpu-facts host=lease firmware: sha256:${code_sum:0:32} /opt/incus/share/qemu/OVMF_CODE.4MB.fd
cpu-facts host=lease firmware: sha256:${debian_sum:0:32} /usr/share/OVMF/OVMF_CODE_4M.fd
cpu-facts host=lease incus_drivers: lxc | qemu 6.0.7 | 10.1.2
cpu-facts host=lease vm=subyard-p0-real-incus/p0-vm qemu_cpu: host,migratable=no,+invtsc
cpu-facts host=lease vm=subyard-p0-real-incus/p0-vm vendor_id: GenuineIntel
cpu-facts host=lease vm=subyard-p0-real-incus/p0-vm model_name: Guest CPU
cpu-facts host=lease vm=subyard-p0-real-incus/p0-vm flags: fpu guest-flag
cpu-facts host=lease vm=other/silent qemu_cpu: unavailable
cpu-facts host=lease vm=other/silent cpuinfo: unavailable (agent not answering)"
[ "$output" = "$expected" ] || fail "unexpected cpu facts:
$output"

# A dormant daemon stays dormant: no Incus client call can activate it through its socket.
: > "$INCUS_CALLS"
output="$(PATH="$bin:$PATH" INCUS_ACTIVE=0 SUBYARD_CPU_FACTS_ROOT="$fixture" bash "$FACTS" lease)" \
  || fail 'cpu facts with an inactive daemon failed'
[ ! -s "$INCUS_CALLS" ] || fail "called Incus with an inactive daemon: $(cat "$INCUS_CALLS")"
[ "$(tail -n 1 <<<"$output")" = 'cpu-facts host=lease incus: daemon inactive' ] \
  && grep -Fq 'cpu-facts host=lease incus_packages: incus=' <<<"$output" \
  && grep -Fxq "cpu-facts host=lease firmware: sha256:${code_sum:0:32} /opt/incus/share/qemu/OVMF_CODE.4MB.fd" <<<"$output" \
  || fail "facts with an inactive daemon: $output"

# Values are bounded and at most four running VMs are read.
cpuinfo 'Long' "$(printf 'f%.0s' {1..5000})" 0 > "$fixture/proc/cpuinfo"
VMS="[$(for index in 1 2 3 4 5 6; do [ "$index" = 1 ] || printf ,; vm p "vm-$index" virtual-machine Running 0; done)]"
output="$(PATH="$bin:$PATH" SUBYARD_CPU_FACTS_ROOT="$fixture" bash "$FACTS" runner)" || fail 'bounded cpu facts failed'
flags="$(sed -n 's/^cpu-facts host=runner flags: //p' <<<"$output")"
[ "${#flags}" = 4096 ] || fail "flags were not bounded: ${#flags}"
[ "$(grep -c ' qemu_cpu: ' <<<"$output")" = 4 ] && ! grep -q 'vm=p/vm-5' <<<"$output" \
  || fail "more than four VMs were read: $output"

# Without Incus only the CPU and KVM facts remain; a failing Incus costs only its own lines.
tools="$TMP/tools"
mkdir "$tools"
for tool in bash awk tr head sed find sort sha256sum cut timeout jq cat; do ln -s "$(command -v "$tool")" "$tools/$tool"; done
output="$(PATH="$tools" SUBYARD_CPU_FACTS_ROOT="$fixture" "$tools/bash" "$FACTS" runner)" || fail 'cpu facts without Incus failed'
[ "$(tail -n 1 <<<"$output")" = 'cpu-facts host=runner incus: not installed' ] \
  && grep -Fxq 'cpu-facts host=runner kvm_intel_nested: Y' <<<"$output" || fail "facts without Incus: $output"
printf '#!/bin/bash\nexit 1\n' > "$tools/incus"
chmod 0700 "$tools/incus"
ln -s "$bin/dpkg-query" "$tools/dpkg-query"
ln -s "$bin/systemctl" "$tools/systemctl"
output="$(PATH="$tools" SUBYARD_CPU_FACTS_ROOT="$TMP/missing" "$tools/bash" "$FACTS" runner)" || fail 'cpu facts with a failing Incus failed'
for line in 'cpu-facts host=runner cpuinfo: unavailable' 'cpu-facts host=runner incus_drivers: unavailable' \
  'cpu-facts host=runner vms: unavailable'; do
  grep -Fxq "$line" <<<"$output" || fail "facts with a failing Incus lack '$line': $output"
done
for label in '' Runner 'a b'; do
  if bash "$FACTS" "$label" >/dev/null 2>&1; then fail "accepted level label '$label'"; fi
done
if bash "$FACTS" runner extra >/dev/null 2>&1; then fail 'accepted an extra argument'; fi
grep -Fq 'private' <<<"$(PATH="$bin:$PATH" VMS="[$(vm p p0-vm virtual-machine Running 4242)]" \
  SUBYARD_CPU_FACTS_ROOT="$fixture" bash "$FACTS" lease)" && fail 'printed QEMU arguments other than -cpu'

# A leased VM prints its facts once, before its first command, and only on hosted runs.
eval "$(function_source "$ROOT/dev/agent-e2e.sh" show_guest_cpu_facts)"
# shellcheck disable=SC2034 # read by the evaluated show_guest_cpu_facts
declare -A GUEST_CPU_FACTS=()
guest() { printf '%s|%s\n' "$E2E_GUEST_TIMEOUT" "$*" >> "$TMP/guest-calls"; [ "$1" != 2 ] || return 1; }
show_guest_cpu_facts 1 /var/tmp/subyard-worktree.a
[ ! -e "$TMP/guest-calls" ] || fail 'printed guest CPU facts outside hosted runs'
export SUBYARD_E2E_CPU_FACTS=1
show_guest_cpu_facts 1 /var/tmp/subyard-worktree.a
show_guest_cpu_facts 1 /var/tmp/subyard-worktree.b
failed="$(show_guest_cpu_facts 2 /var/tmp/subyard-worktree.c)" || fail 'unavailable guest facts failed the run'
[ "$failed" = 'agent-e2e: VM2 CPU facts unavailable' ] || fail "unavailable guest facts: $failed"
[ "$(cat "$TMP/guest-calls")" = '120|1 sudo -n bash /var/tmp/subyard-worktree.a/src/dev/e2e/cpu-facts.sh lease
120|2 sudo -n bash /var/tmp/subyard-worktree.c/src/dev/e2e/cpu-facts.sh lease' ] \
  || fail "guest CPU fact calls: $(cat "$TMP/guest-calls")"
unset SUBYARD_E2E_CPU_FACTS

# The hosted wrapper asks lane controllers and hosted release acceptance for them and prints the
# runner's own facts with the other runner facts.
eval "$(grep -x 'DOCKER_MIRROR=.*' "$ROOT/dev/ci/periodic-e2e.sh")"
eval "$(function_source "$ROOT/dev/ci/periodic-e2e.sh" controller_env)"
# shellcheck disable=SC2034 # read by the evaluated controller_env
BUNDLE="$TMP/bundle" WORKSPACE="$TMP"
: > "$BUNDLE"
[ "$(controller_env printenv SUBYARD_E2E_CPU_FACTS)" = 1 ] || fail 'hosted lane controllers do not ask for CPU facts'
eval "$(function_source "$ROOT/dev/ci/periodic-e2e.sh" run_collector_selection)"
install -d -m 0700 "$TMP/collector-bin"
printf '#!/bin/sh\nprintf %%s "$SUBYARD_E2E_CPU_FACTS" > "$FACTS_SEEN"\n' > "$TMP/collector-bin/python3"
chmod 0700 "$TMP/collector-bin/python3"
PATH="$TMP/collector-bin:$PATH" FACTS_SEEN="$TMP/collector-facts" run_collector_selection "$TMP/out" check >/dev/null 2>&1 || true
[ "$(cat "$TMP/collector-facts")" = 1 ] || fail 'hosted release acceptance does not ask for CPU facts'
# The wrapper's facts are defined from a file in dev/ci, beside the real dev/e2e, so the script
# path resolves as on a runner; a wrong relative path finds no script and prints no CPU facts.
mkdir -p "$TMP/wrapper/dev/ci"
ln -s "$ROOT/dev/e2e" "$TMP/wrapper/dev/e2e"
function_source "$ROOT/dev/ci/periodic-e2e.sh" facts > "$TMP/wrapper/dev/ci/periodic-e2e.sh"
# shellcheck source=/dev/null
. "$TMP/wrapper/dev/ci/periodic-e2e.sh"
incus_builds() { :; }
sudo() {
  [ "$1 $2 $4" = '-n bash runner' ] || return 1
  SUBYARD_CPU_FACTS_ROOT="$fixture" bash "$3" runner
}
output="$(set +e; facts 2>&1)"
grep -Fxq 'cpu-facts host=runner model_name: Long' <<<"$output" || fail "runner facts lack the CPU facts: $output"
printf 'ok: nested VM failures record CPU, KVM, Incus, QEMU and OVMF facts of the runner, leased VM and nested VMs\n'

# A failed check prints the leased VM's kernel faults: crashed processes, oopses and warnings,
# as the fault kind and fixed parsed fields only, never message text, for the newest 40 faults,
# and a fixed line when there are none or the log or its filter fails.
FAULTS="$ROOT/dev/e2e/kernel-faults.sh"
kernel_log="$TMP/kernel.log"
{ printf '[   12.000000] systemd[1]: Started ssh.service\n'
  printf '[   21.077352] cloud-init[316]: double free or corruption (out)\n'
  printf '[  250.100000] traps: bash[4242] general protection fault ip:55d0 sp:7ffd error:0 in bash[5000+e8000]\n'
  printf '[  251.200000] lease-host kernel: bash[4243]: segfault at 10 ip 000055d0 sp 00007ffd error 4 in bash[5000+e8000]\n'
  printf '[  251.300000] GC Thread#0[123]: segfault at 0 ip 00007f00 sp 00007ffe error 6 in libjvm.so[7f00+100]\n'
  printf '[  251.400000] traps: kworker/u8:1[77] trap invalid opcode ip:1 sp:2 error:0\n'
  printf '[  252.300000] BUG: unable to handle page fault for address: ffffffff9bb54ec0\n'
  printf '[  252.300100] Oops: Oops: 0003 [#1] PREEMPT SMP NOPTI\n'
  printf '[  252.300200] Oops: general protection fault, probably for non-canonical address 0xdead: 0000 [#2] SMP\n'
  # A valid task name outside the printable set keeps the record without its name.
  printf '[  251.500000] c++filt[42]: segfault at 8 ip 00401000 sp 7ffc error 4 in c++filt[400000+1000]\n'
  printf '[  251.600000] worker[1] task[123]: segfault at 10 ip 1 sp 1 error 4\n'
  printf '[  251.700000] traps: worker[1] task[124] trap invalid opcode ip:1 sp:2 error:0\n'
  printf '[  251.800000] traps: tab\tname[77] trap invalid opcode ip:1 sp:2 error:0\n'
  printf '[  251.900000] quote"name[78]: segfault at 10 ip 1 sp 1 error 4\n'
  printf '[  253.400000] WARNING: CPU: 1 PID: 316 at mm/slub.c:100 free_to_partial_list+0x1/0x2\n'
  # Fault records that carry other text, and unrelated records that contain the signatures.
  printf '[  253.500000] WARNING: CPU: 2 PID: 9 at drivers/x.c:1 x_probe+0x5/0x9 authorization: fixture-canary\n'
  printf '[  253.550000] WARNING: CPU: 3 PID: 8 at drivers/y.c:1 %s+0x1/0x2\n' "$(printf 's%.0s' {1..800})"
  printf '[  253.600000] BUG: kernel NULL pointer dereference, authorization: fixture-canary\n'
  printf '[  253.700000] Oops: authorization fixture-canary\n'
  printf '[  254.000000] audit: token=fixture-canary bash[123]: segfault at 10 ip 1 sp 1 error 4\n'
  printf '[  254.300000] a-task-name-of-16[5]: segfault at 10 ip 1 sp 1 error 4\n'
  printf '[  260.000000] driver: DEBUG: password=fixture-canary\n'
  printf '[  260.100000] audit: type=1400 name="/srv/Oops: fixture-canary"\n'
  printf '[  260.300000] traps:bash[1] general protection fault fixture-canary\n'
  printf '[  260.600000] WARNING: fixture-canary\n'
  printf 'BUG: unstamped fixture-canary\n'; } > "$kernel_log"
output="$(SUBYARD_KERNEL_FAULTS_LOG="$kernel_log" bash "$FAULTS" lease)" || fail "kernel faults failed: $output"
[ "$output" = "kernel-faults host=lease: [  250.100000] kind=trap comm=\"bash\" pid=4242
kernel-faults host=lease: [  251.200000] kind=segfault comm=\"bash\" pid=4243 at=10 error=4
kernel-faults host=lease: [  251.300000] kind=segfault comm=\"GC Thread#0\" pid=123 at=0 error=6
kernel-faults host=lease: [  251.400000] kind=trap comm=\"kworker/u8:1\" pid=77
kernel-faults host=lease: [  252.300000] kind=bug
kernel-faults host=lease: [  252.300100] kind=oops code=0003 die=1
kernel-faults host=lease: [  252.300200] kind=oops code=0000 die=2
kernel-faults host=lease: [  251.500000] kind=segfault pid=42 at=8 error=4
kernel-faults host=lease: [  251.600000] kind=segfault pid=123 at=10 error=4
kernel-faults host=lease: [  251.700000] kind=trap pid=124
kernel-faults host=lease: [  251.800000] kind=trap pid=77
kernel-faults host=lease: [  251.900000] kind=segfault pid=78 at=10 error=4
kernel-faults host=lease: [  253.400000] kind=warning cpu=1 pid=316 at=free_to_partial_list+0x1/0x2
kernel-faults host=lease: [  253.500000] kind=warning cpu=2 pid=9 at=x_probe+0x5/0x9
kernel-faults host=lease: [  253.550000] kind=warning cpu=3 pid=8 at=$(printf 's%.0s' {1..96})
kernel-faults host=lease: [  253.600000] kind=bug
kernel-faults host=lease: [  253.700000] kind=oops" ] \
  || fail "unexpected kernel faults: $output"
# The newest 40 faults, each at most 200 bytes.
for index in $(seq 1 60); do
  printf '[ %d.0] bash[%d]: segfault at %s ip 1 sp 1 error 4\n' "$index" "$index" "$(printf 'f%.0s' {1..400})"
done > "$kernel_log"
output="$(SUBYARD_KERNEL_FAULTS_LOG="$kernel_log" bash "$FAULTS" lease)" || fail 'bounded kernel faults failed'
prefix='kernel-faults host=lease: '
record="[ 21.0] kind=segfault comm=\"bash\" pid=21 at=$(printf 'f%.0s' {1..400})"
[ "$(wc -l <<<"$output")" = 40 ] && [ "$(head -n 1 <<<"$output")" = "${prefix}${record:0:200}" ] \
  && [ "$(awk '{print length($0)}' <<<"$output" | sort -n | uniq)" = "$((200 + ${#prefix}))" ] \
  || fail "kernel faults were not bounded: $(head -c 400 <<<"$output")"
# A boot log larger than the address-space limit is streamed: the newest fault is still printed.
{ awk 'BEGIN { for (i = 0; i < 460000; i++) print "[ 1.0] systemd[1]: a long unrelated kernel record that the filter streams past" }'
  printf '[ 9.0] BUG: kernel NULL pointer dereference, address: 0000000000000008\n'; } > "$kernel_log"
output="$(ulimit -v 24576; SUBYARD_KERNEL_FAULTS_LOG="$kernel_log" bash "$FAULTS" lease)" || fail 'large kernel log failed'
[ "$output" = 'kernel-faults host=lease: [ 9.0] kind=bug' ] || fail "large kernel log: $output"
printf '[ 1.0] systemd[1]: Started ssh.service\n' > "$kernel_log"
[ "$(SUBYARD_KERNEL_FAULTS_LOG="$kernel_log" bash "$FAULTS" lease)" = 'kernel-faults host=lease: none' ] \
  || fail 'a clean kernel log did not print none'
[ "$(SUBYARD_KERNEL_FAULTS_LOG="$TMP/missing.log" bash "$FAULTS" lease)" = 'kernel-faults host=lease: unavailable' ] \
  || fail 'an unreadable kernel log did not print unavailable'
# A failing filter is not a clean log.
install -d -m 0700 "$TMP/awk-fails"
printf '#!/bin/sh\ncat >/dev/null\nexit 2\n' > "$TMP/awk-fails/awk"
chmod 0700 "$TMP/awk-fails/awk"
[ "$(PATH="$TMP/awk-fails:$PATH" SUBYARD_KERNEL_FAULTS_LOG="$kernel_log" bash "$FAULTS" lease)" = 'kernel-faults host=lease: unavailable' ] \
  || fail 'a failing kernel fault filter did not print unavailable'
for label in '' Lease 'a b'; do
  if bash "$FAULTS" "$label" >/dev/null 2>&1; then fail "kernel faults accepted level label '$label'"; fi
done

# Only a failed check on a hosted run asks the leased VM for them.
eval "$(function_source "$ROOT/dev/agent-e2e.sh" show_guest_kernel_faults)"
rm -f "$TMP/guest-calls"
show_guest_kernel_faults 1 /var/tmp/subyard-worktree.a
[ ! -e "$TMP/guest-calls" ] || fail 'printed kernel faults outside hosted runs'
export SUBYARD_E2E_CPU_FACTS=1
show_guest_kernel_faults 1 /var/tmp/subyard-worktree.a
failed="$(show_guest_kernel_faults 2 /var/tmp/subyard-worktree.c)" || fail 'unavailable kernel faults failed the run'
[ "$failed" = 'agent-e2e: VM2 kernel faults unavailable' ] || fail "unavailable kernel faults: $failed"
[ "$(cat "$TMP/guest-calls")" = '60|1 sudo -n bash /var/tmp/subyard-worktree.a/src/dev/e2e/kernel-faults.sh lease
60|2 sudo -n bash /var/tmp/subyard-worktree.c/src/dev/e2e/kernel-faults.sh lease' ] \
  || fail "guest kernel fault calls: $(cat "$TMP/guest-calls")"
# A guest check keeps its exit status; only a failed one asks for kernel faults.
eval "$(function_source "$ROOT/dev/agent-e2e.sh" run_guest)"
phase_start() { :; }
phase_end() { :; }
# shellcheck disable=SC2034 # read by the evaluated run_guest
prepare_guest() { PREPARED_DIRECTORY=/var/tmp/subyard-worktree.d; }
write_guest_command() { :; }
normalize_terminal_progress() { cat; }
# Through eval, so shellcheck does not take these stubs for the helpers called above.
eval 'show_guest_cpu_facts() { :; }
show_guest_kernel_faults() { printf "faults %s %s\n" "$1" "$2"; }'
guest() { case "$2" in */run.sh) return "$CHECK_RC" ;; esac; }
output="$(CHECK_RC=0 run_guest 1 bundle hash check)" || fail 'a passing guest check failed'
! grep -q '^faults' <<<"$output" || fail "a passing guest check printed kernel faults: $output"
rc=0
output="$(CHECK_RC=7 run_guest 1 bundle hash check)" || rc=$?
[ "$rc" = 7 ] && grep -Fxq 'faults 1 /var/tmp/subyard-worktree.d' <<<"$output" \
  || fail "a failed guest check: rc=$rc output=$output"
unset SUBYARD_E2E_CPU_FACTS
printf 'ok: a failed nested check records the leased VM kernel faults, bounded\n'
