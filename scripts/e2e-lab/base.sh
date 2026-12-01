#!/usr/bin/env bash
# Trusted image builder recipe. No checkout, operator settings or lease keys.
set -euo pipefail

base_configure_apt() {
  # Like the yard, the builder's bridge has no IPv6 route. Apt does not retry an unreachable
  # IPv6 address, which also leaves a retryable IPv4 failure unretried, so steer apt to IPv4.
  printf '%s\n' 'Acquire::ForceIPv4 "true";' \
    | install -m 0644 /dev/stdin /etc/apt/apt.conf.d/99force-ipv4
  # Persist retries for upgrade, Incus installation and later guest package reads too.
  printf '%s\n' 'Acquire::Retries "5";' \
    | install -m 0644 /dev/stdin /etc/apt/apt.conf.d/99subyard-retries
}

base_fetch_apt() {
  local operation="$1"
  local -a fetch_options=(-o Acquire::http::Timeout=30 -o Acquire::https::Timeout=30)
  if [ "$operation" = install ]; then
    # Watch only the fetch. Interrupting dpkg could leave a partial install.
    fetch_options+=(--download-only)
  fi
  # Python is already present for cloud-init, before curl gets installed.
  LC_ALL=C python3 - "${fetch_options[@]}" "$@" <<'PY' || return $?
import http.client
import signal
import socket
import subprocess
import sys
import threading
import time
from pathlib import Path
from urllib.parse import urljoin, urlsplit


getaddrinfo = socket.getaddrinfo
resolved = []


def ipv4(host, port, _family=0, socktype=0, proto=0, flags=0):
    # Keep the system resolver in a killable process so DNS shares the probe budget.
    result = subprocess.run(["getent", "ahostsv4", "--", host], stdout=subprocess.PIPE,
                            text=True, timeout=2, check=False)
    if result.returncode:
        raise socket.gaierror(socket.EAI_NONAME, "IPv4 resolution failed")
    addresses = dict.fromkeys(line.split()[0] for line in result.stdout.splitlines() if line)
    resolved.extend(addresses)
    return [entry for address in addresses for entry in
            getaddrinfo(address, port, socket.AF_INET, socktype, proto, flags | socket.AI_NUMERICHOST)]


def probe_timeout(_signum, _frame):
    raise TimeoutError


class FetchTerminated(Exception):
    pass


def fetch_terminated(_signum, _frame):
    raise FetchTerminated


def probe(scheme, host, port, path, lines):
    resolved.clear()
    connect = http.client.HTTPSConnection if scheme == "https" else http.client.HTTPConnection
    peer = connect(host, port, timeout=3)
    try:
        peer.request("HEAD", path)
        reply = peer.getresponse()
        status = reply.status
        # A missing InRelease or unsupported HEAD still proves connectivity.
        response = f"HTTP {status}"
        location = reply.getheader("Location") if 300 <= status < 400 else None
        return status < 500 and status != 429, location
    except (OSError, ValueError, http.client.HTTPException, subprocess.TimeoutExpired) as error:
        response = type(error).__name__
        if isinstance(error, OSError) and error.errno is not None:
            response += f" errno={error.errno}"
        return False, None
    finally:
        peer.close()
        address = ", ".join(resolved[:4]) or "unresolved"
        lines.append(f"{scheme}://{host}:{port} {response} (IPv4 {address})")


def mirror_status(mirrors, budget=8):
    # Bound DNS, connect and HTTP together, even if a resolver or peer stalls.
    deadline = time.monotonic() + budget
    reachable, lines = True, []
    for (scheme, host, port), path in mirrors.items():
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            lines.append("probe budget exhausted")
            break
        signal.setitimer(signal.ITIMER_REAL, min(3, remaining))
        try:
            available, location = probe(scheme, host, port, path, lines)
            if location:
                target = urlsplit(urljoin(f"{scheme}://{host}:{port}{path}", location))
                if target.scheme not in ("http", "https") or not target.hostname:
                    lines.append("unsupported mirror redirect")
                    available = False
                else:
                    target_port = target.port or (443 if target.scheme == "https" else 80)
                    target_path = target.path or "/"
                    if target.query:
                        target_path += "?" + target.query
                    available, _ = probe(target.scheme, target.hostname, target_port, target_path, lines)
            reachable &= available
        except (TimeoutError, ValueError) as error:
            lines.append(f"mirror probe: {type(error).__name__}")
            reachable = False
        finally:
            signal.setitimer(signal.ITIMER_REAL, 0)
    return reachable, "\n".join(lines)


def diagnostics(mirrors, report="", budget=8):
    print("[apt fetch diagnostics]\nIPv4 routes:", flush=True)
    try:
        routes = subprocess.run(["ip", "-4", "route"], stdout=subprocess.PIPE,
                                stderr=subprocess.STDOUT, timeout=2, check=False)
        print(routes.stdout[:768].decode(errors="replace").rstrip())
    except (OSError, subprocess.TimeoutExpired) as error:
        print(type(error).__name__)
    print("DNS resolver (/etc/resolv.conf):")
    try:
        with open("/etc/resolv.conf", "rb") as resolver:
            for line in resolver.read(768).decode(errors="replace").splitlines():
                if line.startswith("nameserver "):
                    print(line)
    except OSError as error:
        print(type(error).__name__)
    print("Configured apt mirrors (IPv4 HTTP HEAD):")
    print((report or mirror_status(mirrors, budget)[1] or "no HTTP(S) fetch URIs")[:1536])
    print("[end apt fetch diagnostics]", flush=True)


def progress():
    files = {}
    for directory in ("/var/lib/apt/lists/partial", "/var/cache/apt/archives/partial"):
        for path in Path(directory).glob("*"):
            try:
                files[path] = path.stat().st_size
            except FileNotFoundError:
                continue  # APT moved the completed download.
    return files


def forward_fetch(output, failed):
    for line in output:
        if line.startswith(("Err:", "W: Failed to fetch ", "E: Failed to fetch ")):
            failed.set()
        print(line, end="", flush=True)


def stop_apt(apt):
    apt.terminate()
    try:
        apt.wait(timeout=2)
    except subprocess.TimeoutExpired:
        apt.kill()
        apt.wait()


def fetch(command):
    # Let APT resolve enabled .list/.sources entries, architecture and package
    # candidates. Keep one actual fetch path per HTTP(S) origin.
    # Quiet update suppresses the printed URIs on some APT versions.
    plan_command = [arg for arg in command if arg != "-qq"] + ["--print-uris"]
    plan = subprocess.run(plan_command, stdout=subprocess.PIPE, text=True, check=False)
    mirrors = {}
    for line in plan.stdout.splitlines():
        if line.startswith("'"):
            uri = urlsplit(line.split("'", 2)[1])
            if uri.scheme in ("http", "https") and uri.hostname:
                port = uri.port or (443 if uri.scheme == "https" else 80)
                mirrors.setdefault((uri.scheme, uri.hostname, port), uri.path or "/")
    if plan.returncode:
        diagnostics(mirrors)
        return plan.returncode

    previous, dead = progress(), False
    with subprocess.Popen(command, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                          text=True, errors="replace") as apt:
        failed = threading.Event()
        reader = threading.Thread(target=forward_fetch, args=(apt.stdout, failed), daemon=True)
        try:
            reader.start()
            while True:
                try:
                    status = apt.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    current = progress()
                    if current != previous or not mirrors:
                        previous, dead = current, False
                        continue
                    reachable, report = mirror_status(mirrors)
                    current = progress()
                    # Check again after probing in case the fetch made progress.
                    if dead and not reachable and current == previous and apt.poll() is None:
                        stop_apt(apt)
                        reader.join(timeout=1)
                        print("apt fetch stopped after stalled downloads and failed mirror probes")
                        diagnostics(mirrors, report)
                        return 100
                    dead, previous = not reachable and current == previous, current
                    continue
                reader.join()
                if failed.is_set() or status:
                    diagnostics(mirrors)
                return status
        except FetchTerminated:
            # GNU timeout gives the process group ten seconds before KILL.
            diagnostics(mirrors, budget=4)
            stop_apt(apt)
            return 143


if __name__ == "__main__":
    socket.getaddrinfo = ipv4
    signal.signal(signal.SIGALRM, probe_timeout)
    signal.signal(signal.SIGTERM, fetch_terminated)
    sys.exit(fetch(["apt-get", *sys.argv[1:]]))
PY
  if [ "$operation" = install ]; then
    apt-get --no-download "$@"
  fi
}

base_update_distro() {
  # A refreshed immutable image must contain current distro/security updates,
  # including packages already present in an unchanged upstream fingerprint.
  export DEBIAN_FRONTEND=noninteractive
  base_configure_apt
  apt-get -o Acquire::http::Timeout=30 -o Acquire::https::Timeout=30 update -qq
  apt-get -o Dpkg::Options::=--force-confold -y -qq upgrade
}

base_prepare_platform() {
  install -d -o dev -g dev /home/dev/.cache /home/dev/.cache/subyard-e2e-platform
  printf '%s\n' subyard-e2e-platform-v1 > /home/dev/.cache/subyard-e2e-platform/.subyard-e2e-platform-marker
  chown dev:dev /home/dev/.cache/subyard-e2e-platform/.subyard-e2e-platform-marker
}

base_finalize_image() {
  # The runtime validates a new boot, then scrubs regenerated daemon state before publish.
  getent group kvm >/dev/null || groupadd --system kvm
  usermod -aG kvm dev
  base_prepare_platform
  # Leased guests must not update themselves: a timer-started unattended upgrade changes the
  # system under test and holds guest shutdown past the broker's release stop. A mask also
  # survives the preset pass of a published image's first boot.
  systemctl disable --now apt-daily.timer apt-daily-upgrade.timer
  systemctl mask apt-daily.timer apt-daily-upgrade.timer
  install -d -m 0755 /var/lib/subyard
  {
    printf 'environment=%s\n' "$SUBYARD_BASE_ENVIRONMENT"
    sha256sum "$recipe_root/manifest.sha256"
    dpkg-query -W -f='${Package}=${Version}\n' | LC_ALL=C sort
  } > /var/lib/subyard/base-manifest.txt
  sha256sum /var/lib/subyard/base-manifest.txt | cut -d ' ' -f1 > /var/lib/subyard/base-manifest.sha256
  apt-get clean
}

base_prepare_nested_host() {
  # The host installer grants its operator access using these tools on first boot.
  DEBIAN_FRONTEND=noninteractive apt-get -y -qq install --no-install-recommends acl
  install -d -m 0755 /etc/systemd/system/incus.service.d /var/lib/subyard/product-image
  printf '%s\n' '[Service]' 'Environment=INCUS_SECURITY_APPARMOR=false' > /etc/systemd/system/incus.service.d/nested-host.conf
  systemctl daemon-reload
  # Retain only the public image bytes. Each new Incus daemon owns its database and keys.
  local variant source fingerprint
  # The builder removes this recipe tree before publishing the base.
  local INCUS_CONF="$recipe_root/image-client"
  export INCUS_CONF
  for variant in minimal cloud; do
    source=debian/13
    [ "$variant" != cloud ] || source=debian/13/cloud
    install -d -m 0755 "/var/lib/subyard/product-image/$variant"
    (cd "/var/lib/subyard/product-image/$variant"
     fingerprint="$(incus image list images: "$source" type=container --format json | jq -er --arg arch "$(uname -m)" --arg alias "$source" '
       [.[] | select(.architecture == $arch and any(.aliases[]; .name == $alias)) | .fingerprint] | unique | select(length == 1) | .[0] | select(test("^[a-f0-9]{64}$"))')"
     incus image export "images:$fingerprint" yard
     set -- yard*
     [ "$(cat "$@" | sha256sum | cut -d" " -f1)" = "$fingerprint" ]
     printf '%s\n' "$fingerprint" > fingerprint)
  done
  (cd /var/lib/subyard/product-image && sha256sum ./*/yard* ./*/fingerprint > SHA256SUMS)
}

base_install_incus() (
  local recipe_root="$1"
  export SUBYARD_ENGINE_CONTEXT=1 SUBYARD_ENGINE_CONTEXT_SCHEMA=1 ASSUME_YES=1
  export SUBYARD_USER=dev SUBYARD_OPERATOR_HOME=/home/dev
  export SUBYARD_CONFIG_DIR=/etc/subyard SUBYARD_CONFIG_HOME=/etc/subyard
  export SUBYARD_HOME=/home/dev/.local/share/subyard STORAGE_PATH=/var/lib/incus/storage-pools/default
  export HOST_BASE=/srv/subyard RESTRICTED_DISK_PATHS='' ACCESS_KIND=local YARD_KIND=container
  export YARD_INSTANCE_NAME=base INCUS_PROJECT=default INCUS_BRIDGE=incusbr0 SSH_HOST=''
  export DEV_USER=dev DEV_UID=1000 DEV_SUDO=yes FORWARD_SSH_AGENT=0 NESTED_E2E_VMS=0
  SUBYARD_DISPATCHER_PATH="$recipe_root/bin/yard-engine" MIN_INCUS_VER=6.0.7 \
    bash "$recipe_root/scripts/01-install-incus.sh" --upgrade-only --yes --zabbly
  incus --version >/dev/null
)

base_main() {
  [ "$(id -u)" -eq 0 ] || { echo 'base recipe requires root' >&2; exit 1; }
  case "${SUBYARD_BASE_ENVIRONMENT:-}" in
    subyard-pair | android-test | system-container) ;;
    *) echo 'unknown base environment' >&2; exit 2 ;;
  esac
  base_update_distro
  recipe_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
  base_install_incus "$recipe_root"
  if [ "$SUBYARD_BASE_ENVIRONMENT" = system-container ]; then base_prepare_nested_host; fi
  base_finalize_image
}

# The runtime executes this file; host-free contracts source the same production main.
[ "${BASH_SOURCE[0]:-$0}" = "$0" ] || return 0
base_main "$@"
