# E2E VM acceptance

The default `./tests/run.sh` is host-free. Live acceptance uses the disposable pool documented in
[Agent E2E VM pool](test-vms.md#agent-workflow); that guide is the source of truth for setup,
exact-slot selection, leases, recovery, and the outer-yard boundary. Choose checks using the
[dev-flow](https://github.com/Dmitry-Borodin/dev-flow) check kinds and the Subyard parameters in
[Subyard dev-flow](../.agents/skills/subyard-dev-flow/SKILL.md#choose-checks-by-risk).
To run a release smoke, select an available slot from redacted status and pass it explicitly:

```sh
dev/agent-e2e.sh --status
slot=1
dev/e2e/p0-acceptance.sh --slot "$slot"
```

GitHub workflows do not access the VM pool. The full matrix command is
`dev/e2e/p0-acceptance.sh --slot "$slot" --lane full`; the skill defines when smoke or full coverage applies.

Never run these checks on the operator host, in the privileged outer yard, or in a working yard.

## Official Incus client contract

Inside an allocated E2E VM, the server/extensions half can be checked without creating an instance:

```sh
SUBYARD_REAL_INCUS_SOCKET=/var/lib/incus/unix.socket \
go test -tags realincus ./internal/adapters/incusclient -run '^TestRealIncusServerContract$'
```

The full acceptance runner creates its own marked container and VM, then runs:

```sh
SUBYARD_REAL_INCUS_SOCKET=/var/lib/incus/unix.socket \
SUBYARD_REAL_INCUS_CONTAINER_PROJECT=subyard-e2e-container \
SUBYARD_REAL_INCUS_CONTAINER_INSTANCE=yard-e2e-container \
SUBYARD_REAL_INCUS_VM_PROJECT=subyard-e2e-vm \
SUBYARD_REAL_INCUS_VM_INSTANCE=yard-e2e-vm \
bash tests/real-host/incus-contract.sh
```

This checks the same server, instance, async exec, stdio-flush, operation-event delivery and
event-cancellation semantics covered by the fake Unix/WebSocket server. It executes only `printf`
inside each selected running instance.

## Versioned configuration source

Shared-only onboarding, terminal confirmation, declined-operation immutability and local
HostID persistence are covered by `tests/cli-contract.sh` and the configuration-source Go
tests. Installed authenticated SSH/Git transport and bidirectional convergence are covered
by `dev/e2e/config-sync-acceptance.sh --slot N`, including refusal on dirty, diverged and
conflicted checkouts without changing live settings or remote refs. Periodic E2E runs it by
default as `periodic:config-sync`, also selectable through `checks`; it is outside release
acceptance. Changes to `internal/configsync`, configuration-source SSH/Git transport, or
`config sync` / `config set --git` commands require this lane under the
[coverage ownership map](testing.md#coverage-ownership).

## Platform and release checks

Temporary shared SSH-agent access has a focused disposable-host check:

```sh
dev/agent-e2e.sh --slot "$slot" --purpose orca-ssh-agent --vm 1 -- \
  env SUBYARD_E2E_ORCA_BOOTSTRAP=1 SUBYARD_E2E_ORCA_SSH_AGENT=1 \
  bash config/profiles/orca/tests/e2e/orca-bootstrap.sh
```

It unlocks a generated encrypted key through a real terminal and checks Git pushes
from a yard and an already-open paired Orca terminal, cross-yard isolation,
rejected agent mutations, wrong passphrases, cancellation, explicit revocation and
expiry. Grants do not restart Orca. See [test VMs](test-vms.md) for fixture scope
and bounded debugging options. Reconnect deadline and worker failure behavior
also have focused runtime tests with real OpenSSH agents.

The default release smoke checks the pool boundary and disconnect handling, exercises real Incus on
VM1, then upgrades a checksum-pinned published v0.28.0 runtime to the candidate. It runs candidate
`init` twice, preserves operator and guest data across one reboot, exports the changed project,
rolls back and forward, and tears the yard down without removing the installed runtime. Its scoped
two-owner peer phase starts a fresh candidate yard twice and exercises real remote projects and RPC;
offline recovery and credential exchange remain in the full peer phase. Cleanup and a final boundary
check close the run.

The explicit `--lane full` matrix runs on the ordinary 4 GiB pair. It retains
current broker runtime activation/rollback, nested teardown, power/systemd
and full peer scenarios, and includes the same release-smoke phase before peer acceptance. It assumes the host-free core,
loopback SSH/crypto and engine-release contracts have already passed, so it does not repeat them on
the VMs. The disposable VMs exercise real KVM and kernel behavior. See
[test VM capacity and scope](test-vms.md#capacity-and-test-scope) for the owning broker checks.

Android acceptance needs only one `--type android-test` VM (8 GiB / 40 GiB). With the default
software graphics each emulator slot reserves 4.5 GiB (3.5 GiB before this release), so the VM
holds one active emulator and refuses a second for memory. A pair is used for
scenarios with two independent hosts; `--vm 1` alone still allocates the default pair.

Exercise a synthetic project through `sync`, ordinary TTL-refreshed `list`, forced `list --live`,
`shell`, `export`, and `remove`; test an
active profile resource through bring-up/status/shutdown. Android emulator process checks must stay
user-scoped and argv-anchored.

The host-free `tests/engine-release.sh` proves engine and full-runtime checksums/provenance,
offline and incomplete-download behavior, atomic upgrade/rollback layout, stdio half-close and
supported/unsupported protocol negotiation. On the E2E lane, install two versioned runtimes on VM1,
connect from VM2 over SSH stdio, upgrade the owner while the controller stays on the previous
version, and then run `yard update --rollback`. Published upgrade coverage starts at the checksum-pinned
v0.28.0 anchor. Retained-data/reboot and compatible rollback/roll-forward checks use
supported published sources and current candidate bundles; older migration support
remains in product code and host-free reader contracts.

If guarded yard restoration fails during an owner-host boot, inspect the bounded host-side journal
before running `yard init` or manually starting the yard:

```sh
sudo journalctl -b -u subyard-power-reconcile.service --no-pager -n 200
```

The reconciler keeps Incus autostart disabled and retries temporary Incus or storage unavailability
every 30 seconds, with a two-minute execution limit per attempt. There is no total attempt limit:
a storage pool inside a login-unlocked home cannot become available until the operator signs in.
After it becomes available to Incus, the next attempt restores desired-running yards through the
ordinary network guards. Invalid managed-yard metadata and network-safety failures remain failed
and visible in this journal; they do not trigger automatic retries. Failure to read the Incus
inventory within its readiness timeout also remains retryable.

Use two synthetic credential peers to exercise pinned SOPS/age tooling and the real SSH path:
reciprocal trust, a shared record, an exclusive assignment move, sync, materialization and revoke.
Also exercise a disposable remote yard through its real SSH identity and RPC transport. Repeat cold
CLI startup, idle RPC RSS/CPU, snapshot latency and package-size measurements; compare them with the
host-free baseline in `docs/development.md`. Record results outside the public repository without
host names, credentials or payloads.

Branch CI and Release preparation workflows use one prepared-context entrypoint for the exact pinned
binaries, real crypto and loopback OpenSSH contracts:

```sh
bash tests/real-host/adapter-contracts.sh
```

The entrypoint creates a complete temporary engine context, installs the versions and checksums
pinned in `config/host.env`, and removes its operator/config/data roots on exit. Its fixtures create
only temporary synthetic peer ledgers, check that plaintext never enters them, decrypt through the
second peer and verify revoke materialization. They do not replace the real SSH
peer/exclusive-handoff check.

The post-quantum peers check (`--check pq-credential-peers`) also downloads the published v0.35.0
bundle at the checksum in `dev/e2e/published-upgrade-baselines.tsv` and runs it as a peer over
loopback OpenSSH. It covers trust refusal in both directions with that release and a new
installation, a restore without `age-pq.txt`, trust order and gossip across three hosts, and two
active peers that synchronize each other at the same time.

If OpenSSH server is installed, a non-privileged loopback gate verifies the real SSH handshake,
temporary host/client keys, strict host-key checking and the framed RPC stream without touching the
system daemon. It also dispatches a native owner `settings.list` query and checks the selected
yard against a distinct persisted setting. The existing adapter registry IDs are local T1 checks.

This closes the OpenSSH transport implementation itself; the two-E2E-VM run remains responsible
for routing, disconnect and exclusive-handoff behavior across a real host boundary.

The same ephemeral server also exercises real credential Git/SSH exchange together with the pinned
age/SOPS binaries.

It verifies reciprocal trust roles, the retained SSH route, signed encrypted sync, remote decrypt,
plaintext isolation and revoke. The two-E2E-VM lane still verifies host identity separation,
failure/reconnect and an exclusive handoff with real consumers.

## GitHub broker

The focused fixture uses a synthetic App key and never mints a real GitHub token. The controller
keeps one exact slot lease while it prepares, reboots, verifies recovery, and cleans up the VM.

```sh
config/profiles/github/tests/e2e/acceptance.sh --slot "$slot"
```

Add `--hermes` to run the broader Hermes profile fixture under the same lease; `--wait 60m`
extends lease acquisition when the pool is busy.

This checks profile defaults, persistent owner service, SSH reconnect, crash recovery, reboot,
explicit disable and preservation of Hermes state. Real GitHub App permissions and token use
still require an operator-configured installation and an authorized sandbox repository.

For complete connection synchronization, run the focused two-owner fixture in one disposable
`subyard-pair` lease:

```sh
bash config/profiles/github/tests/e2e/connection-sync.sh --slot "$slot"
```

It installs the same current-worktree candidate on both owners and checks legacy migration,
real SSH/SOPS exchange of identifiers and PEM, automatic materialization without local ID input,
the installed automatic-sync worker, coherent rotation, revoke and local-only exclusion. A
loopback synthetic issuer verifies the received App ID, installation route and RSA signature;
no real GitHub token is minted. Owner service status and guest isolation are checked through
the actual profile transport.
