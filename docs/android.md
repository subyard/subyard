# Android emulator leases

The Android profile supplies a shared pool with two slots by default ([Pool size](#pool-size)). A slot starts only for a
lease and returns to the pool after its emulator, compositor, ADB server and connections have
stopped. Each allocation starts without data of an earlier one: from a [prepared emulator](#prepared-emulators)
or with fresh Android userdata. Existing personal
AVDs are neither imported into the pool nor removed.

Run `yard provision android` on the owner host (use `yard -Y NAME provision android` for a
named yard). This adds Android to that yard's local profiles while preserving existing selections,
including when a configuration sync source is registered. To save the selection in Git instead,
use the [explicit Git workflow](configuration.md#enabling-a-profile-with-a-registered-source).
An already selected profile can be provisioned directly. Provisioning reconciles
yard prerequisites and installs the toolchain under one confirmation. It installs the shared SDK
at `/srv/cache/android-sdk`, JDK at `/opt/jdk-17`, the in-yard client and
the pool service. It also writes `/etc/profile.d/subyard-android.sh`; open a new login shell after
installation to load the SDK environment. A selected profile alone does not prove installation.
The yard needs x86_64 KVM. `EMULATOR_GPU` is a typed Android setting with the shipped default
`software-gles`: headless SwiftShader OpenGL ES without a GPU render node or
compositor. Guest Vulkan is explicitly disabled in this mode to reduce startup work on small
VMs. Verbose guest-to-host log forwarding is silenced; guest log buffers remain available through
`adb logcat`. Select `software` for SwiftShader with Vulkan support; it can require more
startup time and CPU capacity. Neither mode substitutes hardware rendering automatically.
For hardware graphics, the profile must also grant the render node. Only the profile's own
`config/profiles/android/profile.conf` declares devices, and it sets `YARD_DEVICES="kvm"`; a yard
or host `YARD_DEVICES` value is ignored and reported, never applied (see
[scalar settings](configuration.md#scalar-settings)). Change it to
`YARD_DEVICES="kvm gpu"` in that profile. Then select host mode for the yard and converge it
with idle pool slots:

```sh
yard -Y NAME config set EMULATOR_GPU host --scope yard
yard -Y NAME init
yard -Y NAME provision
```

`yard config fields EMULATOR_GPU` lists the allowed values and scopes, and
`yard -Y NAME config show EMULATOR_GPU` shows the winning one; other values are refused.
Host mode requires a working hardware render node and never falls back to software. KVM remains
required in every mode. A VM yard's emulated virtio display has no 3D acceleration and renders in
software, so the pool refuses host-mode leases there before allocation. See the upstream
[graphics modes](https://developer.android.com/studio/run/emulator-acceleration#accel-graphics) and
[slow-emulator troubleshooting](https://developer.android.com/studio/run/emulator-troubleshooting#emulator_runs_slow_after_an_update).
These are settings,
not flags to `yard init`. Setup never changes the outer yard's trust lane or enables host
privileges to work around missing devices. Both container and VM yards are supported.

The profile's [`toolchain.json`](../config/profiles/android/toolchain.json) selects exact Linux
x86_64 JDK 17 and SDK revisions, archive URLs and upstream checksums from Google's
[repository metadata](https://dl.google.com/android/repository/repository2-3.xml). Every SDK
package in that manifest is a default and is installed:

| Default | Packages |
| --- | --- |
| Platforms | `platforms;android-35`, `platforms;android-37.2` |
| Build tools | `build-tools;36.0.0` (AGP 9.x default), `build-tools;37.0.0` (latest stable) |
| Tools | `platform-tools`, `cmdline-tools;latest`, `emulator` |

The list is kept small to save disk space; other platforms and build tools are added on demand with
[`android-broker sdk install`](#additional-sdk-packages). Minor API levels are separate packages: AGP's
`compileSdk` 36 with minor level 1 uses `platforms;android-36.1`, whose metadata reports API level
`36.1`. `ANDROID_API` remains the emulator default API (an integer system-image level, 36 by default)
and needs no installed build platform; `BUILD_TOOLS_VERSION` is kept for compatibility and must name a
default build-tools package (36.0.0). Neither narrows the default list.

Archives do not contain the `package.xml` the SDK manager writes for installed packages, and AGP
cannot see a minor-API platform without it on a read-only SDK: it reports the platform missing and
tries to download it. The profile vendors Google's repository entries in
[`toolchain-metadata.xml`](../config/profiles/android/toolchain-metadata.xml): the repository root,
the SDK license and the unmodified entry, including archive checksums, for every pin and for earlier
defaults that existing yards may still have. After verifying each pinned archive, provisioning writes
`package.xml` offline from the vendored entry whose path and archive checksum match, so the metadata
describes exactly the verified bytes and provisioning does not depend on Google still listing a pinned
revision. A pin without a unique vendored entry is refused as a configuration error before any change.
`package.xml` is outside the recorded payload digest, the setup check reports a missing or mismatched
one as drift, and repeated provisioning adds it to existing components without downloading them again.

To update a pin, change its revision, URL and digest in `toolchain.json`, then run the developer helper,
which needs network access and rewrites the vendored file for all pins while keeping retired entries:

```sh
python3 config/profiles/android/toolchain.py vendor-metadata config/profiles/android/toolchain.json
```

Platforms and build tools installed by earlier profile defaults stay on disk after an upgrade: no
migration removes them and provisioning never replaces them. `sdk list` labels them
`previous-default`. Provisioning also writes their `package.xml` when their installation receipt and
payload are unchanged and the profile vendors the entry for their archive (currently
`platforms;android-34` r2 and r3, `platforms;android-36` r2 and `build-tools;35.0.0`). Otherwise
`sdk list` reports `"metadata": false`; the broker keeps such a package, never replaces it and does not
treat it as installed.
Updating a manifest pin and provisioning again replaces the affected component under the exclusive
SDK maintenance lock; active emulator leases retain their shared lock until release. The setup check
compares the installed package revision, JDK runtime version and recorded component payload digest
with the selection. A missing or invalid installation receipt causes a verified reinstall, and so does
a `platform-tools/adb` other than this release's [wrapper](#gradle-and-connected-tests). Existing
SDK/JDK mounts remain read-only in L2 environments. The profile currently keeps JDK 17 and emulator
API 34/35/36 compatibility; changing the JDK major requires matching manifest pins and `JDK_VERSION`
in `profile.conf`. The profile derives its JDK environment and mount paths from that setting.

Google Android SDK licenses are accepted automatically and offline. When
`licenses/android-sdk-license` has no accepted hash, provisioning records the hash the SDK manager
derives from that license's text in the vendored `toolchain-metadata.xml` (the text the generated
`package.xml` files carry); it logs `Android: accepted Google Android SDK licenses for <packages>`.
Existing hashes are kept, and the setup check reports a missing license record as drift.

A failed toolchain step logs `android toolchain: <step> failed: <error>`, naming the step (for
example `install platform-tools` or `licenses`) and its fixed refusal, exit status or error code,
without paths, URLs or native command output.

System images use the manifest's explicit `latest-stable` policy for the requested API, variant
and ABI. The pool refreshes upstream metadata at most daily, verifies the installed package and
revision, and keeps immutable image revisions under its existing cache keys and prune controls.
Provision logs report per-archive successful download bytes and duration, toolchain preparation
time and installed SDK/JDK bytes. Download bytes describe the final successful archive, excluding
failed retry traffic; they are not a total network counter. Compatible components report reuse.
No additional persistent archive cache is enabled.

Provision adequate capacity before use: with the default software graphics, two devices reserve
9.5 GiB including the pool's yard allowance (7.5 GiB with `host` graphics). Yard processes and
other workloads need additional capacity. Both presets use two guest vCPUs and 2560 MiB guest RAM
plus 1024 MiB per emulator for the runtime and renderer; `software` and `software-gles` add another
1024 MiB because CPU rendering and a screen viewer otherwise exhaust the emulator's memory ceiling.
This raises each default slot's ceiling from 3.5 to 4.5 GiB; an emulator already running keeps its
previous ceiling until its lease ends. Phone is
1080×1920 at 420 dpi; tablet is 800×1280 at 160 dpi (an 800×1280 dp tablet layout).
These are fixed presets, not a fallback chosen under memory pressure. The tablet stays below
the emulator's three-million-pixel threshold, which otherwise forces 4 GiB guest RAM in
[current emulator sources](https://android.googlesource.com/platform/external/qemu/+/refs/heads/emu-main-dev/android/android-emu/android/main-common.c).
Native acceptance on the standard 8 GiB VM verifies one active emulator and safe capacity
refusal for a second. Device/API combinations and owned viewers run sequentially; simultaneous
native lease isolation is outside that scope.
Admission bounds visible available RAM by every finite runtime cgroup ancestor and any verified
read-only physical-owner meminfo bind. Virtualized LXCFS counters require that physical source;
missing or unsafe evidence blocks allocation. Status reports these bounds, the limiting source,
a 512 MiB reserve and pending startup promises. Concurrent provisioning reserves the full preset
budget until readiness or confirmed cleanup; held emulators are already reflected in available RAM.
The pool grants a lease after boot completion, guest network readiness and a responsive package
manager. The same Android framework must pass those checks while the emulator cgroup's CPU and
memory pressure (`some avg10`) stay at or below 20% and 5%, respectively, for 20 seconds. The boot
readiness wait is bounded at 20 minutes after network setup; a timeout reports the last guest probe
and cgroup pressure readings.
Swap does not increase allocation headroom. The pool service has its own 2 GiB RAM and 2 GiB swap
ceilings, verified against ancestor RAM limits. Runtime services use separate cgroups and their
existing per-device memory ceilings. Initial image installation requires at least
8 GiB free disk space for staging, potentially more for a larger image and its temporary SDK dependencies,
plus 2 GiB per configured slot and 1 GiB for yard headroom (13 GiB total for the default pool).
The installer preserves that slot/headroom allowance and removes failed staging data. Runtime starts
also check this minimum free-space allowance. It is not a userdata quota: an SDK image may
require a larger virtual partition, and writes can consume additional disk space. Size the yard
for the expected workload. Capacity errors never shrink the configured pool or stop another consumer's lease.

Once provisioned, agents run these commands **inside the yard**. The local client connects
directly to the pool's Unix socket; it does not require host command execution or Incus access.

From the owner host, use a login shell to load the SDK profile's PATH (select a named yard with
`-Y NAME`):

```sh
yard shell -- bash -lc 'android-broker status'
```

Inside the yard:

```sh
android-broker catalog
android-broker status
android-broker run --device phone --api 35 -- ./run-device-tests.sh
android-broker run --device tablet --api 36 --wait 120 -- bash
```

The defaults are `EMULATOR_SHARING=shared`, `EMULATOR_DEVICE=phone`,
`ANDROID_API=36`, `ANDROID_VARIANT=google_apis` and `ANDROID_ABI=x86_64` in the Android profile.
`status` reports the configured defaults. `catalog` reports phone/tablet presets, Android 14/15/16
(API 34/35/36), available Google APIs/Play Store image revisions and local cache presence. Unsupported
requests fail without substituting a device or API. A full pool reports busy; `--wait SECONDS`
waits at most the requested duration (maximum 3600). Provisioning has its own download and boot
checks; cold boot is bounded to 20 minutes, allowing software rendering on modest nested VMs.
A successful allocation is returned only after Android reports `sys.boot_completed=1` and
configures a guest IPv4 address. Wi-Fi initialization can finish after the boot-complete property;
the pool enables guest Wi-Fi if it is still off. If IPv4 is absent, it requests a connection to
the emulator's default open `AndroidWifi` network once, then waits within the same boot deadline.
Readiness does not depend on a public probe service.
Android's DNS service can settle after IPv4 configuration; commands that need Internet access
should allow a bounded connection retry.

`run` provides the command with:

| Variable | Meaning |
| --- | --- |
| `ANDROID_SERIAL` | Serial of this allocation (`emulator-5554` inside its private ADB server) |
| `ADB_SERVER_SOCKET` | Private local Unix socket for this allocation's ADB server (used by the `adb` CLI, which also finds it through its parent processes) |
| `ANDROID_ADB_SERVER_PORT` | Loopback TCP port relaying to the same ADB server (used by AGP/ddmlib) |
| `SUBYARD_EMU_SLOT`, `SUBYARD_EMU_GENERATION` | Public slot and generation identifiers |
| `SUBYARD_EMU_DEVICE`, `SUBYARD_EMU_API`, `SUBYARD_EMU_ANDROID_VERSION` | Resolved device and Android version |
| `SUBYARD_EMU_VARIANT`, `SUBYARD_EMU_ABI` | Resolved image variant and ABI |
| `SUBYARD_EMU_START` | `snapshot` or `fresh`: how this emulator started ([prepared emulators](#prepared-emulators)) |

Use `ANDROID_SERIAL` with `ADB_SERVER_SOCKET` or `ANDROID_ADB_SERVER_PORT`; the serial alone is not
an allocation identity. The `adb` CLI prefers the supplied socket; AGP's ddmlib connects only to
`127.0.0.1:$ANDROID_ADB_SERVER_PORT` and runs `adb -P PORT start-server`, which reaches the same relay
instead of starting its own server. `run` and `acquire` always open this port on the invoking
environment's loopback. Loopback is shared by every local account, so the relay accepts a connection
only when the kernel reports the connecting socket's owner as the client's own user; other connections
are closed before a lease channel opens. Before starting the command, `run` (and `acquire`, before
printing its environment) checks `host:version` through the port and fails without running the command
when the allocation's ADB server does not answer. Release closes the port. Every connection authenticates to the pool with the
lease capability; neither shared TCP ports nor a host Incus ADB proxy grant access. Release closes
existing connections, and an old socket/capability cannot reach a later generation. The runtime's
network namespace contains only its own ADB server and emulator. A per-allocation `slirp4netns`
service supplies outbound networking without publishing inbound ports or changing yard firewall
rules. It blocks access through the host loopback gateway and uses the yard's configured
non-loopback IPv4 DNS servers. Release verifies that both runtime and network helper have stopped.

The wrapper renews every 300 seconds, preserves the command's exit code and releases on exit,
interrupt, hangup or termination. The pool owner checks expiry independently of the wrapper. After
1200 seconds without a successful renewal, it closes access and stops the runtime. Inactivity in
ADB or CPU usage does not release a live lease. A failed stop quarantines the slot and keeps its
image protected until an owner retry confirms cleanup. Restarting the pool owner revokes previous
leases and cleans recorded runtimes before accepting requests; stopping the yard also stops its
runtime services.
Renewal also stops when the requesting parent session exits or changes identity. Killing the
wrapper stops its renewal thread; the remaining command or detached ADB relay cannot renew it.
The server checks expiry every five seconds, independently of the renewal cadence, and removes
disposable userdata after stopping runtime and network helpers. Shared images and SDK caches remain.

### Prepared emulators

With `EMULATOR_GPU=software-gles`, a lease loads an already booted emulator when the pool has prepared one for its
device, API and variant. It is ready in seconds and does not download Google's models again. Other
graphics modes always boot fresh.

The pool prepares by itself. After the second lease of a device and image, once every slot has been free for two minutes,
it boots the verified image twice, waits until Android's downloads end, saves the emulator and loads it once as a check.
No lease ever contributes data to it. The work uses one slot and its memory, takes at most 30 minutes, and ends
as soon as anyone requests an emulator, provisions, prunes or stops the pool. A failed preparation is repeated after
24 hours at the earliest.

- **Isolation:** the saved emulator is root-owned and mounted read-only. Each lease writes to its own files, which disappear with it.
- **Shared identity:** all leases of one prepared emulator have the same Android ID and advertising ID. Use `--fresh` with
  `run`, `acquire` or `view` for a newly booted device, for example to test the first boot, to register with
  Google Play services, or when two leases must look like different devices to a server.
- **Failed load:** the lease boots fresh within the same 20 minutes, or fails when a loaded emulator does not become ready in
  that time. After two such failures in a row the pool removes that prepared emulator.
- **Disk:** at most three, about 4.3 GB each, in `/var/lib/subyard-android/prepared`. The least recently used goes first, also when
  a lease or an image download needs the space. One that is older than seven days is replaced after its next use.
  `yard emu cache prune` removes all that no lease uses.

The allocation reports `start` and, for a fresh boot, `start_reason`. `status` lists `prepared.bases` and, under
`prepared.missing`, why a requested one does not exist: too few leases, a busy pool, low disk space or memory, or the last failure.
After a rollback to a release without this feature the directory stays unused; remove it as root if you need the space.

### Pool size

`EMULATOR_POOL_SIZE` is a typed Android setting for the number of slots: a whole number from 1 to
32, by default 2. Set it for one yard and apply it:

```sh
yard -Y NAME config set EMULATOR_POOL_SIZE 3 --scope yard
yard -Y NAME provision android
yard -Y NAME emu status
```

`yard init` alone does not resize the pool; it ends by printing `yard -Y NAME provision`, which
provisions every selected profile, Android included.
Every slot is still admitted by free memory, and each configured slot adds 2 GiB to the free disk
space the pool requires.
Provisioning compares the setting with the installed configuration, the slots of the running pool
and their accounts, and repairs any difference, including a `size` edited by hand in
`/etc/subyard-android.json`. A release update keeps the setting.

Resizing restarts the pool service, so provisioning first waits for the running emulators. It prints
the slots and projects it waits for. Leases continue, renew and end as usual, while new emulators, SDK
package installations and image preparation are refused as busy, with maintenance as the reason. A request
with `--wait SECONDS` keeps waiting through the maintenance and the restart, then gets a slot of the
resized pool. `maintenance` in the pool status is `true` during that time.

The wait ends after 25 minutes, longer than an abandoned lease lives. Provisioning then reports
`Android SDK is in use`, names the slots and changes nothing in the pool. Ctrl-C stops the wait
earlier. In each case the pool gives out slots again at once. As during any provisioning,
other `yard` commands for all yards of this installation say so and wait until it ends: `yard status`, `yard list`,
`yard shell`, `yard provision --list`, new Yard RPC sessions and every command that changes something. That
includes `yard emu revoke`, so stop the wait before you revoke a lease. `yard emu status` and
`yard config show` work meanwhile, and agents inside a yard are not affected.

Provisioning does not wait for a quarantined slot, which stays occupied until
`yard emu revoke --slot ID`. `Android pool slots in use` means a quarantined slot, or leases recorded by a
stopped service in slots that shrinking would remove. Follow the printed step, then repeat the command.
Shrinking removes the highest-numbered slots. Android userdata lives only as long as its lease, so
an idle slot has none to delete. The `subyard-android-NNN` system accounts of removed slots
stay, cached images are kept, and later growth reuses the accounts.

### Gradle and connected tests

```sh
android-broker run --device phone --api 35 -- ./gradlew :app:connectedDebugAndroidTest
```

A Gradle daemon detaches from the command's process group, so it survives the wrapper's stop and the
lease release. AGP reads `ANDROID_ADB_SERVER_PORT` once per daemon JVM when it initializes ddmlib, so a
reused daemon would keep the previous lease's closed port and try to start a private ADB server there.
`run` therefore appends `-Dorg.gradle.daemon=false` to the command's `GRADLE_OPTS`, keeping the
caller's other options; Gradle honors it over `org.gradle.daemon=true` in a project's
`gradle.properties`. A caller that already passes `-Dorg.gradle.daemon` in `GRADLE_OPTS` keeps its
choice; other `org.gradle.daemon.*` properties do not count.
The build, or Gradle's single-use daemon when the project's JVM arguments require one, stays inside the
lease and exits with it; the yard's Gradle caches are still reused. `acquire` does not change Gradle
settings: with an explicit lease, `--no-daemon` is required.

AGP 9.5 runs connected tests in a separate Gradle worker that starts without the variables above, so
its `adb` would use the default server on port 5037 and find no device. The SDK's `platform-tools/adb`
is therefore a small wrapper around the unmodified `platform-tools/.subyard/adb`, the path that
`adb version` prints. A call without `ADB_SERVER_SOCKET`, `ANDROID_ADB_SERVER_PORT`,
`ANDROID_ADB_SERVER_ADDRESS` and the options `-H`, `-P` and `-L` uses the ADB socket of its nearest
parent process, of the same user, that has a lease. Without one, `adb` runs as usual. With `acquire`,
this works when Gradle itself starts with the printed variables. Inside a container only the
container's own processes count.
A Gradle daemon kept by choice stays with the lease it started in. While that lease lives, a build in
another lease that reuses the daemon runs its connected tests on the first lease's emulator; the serial
is the same in every lease and does not show it. After that lease ends, `adb` in the daemon's workers
reports `the emulator lease this process was started in has ended` and fails.

When its workers find no device, AGP can still report `BUILD SUCCESSFUL` with 0 tests. After a green
`connected*` build, check the number of tests in the result XML under
`app/build/outputs/androidTest-results/connected`.

`adb forward` and `adb reverse` work, but their TCP endpoints are inside the emulator runtime's private
network namespace: a forwarded local port is not reachable from the command, and a reversed device port
reaches nothing in the invoking environment. AGP's connected and orchestrated instrumentation tests,
install, shell, logcat and file transfer use ADB services only and do not need them. Features that
require a host-side TCP connection through a forward, such as AGP's emulator control access for tests,
are not supported. Compose screenshot tests and other layoutlib-based screenshot tests run on the host
JVM without a device.

### Additional SDK packages

The shared SDK is read-only to agents; AGP reports `SDK directory is not writable` or
`Failed to find target` when a project needs a package outside the defaults. Add it through the pool:

```sh
android-broker sdk list
android-broker sdk install 'platforms;android-33' 'build-tools;34.0.0'
```

Allowed identifiers are `platforms;android-N[.M]`, `platforms;android-N-extM` (for
`compileSdkExtension`), `build-tools;X.Y.Z[-rcN]`, `ndk;X.Y.Z` and `cmake;X.Y.Z[.W]`. Platform previews
and betas, system images (the pool manages them), add-ons, sources, extras and the tools the pool runs
are refused. Every invalid identifier in a request is reported together and nothing is installed.
The pool service runs the installed SDK manager into private staging under the SDK root, accepts the
Google SDK licenses automatically (logged as above, in the service journal and on the client), verifies
each package's recorded identifier and platform API level, and publishes it by renaming one new
directory into the shared SDK. It never replaces an existing directory: packages with valid
`package.xml` are reported as already installed, and other existing paths are refused (a
profile-installed one with the hint to rerun provisioning). Independent refusals are reported together.
If a publication fails part-way, the error names the packages that were already published; the license
log lists only installed packages. Installation holds the SDK
maintenance lock shared, so held emulator leases continue; provisioning and image preparation hold it
exclusively and are serialized against it, and one installation runs at a time. Installation is
bounded to 30 minutes and needs 8 GiB free disk space beyond the pool's headroom; a disconnected client
does not cancel it, while pool shutdown does and removes its staging. `sdk list` reports `default`
packages, `previous-default` ones from an earlier default list and `added` ones, each with whether its
`package.xml` is valid. Repeated `yard setup` and provisioning keep added packages; a manifest default
with the same identifier replaces an added copy only when provisioning converges that default.

Installation is add-only: there is no uninstall route, and removing an added package requires an
owner-side change to the yard. Any local account that can reach the pool socket, including L2 project
environments, can request installs of allowed identifiers; their total size is bounded only by the disk
headroom check.

### Explicit leases

For explicit multi-step use, choose a new private lease-file path:

```sh
android-broker acquire --device phone --api 35 --lease-file /tmp/my-android-lease.json
android-broker renew --lease-file /tmp/my-android-lease.json
android-broker release --lease-file /tmp/my-android-lease.json
```

Acquire prints JSON containing allocation metadata and the connection environment. The secret
credential stays in the mode-0600 lease file; keep it private. Explicit acquire does **not** renew
automatically: call `renew` every five minutes while working, or prefer `run -- bash`.
Repeated release is safe. Public status contains owner yard/project/run/purpose and timestamps,
without capabilities or connection endpoints. `--yard`, `--project` and `--purpose` supply display
attribution when the client is outside a managed workspace; these labels do not authorize access.
Project environments receive their yard name and project ID from the normal environment launcher.

The provisioned `android-broker` client is available inside the yard and Android project environments.
L2 mounts the SDK, JDK and client code read-only and needs no KVM, Incus or sudo access. On the
owner host, `yard emu ...` uses the profile handler; `yard -Y OWNER/YARD emu ...` follows the
standard owner routing.
The Android profile does not install a `yard` binary inside the yard.
`run` executes work on the selected owner. Its ADB Unix socket belongs to that execution
environment and is not a controller-local endpoint. Remote `view` instead runs the viewer on
the controller and carries broker requests, ADB and media over SSH to the selected yard.

L1 agents share the yard's `/srv/cache/gradle`. Each L2 environment keeps its own writable Gradle
home at `/home/dev/.gradle` in that container; it survives container stops and is discarded when
the environment is recreated. A writable Gradle cache is never shared across container boundaries.
In the yard's cache, Gradle 8.0 and newer removes created files and build cache entries unused for 3 days instead of its default 7
(recent versions free transforms about a day later); a retention in your own `init.d` script wins. Change the default with `yard -Y NAME config set GRADLE_CACHE_RETENTION_DAYS 5 --scope yard`, then `yard -Y NAME provision android`.

## View from a Linux laptop

Run `yard emu view` on the computer where the window should appear. Install Subyard,
`scrcpy` and ADB on that computer. The Android profile and emulator hardware belong to
the server's yard; the laptop does not need an Android profile or KVM.

Register the owner once over SSH, then use its authoritative HostID and yard name:

```sh
# On the laptop, once per owner:
yard host add me@my-server
yard yards

# On the laptop, for each viewing session:
yard -Y owner-host/default emu view
yard -Y owner-host/default emu view --control --device tablet --api 35
```

Replace `owner-host/default` with the `<HostID>/<yard>` reported by registration and
`yard yards`. The selector determines which server and yard supply the emulator.
Without a selector, `view` uses the default yard; it does not select a remote server
automatically. A short yard name is usable only when it identifies one known yard.
See [owner registration and yard selection](workflows.md#select-local-and-remote-yards).

For a remote yard, this one command opens local `scrcpy` and uses the registered SSH
connection to reach the pool. It needs no manually opened tunnel or graphical session
on the server. Keep the command running while viewing. Both machines must have a
Subyard runtime that supports controller viewer sessions, and the Android profile must
be provisioned on the selected owner. After updating Subyard, refresh the in-yard client
through `yard -Y owner-host/default provision android` on the laptop, or
`yard -Y default provision android` on the server.

For a local yard, `yard -Y NAME emu view` opens the viewer on that yard's owner host.
The in-yard client also provides `android-broker view`, but it requires a graphical
environment where it executes; an ordinary headless agent shell does not provide one.

## Show an agent's leased device

A standalone `view` acquires a new emulator. To show the same device an agent is using,
the agent acquires an explicit lease inside the yard. These handoff instructions are also
available to agents through the installed `android-broker --help`:

```sh
android-broker acquire --device phone --api 36 --lease-file /tmp/my-android-lease.json
android-broker renew --lease-file /tmp/my-android-lease.json
```

Choose a new private lease-file path, use the ADB environment returned by acquire, and
renew every five minutes throughout the work. Tell the operator the selected yard
and the absolute lease-file path; do not send the file contents or put them in a repository.
The operator runs this on the laptop:

```sh
yard -Y owner-host/default emu view --lease-file /tmp/my-android-lease.json
```

For a remote yard, `--lease-file` is a path inside that selected yard. A lease created in an
Android project environment can be attached only when its file is also accessible from the yard.
The client reads it through the authenticated SSH connection; no manual copy to the laptop is needed. For a
local owner invocation or `android-broker view`, the path is local to the invoking environment.
Add `--control` when operator input is wanted. The agent remains responsible for renewing
and releasing its lease after the attached viewer closes.

```sh
android-broker release --lease-file /tmp/my-android-lease.json
```

The viewer requires `scrcpy` and ADB in the invoking environment. It is view-only unless
`--control` is specified. A standalone viewer owns a new lease and releases it when closed. An
attached viewer requires its owner's lease file, does not renew that lease and never releases it.
The client carries scrcpy's media streams through the same authenticated lease channel as ADB.
While opening the first media stream, it retries an explicit ADB service-unavailable response
within a 60-second readiness window, backing off to one attempt per second. Each attempt opens a
fresh authenticated channel. Transport errors and failures on later streams are not retried.
If scrcpy fails, the client reports the first relay failure's stage and elapsed time when available,
without including lease credentials or connection addresses.
Its temporary TCP listener binds only to the invoking environment's loopback address and closes
with the viewer; it does not publish the emulator's private ports. As with normal scrcpy forwarding,
the invoking environment must be trusted while its local viewer is open.
GUI sockets are not mounted into agent environments.

### Share a leased screen in a browser

In a container or VM yard whose owner runs Tailscale, an agent can give the operator a link that opens its
leased screen in a browser, with taps, swipes, keys and text when it passes `--control`:

```sh
android-broker share --control --lease-file /tmp/my-android-lease.json
android-broker unshare --lease-file /tmp/my-android-lease.json
```

`share` prints one `https://OWNER.TAILNET.ts.net:PORT/#SECRET` link. The operator opens it on
any device in the tailnet with a current Chrome, Edge, Firefox or Safari; nothing is installed or
run on that device. The page decodes the H.264 stream with WebCodecs, which browsers offer only on
HTTPS pages. It is view-only without `--control`. The Back, Home and Recent apps buttons, a right
click (Back), the wheel and the keyboard act on the device while the screen has focus.

`yard init` publishes the route once per yard, as part of the Android profile's owner service: an
owner loopback listener for the yard's port 8766 and a `tailscale serve` HTTPS entry for the same
owner port. A container yard gets the loopback Incus proxy device `subyard-emu-web`. A VM yard
gets the owner socket unit `subyard-emu-web-YARD.socket`: for each connection it runs
`ssh -W 127.0.0.1:8766` as the setup account through the yard's SSH alias, so no network policy
or kernel setting changes. The port is the `ANDROID_WEB_HOST_PORT` setting, by default
the yard's SSH port plus 31000 wrapped into `1024..65535` like the
[preview port](workflows.md#static-web-previews); settings refuse a port that another host listener
setting uses. Init records the link
origin in `/etc/subyard/emu-web.json` in the yard, or why there is none: no `tailscale` command,
Tailscale not running or not logged in, HTTPS certificates not enabled for the tailnet (Tailscale
admin console, DNS page), the owner port in use or recorded for another yard, which the reason
names, or a `tailscale serve` handler or socket unit that the yard's record does not list. `share` refuses with that reason; repeat `yard -Y NAME init` after
fixing it. Enabling HTTPS certificates publishes the owner's tailnet machine name in the public
Certificate Transparency logs. The owner records what it published for each yard in
`$SUBYARD_HOME/android-viewer/YARD.json`, and only that record makes a serve entry, socket unit
or device the yard's. Yards that deselect the profile get no route, and init withdraws an earlier
one. `yard profile disable android` and `yard rename` withdraw everything, the serve entry first, including
the container device and the route file in a running yard; disabling the profile before a rollback
leaves nothing behind. `yard teardown` withdraws the serve entry and a VM yard's socket units, and
the device goes with the instance. Init adopts an unrecorded device of exactly the yard's own
shape, such as one left by an interrupted teardown. Init changes the owner's Tailscale serve settings and socket units with
elevated rights; it reads them without elevated rights and refuses, before changing anything,
when it cannot read them while a record exists or when a recorded unit file lacks the yard's mark.
After a rollback to a release without this route, the owner keeps the serve entry, a VM yard's
socket unit and the record, also through a later teardown; remove them on the owner with
`sudo tailscale serve --https=PORT off` and `sudo systemctl disable --now subyard-emu-web-YARD.socket`,
then delete `/etc/systemd/system/subyard-emu-web-YARD.socket`,
`/etc/systemd/system/subyard-emu-web-YARD@.service` and `$SUBYARD_HOME/android-viewer/YARD.json`.

The yard serves the page and its WebSocket on loopback only while a lease is shared.
The secret in the link fragment is never sent in an HTTP request; the page sends it as its first
WebSocket message, and a viewer without it gets no device stream. Each `share` relay start
creates a new secret, so earlier links stop working; repeating the same `share` keeps the
link. The newest browser tab replaces an earlier one, and the share ends with release, expiry or
`unshare`. A yard serves one browser share at a time: another lease's `share` is refused until
that share ends. For each viewer, the yard pushes the pinned
scrcpy-server from the profile's toolchain to the device and starts it with H.264 video, no audio
and the `--max-size` limit (default 1024). Anyone holding the link has the shared screen and, with
`--control`, input on that device; treat it like the lease's ADB access. Browsers share cookies
among all HTTPS services on the owner's tailnet name; the viewer page sets and reads none.

```sh
android-broker cache prepare --api 35
android-broker cache prepare --api 36
android-broker cache prune --dry-run
android-broker cache prune
```

Prepare images before starting emulators when the pool is idle. It installs one requested API,
variant and ABI into the verified pool cache without creating a lease, changing a slot generation
or starting a runtime. It takes the SDK maintenance lock exclusively: an active lease makes
prepare fail busy, and allocations fail busy while preparation is running. Prepare API 35 and API
36 first when a phone and tablet will be leased concurrently. An installation can take up to 15
minutes; a disconnected client does not cancel its bounded cache work, while pool shutdown cancels
it and removes its private staging directory.

Prune only removes verified, reproducible images owned by the pool under
`/var/lib/subyard-android/images`. It skips images referenced by provisioning, held, draining or
quarantined slots. Pinning, download and pruning are coordinated; concurrent requests download a
missing revision once. Prune also removes [prepared emulators](#prepared-emulators) that no lease uses.
Dry-run lists candidates without deleting anything. Results list removed
and skipped images and byte counts; an empty result succeeds. A later acquire downloads a removed
image again. Shared SDK build tools, Gradle caches and personal AVDs are outside this cleanup scope.
The installed SDK manager handles download integrity and licensing in a private staging SDK;
the pool verifies the requested API, variant, ABI and exact revision before publishing the image.

The shared build SDK is read-only to agents. Setup serializes changes and [waits](#pool-size) for emulator
leases and SDK package installations to release their SDK read locks; repeated setup installs
missing components without upgrading binaries under a running emulator. Changing the pool service/configuration requires idle
slots. The legacy manual launch/controller entrypoints reject new starts. An existing legacy
emulator must be stopped explicitly before activating the new pool; setup does not claim unknown
processes or erase existing Android data.

For an existing Android L2 environment, stop it with `yard down PROJECT` before upgrading the
yard, then run `yard up --rebuild PROJECT` to apply the new read-only mounts, runtime user and
private Gradle home. Preserve any needed files from the old container's writable layer first;
rebuild replaces that layer while retaining the mounted project workspace. Starting an existing
environment does not update its mounts, and the normal profile manifest check requires rebuild
when the profile changes.

If provisioning reports that the SDK is in use, it lists the occupied slots and their owners when
the pool responds. Use `yard [-Y YARD] emu status` to check the affected pool. Let `run` sessions
finish, or have lease holders run
`android-broker release --lease-file FILE` for explicitly acquired leases. Wait for any
`android-broker sdk install` or `android-broker cache prepare` to finish before retrying.

Owners can use `yard emu revoke --slot ID` to revoke one lease or retry cleanup of a quarantined
slot, or `yard emu down` to drain all slots through the normal confirmation policy. Use the same
yard selection as provisioning. These operations use a separate owner-only socket. Service
diagnostics are available through the yard's system journal: the `subyard-android-pool` unit keeps the
last lines of a failed SDK or image installation.

## Release acceptance

Run the ordinary Android gate on one disposable `android-test` VM:

```sh
bash config/profiles/android/tests/e2e/acceptance.sh --slot "$slot" --lane full
```

It initializes a real yard and provisions the Android profile, builds one tiny launchable
application with the installed AAPT2, javac, D8, zipalign and apksigner, and verifies its
resources, Activity, API levels, DEX, alignment and signature. It uses no Gradle distribution
or emulator runtime. It verifies that the SDK lives on this yard's owned `/srv` volume.
Marker-owned yard teardown removes that volume and the disposable SDK environment;
the fixture verifies removal of its backing volume, instance, Incus project, project state
and temporary state, while preserving the reusable yard definition and an unrelated user file. The outer
runner releases the disposable VM lease. This checks environment removal through the normal
Yard lifecycle; emulator image-cache work remains in the diagnostic lanes.

The `gradle` lane provisions the same way, then runs the reported scenario on a minimal AGP 9 project:
it builds with `compileSdk` 37 minor 2 and 35 on default packages, confirms that 36 minor 1 fails
without changing the SDK, adds `platforms;android-36.1` with `android-broker sdk install`, builds
against it and runs `connectedDebugAndroidTest` through `run` without `--no-daemon`, checking that no
Gradle daemon survives. It checks that the relay port refuses another local account and that
repeated provisioning keeps the added package. It downloads the pinned Gradle distribution, and Maven
dependencies from Google and Google's Maven Central mirror, because Maven Central answers shared CI
addresses with HTTP 429. It reports the number of relay refusal records with the first 50 and the last;
each record carries the relay's running total. During the connected stage it keeps the newest logcat
(main, system, crash, events and kernel) and guest memory samples in bounded files and, on failure,
prints redacted, bounded sections of them with a meminfo snapshot taken as Gradle starts.

```sh
bash config/profiles/android/tests/e2e/acceptance.sh --slot "$slot" --lane gradle
```

Release acceptance declares parallel `full`, `memory-lease`, `gradle` and `share` lanes. `memory-lease` owns
memory-budget, renewal, requester-death natural expiry and clean reuse assertions.
The shorter `memory-budget` lane keeps provisioning, memory-budget checks and image
preparation plus the existing optional observation callbacks; Telemetry uses it without
the long memory-lease lifecycle. Its resource observer starts its own short allocation.

The longer viewer, restart/recovery and two-project workflows are explicit optional
diagnostics: `--lane diagnostics` runs the former broad sequence; `recovery`, `viewer`,
`viewer-native-debug` and `sdk-images` select focused diagnostics. They use the same
controller and fresh disposable allocation. Run them when changes need those physical contracts.

The `share` lane checks the browser share. Without a `tailscale` command on the owner, `yard init`
must record the unavailable route. With a recording stand-in for the Tailscale CLI, init must
publish a root-made `tailscale serve` entry, the `subyard-emu-web` device and a root-owned
`/etc/subyard/emu-web.json`, and a repeated init must not change the serve entry. The agent shares
its lease with `share --control`, and headless Chrome or Chromium opens the printed link on the
route's owner loopback origin, which is a secure context like HTTPS. It requires an unchanged
repeated `share`, a decoded frame within 60 seconds, at least 4 of 8 clicks on the page that change
the device's focused window and the page within 5 seconds, a median click-to-frame time of at most
3 seconds, a refused wrong secret, a reopened link that streams again, no emulator OOM kill, a link
that stops answering after `unshare` while the lease keeps its device, a pool resize that waits for that lease and then serves a request that
waited with `--wait`, and an init that withdraws the device when Tailscale stops. It then checks [prepared emulators](#prepared-emulators):
a build that a lease cancels, a completed build, two isolated leases at once and a later one from an unchanged base, and
a fresh boot when the base is damaged. Each click waits up to 180 seconds for the Settings homepage to be
focused with a clickable entry in its UI dump and targets that entry; while waiting it presses Wait
on up to five System UI "isn't responding" dialogs and lists when in `anr_waits`. Scroll frame
rates are logged. tailscaled's own HTTPS proxy and certificate are not part of the lane. The optional
`share-vm` lane, dispatched on demand, runs the same checks from a VM yard, where the link reaches
the yard through the owner socket unit and the yard SSH alias, and requires teardown to remove the
unit; it skips the pool resize. Because the emulator then runs in a VM inside the runner VM, it requires only one click that
changes the focused window and the page within 30 seconds and logs click latencies. Release
acceptance runs `share` on the GitHub-hosted ubuntu-24.04 runner itself, as Periodic E2E does,
because an emulator in a VM inside the runner VM does not accept UI input in time. This applies at
the full release level too, where the other Android lanes require a VM.

## Agent guidance

Successful Android provisioning registers the `subyard-android` user skill alongside
core preview guidance. Coding agents can discover its Android build/test and emulator
description from any project inside the yard. It explains the actual toolchain exports,
L1/L2 cache distinction, bounded catalog/status probes and `android-broker run` leases.
Skill installation does not prove that the emulator pool is currently ready.
Static runtime refresh updates this guidance without restarting the pool or allocating
an emulator; disabling the provider removes only its managed skill artifacts. See the
[shared delivery contract](../config/skills/README.md).
