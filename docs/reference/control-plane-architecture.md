---
title: Architecture of the CLI and control plane
status: architecture and design constraints
updated: 2026-11-29
note: >
  Current architectural boundaries and accepted design constraints. The implementation guide
  describes shipped interfaces.
---

# Architecture of the CLI and control plane

This reference explains current system boundaries and the decisions that constrain further work.
[Control-plane implementation](../control-plane.md) describes the current components and implemented
interfaces. The production CLI/control plane is a Go engine with narrow Bash physical adapters.
Veranda, the native desktop client, lives in [subyard/veranda](https://github.com/subyard/veranda),
is versioned and released separately and is tested against published Subyard releases. Subyard keeps
the Yard RPC contract [`api/yard-rpc/v1`](../../api/yard-rpc/v1/README.md) and its server.

The runtime layers `L0 host → L1 yard → optional L2 project-env → nested test runtime` and profiles as
an orthogonal axis remain unchanged. A profile describes toolchains, caches, environment and devices
across L1 and/or L2; it is not another runtime layer. See [Workflows](../workflows.md) and
[Profile extensions](../control-plane.md#profile-extensions). This document describes the control plane.

## 1. Architectural decisions

- The product is **Subyard**, and its CLI is **`yard`**. The graphical application's full name is
  **Subyard Veranda**, shortened to **Veranda**. Its positioning is:
  **Veranda - Nice view into every yard.**
- Go owns the Linux owner-side engine, CLI/control plane and official Incus client. Bash owns
  bounded platform integration and safety guards for host/Incus/network/storage/systemd and profile
  hooks.
- Veranda uses versioned Yard RPC. It duplicates neither owner domain logic nor Incus access.
- Each operation has exactly one production implementation path. A compatibility shim may redirect
  a call but owns no business logic.
- Veranda lives in [subyard/veranda](https://github.com/subyard/veranda) with its own version,
  releases and CI, which tests it against published Subyard releases. This repository keeps the
  Yard RPC contract `api/yard-rpc/v1` and its server. The core installer and `yard update` remain
  CLI/engine-only.
- [Client compatibility](decisions-and-glossary.md#veranda-engine-window) is by API: the negotiated
  protocol range is hard admission and capabilities are the runtime gate. Yard RPC versions and
  capabilities form an independent wire contract for typed negotiation, feature gating and
  actionable incompatibility diagnostics.

The shared `Orchestrator` owns policy/confirmation, and core CLI/RPC commands share preparation in
[`internal/cli/prepared_command.go`](../../internal/cli/prepared_command.go). Exact owner plans bind
operation payloads through digest/expiry, single-use execution and native operation steps.
Architectural simplification should consolidate places that independently describe one operation
while preserving identity, confirmation, atomic state and recovery. A language change, daemon or
general workflow framework does not by itself remove that duplication.

The [Rust release-owner evaluation](rust-release-owner-evaluation.md) is stopped.
Go remains the production release-transition owner; the reference branch retains the
evaluation implementation.

## 2. System topology

The owner engine and its clients use the topology below; Veranda's local, remote and
Windows/macOS paths are described in its own repository.

```text
Linux
  yard CLI ──────────────────────────────────┐
  Veranda ── local stdio ─────────────────────┤
  Veranda ── SSH stdio (remote mode) ─────────┤
                                              ├─ Go engine on Linux owner-host
Windows/macOS                                 │    ├─ Incus Go client → Incus Unix socket
  Veranda ── SSH stdio ──────────────────────┘    └─ structured runner → Bash adapters
```

- The Linux CLI can use the local engine or select a remote owner-host. Clients use the same
  owner-side boundary for remote access.
- Windows/macOS clients are designed to be remote-only: they reach a Linux owner-host over SSH and require no
  local Incus, Go engine or privileged helper.
- Local and remote use the same RPC contract; only the transport differs.
- The engine has neither a public TCP API nor a mandatory persistent daemon.

### Domain identity topology

Canonical identity contract (accepted on 2026-07-23):

```text
OwnerHost (L0)
  ├─ ordinary Yard (L1: default/named; owner reached locally or remotely)
  │    └─ Project
  │         └─ optional ProjectEnv (L2)
  └─ profile-owned test Yard (special role, no coding agents)
```

- A yard's identity is the host-scoped pair `(owner-host, yard name)`; the same name on two
  owner-hosts does not identify one yard.
- `default` is an ordinary canonical yard name with an ordinary `yards/default/` registration.
  Yard-scoped commands use it when no selector is supplied; host-wide inventory commands retain
  their documented scope. This is not a separate yard identity or switchable alias.
- The operator sets `OwnerHost.HostID`. The first `yard setup` offers the current hostname as the
  default; Enter accepts it. After setup, this is a stored identity, not a live reference to the OS
  hostname. A later HostID rename is a separate confirmed migration of controller references, not a
  rename of yards.
- A yard has a stable owner-local ID (UUID). A yard rename is an owner-local operation that keeps
  the ID and native addresses; controllers follow it by ID, and the name wins on a conflict.
- `local|remote` and SSH/stdio describe controller-side connection/access, not yard type or identity.
- `YardRuntime`, `YardKind (container|vm)`, `YardInstance` and `YardImage` describe yard runtime but
  do not replace the yard itself.
- `EnvironmentProfile` is an orthogonal contract for dependencies, settings and resources selected
  for a yard; a profile is not a yard, project, project environment or coding agent.
- `yard provision <profile>` enables that profile for the selected yard, reconciles prerequisites
  and installs its toolchain. A dedicated test yard is configured separately; provision does not
  create a companion yard or own the outer test pool's privileged lifecycle.
- A profile-owned test yard has an explicit role/capability `allows_coding_tools=false`, which is not
  inferred from its name. Coding agents do not run there; profile-owned brokers/VMs/resources are
  not agents.
- Controller-side host connections, endpoints, pinned host keys and trust state are separate entities.
  Registering or removing a connection does not create, rename or delete authoritative yards or
  projects on the owner-host.

| Entity | Identity | Owner / source of truth | Runtime representation |
|---|---|---|---|
| `OwnerHost` | operator-owned `HostID`, initial default = hostname | L0 host itself | Linux host + owner-side engine |
| Ordinary `Yard` | `(OwnerHost, yard name)`, including `default` | owner-host yard registry/state | separate L1 Incus instance + `/srv` |
| Profile-owned test yard | owner-host + explicit special role/context | owner-host profile/test registration | privileged companion L1; no coding agents |
| `Project` | `(Yard, project ID)` | selected owner-host/yard registry | workspace and project metadata |
| `ProjectEnv` | `(Project, environment instance)` | selected yard's lifecycle | optional L2 container |
| `EnvironmentProfile` | versioned profile ID | package/registry snapshot | desired dependencies, settings and resources for the selected yard |
| Host connection/trust | `(HostID, connection record)` | Veranda app-local store for GUI; controller config for CLI | pinned SSH trust + transport session |
| Yard runtime/image facts | yard + observed generation | owner-host/Incus | kind, instance, desired/observed image |

## 3. Technology ownership

| Layer | Technology | Owns | Does not own |
|---|---|---|---|
| CLI/control plane | Go | command registry, config/context, state/transactions, cross-yard routing, operation identity/audit, Incus operations/events, credential metadata/revision/trust/assignment/sync decisions, RPC | host-specific implementation details, profile process identity and secret payload |
| System/safety adapters | Bash | fresh-host bootstrap, bounded host `check/plan/apply/verify` mechanics, Incus/storage/network/UFW, mounts/idmap, systemd, destructive guards/rollback, pinned credential tools, protected crypto/materialization, profile/consumer hooks | command registry, cross-yard/credential business policy, RPC |
| Veranda (separate repository) | Rust/gtk4-rs | desktop client over Yard RPC: local/SSH transport, app-local connection/trust store, presentation | Incus, owner state/plans/mutations, domain validation, ledger payload |
| In-yard desired state | Go-owned reconcile + Bash/component hooks | packages/users/files/services in an already created L1 | host/Incus/control plane |

In-yard provisioning uses Go-owned reconciliation with Bash/component hooks, rather than an
Ansible backend; see [decision 47](decisions-and-glossary.md#decision-47).

## 4. Control-plane composition

### Current entrypoint and retained Bash boundary

`bin/yard` launches the Go engine from `.build/yard` or a verified release runtime. Go owns
command/context/state, routing and stage order. `scripts/NN-*.sh`, install/lifecycle leaves and
profile hooks remain physical adapters.

The exact current map and stable interfaces are in [Control-plane implementation](../control-plane.md).
Keeping host guards in shell does not grant shell authority to select workflows, request consent
again or calculate desired selection.

### Internal Go engine boundaries

```text
presentation
  ├─ CLI
  └─ RPC stdio
        ↓
application
  ├─ use cases / orchestration
  ├─ domain routing + operation correlation
  └─ operation lifecycle
        ↓
domain
  ├─ yard/project identity and resolution
  ├─ state transitions and invariants
  └─ typed errors/events
        ↓
consumer-owned ports
  ├─ Incus
  ├─ ProjectStore / status facts
  ├─ CredentialMetadataReader / CredentialStatusReader / CredentialCrypto
  ├─ Clock / IDSource
  ├─ Prompter / AuditSink / EventSink
  ├─ AdapterRunner
  └─ RemoteTransport
        ↓
production adapters                 test adapters
  ├─ official Incus Go client         ├─ fake Incus REST/WebSocket
  ├─ OS filesystem/clock/exec         ├─ sandbox/in-memory state
  ├─ SSH                              ├─ manual clock/IDs/backoff
  └─ structured Bash runner           └─ scripted exec/SSH/prompt/audit
```

Dependencies should point towards consumer-owned ports. Domain/application policy must not depend
on the Incus client, `os/exec`, SSH or the host filesystem. Production packages must not import
`internal/testkit`. These are architectural constraints; the current package map is maintained in
[Control-plane implementation](../control-plane.md#implementation-map).

## 5. Required contracts

### Commands and context

- The command manifest contains the canonical name, aliases, handler, read-only/mutating status,
  execution plane, help, verbs/options and completion provider. It is the sole source of truth for
  dispatch, `--list`, help and completions.
- Configuration is loaded explicitly once with compatible precedence; the result is a normalized,
  immutable context. Pure libraries neither read nor mutate ambient globals.

### State and reconciliation

- The project store, cross-yard resolver, yard metadata and remote cache are separate. Schema/version
  and migration policy are explicit; writes are atomic.
- The Go-owned reconciler orders stages, builds a plan and invokes `check → apply → verify` through
  the stage runner. The top-level prompt belongs to the Go orchestrator. A stage adapter receives
  validated context and performs bounded physical checks/mutations; a Bash leaf has no second planner.
- The operation ID connects plan, confirmation, apply, verify, progress, cancellation and audit.

### Credential control plane

- One host-scoped ledger serves yard contexts as consumer/assignment targets. It is not part of
  project/yard state, is not mounted wholesale into L1 and is not included in a generic RPC snapshot.
- The domain owns the immutable revision DAG, signature/trust decisions, merge/conflict,
  revoke/tombstone, assignment epoch and sync scheduling. SOPS/age/Git/SSH, identity permissions,
  systemd timers and atomic consumer materialization are accessible only through narrow ports/adapters.
- The engine and clients see credential IDs and redacted metadata/head/assignment/sync status, never
  values. Secret-bearing add/import/rotate accept payloads only locally on the owner-host through
  protected stdin/FD/file handles; initial RPC neither carries secret payloads nor exposes remote
  ingestion APIs.
- The local-only ledger is physically separate and never exported. Exclusive handoff and staging
  start retain fail-closed authority/freshness checks; `remote add` or project sync do not implicitly
  establish peer trust.

### Adapter and safety boundary

- New Go-owned operations pass shell adapters only schema-validated structured input with an
  allowlist. Existing host reconcile/profile adapters receive one Go-validated context snapshot
  and operation ID; their typed stage/resource registry remains the sole production path. Machine
  results, human diagnostics/stderr and secrets use separate channels.
- Structured metadata contains only opaque credential references. Secret payloads are not serialized
  into JSON envelopes/RPC/events/audit and reach adapters only through a separate protected input channel.
- Domain commands do not construct `incus`/`ssh` quoting or know absolute platform paths.
- The Incus adapter returns authoritative effective configuration from `ExpandedConfig` and raw
  local configuration separately from `Config`; application decisions do not manually reproduce
  profile/local precedence. Incus normalizes an empty local value into an absent raw key with profile
  fallback. Config writers merge only owned metadata and preserve unrelated local keys.
- Before host mutation, Go-owned typed assessment and the central impact resolver choose `never`,
  `Proceed? [Y/n]` for reversible/reproducible changes, or `Proceed? [y/N]` for irreversible loss that
  is difficult to recover. The Bash safety adapter has no second prompt and rechecks destructive
  ownership guards fail closed. Before the top-level prompt, sudo, target mutation, lease acquisition
  and secret transfer are forbidden. `--yes` supplies automation/orchestrator consent only and
  bypasses neither guards nor verification.
- Secrets do not travel through argv, logs, diffs or unbounded context; temporary files have minimal
  permissions and cleanup.

### RPC and events

- `yard rpc --stdio` uses framed JSON, handshake/version negotiation, capability discovery, typed
  requests/responses/errors, operation IDs and deadlines/cancellation.
- Human CLI stdout is not an API. RPC frames, diagnostics/stderr and audit are separate channels.
- The server returns a complete `system.snapshot`/`system.resync` with a revision, then continues one
  session-wide ordered event stream. The client tracks sequences/revisions: a gap, restart or
  reconnect makes its state `stale` and requires a new complete `system.resync`.
- Backpressure is bounded; a slow client blocks neither the Incus listener nor operation completion.
- Local processes and SSH run the same command: `yard rpc --stdio`.

## 6. Testability inside a yard

An ordinary unprivileged L1 yard can run the host-free checks without the host Incus socket, root,
host systemd/UFW/NetworkManager or an external SSH owner. Port boundaries keep engine failure paths
testable there; physical acceptance remains separate. The [testing guide](../testing.md) defines the
current check selection and execution policy.

### Test ports, not a test mode

- Introduce interfaces only at side-effect boundaries. Do not wrap pure logic in interfaces solely
  for mockability.
- Production/test adapters implement the same consumer-owned ports. Domain logic has no `if test`
  branches or general `YARD_TEST_MODE` that disables guards or changes control flow.
- Product-owned paths arrive through validated `RuntimePaths`; tests isolate their filesystem roots
  in temporary directories. Fixture conventions follow the
  [testing guide](../testing.md#keep-tests-proportional), including `testkit.TempDir` for private roots
  and `testkit.WriteFile` for exact file modes.
- Clock, IDs, randomness and retry/backoff are controllable so timeout/cancellation/crash/reconnect
  can be checked deterministically without `sleep`.
- Substitute platform facts and profile process identity at their owner's boundary: KVM uses a
  fact seam, and process probe/kill uses the shared user-scoped argv-anchored predicate. Arbitrary
  host devices/processes are not test inputs.
- A fake models the observable contract rather than copying business logic. Run a shared conformance
  suite against fake and production adapters wherever production is safe in temp/loopback.

### Yard-safe test layers

1. Pure unit/property/fuzz: parsing, validation, planning, state transitions, routing, retries,
   redaction and protocol codecs.
2. Port conformance: in-memory/scripted adapters and safe production adapters.
3. Process integration: a real built `yard` with temporary XDG/HOME/runtime directories;
   stdout/stderr, exit codes, signals, cancellation, atomic writes and path bounds.
4. Fake Incus integration: a local Unix/HTTP server implementing the required subset of REST and
   WebSocket events; the real official Go client checks API extensions, async operations, errors,
   disconnects, event gaps and backpressure.
5. RPC/transport integration: local stdio and scripted SSH; handshake, framing, incompatible versions,
   disconnect/reconnect/resync and multiple clients.
6. Shell adapter contract: the same `check/plan/apply/verify` flow through temporary directories and
   fake binaries in `PATH`, without disabling safety logic.
7. Credential conformance: fake metadata readers/crypto and concrete credential-runtime adapters on
   temporary roots check revision DAGs, safe merge, tamper quarantine, the local-only boundary,
   assignment freshness and redaction; production tests use only synthetic payloads.

### Minimal real-host lane

Only a real owner-host can prove:

- Incus containers/VMs, storage, idmap/mounts and kernel/network namespaces;
- NetworkManager/UFW/systemd integration, reboot/resume and preservation of connectivity by host guards;
- pinned SOPS/age installation, host identity permissions, systemd credential timers and real SSH peers;
- the real SSH host-key/agent path between machines for remote yards;
- installed-binary packaging/upgrade/rollback and compatibility with supported Incus versions.

Physical acceptance should reuse the yard-safe conformance expectations rather than reimplementing
orchestration. Use the [VM guide](../test-vms.md) and [real-host acceptance guide](../real-host-acceptance.md)
for current ownership, execution and release requirements.

## 7. Yard RPC clients

Veranda and other clients live outside this repository; see
[subyard/veranda](https://github.com/subyard/veranda) for the desktop client's architecture,
resource budgets and delivery. The engine side of the boundary is fixed here:

- Clients use only the [versioned RPC contract](../control-plane.md#rpc) published in
  [`api/yard-rpc/v1`](../../api/yard-rpc/v1/README.md). They contain no owner domain rules, do not
  parse human CLI output and get no direct Incus or host shell access.
- Owner-mutating clients show the server-side plan and confirm the exact operation payload;
  authoritative validation and results remain with the engine.
- The profile projection uses current shipped profiles and owner-side selection/provision semantics.
  Selection changes only through an owner exact plan; `Applied` comes only from an actual owner check.
- Incompatible RPC/profile schemas or missing required capabilities are refused before the
  corresponding mutations, with actionable diagnostics. There is no automatic conversion or fallback
  through human CLI output.
- The Go engine does not import client implementation types, and no shared runtime/library is
  introduced between the engine and a client. Contract changes require engine conformance coverage
  (`TestYardRPCGoldenFrames` and the schema checks).

## 8. Performance, reliability and delivery

### 8.1. Reliability and delivery

- No permanent polling or background process without a demonstrated need.
- One `vMAJOR.MINOR.PATCH` tag publishes the self-contained Yard runtime artifacts. Veranda is
  released from its own repository with its own version.
- `subyard-install.sh` and `yard update` retain their CLI/engine-only contract. Veranda installs and
  updates separately.
- RPC protocol versions change independently of product SemVer; capabilities extend the additive
  surface. A client refuses an engine outside its protocol range or without a required capability
  (see [client compatibility](decisions-and-glossary.md#veranda-engine-window)), and may refuse one
  below its minimum `contractRevision`, naming the outdated side; there is no upper revision bound.
- Current RPC v1 remains `min=1,max=1`; there is no requirement to implement a multi-version RPC
  server in advance. Decide whether a transitional v1+v2 release is needed at the first actual
  breaking wire change.
- Update/rollback support explicit config/state migration. Rollback means the previous release,
  not two production implementations in one version.

Release transitions are owned by
[`internal/releasetransition`](../../internal/releasetransition), with compiled typed capabilities selected
by [`config/release-transition.json`](../../config/release-transition.json). Completed one-time migrations
are durable history and never reopen to repair later drift. Separate activation/repair reconciliation
converges runtime resources without changing migration history. Protected evidence, authorization
binding, durable checkpoints and verified forward recovery preserve the host and operator-owned state.
The [release migration contract](../control-plane.md#release-migrations) describes current supported
legacy compatibility and recovery cases; the
[resumable release transition design](resumable-release-transition-design.md) explains the decisions.

## 9. When `yardd` is needed

A persistent Yard daemon is not required by the current architecture. Introduce one only after a
separate decision establishes at least one of these scenarios:

- notifications while no client is connected;
- schedules;
- operations that must survive all clients disconnecting;
- a shared queue/lease for multiple clients.

Even then, `yardd` implements the same versioned Yard RPC and gives clients no direct Incus or host
shell access.

This gate concerns Yard engine operations. A long agent turn on provisioned `opencode serve`,
Codex app-server or another vendor server inside L1 is not a Yard operation and does not by itself
require `yardd`: the agent server/client retains session lifecycle, and Subyard supplies only server
provisioning and a connection descriptor. Client/transport disconnect must not cancel an active turn;
the agent server continues until it needs operator input, then waits without automatically granting
approval. Reconnection returns to the same session and shows accumulated results or pending requests;
explicit cancellation remains separate. This initial disconnect contract assumes that the agent
server, yard and owner-host keep running; it does not promise restart-safe execution or failover.
Agent transcripts, turns, questions and approvals remain with the agent server/client rather than
being added to Yard RPC or its clients. For SSH access guidance, see
[SSH agent transport](../ssh-agent.md).

## 10. Related documents

- [Control-plane implementation](../control-plane.md) records current components and interfaces.
- [Decisions and glossary](decisions-and-glossary.md) records current accepted decisions and terminology.
- [Resumable release transition design](resumable-release-transition-design.md) describes the release
  activation and recovery design in detail.

Persistent configuration authoring validates prospective logical overlays through the existing loader
and binds actual source/profile/asset reads before CAS publication. The bounded early alias-repair
operation uses the same prospective resolver and writer guards, with release shared lock before the
configuration lock. Its independent protected metadata proof reads the existing store grammar,
seals/assets, links, authoritative history and recovery closure; it never observes historical native
outputs or executes an old unfinished transaction. A completed predecessor binding enters an ordinary
new candidate plan and is rechecked by the existing engine under its release lock. Source-only success
means schema-valid source; readiness and changed-input original-owner recovery have separate consent.
