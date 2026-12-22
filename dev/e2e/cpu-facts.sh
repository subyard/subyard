#!/usr/bin/env bash
# Prints the CPU and virtualization facts a nested VM failure needs for analysis and upstream
# reports: this machine's CPU identity, microcode and flags, KVM nesting, and, where Incus runs,
# its packages, QEMU version and OVMF firmware builds, plus for each running VM the CPU that QEMU
# was given and, when its agent answers, the CPU the VM sees. Hosted Periodic runs print it on
# the runner, in each leased VM and on nested VM failures, so every level of a failure is known.
# Read-only and bounded. Each read is independent: a missing tool or a hung VM costs its line.
# Usage: cpu-facts.sh HOST, where HOST labels the level (runner, lease).
set -uo pipefail

host="${1:-}"
[[ "$host" =~ ^[a-z][a-z0-9-]{0,31}$ ]] && [ "$#" = 1 ] \
  || { printf 'usage: cpu-facts.sh HOST (a short lowercase level label)\n' >&2; exit 2; }
# SUBYARD_CPU_FACTS_ROOT exists only so host-free tests can use fixture /proc, /sys and firmware.
root="${SUBYARD_CPU_FACTS_ROOT:-}"
VALUE_BYTES=4096
MAX_VMS=4
MAX_FIRMWARE=4

fact() { # <label> <name> <value>
  local value="${3//$'\n'/ }"
  printf 'cpu-facts %s %s: %s\n' "$1" "$2" "${value:0:$VALUE_BYTES}"
}

# The first processor's identity lines; every vCPU of a VM reports the same model and flags.
cpu_lines() { # <label> < cpuinfo
  local label="$1" key value
  while IFS=: read -r key value; do
    [ -n "$key$value" ] || break
    key="${key%"${key##*[![:space:]]}"}"
    case "$key" in
      vendor_id|'cpu family'|model|'model name'|stepping|microcode|flags|'vmx flags'|bugs)
        fact "$label" "${key// /_}" "${value# }" ;;
    esac
  done
}

label="host=$host"
if [ -r "$root/proc/cpuinfo" ]; then
  cpu_lines "$label" < "$root/proc/cpuinfo"
else
  fact "$label" cpuinfo unavailable
fi
for module in kvm_intel kvm_amd; do
  parameter="$root/sys/module/$module/parameters/nested"
  [ ! -r "$parameter" ] || fact "$label" "${module}_nested" "$(head -c 16 "$parameter")"
done

# A handler here holds a crashed QEMU, and so its VM's stop, until the core is dumped.
[ ! -r "$root/proc/sys/kernel/core_pattern" ] \
  || fact "$label" core_pattern "$(head -c 256 "$root/proc/sys/kernel/core_pattern")"

command -v incus >/dev/null 2>&1 || { fact "$label" incus 'not installed'; exit 0; }
# Upstream rebuilds keep one version string; the package names the bundled QEMU and OVMF build.
fact "$label" incus_packages "$(dpkg-query -W -f='${db:Status-Abbrev} ${Package}=${Version}\n' 'incus*' \
  </dev/null 2>/dev/null | awk '$1 == "ii" {printf "%s%s", sep, $2; sep = " "}')"
firmware="$(find "$root/opt/incus/share/qemu" "$root/usr/share/OVMF" -maxdepth 1 -type f \
  -name 'OVMF_CODE*' 2>/dev/null | sort | awk -v max="$MAX_FIRMWARE" 'NR <= max')"
while IFS= read -r path; do
  [ -n "$path" ] || continue
  # A 32-digit prefix identifies the build; diagnostic snapshots redact 64-digit hex runs.
  fact "$label" firmware "sha256:$(sha256sum "$path" 2>/dev/null | cut -c1-32) ${path#"$root"}"
done <<<"$firmware"
# Like scripts/01-install-incus.sh: a client call would activate a dormant daemon through its
# socket, and a fresh lease must reach its check with Incus as the base left it.
command -v systemctl >/dev/null 2>&1 && systemctl is-active --quiet incus.service \
  || { fact "$label" incus 'daemon inactive'; exit 0; }
fact "$label" incus_drivers "$(timeout 10 incus query /1.0 </dev/null 2>/dev/null \
  | jq -r '.environment | "\(.driver) \(.driver_version)"' 2>/dev/null || printf unavailable)"

vms="$(timeout 10 incus list --all-projects --format json </dev/null 2>/dev/null | jq -r --argjson max "$MAX_VMS" '
  [.[] | select(.type == "virtual-machine" and .status == "Running")
   | [.project, .name, (.state.pid // 0 | tostring)] | @tsv] | .[:$max][]' 2>/dev/null)" \
  || { fact "$label" vms unavailable; exit 0; }
[ -n "$vms" ] || { fact "$label" vms none; exit 0; }
while IFS=$'\t' read -r project name pid; do
  vm="$label vm=$project/$name"
  cpu=''
  # Only the -cpu argument of the VM's QEMU process; nothing else of its command line.
  if [[ "$pid" =~ ^[1-9][0-9]*$ ]] && [ -r "$root/proc/$pid/cmdline" ]; then
    cpu="$(tr '\0' '\n' < "$root/proc/$pid/cmdline" | awk 'previous == "-cpu" && !found {print; found = 1} {previous = $0}' \
      | tr -cd 'A-Za-z0-9_,.=+-')"
  fi
  fact "$vm" qemu_cpu "${cpu:-unavailable}"
  if guest="$(timeout 15 incus exec "$name" --project "$project" -- cat /proc/cpuinfo </dev/null 2>/dev/null)"; then
    cpu_lines "$vm" <<<"$guest"
  else
    fact "$vm" cpuinfo 'unavailable (agent not answering)'
  fi
done <<<"$vms"
