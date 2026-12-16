# AmneziaVPN yard

The optional `amnezia` profile provides a dedicated named Incus VM for the stock AmneziaVPN app.
Subyard manages the VM, persistent storage, SSH administration route and VPN network boundary.
AmneziaVPN installs and manages the VPN server, containers, protocols and clients through SSH.
There is no browser administration panel or Subyard client registry.

## Quick start

From zero to a working XRay VPN on an owner with one public IPv4:

```sh
yard -Y vpn init --profile amnezia
yard -Y vpn start
yard -Y vpn vpn-admin up
yard -Y vpn xray up
yard -Y vpn status
```

`status` shows the administration hint `Manage in AmneziaVPN: amnezia@IPV4:2226` and the XRay
endpoint `IPV4:443/tcp`. Export the [administrator key](#install-and-manage-through-amneziavpn),
then in the stock AmneziaVPN app add a **Self-hosted VPN** server with that address, user and key,
choose **Manual**, **XRay**, port `443`, and **Install**. Set the
[XRay site](#xray-settings), share a client from **Share VPN Access**, and close administration
with `yard -Y vpn vpn-admin down`. Allow TCP 443 and, while administering, TCP 2226 in the
provider firewall.

AmneziaWG is the fallback where UDP passes: `yard -Y vpn awg up`, then in the app add
**AmneziaWG** to the same server with UDP port `51820`, and allow that UDP port.

## Create the environment

Use an amd64 owner with KVM, Incus meeting Subyard's general minimum, and QEMU exposing the
`virtio-balloon-pci` `free-page-reporting` property. Initialization verifies the fixed override and
the guest's negotiated reporting feature and setting. The preset uses Debian 13, with Ubuntu 24.04 as its image fallback, two virtual CPUs,
2 GiB RAM, host CPU weight 1000, a 10 GiB root disk and a separate 2 GiB state block volume. It requests Free Page
Reporting and a pinned private IPv4. Coding integrations, work projects, host mounts, shared
credentials, agent forwarding and nested VM access are excluded.

Budget CPU and RAM for the VPN and owner alongside busy coding yards. Use the shared
[yard resource limits](configuration.md#yard-resource-limits) to cap those yards, including
`default`; `yard init` reconciles nonempty limits on existing instances. Choose limits for the
owner's capacity and workload. The VPN preset's limits are ceilings rather than reserved capacity.
The CPU weight gives QEMU a larger relative share when it competes for host CPU; it does not
reserve physical cores or guarantee latency. Subyard applies it through a dedicated systemd scope,
since Incus 6.0.6's `limits.cpu.priority` applies only to containers. The owner must support cgroup v2
CPU control and have unrestricted ancestors between the Incus service and the root cgroup.
Initialization refuses to move QEMU if that would bypass an existing CPU, memory, task, I/O or
CPU-affinity limit. Ancestor limits that remain above the scope continue to apply.

```sh
yard -Y vpn init --profile amnezia
yard -Y vpn start
yard -Y vpn status
```

Initialization prepares Docker, containerd, persistent storage and a dedicated SSH administrator.
It does not install a VPN server. Repeat `init --profile amnezia` to reconcile or retry environment
preparation. Plain `init` reconciles the base yard without selecting another environment profile.
If initialization added you to `incus-admin`, open a new login session before subsequent commands
so they receive that group membership.

Four ports have separate purposes:

| Setting | Default | Purpose |
| --- | --- | --- |
| `SSH_PORT` | TCP 2225 | Subyard's normal loopback SSH transport |
| `RESOURCE_VPN_ADMIN_PORT` | TCP 2226 | Owner IPv4 to guest SSH port 22, for AmneziaVPN |
| `RESOURCE_XRAY_PORT` | TCP 443 | Owner IPv4 to the same guest TCP port, for XRay (`yard xray`) |
| `RESOURCE_AWG_PORT` | UDP 51820 | Owner IPv4 to the same guest UDP port, for AmneziaWG (`yard awg`) |

Each VPN resource forwards its configured port; it does not assume a port the app chose itself.
The XRay port is any TCP port except 22; the administration and AmneziaWG ports are in
`1024..65535`. Each port must be unused on its exact owner address. Provider firewalls must
separately allow each enabled VPN port and, while administering the server, the administration port.

Profile initialization and explicit provisioning fill missing owner IPv4/interface settings when
exactly one suitable public IPv4 is assigned to an active owner interface. Existing nonempty
settings and ports are preserved. No external IP-discovery service is used. If discovery is
ambiguous, supply the endpoint before starting the yard:

```sh
yard -Y vpn config set RESOURCE_VPN_IPV4 203.0.113.10 --scope yard
yard -Y vpn config set RESOURCE_VPN_INTERFACE eth0 --scope yard
yard -Y vpn config set RESOURCE_XRAY_PORT 443 --scope yard
yard -Y vpn config set RESOURCE_AWG_PORT 51820 --scope yard
yard -Y vpn config set RESOURCE_VPN_ADMIN_PORT 2226 --scope yard
yard -Y vpn start
```

Replace the documentation address and interface with the owner's real values. The address must
be assigned directly to an active owner interface; an upstream NAT address is not covered.
Private addresses are not selected automatically, although explicitly configured private IPv4
addresses are allowed for test owners. Source-managed configuration must receive settings through
its registered source.

Initialization and `yard start` open no public route. `vpn-admin up`, `xray up` and `awg up` each
assess their endpoint and publish their owned route after the operation's confirmation; a VPN
route can be ready before the app has installed that protocol. Later stop/start operations
preserve each enablement choice. An explicit `xray down` or `awg down` disables that route
persistently, including across repeated provisioning and restarts; `up` enables it again.

## Install and manage through AmneziaVPN

Open the administration route explicitly:

```sh
yard -Y vpn vpn-admin up
yard -Y vpn vpn-admin status
yard -Y vpn status
```

The selected yard's detailed status includes a hint such as
`Manage in AmneziaVPN: amnezia@203.0.113.10:2226`. It identifies the application, address, port and
user without exposing credentials. Resource status and RPC responses do not contain private keys.
Initialization adds the dedicated `amnezia` account to the VM's `sudo` group and grants it
passwordless administrative access, which the native installer requires. These rights apply
inside the VPN VM.

Export its private key into a protected file on the owner, without printing it:

```sh
install -d -m 0700 ./vpn-access
install -m 0600 /dev/null ./vpn-access/admin.key
incus exec yard-vpn --project subyard-vpn -- \
  cat /srv/amnezia/admin.key > ./vpn-access/admin.key
chmod 0600 ./vpn-access/admin.key
```

Use the instance and project names shown by `yard -Y vpn config show` if they differ. The export
uses the documented [Incus exec command](https://linuxcontainers.org/incus/docs/main/reference/manpages/incus/exec/).
Transfer the file to the administrator's device through a protected channel. This key grants full
administrative access to the dedicated VM; keep it out of repositories, issues, chat and logs.
Subyard generates an ED25519 key, supported by the
[native credentials screen](https://github.com/amnezia-vpn/amnezia-client/blob/5.1.0.6/client/ui/qml/Pages2/PageSetupWizardCredentials.qml).
When entering it in the app, include the complete key with its BEGIN and END lines.

Use the stock [AmneziaVPN app](https://github.com/amnezia-vpn/amnezia-client/releases/tag/5.1.0.6),
with 5.1.0.6 as this profile's acceptance reference. Run it on a computer with at least 3 logical
CPUs: with fewer, 5.1.0.6 can stop without an error while applying server settings.

1. Add a **Self-hosted VPN** connection.
2. Enter the owner's advertised IPv4 and administration port, for example `203.0.113.10:2226`,
   username `amnezia`, and the exported SSH private key.
3. Choose **Manual**, select **XRay**, and set its TCP port to `RESOURCE_XRAY_PORT`, normally
   `443`, before installing. For AmneziaWG select **AmneziaWG** and its UDP port
   `RESOURCE_AWG_PORT`, normally `51820`.
4. Let the app install the server and create its administrator connection.
5. To add the other protocol later, open **Settings** → **Servers** → the server → **Protocols**,
   select it, set the same port as its Subyard setting and choose **Install**.

The upstream [self-hosted setup guide](https://docs.amnezia.org/documentation/instructions/install-vpn-on-server/)
explains the SSH workflow. The
[5.1.0.6 protocol settings screen](https://github.com/amnezia-vpn/amnezia-client/blob/5.1.0.6/client/ui/qml/Pages2/PageSetupWizardProtocolSettings.qml)
supports choosing the port before installation. Automatic setup chooses its own protocol and a
random port, which will not necessarily match Subyard's route. Use the owner's advertised address rather than
the guest's private address: the native app also uses this host address for client configurations.

After setup, close the administration route when it is not needed:

```sh
yard -Y vpn vpn-admin down
```

This closes public SSH administration while VPN traffic continues through the separate XRay and
AmneziaWG routes. Reopen it before managing clients, checking the server or updating protocols. If adding
an existing native server to another administrator's app, enter the same credentials and choose
**Skip setup**, then **Management** → **Check the server for previously installed Amnezia services**;
see [native server discovery](https://docs.amnezia.org/documentation/instructions/check-server/).

### XRay settings

XRay installs as VLESS with Reality, which presents another site's TLS handshake to observers.
Open **Settings** → **Servers** → the server → **XRay** → **XRay server settings**:

1. **Transport**: choose **XHTTP** and set **Host** to the site, then **Save** and **Continue**.
2. **Security**: keep **Reality**, set **Fingerprint** to `chrome` and the site field to the same
   site, then **Save** and **Continue**.

Choose a site that serves TLS 1.3 and HTTP/2 on port 443 and that both the server and the clients'
networks reach, for example a large public website unrelated to you. Saving re-creates the
server's settings: share clients again afterwards. In 5.1.0.6 each save also rebuilds the XRay
container from Docker Hub and GitHub, because the app's expected Xray-core version differs from
the one its image installs; the VPN yard needs egress to both. Acceptance verifies native-format exports
with these settings and a direct Xray-core client.

## Share and revoke clients

Use the app's **Share VPN Access** screen to create and name a separate guest client for each
device. Select the server, the XRay or AmneziaWG protocol and a format supported by the
recipient. The app can share an AmneziaVPN key/file, an XRay native JSON configuration or a
native AmneziaWG `.conf` file. Treat exported access as a
secret and keep local files in a private directory with mode `0600`.

To remove access, open **Users**, select the protocol and the named client, choose **Revoke**, and
confirm with **Continue**. This removes that client while retaining the other clients. Creating, sharing and revoking
clients are native app operations; Subyard does not generate a first client or edit the app's peer
registry. See the official [sharing and revocation guide](https://docs.amnezia.org/documentation/instructions/share-connection/).

Subyard's network boundary blocks decrypted VPN traffic to external private, loopback, metadata
and special-use networks, the owner's configured endpoint and VM management services. IPv6
traffic cannot leave the VM through its uplink. The native app owns client routes, DNS and protocol settings;
client-side split routing or disconnecting the tunnel changes what traffic reaches this boundary.
Owner SSH and neighboring yards retain their existing network policy.

## Status and network control

```sh
yard -Y vpn xray status
yard -Y vpn awg status
yard -Y vpn vpn-admin status
```

`yard -Y vpn status` lists each enabled route's endpoint, for example
`xray  up  203.0.113.10:443/tcp`. Each resource's JSON distinguishes environment/network readiness
from native installation:

| Field | Meaning |
| --- | --- |
| `ready` | The selected resource's environment and owned route are ready |
| `network_enabled` | The resource's network boundary is enabled |
| `ingress` | The selected resource's owned ingress device exists |
| `xray_installed`, `vpn_installed` | A recognized native XRay or AmneziaWG container exists |
| `xray_running`, `vpn_running` | That container is running and publishing the configured port |
| `management` | AmneziaVPN application, host, administration port and username |
| `xray_port`, `vpn_port` | The configured XRay TCP or AmneziaWG UDP port; `null` while its setting is unset |

An installed or running container does not by itself prove a working client connection. In
particular, the app's container can remain running while `xray down` or `awg down` has disabled
its network boundary. A ready administration route does not imply that VPN installation has completed.

```sh
yard -Y vpn xray down
yard -Y vpn awg down
yard -Y vpn vpn-admin down
yard -Y vpn stop
```

`xray down` and `awg down` remove that protocol's owned ingress and close its port in the guest;
the other protocol is unaffected. Native containers, images, keys and clients remain app-owned
and are retained. `vpn-admin down` removes only the administration route. Stopping the yard stops
the VM and its processes. If the guest agent is unavailable, shutdown still closes owned ingress
and retains pending boundary cleanup; retry `down` when guest access returns. Removing a proxy
alone does not prove that an established tunnel has terminated before guest cleanup converges.

Close a route before changing its endpoint settings, and close all routes before deselecting the
profile. Each `up` reports every endpoint collision, foreign ownership metadata and setting
problem it finds. Changing a VPN port also requires changing it in AmneziaVPN and may require
exporting updated client access. A failed bring-up can be retried without replacing the native
server or its clients. When it cannot roll back, for example while the yard is still finishing
a slow clean stop, the error says whether owned ingress remains published, is closed or is
unknown. Close it with `yard -Y <vpn-yard> xray down` or `awg down` after that stop ends.

VM boot follows Subyard's managed desired-power workflow and host network guards. No independent
Incus autostart bypass is installed. Network policy changes stop this VM cleanly, wait up to
180 seconds and never force it off; see [network policy recovery](control-plane.md#yard-network-policy).
Stopping another yard does not stop this VM. Free Page Reporting returns idle memory to the
immediate owner without reserving RAM. The CPU scheduling policy is restored through managed
starts, repeated initialization and owner boot reconciliation. After starting or restarting a VM
directly through Incus, run `yard -Y vpn init` to restore the managed scheduling policy.

## Update, backup and recovery

After a Subyard update a VPN port that the update left closed opens again with `awg up` or
`xray up`; the AmneziaWG commands are `yard awg`, formerly `yard vpn`. Before rolling Subyard back
to a release without XRay, run `xray down`.

AmneziaVPN owns installation and updates of its server containers and images. Subyard does not
pin or replace them during environment provisioning. Repeating profile initialization preserves
native server state and the administrator key. Check free space before native image updates: the
preset's separate state volume is 2 GiB, and existing volumes are not automatically enlarged.

The environment sets public DNS resolvers for Docker image builds. Native container networks may
communicate inside the dedicated VM, including Amnezia's DNS sidecar. Container traffic cannot
reach VM-local management services or external private networks through either Docker bridge.
Amnezia continues to own client DNS settings.

The app's **Management** → **Update server packages** action runs the VM's package manager over
the administration route (`apt-get dist-upgrade`, keeping modified configuration files). When
the update upgrades Docker or containerd, both daemons restart with their persistent storage,
the environment reapplies its firewall, and the native containers return under their own restart
policy. Native state, clients and the VPN route are retained; expect a brief VPN interruption
while the daemons restart. A new kernel takes effect only after a restart: decline the app's
reboot question and restart the VM with `yard -Y vpn stop` and `yard -Y vpn start`, which keep the
managed CPU policy and network guards. Check free space on the root disk before large updates.

AmneziaVPN's server setup also runs its host firewall script. In 5.1.0.6 that script ends with a
raw-table `iptables` rule for CVE-2026-98432, dropping TCP packets that carry IP options, behind a
kernel version check. The app sends the script to the server one line at a time, so that
multi-line check never runs as a whole, and its final `iptables` line runs without `sudo`; setup
leaves no such rule in the VM. The environment does not add one: keep the VM kernel current through
package updates and a restart. The rule does not conflict with the environment's network policy,
which owns only its own nftables table. With the rule applied as root, administration, VPN traffic
and revocation behave as before.

Persistent Docker and containerd storage lives under `/srv/amnezia/docker` and
`/srv/amnezia/containerd`. Native configuration remains in the app's container storage, rather
than a Subyard client configuration file. Docker and containerd require the dedicated `/srv`
volume; if it is unavailable, environment preparation refuses to create replacement state on
the root disk. Repair the mount through `yard -Y vpn init` before retrying.

Back up the entire `/srv/amnezia` state with the VM stopped, using an encrypted backup tool and
a destination outside the VPS. Preserve ownership and permissions, including root ownership,
mode `0700` on the state root and `0600` on the administrator key. Preserve the internal Docker
and containerd permissions; do not apply those modes recursively. Keep non-secret endpoint
settings and the administrator app's own backup with the recovery instructions.

Restore a consistent state volume through the normal Incus/storage recovery workflow while the
VM is stopped. Reconcile the dedicated profile, reopen administration, and check the restored
server in AmneziaVPN before enabling the VPN route and verifying clients. Do not merge independently initialized
state directories. `teardown --keep-data` retains the state volume; destructive teardown can
remove it and requires its existing confirmation.

State created by the old Subyard-managed custom VPN runtime is refused. Use a fresh dedicated
named yard for the native app environment. There is no automatic conversion or implicit removal
of existing users; retain the old environment and backup until its replacement is verified and
you have decided how to retire it.

The owner IP, uplink, physical memory and outage boundary remain shared with neighboring yards.
VM limits do not guarantee latency, bandwidth, provider filtering behavior or recovery from loss
of the VPS without an external backup.

## Acceptance check

On an available allocated two-VM test slot, run:

```sh
config/profiles/amnezia/tests/e2e/acceptance.sh --slot N --lane full
config/profiles/amnezia/tests/e2e/acceptance.sh --slot N --lane xray
config/profiles/amnezia/tests/e2e/acceptance.sh --slot N --lane resources
config/profiles/amnezia/tests/e2e/acceptance.sh --slot N --lane maintenance
```

The acceptance workflow runs stock AmneziaVPN 5.1.0.6 under a virtual display on the second test
VM. Through its GUI, it installs the server over dedicated SSH using Manual AmneziaWG and the
configured port, creates two named clients, exports their native configurations, and revokes one
while the other retains access. It also closes/reopens administration and rediscovers the native
server. Independent compatible clients probe the exported configurations. The XRay scenario,
in the full lane and alone in the `xray` lane, opens TCP 443, adds XRay to the same server,
sets XHTTP and Reality, exports two native clients, revokes one, restarts the yard and closes
the route, checking traffic through a pinned Xray-core client at each step.

The lifecycle checks cover repeated environment preparation, network shutdown/re-enablement,
private/management-network denial, isolation, state preservation, neighboring workload behavior,
VM and owner reboot recovery, unavailable guest-agent cleanup, mount recovery and Free Page
Reporting cycles. Credentials remain in protected files inside the disposable lease. This describes
acceptance coverage, not a recorded passing run; it does not establish provider filtering behavior
or production VPS performance. See [test VM ownership and allocation](test-vms.md).

The focused `maintenance` lane uses the same native clients. It records what the stock host
firewall script left in the VM, applies its raw-table rule as root, and checks administration,
retained-client traffic and revocation beside the environment policy. It then steps Docker and
containerd back one repository version, runs the app's **Update server packages** action without
its reboot, and requires both packages at their repository candidates, unchanged native state and
readiness, working traffic, retained revocation and one native server discovery.

The focused `resources` lane checks the new two-CPU preset, convergence from the prior one-CPU
limit without changing RAM or native server state, repeat initialization without a VM restart,
and reporting before and after owner reboot. It compares neutral and elevated CPU weights under
controlled competition with an ordinary yard while a native VPN client remains usable. It also
checks refusal to bypass an Incus service CPU ceiling without stopping the ordinary yard, and
the scheduling policy after managed VM restart and owner reboot. The full lane includes these
resource checks alongside its recovery and network scenarios.
