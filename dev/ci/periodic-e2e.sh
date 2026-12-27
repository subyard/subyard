#!/usr/bin/env bash
# Runs a periodic E2E VM check on a disposable GitHub-hosted runner. The runner becomes an ordinary
# owner: the candidate runtime installs the test-vms service, and unchanged controllers lease
# from it. A failing check is a result; the probes here only establish that it could run.
set -uo pipefail
umask 022

RESULTS="${RUNNER_TEMP:-/var/tmp}/hosted-logs/results.tsv"
# A batch names its started check here until that check's row is in RESULTS, which is only appended.
RUNNING="${RUNNER_TEMP:-/var/tmp}/hosted-logs/running.tsv"
LOGS="${RUNNER_TEMP:-/var/tmp}/hosted-logs"
# A batch keeps each check's output in its own probe log, and its own lease events (those after
# EVENT_MARK, the broker sequence read before it started) under its own prefix. When that
# sequence could not be read, EVENT_MARK is unscoped and the check's lease events are omitted.
CHECK_LOG="$LOGS/check.log"
DIAGNOSTICS_PREFIX=''
EVENT_MARK=0
# A batch starts a check only when its whole lifecycle ends by this deadline, 10 minutes before
# the workflow step's 340: its bound, the timeout's kill grace, the failure diagnostics and the
# wait for its slot. Every broker or Incus read has a hard bound.
BATCH_SECONDS=19800
KILL_GRACE_SECONDS=600
DIAGNOSTICS_SECONDS=300
SLOT_WAIT_SECONDS=1500
SLOT_POLL_SECONDS=10
READ_SECONDS=30
# Failure diagnostics read both event routes and the broker state at once, so the whole snapshot
# ends within the longer bound plus its kill grace.
BROKER_STATE_SECONDS=50
# Controllers attribute leases from the managed workspace path.
WORKSPACE=/srv/workspaces/Subyard/src
# Runners share egress addresses, so anonymous Docker Hub pulls in lane yards hit its rate limit.
DOCKER_MIRROR=https://mirror.gcr.io
PACKAGES=(acl build-essential ca-certificates curl expect git jq make openssh-client openssh-server ripgrep shellcheck tar xz-utils zsh)

die() { printf 'periodic-e2e: %s\n' "$*" >&2; exit 2; }

require_runner() {
  [ "${GITHUB_ACTIONS:-}" = true ] && [ "${RUNNER_ENVIRONMENT:-}" = github-hosted ] \
    || die 'refusing to run outside a disposable GitHub-hosted runner'
}

incus_root() { sudo -n /usr/bin/incus "$@" </dev/null; }

# Each probe runs in its own subshell so one failure cannot hide the independent ones after it.
# It returns the probe's status, or a failure when the passing row could not be recorded. Callers
# read that status from $? after a plain call: under `||`, `&&` or `if`, Bash ignores errexit
# throughout the probe, and a failing setup command would no longer fail it.
probe() {
  local name="$1" start=$SECONDS rc=0 result=pass
  shift
  printf '::group::%s\n' "$name"
  local log_name="${name//[^a-zA-Z0-9_-]/-}"
  (set -e; "$@") 2>&1 | tee "$LOGS/$log_name.log" &
  wait "$!" || rc=$?
  printf '::endgroup::\n'
  [ "$rc" = 0 ] || { result="fail($rc)"; printf '::error title=%s::exit %s\n' "$name" "$rc"; }
  if ! printf '%s\t%s\t%s\n' "$name" "$result" "$((SECONDS - start))" >> "$RESULTS"; then
    [ "$rc" != 0 ] || rc=74
  fi
  printf '%s: %s in %ss\n' "$name" "$result" "$((SECONDS - start))"
  return "$rc"
}

passed() { grep -q "^$1"$'\tpass\t' "$RESULTS" 2>/dev/null; }

# A probe whose prerequisite failed is recorded as skipped instead of adding a misleading failure.
probe_after() {
  local needed="$1" name="$2"
  shift 2
  if passed "$needed"; then
    probe "$name" "$@"
  else
    printf '%s\tskip (needs %s)\t0\n' "$name" "$needed" >> "$RESULTS"
    return 1
  fi
}

# Upstream rebuilds keep one version string, so name the exact packages as the base manifest does.
incus_packages() {
  "$@" dpkg-query -W -f='${db:Status-Abbrev} ${Package}=${Version}\n' 'incus*' </dev/null 2>/dev/null \
    | awk '$1 == "ii" {printf "%s%s", sep, $2; sep = " "}'
}

incus_builds() {
  local host yard=''
  host="$(incus_packages)" || true
  # A broken daemon must not hold the probe; without runner Incus there is no test yard yet.
  [ -z "$host" ] \
    || yard="$(incus_packages timeout 20s sudo -n /usr/bin/incus exec yard-test-yard --project subyard-test-yard --)" \
    || true
  printf 'Incus on the runner: %s\nIncus in the test yard: %s\n' "${host:-not installed}" "${yard:-unavailable}"
}

write_summary() {
  local -a expected=("$@")
  local index=0 incomplete=0 failed=0 row='' name result seconds
  {
    printf '| Step | Result | Seconds |\n| --- | --- | ---: |\n'
    # Bash drops NUL bytes when reading newline-delimited rows.
    if (( $# )) && IFS= read -r -d '' row 2>/dev/null < "$RESULTS"; then
      printf '::error::Periodic results contain a NUL byte\n' >&2
      failed=1
    fi
    while IFS= read -r row; do
      IFS=$'\t' read -r name result seconds <<< "$row"
      printf '| %s | %s | %s |\n' "$name" "$result" "$seconds"
      # Only standalone callers supply expected rows. Batch results are diagnostic.
      if (( $# )); then
        [[ "$result" == pass ]] || failed=1
        if [[ "$row" != "${expected[index]:-}"$'\t'"$result"$'\t'"$seconds" || ! "$seconds" =~ ^[0-9]+$ ]]; then
          incomplete=1
        fi
        index=$((index + 1))
      fi
    done < "$RESULTS" || incomplete=1
    printf '\n'
    # Recorded once the pool exists, since a check may remove the test yard.
    cat "$LOGS/incus-builds.log" 2>/dev/null || incus_builds
    if (( $# )) && [[ "$index" != "$#" || "$incomplete" = 1 || -n "$row" ]]; then
      printf '::error::Incomplete periodic results: expected these probe rows in order: %s\n' "${expected[*]}" >&2
      failed=1
    fi
    return "$failed"
  } | tee -a "${GITHUB_STEP_SUMMARY:-/dev/null}"
}

facts() {
  local cpu_count module nested
  uname -a
  . /etc/os-release
  printf 'os: %s\n' "$PRETTY_NAME"
  cpu_count="$(nproc)" || return
  printf 'cpus: %s\n' "$cpu_count"
  lscpu | grep -E '^(Model name|Virtualization|Hypervisor vendor)' || true
  # The runner level of nested VM failures; leased VMs print theirs through SUBYARD_E2E_CPU_FACTS.
  sudo -n bash "$(dirname "${BASH_SOURCE[0]}")/../e2e/cpu-facts.sh" runner || true
  free -h
  df -h / /mnt /var/tmp 2>/dev/null || true
  ls -l /dev/kvm 2>&1 || true
  for module in kvm_intel kvm_amd; do
    if [ -r "/sys/module/$module/parameters/nested" ]; then
      nested="$(cat "/sys/module/$module/parameters/nested")" || return
      printf '%s nested: %s\n' "$module" "$nested"
    fi
  done
  systemctl is-active docker || true
  sudo -n iptables -S FORWARD 2>&1 | sed -n '1,5p' || true
  command -v incus lxc lxd 2>/dev/null || true
  incus_builds
  stat -c '%a %U %n' "$HOME" || true
}

enable_kvm() {
  printf 'KERNEL=="kvm", GROUP="kvm", MODE="0666", OPTIONS+="static_node=kvm"\n' \
    | sudo -n tee /etc/udev/rules.d/99-subyard-ci-kvm.rules >/dev/null
  sudo -n udevadm control --reload-rules
  sudo -n udevadm trigger --name-match=kvm
  udevadm settle --timeout=30 || true
  [[ -r /dev/kvm && -w /dev/kvm ]]
  [ "$?" = 0 ] || return 1
  ls -l /dev/kvm
}

prepare_packages() {
  local script_dir
  script_dir="$(dirname "${BASH_SOURCE[0]}")" || return
  bash "$script_dir/apt-install.sh" -qq --no-install-recommends "${PACKAGES[@]}"
}

prepare_host() {
  prepare_packages
  # Hosted images grant runner access to future homes through a default ACL.
  # Disposable fixture homes must honor their own creation modes and umasks.
  sudo -n setfacl -k /home
  if sysctl -n kernel.apparmor_restrict_unprivileged_userns >/dev/null 2>&1; then
    sudo -n sysctl -w kernel.apparmor_restrict_unprivileged_userns=0
  fi
  # Unprivileged guests must traverse storage paths under this home.
  sudo -n chmod 0711 "$HOME"
  # The test-vms host check requires these nodes; nothing has loaded their modules yet.
  sudo -n modprobe vsock
  sudo -n modprobe vhost_vsock
  [[ -c /dev/vsock && -c /dev/vhost-vsock ]]
  [ "$?" = 0 ] || return 1
  free_disk
}

# Hosted runners come with either 82 or 13 GB free, and building a base reserves three VM disks.
# None of these preinstalled tools is used here; Go stays because setup-go installed it there.
free_disk() {
  df -h /
  sudo -n find /opt/hostedtoolcache -mindepth 1 -maxdepth 1 ! -name go -exec rm -rf {} +
  sudo -n rm -rf /usr/local/lib/android /usr/share/dotnet /usr/local/.ghcup /usr/share/swift \
    /usr/lib/jvm /usr/lib/google-cloud-sdk /usr/local/share/powershell /usr/local/share/chromium \
    /usr/local/lib/node_modules /opt/microsoft /opt/google /opt/az /usr/share/miniconda \
    /usr/local/julia* /usr/local/share/vcpkg /usr/share/kotlinc /usr/local/aws-cli \
    /usr/local/aws-sam-cli /usr/share/gradle* /usr/share/apache-maven* /usr/share/sbt /opt/pipx \
    /usr/lib/firefox /usr/share/az_* /usr/share/rust "$HOME/.rustup" "$HOME/.cargo" \
    /usr/local/share/boost /opt/mssql-tools /usr/lib/mono /usr/lib/llvm-16 /usr/lib/llvm-17 \
    /usr/lib/llvm-18 /etc/skel/.rustup /etc/skel/.cargo /home/packer
  df -h /
  # What is left, for the next trim. du fails when a file goes away during its walk.
  { sudo -n du -xh -d 3 / 2>/dev/null || true; } | sort -h | tail -n 30
}

drop_docker() {
  sudo -n systemctl stop docker.socket docker.service containerd.service
  sudo -n systemctl disable docker.socket docker.service containerd.service
  sudo -n rm -rf /var/lib/docker /var/lib/containerd
  sudo -n ip link delete docker0 2>/dev/null || true
  sudo -n iptables -P FORWARD ACCEPT
  sudo -n iptables -F DOCKER-USER 2>/dev/null || true
  sudo -n iptables -S FORWARD | sed -n '1,5p'
}

install_candidate() {
  local bundle="$1" owner group
  owner="$(id -un)" || return
  group="$(id -gn)" || return
  sudo -n install -d -o "$owner" -g "$group" -m 0755 /srv/workspaces /srv/workspaces/Subyard "$WORKSPACE"
  tar -xzf "$bundle" -C "$WORKSPACE"
  [ -f "$WORKSPACE/.subyard-acceptance/candidate.json" ]
  jq -er .version "$WORKSPACE/.subyard-acceptance/candidate.json"
}

# Install the candidate through its public installer before creating the test-vms pool.
install_runtime() {
  local release="$WORKSPACE/.subyard-acceptance/release" version
  version="$(jq -er .version "$WORKSPACE/.subyard-acceptance/candidate.json")"
  env YARD_RELEASE_BASE_URL="file://$release" bash "$release/subyard-install.sh" --version "$version" --yes
  "$HOME/.local/bin/yard" version
}

# One slot per job. The reserve leaves a 9 GiB pair admissible on a 16 GiB runner.
# The documented path for a host without Incus: init installs it, then the service is registered.
# This process predates the incus-admin group that init creates.
install_pool() {
  local cpu="$1" free_gib
  install -d -m 0700 "$HOME/.config/subyard"
  cat >> "$HOME/.config/subyard/config.env" <<'CONFIG'
CODING_TOOL_INTEGRATIONS=''
E2E_VM_SLOT_COUNT=1
E2E_MEMORY_RESERVE=2GiB
E2E_DISK_RESERVE=2GiB
CONFIG
  if [ -n "$cpu" ]; then
    printf 'E2E_VM_CPU=%s\n' "$cpu" >> "$HOME/.config/subyard/config.env"
  fi
  # The default 20 GiB disk needs 62 GiB to build a base; the small runner disk has less.
  free_gib="$(df --output=avail -BG "$HOME" | tail -n 1 | tr -dc 0-9)"
  if [ "$free_gib" -lt 65 ]; then
    printf 'E2E_VM_DISK=12GiB\n' >> "$HOME/.config/subyard/config.env"
    printf 'only %s GiB free: using 12 GiB VM disks\n' "$free_gib"
  fi
  "$HOME/.local/bin/yard" -Y test-yard init --profile test-vms --yes </dev/null
  incus_root --version
  sg incus-admin -c '"$HOME/.local/bin/yard" service register test-vms --yard test-yard --yes </dev/null'
  sg incus-admin -c '"$HOME/.local/bin/yard" test-vms status </dev/null'
  incus_builds | tee "$LOGS/incus-builds.log"
}

prepare_runner_host() {
  # Match the disposable broker guest's operator and dependency-only Incus installation.
  # No password, but not locked: sshd without PAM refuses even key logins to a `!` account,
  # and fixtures start loopback sshd daemons for this operator as on the broker guest.
  sudo -n useradd --create-home --shell /bin/bash --password '*' dev
  sudo -n chmod 0711 /home/dev
  printf '%s\n' 'dev ALL=(ALL) NOPASSWD:ALL' | sudo -n tee /etc/sudoers.d/90-subyard-e2e-dev >/dev/null
  sudo -n chmod 0440 /etc/sudoers.d/90-subyard-e2e-dev
  sudo -n visudo -cf /etc/sudoers.d/90-subyard-e2e-dev
  sudo -n bash -euc '. "$1/scripts/e2e-lab/base.sh"; base_install_incus "$1"; base_prepare_platform' bash "$WORKSPACE"
  sudo -n usermod -aG incus-admin,kvm dev
  bash "$WORKSPACE/dev/ci/runner-lease.sh" prepare
}

controller_env() {
  local candidate_sha
  candidate_sha="$(sha256sum "$BUNDLE" | awk '{print $1}')" || return
  env SUBYARD_E2E_ROUTE_REGISTRY="$HOME/.subyard/e2e/routes" \
    SUBYARD_E2E_CANDIDATE_BUNDLE="$BUNDLE" \
    SUBYARD_E2E_CANDIDATE_SHA256="$candidate_sha" \
    SUBYARD_E2E_CONTROLLER_WORKSPACE="$WORKSPACE" \
    SUBYARD_E2E_DOCKER_MIRROR="$DOCKER_MIRROR" SUBYARD_E2E_CPU_FACTS=1 \
    PYTHONDONTWRITEBYTECODE=1 "$@"
}

sample_runner_margin() {
  exec python3 -B -c '
from pathlib import Path
from select import select

proc = Path("/proc")
resources = ("cpu", "memory", "io")
events = ("oom_kill", "pswpout")
peak = {}
available = swap_used = start = None
finished = False

def rows(path):
    try:
        return [line.split() for line in (proc / path).read_text().splitlines()]
    except OSError:
        return []

while True:
    mem = {key: int(value) for key, value, *_ in rows("meminfo")}
    if "MemAvailable:" in mem:
        current = mem["MemAvailable:"]
        available = current if available is None else min(available, current)
    if "SwapTotal:" in mem and "SwapFree:" in mem:
        current = mem["SwapTotal:"] - mem["SwapFree:"]
        swap_used = current if swap_used is None else max(swap_used, current)
    totals = {}
    for resource in resources:
        for kind, *fields in rows(f"pressure/{resource}"):
            key = (resource, kind)
            values = dict(field.split("=") for field in fields)
            # The rolling avg10 can include activity before the check.
            peak[key] = max(peak.get(key, 0), float(values["avg10"]))
            totals[key] = int(values["total"])
    totals.update((key, int(value)) for key, value in rows("vmstat") if key in events)
    if start is None:
        start = totals
        print(flush=True)
    if finished:
        break
    # The writer closing the pipe wakes us for a final sample.
    finished = bool(select([0], [], [], 2)[0])

def delta(key):
    return totals[key] - start[key] if key in start and key in totals else "n/a"

summary = "Runner resource margin mem_total_kib={} min_mem_available_kib={} max_swap_used_kib={}".format(
    mem.get("MemTotal:", "n/a"), available if available is not None else "n/a",
    swap_used if swap_used is not None else "n/a")
for resource in resources:
    for kind in ("some", "full"):
        key = (resource, kind)
        value = peak.get(key)
        pct = "n/a" if value is None else f"{value:.2f}"
        summary += f" max_psi_{resource}_{kind}_avg10_pct={pct}"
        summary += f" psi_{resource}_{kind}_total_us_delta={delta(key)}"
summary += " oom_kill_delta={} pswpout_pages_delta={}".format(*(delta(event) for event in events))
print(f"{summary}\n::notice::{summary}")
'
}

run_check() {
  local status=0 sampler_fd sampler_pid sampler_output
  cd "$WORKSPACE"
  coproc { sample_runner_margin; }
  sampler_pid=$! sampler_fd=${COPROC[1]:-}
  if [ -n "$sampler_fd" ] && exec {sampler_output}<&"${COPROC[0]:-}"; then
    # Start the check only after the sampler has read its baseline counters.
    read -r -u "$sampler_output" _ || true
  else
    exec {sampler_fd}>/dev/null {sampler_output}</dev/null
  fi
  # Close the sampler pipes for the check and all of its descendants.
  (
    if [ "${1:-}" = run_collector_selection ]; then
      SUBYARD_E2E_ROUTE_REGISTRY="$HOME/.subyard/e2e/routes" "$@" </dev/null
    else
      controller_env "$@" </dev/null 2>&1 | tee "$CHECK_LOG"
    fi
  ) {sampler_fd}>&- {sampler_output}<&- || status=$?
  exec {sampler_fd}>&-
  cat <&"$sampler_output" || true
  exec {sampler_output}<&-
  wait "$sampler_pid" || true
  # The runner is gone afterwards, and only these events hold a refusal's or quarantine's reason.
  # Checks lease through either the service route or the yard route, with separate histories.
  if [ "$status" != 0 ]; then
    if [ "$EVENT_MARK" = unscoped ]; then
      printf '%s\n' "$UNSCOPED_EVENTS"
    else
      lease_events 50 | jq -c '.[]' || lease_events 50 --yard test-yard | jq -c '.[]' || true
    fi
    keep_diagnostics || true
    print_incidents || true
  fi
  return "$status"
}

UNSCOPED_EVENTS='Lease events omitted: the broker sequence before this check could not be read'

# This controller's lease events from one route as the client prints them; after a positive
# EVENT_MARK, only the events after that broker sequence.
lease_events() {
  local count="$1" events
  shift
  [ "$EVENT_MARK" != unscoped ] || { printf '%s\n' "$UNSCOPED_EVENTS" >&2; return 1; }
  events="$(timeout -k 5s "$READ_SECONDS" env SUBYARD_E2E_ROUTE_REGISTRY="$HOME/.subyard/e2e/routes" \
    dev/agent-e2e.sh "$@" --logs --slot 1 -n "$count" --json </dev/null)" || return
  if [ "$EVENT_MARK" -gt 0 ]; then
    jq -ce --argjson mark "$EVENT_MARK" 'map(select(.sequence > $mark))' <<<"$events"
  else
    printf '%s\n' "$events"
  fi
}

# The highest broker event sequence one route has shown this controller: 0 without any history,
# and a failure when the read fails for any other reason.
route_mark() {
  local events
  if events="$(EVENT_MARK=-1 lease_events 200 "$@" 2>&1)"; then
    jq -er '[.[].sequence] | max // 0 | select(type == "number" and . >= 0 and floor == .)' <<<"$events"
  else
    grep -q 'no controller lease history' <<<"$events" && printf '0\n'
  fi
}

# The highest sequence over both routes; it fails rather than mistake an unread route for none.
event_mark() {
  local service yard
  service="$(route_mark)" && yard="$(route_mark --yard test-yard)" || return
  printf '%s\n' "$((service > yard ? service : yard))"
}

# Uploaded by the workflow after a failure: lease events of both routes after EVENT_MARK, including a
# failed stop's console and Incus log tails. Never sweep private evidence trees or assets.
keep_diagnostics() {
  local output="$LOGS/$DIAGNOSTICS_PREFIX" readers=()
  install -d -m 0700 "$LOGS" || return
  # Broker sequence 0 selects the controller's whole history: a lone check, or no earlier events.
  if [ "$EVENT_MARK" = unscoped ]; then
    printf '%s\n' "$UNSCOPED_EVENTS" > "${output}events-scope.txt"
  else
    printf 'Lease events after broker sequence %s\n' "$EVENT_MARK" > "${output}events-scope.txt"
    lease_events 200 > "${output}service-events.json" 2>&1 &
    readers+=("$!")
    lease_events 200 --yard test-yard > "${output}yard-events.json" 2>&1 &
    readers+=("$!")
  fi
  # Lease events can lack a quarantine's cause; the broker's own state and journals keep it.
  # This snapshot covers the whole pool at the time of the failure.
  timeout -k 5s "$BROKER_STATE_SECONDS" \
    sudo -n /usr/bin/incus exec yard-test-yard --project subyard-test-yard -- bash -s \
    < "$(dirname "${BASH_SOURCE[0]}")/broker-state.sh" > "${output}broker-state.log" 2>&1 &
  readers+=("$!")
  # The one-minute host sink empties the broker spool, often before this snapshot.
  timeout -k 5s "$BROKER_STATE_SECONDS" bash "$(dirname "${BASH_SOURCE[0]}")/broker-state.sh" \
    --drained "${SUBYARD_HOME:-$HOME/.subyard}/logs/test-vms-broker-incidents" \
    > "${output}drained-incidents.log" 2>&1 &
  readers+=("$!")
  wait "${readers[@]}" || true
}

# The uploaded broker state expires; the job log keeps the incidents of this check's own lease
# events: readiness, QMP and console evidence of a VM that stopped, already redacted by the broker.
print_incidents() {
  local output="$LOGS/$DIAGNOSTICS_PREFIX" id route incident
  # A route without this controller's history leaves an error text instead of events.
  for id in $(for route in service yard; do
    jq -r '.[].incident_id? // empty | select(test("^[a-z0-9-]+$"))' "${output}${route}-events.json" 2>/dev/null || true
  done | sort -u | tail -n 2); do
    incident="$(print_incident "$id")"
    printf '%s\n' "$incident"
    # The evidence of a base builder VM is a separate incident that the slot's incident names.
    id="$(sed -n '/^incident: builder_incident:$/{n;s/^incident: //p}' <<<"$incident")"
    [ -z "$id" ] || print_incident "$id"
  done
}

print_incident() {
  local output="$LOGS/$DIAGNOSTICS_PREFIX"
  awk -v id="$1" '
    /^-- [a-z0-9-]+\.json$/ || /^== Incus and broker journal$/ { if (shown) exit; shown = ($2 == id ".json"); if (!shown) next }
    shown && (size += length($0) + 1) > 49152 { print "[incident cut at 48 KiB]"; exit }
    shown { print "incident: " substr($0, 1, 512) }
  ' "${output}broker-state.log" "${output}drained-incidents.log"
}

run_collector_selection() {
  local output="$1" check_id="$2" native_status=0 required_checks required excluded=()
  local catalog="$WORKSPACE/dev/e2e/release-vm-checks.json"
  # A selection also runs the catalog checks it requires, such as vm:p0-full its split checks.
  # Those have their own hosted jobs, and this job certifies exactly one selected check.
  if [ -f "$catalog" ]; then
    required_checks="$(jq -r --arg check "$check_id" '
      if .schema_version == 3 then .checks[] | select(.id == $check and .release) | .requires[]?
      else .checks[] | select("vm:" + .id == $check) | .requires[]? | "vm:" + . end' "$catalog")" || return
    while IFS= read -r required; do
      [ -z "$required" ] || excluded+=(--exclude "$required")
    done <<< "$required_checks"
  fi
  # Hosted jobs have their own time limits; keep the capacity bound well inside them.
  # Release acceptance on hosted runners shares their Docker Hub egress, like Periodic lanes.
  SUBYARD_E2E_CAPACITY_WAIT="${SUBYARD_E2E_CAPACITY_WAIT:-30m}" SUBYARD_E2E_DOCKER_MIRROR="$DOCKER_MIRROR" SUBYARD_E2E_CPU_FACTS=1 \
    python3 -B "$WORKSPACE/dev/release-acceptance.py" run --output "$output" --only "$check_id" --slots slot-1 \
    "${excluded[@]}" || native_status=$?
  printf 'Native collector aggregate exit: %s\n' "$native_status"
  # Full receipt remains incomplete; only one requested terminal selection defines this job.
  jq -es --arg check "$check_id" 'length == 1 and .[0].state == "finished"
    and .[0].capture_status == "recorded" and .[0].selected == [$check]
    and .[0].selected_status == "passed"' "$output"/runs/*.json >/dev/null
}

# Both fail when any of their probes failed; a skipped probe follows a failed one.
host_probes() {
  local status=0
  : > "$RESULTS" || status=1
  probe facts facts; [ "$?" = 0 ] || status=1
  probe kvm-udev enable_kvm; [ "$?" = 0 ] || status=1
  probe prepare-host prepare_host; [ "$?" = 0 ] || status=1
  probe docker-removed drop_docker; [ "$?" = 0 ] || status=1
  probe_after prepare-host candidate install_candidate "$BUNDLE"; [ "$?" = 0 ] || status=1
  return "$status"
}

pool_probes() {
  local status=0
  probe_after candidate candidate-runtime install_runtime; [ "$?" = 0 ] || status=1
  probe_after candidate-runtime test-vms-service install_pool "$1"; [ "$?" = 0 ] || status=1
  return "$status"
}

check_probes() {
  local id="$1"
  BUNDLE="$2"
  shift 2
  local cpu="${SUBYARD_E2E_POOL_CPU:-}" status=0
  local -a expected=(facts kvm-udev prepare-host docker-removed candidate)
  [[ -z "$cpu" || "$cpu" =~ ^[1-9][0-9]*$ ]] || die 'pool CPU must be a positive integer'
  host_probes; [ "$?" = 0 ] || status=1
  if [ "${SUBYARD_E2E_TIER:-vm}" = runner ]; then
    expected+=(runner-host)
    probe_after candidate runner-host prepare_runner_host; [ "$?" = 0 ] || status=1
    probe_after runner-host "check:$id" run_check "$@"; [ "$?" = 0 ] || status=1
  else
    expected+=(candidate-runtime test-vms-service)
    pool_probes "$cpu"; [ "$?" = 0 ] || status=1
    probe_after test-vms-service "check:$id" run_check "$@"; [ "$?" = 0 ] || status=1
  fi
  probe facts-after facts; [ "$?" = 0 ] || status=1
  write_summary "${expected[@]}" "check:$id" facts-after || status=1
  return "$status"
}

# The next check can lease slot 1 when the broker reports it available and its project is empty.
# An empty project alone can belong to a quarantined slot.
slot_ready() {
  timeout -k 5s "$READ_SECONDS" env SUBYARD_E2E_ROUTE_REGISTRY="$HOME/.subyard/e2e/routes" \
    dev/agent-e2e.sh --status --json </dev/null \
    | jq -e 'any(.pool.slots[]; .slot_id == "slot-001" and .state == "available")' >/dev/null \
    && timeout -k 5s "$READ_SECONDS" sudo -n /usr/bin/incus exec yard-test-yard --project subyard-test-yard -- \
      incus list --project subyard-e2e-vms-slot-1 --format json </dev/null | jq -e 'length == 0' >/dev/null
}

# A check killed before its release leaves a lease that expires twenty minutes after its last
# renewal, and a quarantined slot may recover; the wait ends by the batch deadline.
slot_clean() {
  local deadline=$((SECONDS + SLOT_WAIT_SECONDS)) ready
  [ "$deadline" -le "$BATCH_SECONDS" ] || deadline="$BATCH_SECONDS"
  while :; do
    ready=0
    slot_ready || ready=$?
    # A poll that ended after the deadline does not count, even when it saw a clean slot.
    [ "$SECONDS" -le "$deadline" ] || { printf 'slot 1 is not available with an empty project\n' >&2; return 1; }
    [ "$ready" != 0 ] || return 0
    sleep "$((deadline - SECONDS < SLOT_POLL_SECONDS ? deadline - SECONDS : SLOT_POLL_SECONDS))"
  done
}

# Each check leases its own fresh container from the one pool and must leave the slot empty. A
# failed check does not stop the next one; a slot that stays occupied skips the rest.
# The verdict is kept here, never read back from the files: the batch passes only when every check
# returned success and had its row recorded, and every marker write and slot wait succeeded.
batch_probes() {
  local name="$1" checks="$3" count index id seconds needed=test-vms-service ready=1 passes=0 reason member
  local -a command failed=()
  BUNDLE="$2"
  host_probes; [ "$?" = 0 ] || failed+=("runner setup failed")
  # Batch members declare no pool CPU, so the pool keeps its default.
  pool_probes ""; [ "$?" = 0 ] || failed+=("pool setup failed")
  # A wrong read of this gate can only skip checks, which fails the batch.
  passed test-vms-service || ready=0
  CHECK_LOG=/dev/null
  # Lease reads and the slot check use the managed workspace's controller attribution.
  if [ -d "$WORKSPACE" ] && ! cd "$WORKSPACE"; then
    failed+=("could not enter managed workspace")
    ready=0 needed=managed-workspace
  fi
  count="$(jq length <<<"$checks")" || { failed+=("could not count batch checks"); count=0; }
  for ((index = 0; index < count; index++)); do
    if ! member="$(jq -r --argjson index "$index" '.[$index] | .id, .timeout_seconds, .command[]' <<<"$checks")"; then
      failed+=("check $((index + 1)) could not be read")
      continue
    fi
    mapfile -t command <<<"$member"
    id="${command[0]}" seconds="${command[1]}" command=("${command[@]:2}")
    DIAGNOSTICS_PREFIX="${id//[^a-zA-Z0-9_-]/-}-"
    if [ $((SECONDS + seconds + KILL_GRACE_SECONDS + DIAGNOSTICS_SECONDS + SLOT_WAIT_SECONDS)) -gt "$BATCH_SECONDS" ]; then
      printf '%s\tfail(not run: batch time)\t0\n' "check:$id" >> "$RESULTS"
      printf '::error title=check:%s::not run: the batch has no time left for its %s-second bound\n' "$id" "$seconds"
      failed+=("$id: not run, no batch time left")
      continue
    fi
    if [ "$ready" = 0 ]; then
      printf '%s\tskip (needs %s)\t0\n' "check:$id" "$needed" "clean:$id" "$needed" >> "$RESULTS"
      failed+=("$id: skipped, needs $needed")
      continue
    fi
    EVENT_MARK="$(event_mark)" || EVENT_MARK=unscoped
    # An interrupted job has no row for its running check; the export keeps its log by this one.
    printf '%s\trunning\t0\n' "check:$id" > "$RUNNING" || failed+=("$id: running marker not written")
    SUBYARD_E2E_LEASE_IMAGE="${command[1]}" probe "check:$id" run_check "${command[@]:2}"
    if [ "$?" = 0 ]; then
      passes=$((passes + 1))
    else
      failed+=("$id: failed, or its result row was not written")
    fi
    : > "$RUNNING" || failed+=("$id: running marker not cleared")
    probe "clean:$id" slot_clean; [ "$?" = 0 ] || { ready=0; failed+=("$id: slot 1 not clean afterwards"); }
    needed="clean:$id"
  done
  probe facts-after facts; [ "$?" = 0 ] || failed+=("facts-after failed")
  write_summary || true
  if [ "$passes" = "$count" ] && [ "${#failed[@]}" = 0 ]; then
    printf 'Batch verdict: pass, %s of %s checks\n' "$passes" "$count"
    return 0
  fi
  printf 'Batch verdict: fail, %s of %s checks passed\n' "$passes" "$count"
  for reason in "${failed[@]}"; do printf '::error title=%s::%s\n' "$name" "$reason"; done
  return 1
}

# Allow host-free tests to invoke individual runner operations with command fakes.
[[ ${BASH_SOURCE[0]:-$0} == "$0" ]] || return 0
require_runner
install -d -m 0700 "$LOGS" || exit $?
case "${1:-}" in
  diagnostics)
    # A separate always() step also runs after interruption; the original shell's
    # failure handler need not have completed. Read broker events only, no lease.
    [ -d "$WORKSPACE" ] && [ -f "$WORKSPACE/dev/agent-e2e.sh" ] || exit 0
    cd "$WORKSPACE" || exit $?
    BUNDLE=''
    keep_diagnostics
    ;;
  check)
    [ "$#" -ge 6 ] && [ "$4" = --image ] && [ -n "$5" ] \
      || die 'usage: periodic-e2e.sh check ID BUNDLE --image IMAGE COMMAND...'
    shift
    SUBYARD_E2E_LEASE_IMAGE="$4" check_probes "$1" "$2" "${@:5}"
    ;;
  batch)
    # Each command is --image IMAGE EXECUTABLE [ARGUMENTS...], one line per element.
    [ "$#" = 4 ] && jq -e 'def line: type == "string" and length > 0 and (test("\n") | not);
        type == "array" and length > 1 and all(.[]; (.id | line)
        and (.timeout_seconds | type == "number" and . > 0 and . == floor)
        and (.command | type == "array" and length > 2 and .[0] == "--image" and all(.[]; line)))' \
        <<<"$4" >/dev/null \
      || die 'usage: periodic-e2e.sh batch NAME BUNDLE CHECKS_JSON'
    batch_probes "$2" "$3" "$4"
    ;;
  acceptance)
    [ "$#" = 5 ] || die 'usage: periodic-e2e.sh acceptance ID PREPARED OUTPUT VERSION'
    check_id="$2" prepared="$3" output="$4" version="$5"
    collector="$PWD/dev/release-acceptance.py"
    # Source verification and profile inventory need tools before any VM setup.
    prepare_packages || exit $?
    python3 -B "$collector" prepare --prepared "$prepared" --output "$output" --version "$version" || exit $?
    placement="$(python3 -B "$collector" hosted-tier "$check_id" --with-cpu)" || exit $?
    read -r tier SUBYARD_E2E_POOL_CPU <<< "$placement"
    [ "$tier" != runner ] || export SUBYARD_E2E_TIER=runner
    # The collector is executed from the managed workspace so its lease attribution is ordinary.
    # Its aggregate exit remains incomplete while other checks are unrequested.
    check_probes "$check_id" "$output/candidate-bundle.tar.gz" \
      run_collector_selection "$output" "$check_id"
    ;;
  *) die 'usage: periodic-e2e.sh {check ID BUNDLE --image IMAGE COMMAND...|batch NAME BUNDLE CHECKS_JSON|acceptance ID PREPARED OUTPUT VERSION}' ;;
esac
