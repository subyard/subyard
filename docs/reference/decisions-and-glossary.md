---
title: Decisions, assumptions, and glossary
status: living
updated: 2026-10-07
note: Current accepted contracts, rationale, and explicit implementation limits.
---

# Decisions, assumptions, and glossary

This reference records current accepted decisions and their rationale. The [CLI
reference](../cli-reference.md), [configuration guide](../configuration.md), [control
plane](../control-plane.md), and owning profile guides describe operational behavior. Proposed
work is identified explicitly; accepted direction does not imply completed implementation or
acceptance. Superseded alternatives and execution reports belong in Git history.

<a id="subyard-model"></a>

## Product model and trust boundary

Subyard provides reusable development isolation, protecting personal data and the host from
mistakes by autonomous coding tools. It is not inherently a production application platform.
Coding tools and environment profiles are independent: Codex, Claude, OpenCode, and pi are
tools; Android describes a codebase and its environment requirements.

The trust boundary is the host. Agents are trusted peers of one operator and may intentionally
use that operator's subscription. Subyard does not promise to hide supplied credentials from all
code inside their receiving environment. System containers protect against accidental host
damage but share the kernel; malicious kernel escape is outside that boundary. Explicit VM yards
provide a separate kernel and stronger isolation, with independently verified virtiofs, network
transport, and nested virtualization.

Autonomous local editing/build/testing is compatible with explicit approval for outward
publication. Commit/push prompts are coding-tool policy, not a hard credential boundary. App
installation tokens can carry write permissions; the yard boundary alone does not prevent push.
Pi has no equivalent native permission mechanism and relies on instructions. Diagnostics must
distinguish verified rules from unverified enforcement.

File modes protect secrets, keys, other users' data and root-owned policy or executables; those
checks stay strict. Elsewhere the owner is the boundary: Subyard's own broader single-link file
or directory is narrowed in place (`safefs.RepairMode`, Python `safefs.repair_mode`), a narrower
mode is kept unless it marks a sealed or retired state, and group ownership is not compared.
Only what the repair cannot change (another owner, a symlink, extra hard links, group or other
write on root policy) is refused.

<a id="entities-and-layers"></a>

## Entities, layers, and identity

The domain map is `OwnerHost → Yard → Project → optional ProjectEnv`. Profiles are
configuration, not virtualization layers. Coding sessions/turns/transcripts/questions/approvals
belong to their upstream client/server and are never aggregated by Yard RPC, status, or Veranda.

| Layer | Boundary and ownership |
| --- | --- |
| L0 | Physical owner host, Incus, host networking and guards |
| L1 | Incus yard; guest userspace, persistence, unioned profile capabilities |
| L2 | Project Docker environment, selected profile/image/workspace; user starts coding tools |
| L3 | Optional runtime created by code under test, such as rootless Docker sandboxes |

Workloads use only the necessary prefix: L1 self-development need not create L2, and ordinary L2
work need not create L3. People enter L1 through SSH or L2 through container attachment; tests
create L3 programmatically. Multiple yards are independent L1 instances on one owner.

`YardRef = HostID + YardName`; input is a `YardSelector`. `AccessKind` is local/remote;
`YardKind` is container/VM. SSH endpoints/aliases, instance names, and images are not yard
identity. `EnvironmentProfile` and `CodingToolIntegration` are distinct many-to-many yard
relationships; projects select environment profiles. Public tool noun is `integration`, key
`CODING_TOOL_INTEGRATIONS`. L1 `YARD_IMAGE`/fallback differs from L2 `PROJECT_ENV_BASE_IMAGE`;
desired `YardImageRef` differs from observed `ResolvedYardImage`.

`default` is an ordinary canonical yard with registration/settings under `yards/default/`, not a
special settings scope, inheritance from default into other yards, or a switchable default role.
Selector defaults are command-specific: unselected status reports host-wide inventory. There is
no global sticky context.

Project selectors are `<project>/<yard>/<HostID>`, shortened to `<project>/<HostID>` for
default. Short names resolve only uniquely; ambiguity fails with canonical suggestions.
Yard-only selection is `<HostID>/<yard>`. Technical transport details belong to explicit
verbose/JSON output, not minimal human identity tables.

<a id="per-yard-record-keys"></a>

### Per-yard record keys

New per-yard records live inside `yards/<name>/` or are keyed by a stable yard ID, never in a new
name-keyed store beside it. Existing name-keyed stores (Incus markers, network policy, credential
ledger, resource endpoints, profile state, guest facts, controller routes) are re-keyed only when
their schema changes for another reason. Native Incus, volume and SSH names stay pinned at
creation. A yard rename can then be a directory move plus pointers.

A yard's stable ID is a lowercase UUID in `yards/<name>/identity.json`; yard names of that form
are refused. Stores move to ID keys over two releases so that each release can roll back to the
previous one without a reverse step. The first release records IDs, adds the
`user.subyard.yard_id` marker and teaches every reader both forms while writers keep names; the
next one rewrites the stores by ID.

<a id="host-identity-and-trust"></a>

## Host identity and controller trust

HostID is operator-controlled; initial hostname is a default snapshot, never a continuing
authority. Explicit owner rename atomically changes persisted HostID without renaming yards,
storage, or Incus resources. On authenticated refresh, registered controllers migrate registry,
cached inventory, ownership/routing references, and transport metadata without another prompt.

Continuity requires the pinned concrete SSH server public key, not endpoint equality or a
caller-set authenticated boolean. Refresh uses managed known_hosts and strict host-key checking.
Collision fails before mutation; no stale HostID alias remains. Changed key produces integrity
failure without migration. Explicit host repair displays old/new fingerprints/IDs and the exact
plan, then may transactionally accept changed key and rename after consent. OpenSSH
aliases/ProxyJump/ProxyCommand work only when a concrete accepted key can be obtained. No extra
Subyard identity/signing key is required for this continuity contract.

Host add commits connection/trust/cache together. Host remove changes controller state only and
rejects live project references; it never removes owner resources. Controllers register owners,
not local alias copies of their actual yards/projects. Remote lifecycle/data-plane operations
run on owner; controller receives neither Incus/root authority nor owner project-state
authority.

<a id="project-identity-and-transport"></a>

## Project identity, transport, and visibility

New records use `ProjectID == Name`: canonical ASCII SafeID, at most 50 bytes, unique
case-insensitively within host/yard. Automatic collision allocation uses numeric suffixes;
explicit invalid/colliding names fail. Workspace is `/srv/workspaces/<ProjectID>/src`, without a
second public hash identity. Source fingerprints remain provenance. Existing legacy hash-bearing
IDs/paths remain stable; owner store outranks workspace metadata and crash-safe normalization
resolves legacy duplicate records.

Admission is a durable owner reservation. It includes records, active reservations, and
physically retained workspace names. Each completed sync invocation creates a fresh independent
snapshot of the same source; same-operation unfinished retries are idempotent. Retained/partial
copies are never overwritten. An approved automatic-name plan may allocate the next available
suffix concurrently, while explicit names remain exact/stale-guarded. Repeat bind retains
identity; duplicate clone URL fails. Multiple sync copies make their common source-path
lifecycle selector ambiguous: choose the copy's name/ID. Exact stored HostPath drives routing;
technical consumers use injective encoding when needed rather than another project ID.

Default sync copies into yard; Git clone is another transport. Explicit host bind independently
authorizes an arbitrary host folder, warns about weakened encapsulation, and appears as a
security warning. Machine-local host paths never enter portable committed project configuration.
Owner-local mappings may differ across machines.

An L2 environment mounts only its own workspace, not neighboring projects. Filesystem visibility
is independent of network egress/remote-yard access. Separate networks and absence of
cross-workspace mounts add defense in depth. Shared dependency caches are deliberate, subject to
each tool's concurrency contract.

Aggregate list/yards/status reports all configured local and registered remote yards, including
not-created runtime. Unreachable owners yield stale snapshots with age or unavailable entries;
expected unavailability does not make an aggregate report fail. Identity/integrity violations
do. Explicit selection scopes detailed status; RPC status remains one context. Size uses
cache-first bounded stale-while-refresh because Incus disk state is not consistently
authoritative for managed volumes. Profile readiness and the security verdict reach the summary from per-yard
snapshots keyed by yard ID: a snapshot is current only while the inputs it was observed against
(engine, boot, instance, power and change counters) still hold, and any command starts one detached
refresh when its yard's snapshot is not current. Triggers only speed up the refresh; they never make
a snapshot current.

<a id="host-safety-and-lifecycle"></a>

## Host safety and yard lifecycle

System containers are default; VM is explicit opt-in. Yard OS/toolchain and project images are
independent. CPU/RAM limits are opt-in, not mandatory defaults. Pool/persistent data live on the
home-volume storage root rather than assuming free root-filesystem space. Host Docker is
unnecessary, but existing host Docker must coexist safely. Only the operator's main host account
receives Incus-admin authority, which is effectively host root.

Docker runs inside yard. Neither host nor yard Docker sockets enter L2. Yard scripts
create/manage environments; tests needing Docker get an independent nested rootless runtime with
private data-root. Namespace/UID separation reduces peer access but cannot hide credentials from
code deliberately receiving them.

Idmapped mounts are preferred; emergency ACL fallback is only for unsupported filesystems. Incus
restricted disk-path enforcement conflicts with shifted mounts, so tooling constrains managed
mounts to per-yard host base instead. Explicit bind has separate operator authority. Never infer
that agents can change Incus device configuration.

Host NetworkManager must leave managed bridges/veth/tap devices unmanaged. Match type/driver as
well as interface naming and verify effective configuration; guards must precede instance
creation/start and rerun during setup. The guard is a self-contained `[device-subyard]` section
with `managed=0` for veths, Incus `tap` devices and checked yard bridges. It never writes
the administrator's `unmanaged-devices` or `no-auto-default` lists and
reads them only for migration safety. A managed device selected by `unmanaged-devices` refuses
migration. `no-auto-default` is notice-only: explicit persisted profiles remain safe, and Subyard
does not inspect whether the active connection is generated. For a selected device relying on an
automatic connection, create an explicit profile before rebooting. Subyard never reloads or
restarts NetworkManager, and no yard starts until NetworkManager has provably read the guard: a persistent record ties the
guard's static content to the boot that wrote it, and only a later boot (or NetworkManager being
inactive across the write) proves the read. On a host where it runs, the first init and a
migration without evidence wait for one host reboot. The record binds only the guard file and
trusts systemd's view of NetworkManager: an administrator who restarts NetworkManager on a
different configuration and then restores the files on disk (a swapped `conf.d`, a temporary
higher-priority file) is outside what it can detect, so reboot after such changes. Setup checks the
selected bridge against the Incus-managed bridge inventory. The drop-in also protects bridges from
owned Incus projects and managed yard instances, including stopped yards, that pass the same
check. NetworkManager reads those rules at startup. Setup removes foreign bridge names from older
drop-ins and pins only the selected yard bridge live. Existing per-device unmanaged overrides stay
in place because previous versions did not record which overrides Subyard set. Foreign bridges
without an override follow the administrator's configuration when NetworkManager next reads it.
A guard written by a released version is rewritten during update, refusing while NetworkManager
provably manages a device the administrator's list marks unmanaged; the host then reboots once.
Bridge-scoped DHCP/DNS and forwarding rules coexist with UFW/host Docker, without broad host
input openings or hardcoded subnets. Package installation/upgrade and networking must be
reproducible through product reconciliation, not unexplained manual host repair. Install
optional dependencies only at the point of need, through detect/advise/offer.

Init is idempotent/resumable ordered check/plan/apply/verify. Desired configuration converges
add/update/remove, rather than merely adding. Potentially disruptive yard changes appear in the
assessed plan before consent. Host safety checks remain fail closed. Internal numbered scripts
are not additional public lifecycle commands.

Outer Incus autostart remains false. The host boot reconciler waits for Incus/network, verifies
effective network guards/routes, starts local desired-running yards sequentially, and rechecks
routes after each. Fresh default/test-VM yards initially desire running; other named yards
stopped. Thereafter explicit desired state survives reboot/update for every yard; legacy
unmanaged instances import observed power. Remote owners restore their own yards. Inner broker
VMs never autostart and wait for acquire.

Subyard restarts an existing yard on the operator's behalf only when Incus left a VM yard with
desired power running stopped at a guest-initiated reboot (an Incus 6.0 defect that loses the
restart of a VM marked `volatile.vm.needs_reset`). A host watcher that runs with Incus starts it
again through the boot start, driven by Incus events rather than a timer, at most three times in
a row; see [the guest reboot loss](../control-plane.md#release-migrations).

VM yards are headless: a fixed owner `raw.qemu.conf` removes the emulated GPU, which slowed boot
and shutdown and never rendered with host hardware. Incus refuses that key on a running VM, so
existing VMs change lazily at their next product start rather than through a migration restart;
the readiness state is a diagnostic, not drift. Foreign raw QEMU configuration refuses and is
never overwritten. Only the serial console remains; see
[VM capabilities](../control-plane.md#dedicated-profiles-and-vm-capabilities).

Rollback refuses installed headless-plus-reporting VM values unless the retained release's bound command manifest proves headless reader support through `_vm-start-policy`.
Host-reboot restoration and hard-cleanup recovery (starts and recreation) preserve reporting VM values because they bypass admission; recreation uses reporting-only, and headless conversion waits for an admitted yard-command start so hard cleanup remains a recovery route for an authorized rollback.

Teardown removes only selected/proven owned resources. Delete instance/veth before bridge, empty
owned project before deleting it, remove network guard only after bridge absence, and backing
data only after pool absence. Authoritative failed observations are not absence. Nested/source
teardown cannot delete outer data or interrupt outer SSH/VS Code: nonempty shared roots survive,
and ambiguous/custom/symlink paths remain with diagnostics. Controller-local workspace
descriptors avoid agent-writable-home lifecycle dependencies.

Generic backup/restore remains an unfinished product capability. Instance backup is not
whole-yard backup: custom persistent volumes need one coordinated restore contract. Host binds,
credentials, and machine-local settings are outside automatic capture. Data-bearing destructive
operations need the owning backup/consent policy; do not promise unimplemented commands.

<a id="settings-and-configuration"></a>

## Settings and effective configuration

Local yards, including the implicit `default`, cannot share a project/instance pair
or a project/`SRV_VOLUME` pair. Refusals identify all known collisions,
address sources and already known marker owners. Host/shared values of `INCUS_PROJECT`,
`YARD_INSTANCE_NAME`, `SSH_HOST`, `SRV_VOLUME`, `HOST_BASE` and `RESTRICTED_DISK_PATHS`
retain their existing inheritance. Operators configure a new named yard's addresses at
yard scope for the non-owner when host values conflict. No automatic address change, rename, move,
deletion or ownership claim repairs a collision.

Immutable shipped defaults, typed persistent Subyard settings, and temporary command overrides
combine into effective configuration. One catalog owns types, scopes, syncability,
merge/application mode, and domain ownership for scalar/file settings. Shared, host, and yard
scopes are typed; unknown ambient environment is not settings. Secret values are always
redacted.

Local-first behavior is authoritative: writers save locally by default or with `--local`;
`--git` saves only the selected setting and immediately commits/pushes. All local scopes outrank
Git scopes; explicit empty is present, not absence. Offline Git fallback is separate under
`.sync/settings/`. Registration alone cannot prevent local profile enablement. Sync push
transports already committed checkout content and never exports local overrides.

Git checkout is transport/versioning, separate from live configuration. Sync has no background
fetch/pull/push. It does not perform merge/rebase/stash/reset/conflict resolution/force.
Dirty/detached/diverged/no-upstream/changed-origin/pending-transaction states fail closed.
Only explicit `sync pull --set-aside` moves a dirty or diverged checkout to the shared version. It
first stores local commits and uncommitted files under `refs/set-aside/<date>`, outside branches and
tags, so ordinary pushes and clones never carry it; Subyard never deletes it.
Authentication belongs to owner operator account, never yard/controller. Source record pins
checkout/origin identity and sanitizes diagnostics. Remote sync runs on owner.

Only catalog-known syncable nonsecret shared/selected-host settings are versioned. Host
enrollment is local, not implied by a Git directory. Missing shared/host subtree means empty
overlay; file-only host directories need not have scalar file, while an existing yard
registration does. Removing a subtree removes only prior managed paths after
ownership/digest/drift/in-use checks. Projects, desired power, observations, trust, secrets,
generated consumers, data home, support tools, and recovery/ownership records are never sync
payload.

Operator configuration is forward compatible. In operator scopes and the Git source, a setting
name, a selected profile or integration, or a file setting this release does not know, such as one
a newer release added, is ignored and reported as configuration state instead of refused, so a
rollback, or a host on an older release sharing Git settings, needs no `config unset`. The
integration applied snapshot reads only the names this release defines. Names are shown, values
never; the secret checks still apply. Shipped defaults, yard templates, typed records and
authoring commands stay strict, so `config set` still refuses a typo; an unknown profile is the
exception and is dropped in every scope. A new setting is therefore additive: its absence keeps
the previous behavior, and it must not change how an existing setting's value is read, widen an
existing setting's scopes or syncability, or restrict a default that an older release grants. A
rename, including an alias-only one where operators write the new name, follows the same rule: it
needs a settings migration that keeps the former assignment readable, or a rollback boundary.
Only a profile setting is gated: one dropped since the latest published release needs a declared rename
([published profile settings](../control-plane.md#declared-rollback-boundaries)). A new
value of an existing setting is not additive either, except an unknown profile or integration in a
selection list, which is dropped. A new integration-init setting stays out of the applied snapshot
at its default.

Configuration root is a storage root, not one undifferentiated settings object: it also holds
secret inputs, consumers, encrypted ledger, project state, and tools. Use precise terms; avoid
ambiguous operator/private/machine config. Show/fields/paths distinguish effective values, typed
contract, and storage roles; status/apply refers to materialized file consumers. See
[Configuration](../configuration.md) for exact current syntax and precedence.

<a id="per-yard-coding-tool-selection-2026-09-20"></a>

## Per-yard coding-tool selection and artifact ownership

Every yard initializes without mandatory tool parameters. Default/named yards inherit active
profile/settings selection; shipped fallback is `claude codex pi`, and OpenCode is opt-in. Init does
not materialize inherited values or empty a fresh named yard. Remote access reaches owner
authority; controller discovery never changes selection.

Requested set uses replacement semantics: unset inherits, explicit empty does not; legacy none
normalizes to empty. Dependency closure is separate, with reasons/provenance. Disabling a
required dependency fails rather than silently cascading. Special validated
`allows_coding_tools=false` suppresses inherited tools to empty and rejects forbidden explicit
requests; it is a capability, never a branch on a concrete profile name.

Enable/disable requires an existing running yard with ready prerequisites, rechecked before
apply. Missing/stopped yard fails before consent/writes with nonzero diagnostic, never automatic
startup. One integration-only Go reconcile shares full-init helpers; services/proxies/project
hooks belong to its exact plan. No second orchestrator or offline-maintenance startup. After
consent desired is persisted; failed reconcile retains desired plus
pending/conflict/error/nonzero so repetition resumes. No-op requires both desired equality and
converged runtime; no global rollback of every package/service is promised. Pairing is separate,
never automatic on enable or persisted in audit/config/RPC. Destructive purge is
separate/deferred.

The `uid:uid` owner and group of files installed for agents is a contract; see
[agent file ownership](../control-plane.md#agent-file-ownership).

Status uses one domain query for requested/effective sets, dependency reasons, provenance, and
observed readiness, distinguishing unset/empty/unknown. Reads never mutate or disclose auth.
Existing init preserves inheritance and canonicalizes only explicit local legacy selection,
never inferring desired from installed binaries or bulk scanning yards.

Structured-file ownership removes only proven unchanged owned JSON/TOML fields, retaining
foreign fields/document/auth/history. Other artifacts have a small root-owned versioned observed
inventory, not another desired database. Missing/corrupt/drifted evidence preserves data with
conflict, never claims success. Retirement of an applied JSON/TOML document whose owned fields
changed, or that is missing, is the exception: it releases ownership and leaves the document
byte-for-byte unchanged (or absent), with a notice counting the retained fields, so a disabled
integration cannot wedge the yard. Stop proven service before removing wiring; preserve explicit
links, session targets, unmanaged binaries, credentials, and user CLI sessions. Special
test-role proven cleanup is a stated preservation exception, but unknown artifacts block a
clean-state claim.

Known shared dispatcher/hook-list adoption is narrow: exact desired or known published
predecessor bytes, expected root ownership/modes, protected symlink-free ancestors. Legacy
first-init adoption offers exact paths and rechecks bytes/targets/config/metadata after consent;
present equality means management from now, never proof of historical ownership. Persistence
link UID and group-name-resolved GID are checked independently; plain-file numeric ownership
follows prior writer.

JSON adoption can reconstruct old owned template values and protected semantic digest, but
adoption is distinct from convergence to new defaults. TOML schema 1 uses raw SHA and requires
trusted historical shipped template, owned pointer/kind set, and matching current managed
values; comments alone are not owned drift. Owning integrations retain historical assets, core
stays generic. Status/enable/disable do not adopt unknown ownership. Release checks this before
refreshing config, with durable desired scope and same reconciler for recovery. Retained schema
1 baseline remains exact; protected companion retirement proof under the same lock is necessary
for removal. Receipt-only restoration preserves document/baseline bytes, never rewrites
release/journal.

Rationale: [controller desired/observed
separation](https://kubernetes.io/docs/concepts/architecture/controller/), [preserving user
configuration](https://www.debian.org/doc/debian-policy/ch-files.html#configuration-files),
[executing reviewed
plans](https://developer.hashicorp.com/terraform/cli/commands/apply#saved-plan-mode), and [one
declarative authority](https://fluxcd.io/flux/faq/#why-are-kubectl-edits-rolled-back-by-flux).
These are references, not dependencies.

<a id="operation-plans-and-confirmation"></a>

## Operation plans and confirmation

`internal/command/table.go` is the single metadata source for aliases/visibility/remote
policy/effects/help/completion/options/verbs; `config/commands.registry` is generated from it. One Go handler-family resolver and
prepared-command pipeline owns canonical args/context/typed state/plan/execute/cleanup. CLI and
RPC share prepare/execute; direct boundary owns preview/prompt/audit, RPC bounded single-use
storage and wire errors. New public mutating commands enter this pipeline or have an explicit
dedicated non-RPC reason. Sessions and generic profile resources retain their own workflows; a
credential value and a pairing link use the protected-input stream. No plugin framework/reflection/generic DAG/second command allowlist
is needed.

Policy follows actual effect, blast radius, and recovery: exactly never, prompt-default-yes, or
prompt-default-no. Reads/navigation/session entry/bounded operational writes/no-op need no
prompt. Important changes with inverse/rollback/simple recreation default yes; irreversible
meaningful-state loss without simple recovery defaults no. Missing/unknown/contradictory
metadata fails closed. Required sequence is read-only assessment/plan → one prompt → apply/sudo
→ verify. No pre-consent target mutation/lease/secret transfer. Explicit automation consent
answers only prompt, never stale/destructive guards or verification. The root password is typed at the
operator's terminal or into a local RPC client's `sudo` askpass program, and Subyard never reads it; only
the client of `yard rpc --root-password` sends it, for one confirmed operation. Empty Enter accepts yes
only on interactive TTY; EOF/non-TTY without explicit consent rejects. Root reexec follows
consent and never repeats it; profile handlers do not add child prompts.
A repeated command finishes an interrupted one. Consent binds identity, scope and desired state. A fact
the operation itself changes compares as the value the plan saw or the value it wants
(`domain.CheckOperationSteps`, or an observed or desired fingerprint); a fact that Incus, systemd or the
kernel changes, such as a unit's active state, is not compared. A recovery record never stores the earlier
value of a fact its own operation writes, except to restore it. Data that a command deletes stays bound exactly.
An update lists each pending disk-/tmp restart before this confirmation, including session,
process and connection loss, `/tmp` reset and persistent-data retention. `--yes` prints the
same list and answers the one prompt; stopped yards are not booted by update. That consent is
the operator's decision to interrupt connected sessions: the stop guard still fences and reports
them but does not refuse.
The update prompt keeps the action's default,
because a superseded controller validates a release plan's recovery class against its own registry.
A profile runtime's stated restart consequence follows the same rule. For a stopped pending yard, run
`yard -Y NAME start`, then `yard migrate` to repair deferred runtimes.
An update interrupted under a released owner retains that owner's confirmation rules.

`OperationPlan` is a cloned preview/wire value; its `Confirmed` field does not grant execution.
The prepared command owns a private approval snapshot and one shared lifecycle across Go copies.
Confirmation, execution and close serialize; callers must not concurrently mutate preview/input
values. Execution consumes approval before native admission, including a refused attempt; retry
requires fresh preparation. Close waits for execution and cleans resources once. Nil/zero handles
cannot execute. Adapter leaves require orchestrator-owned scope approval and may run multiple
leaves within the consumed command. Controller transfer may omit an owner's assessment only while
preserving every other approved scope field and step. Durable recovery retains its separate authority.

Owner-built exact plans bind scope/digest/expiry in one SSH session. Human/RPC share immutable
step projection; owning runners retain check/apply/verify and specialized recovery.
Fresh/stopped targets may require bounded conditional steps: preview distinguishes observed
apply/skip from conditional. Unknown observation never means unknown metadata/target/desired.
After prerequisite, live guard allows only old-scope effect or skip. New work/desired or worse
recovery requires stale/new plan. A plan guard binds what the approved step reads or writes
(target identity, scope, desired state, consumed content hash), never metadata that changes with
unrelated siblings. Agent-writable listings are checked by membership of registered targets;
PIDs and service state are never guard inputs. Partial apply then skip is allowed, but the
operation is not a general transaction. Existing recovery covers only approved partial effects;
durable release/config authorization survives outer plan expiry/disconnect.

A remote owner's root password uses the same stream in a form of its own, `yard rpc --root-password`, and
admits what the RPC session admits. The engine holds it for one `sudo` authorization between the
confirmation and the first change, answers only the password prompt and clears it before the operation
starts any child. From `input.ready` until then no other process of the account can read the engine's
memory or open its input. A process of the account that opened that input or attached a debugger
before can still take the password, as it can replace the account's `sudo` or shell: the form does
not defend against a hostile owner account. There is no root helper, no passwordless rule and no
stored password.

Protected input never enters an RPC frame, argument, environment, audit, log or error. `yard rpc
--protected-input` carries one operation on one stream: the owner shows the exact plan, takes its
digest as the confirmation, only then asks for the announced number of raw bytes, and executes once.
It admits only the operations that read such a value (credential values and the credential of a new
profile connection, whose nonsecret fields are ordinary plan arguments), through the admission of the RPC session, and
the owner issues every deadline. Until the operation reads the value under its lock, a lost client, a
signal or a deadline stores nothing; from then on nothing cuts the write. A client that lost the
result must treat it as unknown and read the current state first: a new stream is a new operation and
can store the value again. The link of an app goes the other way on the same stream: only after the
operation and its verification succeeded, once, as raw bytes, and only for a Tailscale address; a
failure after the app began to restart is unknown, never success. The verb that issues the link is
the only `external-change` action that `PLAN_VERBS` admits. A remote client uses the owner's pinned SSH connection, and the value is
stored on that owner. SSH key passphrases keep their own workflow.

A v1 operation step fact has a 512-byte limit. Init keeps readable paths when they fit and
uses a bounded description with a fingerprint for longer path lists. The authorization still
binds the exact inputs. The Android ADB relay has a private socket directory whose path fits
the Unix address limit, with a fallback under `/tmp` when `TMPDIR` is too long.

<a id="release-transition-and-integrity"></a>

## Release transition and integrity

One Go ReleaseTransition owns exact plan/consent binding/migrations/journal/stable-link
activation/recovery/reconcilers. Installer validates/publishes immutable candidate; ordinary CLI
startup does not implicitly finalize. Public states are ready, migration-required, recovering,
operator-action-required. Durable intent plus reobserved facts selects recovery. Domain epochs
prevent reopening completed one-time migrations; repeatable activation reconciles derived
resources. Stable typed registry IDs and compiled catalog define semantics/blast radius.

Known nonsecret settings may canonicalize/reset in the assessed update plan under ordinary
policy, without another reset flag. Unknown/secret/inherited/ambiguous state blocks before
mutation. After activation default recovery goes forward; rollback is a new assessed goal within
proven compatibility horizon. Migrations have no reverse steps: a release that changes a state format
declares a [rollback boundary](../control-plane.md#declared-rollback-boundaries) instead. The
`prepares_rollback_to` hook contract stays for published releases that use it.
Readiness checks return state/diagnostics; they print nothing.
Outcome warnings render once at operation boundary. Expected drift is not a warning. See
[Release migrations](../control-plane.md#release-migrations) and [transition
design](resumable-release-transition-design.md).

Artifact protection covers corruption/publication errors with existing SHA-256,
manifest/provenance, safe unpack, rename publication, stale guards, pinned root, sealed engine.
Every regular runtime file occurs exactly once in manifest except root runtime-files manifest; nested
names are ordinary entries. Symlinks/special files reject. Corrupt republication preserves
bytes/stable links while removing temporaries. Process V1/journal V2 meanings remain frozen.

Bootstrap and update validate runtime path ancestry to exclude other users from writing the
runtime tree. During an update, other processes running with the operator's UID or as root leave
release, draft, and wrapper paths untouched. Agents run only inside yards.
Bootstrap trusts release artifacts that pass checksum and provenance verification as published.
A crafted archive is a supply-chain issue outside bootstrap's threat model.
Independent trust anchors/TUF/signatures/root-owned helper/fs-verity/FD-backed trees/coordinated
same-UID replacement defense are outside accepted scope; chmod/rehash wrappers would add no
promised guarantee.

Future publication uses [GitHub immutable
releases](https://docs.github.com/en/code-security/concepts/supply-chain-security/immutable-releases),
with corrections as new patch versions. Existing release creation uploads full assets in draft
then publishes; no wrapper. Enabled setting does not prove the next publication's immutable
behavior; actual publication remains its own gate.

**Important retained compatibility.** Migration kind identities are append-only, chosen from
durable source layout, never capability probing/error fallback. Candidate engine always reads
its compatible manifest; retained payload is explicit, protected, exactly resolved within
release store. Ordinary execution clears stale payload override; only retained-adapter
construction projects known legacy aliases. Child clears inherited config-loaded and re-resolves
explicitly selected yard context, preventing default overrides from replacing identity;
internal-child marker prevents recursion.

The approved minimum source version is v0.11.0, inclusive. Earlier installations will use the
existing full uninstall, removing their owned data, then a clean installation performed by the
user. This replaces the V1 upgrade-bridge
and six-month notice plan. Full uninstall never requires running or completing migrations, for any
source version, including pending or invalid V1/V2 journals. It retains ownership guards, explicit
destructive consent and cleanup recovery. Selected-yard teardown keeps its ordinary release admission.
Already accepted V2 history with legacy provenance remains readable. Process V1, Ledger V2,
supported V2 recovery and checkpoint-reader contracts remain independent; see the
[support policy](legacy-migration-support.md).

Direct update requires the **anchor**, the oldest release to which rollback is still possible. It
moves when a format boundary closes rollback to older releases. Since 0.43.0 it is v0.36.0: the
credential ledger and the yard-ID stores closed rollback to v0.35.0 and older. Sources below it first
take published **hop** releases: v0.42.0 from v0.28.0 to v0.35.x, and v0.28.1 then v0.42.0 from
v0.11.0 to v0.27.x. The refusal prints the whole chain; launchers that ship the update path walker (see
[Update path](../control-plane.md#update-path)) walk later chains themselves. There is no bridge
release, state format or epoch-floor increase. The assets of v0.28.1, v0.32.0 and v0.42.0 are
[never deleted](legacy-migration-support.md#published-assets-that-must-stay-available). Later
candidates run no fresh migration coverage from below the anchor; it stays in the v0.28.0 and
v0.42.0 tags.
Accepted history readers and exact unfinished-owner recovery remain supported. Follow
[Moving the update boundary](legacy-migration-support.md#moving-the-update-boundary) for later moves.

The domain upgrade floor is expressed in epochs, separately from the source-version boundary and
rollback eligibility of intact, compatible retained current/previous runtimes. A supported unfinished
transaction pins its exact sealed owner, artifacts and protected evidence until terminal completion,
regardless of age or release count. Released acceptance keeps an actual published baseline per distinct supported caller,
producer or compatibility-bridge contract, rather than testing every version pair. Support and
coverage retire only by explicit decision; no arbitrary time or release-count horizon removes them.

Ledger V2 requires exact `Applied` registry-prefix history. Raising `minimumEpochs` or deleting old
IDs alone is not migration retirement. Separate schema 1 history checkpoints store prefix proofs and
applied suffixes; the byte-identical legacy ledger remains a validated compatibility projection.
A sealed optional owner marker selects the writer; new readers honor existing checkpoints. Initial
conversion needs assessed authorization and verified readiness, preserving in-flight bindings.
The existing observation scope binds the synthetic checkpoint capability and stable source-ledger
fingerprint: marked grants retain conversion on restart; old exact scopes resume without conversion
and need fresh consent later. Ordinary marked updates include conversion in their single consent.
Advancing an existing checkpoint requires a verified reader marker in the exact current/from
sealed release. An unaware source must activate a matching-epoch reader bridge first; a capable
future target alone cannot satisfy that prerequisite. A frozen projection is not rollback
permission after authoritative epochs advance. The checkpoint-aware runtime boundary validates
unaware retained targets against their sealed registry and matching checkpoint/projection epochs,
then rechecks pinned records at execution while preserving frozen transition-owner/catalog bindings.
The main registry keeps its live migration definitions. Future V2 prefix/handler retirement needs
proved history, an explicit new floor and released compatibility pins, with the documented bridge.
See [Supported compatibility and recovery](resumable-release-transition-design.md#supported-compatibility-and-recovery).

Current systemd convergence requires observed loaded/no pending daemon reload plus exact
bytes/enablement. Do not re-enable already enabled units merely to hide missing reload. Exact
rollback to published v0.7.2 permits its known systemd 255 bad-setting only after exact old
bytes and no pending reload; candidate/current verification is not weakened. Legacy layout 1
broker reversal defers to owner reverse because topology predates that typed resource; candidate
tears down its own temporary topology, exact retained executable initializes/checks restored
legacy. Only executable regular files inside release store are eligible; no foreign/symlink
target. Retained failure keeps rolling-back for resumable retry. Journaled before-state, not
live probing, restores legacy desired power between init/check.

**Interrupted activation with changed inputs.** Current journal binds activation scope. Changed
inputs may yield plan-stale; file-bound verified settings receipts can also yield
migration-stale. New consent alone cannot bypass either, and deleting/editing journal is
forbidden. Exactly restored original inputs may resume existing authorization. Current records
contain a hash of observation scope, not a complete frozen copy of original inputs; they cannot
safely support arbitrary replacement or silent settings reset. Bounded fresh-plan recovery admits
only forward activation-only reconciling journals without migration steps, with the target already
active, exact links, unchanged sealed owner and completed ledger. Native owners prove safe plans
against current ownership; a new grant binds the predecessor and new desired scope. A negotiated
separate contract publishes immutable predecessor evidence before journal CAS while retaining
frozen V1 and canonical V2 semantics for old callers. `activation-only-replacement-v1` remains
strict: no replacement chains and no automatic cancellation of a legacy reservation. The separate
`activation-only-replacement-v2` lifecycle contract is explicitly negotiated through process
schema 2 `lifecycle-capabilities`; its `recovery-v2-` receipts use schema 2 with live and archived
evidence. Cancellation admits only a proven unactivated successor; it preserves the predecessor
and requires fresh authorized reassessment. A protected monotonic frontier binds the exact predecessor,
generation and latest cancellation witness. Input cycles select fresh generations; changed inputs
after a cancellation crash need a new grant while finishing original durable intent. Older
cancellations compact only with frontier proof and reference checks. Terminal retirement needs closure
and no current, pending or retained references; age and release count do not authorize deletion.
Exact successor or predecessor completion can close unused receipts, including V1; V1 reservations
are never cancelled automatically. Modern live/archive/frontier namespaces each have independent
512 logical-record and 32 MiB byte budgets. Published/pending pairs count once logically; both files
consume bytes. The frozen ordinary graph and V1 live namespace keep 256-record limits. Eligible
cleanup precedes admission; failures preserve evidence with a ready cleanup warning.
Earlier generationless prerelease V2 state cannot be adopted or rebaselined; preserve its journal,
receipt and exact verified draft owner for original-owner resume. Local tags through v0.17.8 predate
that draft recovery implementation; published release inventory was not inferred from those tags.
Unknown partial mutation, source/settings work (including verified steps), ownership conflict and
corrupt/foreign state remain blocked. See [Release migrations](../control-plane.md#release-migrations).

<a id="resources-and-test-vm-admission"></a>

## Shared resources and test-VM admission

Pool → slot → lease contracts share status/acquire/renew/release, bounded wait,
owner/purpose/timestamps, revoke, and
provisioning/available/held/draining/quarantined/recovering/unavailable states. Backends remain
resource-owned: Android adapter, root test broker/SSH fencing, credential broker. Shared
semantics/conformance do not require a common daemon/database. Lease timing and resource limits
belong to the owning backend; the test-VM runner renews every five minutes and held leases expire
twenty minutes after the last successful renewal (or the initial held grant). Provisioning deadlines
and server reaper cadence remain separate. The runner's keeper verifies the wrapper's and original
launching process's start times and parent identities every second, including during renewal
transport, and closes its timer and transport after either owner disappears. A detached child is
not evidence of a live requester/session; PID reuse does not preserve renewal authority.

Test pool defaults to two configurable outer slots shared across environment types. Each acquire
atomically reserves an explicitly chosen slot and creates fresh disposable VM disks from a
versioned immutable base. Standard allocations use one or two guests; Android allocations use
one larger guest. Release/expiry/revoke fences SSH and deletes disposable guest disks. A new
lease never continues the previous guest state. Increase adds empty slots; shrink fails closed
while retiring slots are held, provisioning, draining, or quarantined. Acquire never starts or
stops the outer allocation yard. Broker/facade services follow outer yard power; inner VMs
remain no-autostart. Explicit retained legacy leases are a compatibility exception, not the
normal allocation contract.

Ordinary L1 agents receive only bounded forced-command facade and lease SSH into their own
disposable guests. No privileged outer-yard socket/state/Incus or host endpoint access. Public
egress is allowed, while owner/outer/private/metadata/other-slot networks are denied. Within
leased disposable guests agents have unrestricted root and may create/remove nested
yards/brokers/leases. Inner namespaces do not inherit outer slot numbers.

Exact slot is required for run/SSH/boundary, not prepare/status/help. Busy/invalid/unknown fails
safely with stable redacted reason. Bounded wait retries same slot only after unambiguous
no-allocation; unknown acquire never retries. No neighbor selection or affinity. Verify returned
slot before guest transport. Human attribution is yard/canonical project/run/purpose,
client-reported and never authorization; hidden keys/lease identities remain
authoritative/redacted. Provenance metadata does not authorize resuming a released guest.
Removed slotless grammar/downgrade must not be resurrected as recovery API.

Verified host physical/cgroup MemAvailable accounts for occupied RAM. Reserve separately only
unfinished starts; held/stopped guests and empty slots have no RAM promises. Cancellation/expiry
retains in-flight reserve until verified cleanup. Existing Reserved/ReadyAt, atomic admission,
the default 4 GiB host reserve, both samples, bounded builder peak, and disk accounting suffice;
no per-VM resident/PSS probes/new persisted schema. Unknown download/peak measurements are never
reported as zero/measured limits. Ordinary smoke requests one standard VM; pair only for
both-guest checks. See [Test VMs](../test-vms.md).

Release updates change a registered test-VM broker in place, after proving its exact registration,
and never delete its yard. Deleting it lost every lease and base image and left no broker when the
packages could not be downloaded again. Everything that can fail without the new engine, above all
the package download, runs before the executable is replaced and keeps the working broker; the
revision is recorded last, so a repeat completes an interrupted update. The broker units only want
`incus.service`: with `Requires=`, a package upgrade that restarts Incus stopped the broker, whose stop
drains every lease. Before the upgrade, new leases are refused and running acquires finish, so it breaks
none; requests for held leases are answered meanwhile, because the store is locked only for the check.
New leases use the new engine and base at once, held ones keep theirs, and the reaper removes the old
base after its last lease. A change of a stored format needs a forward migration.
Nothing an update does ends a lease or session, so it asks no question about them.
The engine revision is a digest of the broker's own Go sources, embedded at build, and
`provision.sh`; it leaves out the version and shared packages, so a release that changes neither
only replaces the broker's executable. `scripts/lib/download.sh` is left out because it only
transports packages, and base recipes because they are installed beside a working broker.
Refused, unproven or failed reads change nothing. The pre-v0.11 test yard name
`e2e-yard` is reserved: release activation matches it by name, skips it and warns with its
recreation commands, so an ordinary yard must not use that name.

Only proven test-owned fixtures are automatically deleted. Unknown unmarked retained
yards/archives require explicit ownership/restore/delete decisions. Existing source/default
profiles/networks/images and operator allocation/transport yard remain outside fixture cleanup.

<a id="credentials-and-memory"></a>

## Credentials, instructions, transcripts, and memory

Subscription identity is server-side account identity, not a shared writable credentials file.
Each host/L1/L2 has its own default mutable auth store and manual login. OAuth rotation/in-place
refresh makes concurrent copied/shared stores unsafe; use private directory storage, not file
binds whose inode can be replaced. Teardown removes rootfs-local coding credentials; login must
be repeated. Subyard neither seeds coding OAuth nor includes it in static encrypted ledger.

Subyard provides user-owned files (skills, dotfiles) from the user's repositories but does not
own or update them: it clones once and leaves the clone to the user and the user's agents. User
skills are linked or registered, and only Subyard's own links are removed. Host instruction
files are not copied into yards; the `user-dotfiles` profile, selected by default in the
`default` yard, follows the Codespaces and Dev Containers dotfiles convention for the yard's own
minimal dotfiles repository, separate from host dotfiles: after the first clone it runs the
repository's install script once, and on disable its `uninstall.sh`. Agent settings/rules use yard defaults/typed overrides.
Transcript/session-only mounts are separate from credentials and may survive teardown
for usage reporting. Agent memory is not a Subyard per-agent managed object or command family;
profiles may choose shared/dedicated mounts. Credential separation remains mandatory even when
other session/memory material is shared.

Static staging/QA secrets use one physical-L0 signed SOPS/age ledger under configuration-root
keys, outside repositories/yard host base/L1. Yard is consumer/assignment, not crypto identity.
Normal teardown retains ledger/identities. Shared and physically separate local-only ledgers are
append-only encrypted/signed revision/commit stores. Init idempotently establishes them.
Explicit trust mutually enrolls public recipients/signers; known-route side active with default
auto-sync, inbound no-return route passive/respond-only. Refresh never silently demotes active.
Six-hour timer/24-hour stale warning are default. Code/shell never secretly sync; explicit
catch-up does.

Safe DAG merges include union/descendant/same-value/revoke-wins. Different concurrent values
remain multihead until explicit resolution and block materialization. Exclusive credentials have
authority/assignment epochs and a fail-closed start guard; hostile stale runtime
fencing would require separate proxy enforcement. Mode 0600 files are atomic consumers, not
portable source authority. Runtime secrets are exact-target read-only files, never public
config/argv/Docker environment/cache. Empty generic host-secret mount does not imply coding
credentials belong there. See [Keys](../keys.md).

<a id="coding-tools-and-backend-clients"></a>

## Coding tools and backend clients

Direct normal launches are supported. Subyard does not retain old agent versions, impose a
version allowlist, or require a launcher. Installer selects current version with integrity
checks. New version alone is not incompatibility: capabilities/policy mechanisms determine
readiness and actionable diagnostics. The narrow Codex home-rule matcher verifies rules only; no
effective client-policy reconstruction. Claude/OpenCode/pi approval enforcement remains
explicitly unverified where native probe is absent; lack of probe neither bans launch nor proves
enforcement.

The yard is the space agents run in. Provisioning installs a missing Claude or
Codex for the developer with the agent's official installer, and each agent then updates itself in place;
the version is the agent updater's choice. Managed policy and checks stay root-owned and accept any
working version. A developer-writable agent can replace itself, as it could already run any other copy
by path; enforcement rests on the managed policy, not on the binary's owner.
Codex's daemon and its updater run as shipped; Orca stays on `--no-daemon`. Pinning
`daemon_auto_start` off is the reversal. Details: [Where Codex runs](../configuration.md#where-codex-runs).

One L1 backend server can serve many projects; same-user per-project servers are not an
isolation boundary. Subyard may supply connection bootstrap, never app-session control plane.
Disconnect does not cancel turns or autoapprove questions; first backend MVP promises no
in-flight survival across server/yard/host restart. Managed restarts must respect live work and
upstream shutdown behavior.

<a id="github-app-token-broker"></a>

## GitHub App token broker

App ID, default installation ID and the RSA private key form one synchronized encrypted connection.
Repository-targeted requests discover that App's installation on the repository with owner-side
App authentication; personal and organization installations remain independently selectable.
Empty requests retain the configured default. No token aggregates installations or overrides their
grants. Git HTTPS selects by credential URL; CLI wrappers select a repository explicitly or from
supported native `gh` context. One atomic owner-side
consumer file prevents mixing IDs and keys across revisions; local paths and transport identities
are excluded. Existing PEM-only entries migrate through ordinary init, preserving local-only scope.

Long-lived App private keys/PATs/refresh tokens stay on owner in protected encrypted-ledger
consumer; a desktop client may deliver a new App key to it once over protected input and keeps nothing. Short-lived installation token may enter L1 command environment without Git/gh
auth-store persistence, remaining valid until GitHub expiry (up to an hour), not revoked at
command completion. Installed App permissions/repositories define scope. Per-call approval/typed
operation allowlists/hard push boundary are outside current credential contract; agent
commit/push prompts remain separate policy. See [GitHub](../github.md).

`GITHUB_ACCESS_MODE=proxy` keeps installation tokens on the owner too: the broker rebuilds each `gh`
and Git request and authenticates it, over the existing per-yard socket. The default stays `token`,
because other programs that read `GH_TOKEN` need one. The mode is part of the installed guest commands
and of the broker's handshake, so neither side falls back to a token after a partial switch or an update.
Proxy mode adds no second policy: GitHub enforces the App's permissions.

<a id="orca-registration-and-runtime"></a>

## Orca registration and runtime

One project maps to one group with its existing canonical src root as Git/folder and every
nested checkout, each with independent path/diff. Repo/checkout/project are different; worktrees
each have entries. Initial names derive project/relative paths; preserve manual
names/colors/order. Subyard owns membership through stable IDs and moves only related entries
out of mixed manual groups. Folder/Git type changes in place preserve ID/path/group/session and
never initialize/delete Git.

Known-root maintenance is separate from periodic discovery. Support at least 1,000 roots without
large caches blocking status/hooks/activation, which never search. One profile timer walks each
project's src once a minute and keeps no search state: Orca's catalog and the registration record
hold the known roots. The earlier resumable SQLite queue cost several CPU-hours a day, rarely
finished a pass and delayed deep clones by minutes. One walk has 45 seconds and random order, so a cut-off
reaches other directories next time; one directory is always listed whole. The timer counts from
the end of a run, so runs never overlap. Ignored/hidden/`.build`/fixture directories remain
discoverable; the dependency and cache names git-fetch skips are not searched, except `.build`.
Ordinary files are not read/watched individually, directory symlinks and Git internals are not
traversed. A cut-off, an unreadable directory or a new repository Git could not verify only warns, in
one line per kind; known roots stay strictly verified. Orca searches before it takes the
registration lock, so an installation does not wait for the search.
Submodule/worktree Git files work. Lifecycle/explicit commands immediately add canonical root
and reconcile known roots without full scan. No automatic sessions/diff aggregator.

Sync removes proven missing managed checkout rows/empty removed-project groups, never disk
files. Preserve live/saved sessions, foreign/remote records, explicit unknown membership, manual
nested folders, existing directories that lost Git. Root errors/missing registered canonical
root disable cleanup; unfinished scan proves no absence. Legacy ungrouped local Git paths
beneath active successfully reconciled canonical root count as managed, including
indistinguishable manual ungrouped entries.

Stale terminal null/pending layouts alone do not retain missing checkout when complete fresh PTY
census lacks it. Live/orphan terminals, other tabs/linked checkouts/available agent
sessions/drafts/buffers/uncertainty survive. Close exact stale native parent tabs before repo
removal to avoid nonempty cached snapshots. Recheck snapshot/liveness/runtime/repo
ownership/path absence before every send; unknown writes require readback, never resend. Native
API lacks atomic fence against concurrent null-tab resurrection between check and close;
auto-cleanup explicitly accepts that narrow race with repeat checks. No whole-server restart or
byte patches for pruning.

Keep stock runtime. Subyard admission caps new repo rows at 1,000 including folder/remote rows,
without performance claim. Existing rows are retained/repaired even above limit; never evict for
room. Unknown adds reserve capacity until resolved/runtime change. Cached-full refusal avoids
one probe per rejected root; actual add uses fresh catalog. No empty group when no root
admitted. Native clients remain independent. Cleanup precedes admission refusal; deferred roots
remain explicit/incomplete, accepted on later freed capacity. Automatic sync reads repo/group
catalogs rather than polling worktree.list; periodic discovery does not run settings
convergence.

Project-action per-repo errors yield warnings without aborting unrelated work; explicit sync
fails on incomplete registration, status explains cause. Restart never emits pairing capability;
`pair` gives it to the terminal or once to a client over the protected stream;
but stock startup may recreate protected unused offer; existing grants/state/projects survive,
unused copied offer may expire. Stock shutdown can kill PTY/agent process trees, so preserved
layouts/grants do not promise running-process preservation. Restart/update follows completed
work or explicit consent to stop it.

Bulk 1,000/1,400-repo/100,001-file diagnostics belong only to explicit manual controller on
leased disposable VM, not ordinary/profile/release acceptance or live checkout. Matching
lease/deadlines/marker cleanup/baseline IDs and unknown-write guards are mandatory. Numerical
native CPU/RPC/worktree costs remain upstream limitation; admission is no claim to fix them. See
[Orca](../orca.md).

## Herdr project spaces

Checkout discovery is one shared library, `scripts/lib/checkout-discovery`, with synthetic core
contract tests; Orca and Herdr each install a copy and keep their own timer and records. There is no
shared inventory service. Installation removes the search database of releases up to 0.43; such a
release creates it again after a rollback and searches from the start. Herdr gives each checkout Orca finds below `src` a space, and also each
Git root directly in the project directory beside `src`; repositories inside such a sibling get
none. The `src` space keeps its project ID; other IDs derive from the project ID and the path
relative to the project directory. Checkout records live in a `checkouts` map of the project's
record, which earlier releases ignore.

A proven-absent checkout loses its space with its layout once no terminal in it is live; Herdr
desktop resurrects a space with a live terminal, so it stays pending. Scan errors, a missing `src`
or a lost `.git` remove nothing, and a removed project's terminals are never stopped. Herdr names
machines only on the client; Subyard suggests `<host-id>-<yard>`. After a rollback to a release
without checkout spaces, the discovery timer's condition skips every run, checkout spaces remain
as unmanaged spaces, and `down` of that release leaves the timer enabled. After a rollback to a
release without the per-source penalty exemption, status shows route drift until `yard herdr up`
rewrites the SSH drop-in. See [Herdr](../herdr.md).

`yard herdr connect` is the main way to reach a yard from Herdr Desktop: it runs on the desktop
computer, uses the yard's SSH alias and changes only Herdr's local machine list, through `hc`. It needs
no tailnet, so publication is optional in `up` on an owner without Tailscale; installed Tailscale and
an already published route are still required to work. After a rollback to a release without the
optional endpoint, `up` on such an owner fails again and an unpublished Herdr shows route drift.
A machine's identity is the yard's Core ID, not its name. `connect` never replaces or removes a machine
and never connects to a stopped yard Core, because `hc` would start one outside the clean login.

<a id="android-profile"></a>

## Android profile

Android owns SDK/JDK/KVM/emulator devices/cache/graphics, never core branches. L1 agents share
writable Gradle using native coordination; each L2 has its own writable Gradle home. Optional
shared read-only dependencies are allowed; cross-L2 writable Gradle mount is not. SDK
maintenance is serialized. Project sdk.dir may outrank environment; profile must reconcile guest
paths without changing host-bound files. Required AVD presets avoid degenerate geometry; clean
per-allocation Android state prevents stale app/keystore databases.

Default shared on-demand pool has two slots, one emulator/exclusive lease each. No hidden
RAM-based sizing; insufficient resources fail explicitly. Release/expiry/revoke closes
access/stops helpers and publishes availability only after verified stop. Prepare verified
API/images with idle pool before allocations; maintenance lock excludes active
allocations/provision. Single acquire may prepare missing image. Run holds lease for command;
prune touches only reproducible unused artifacts with dry-run/lease/download/retained-AVD
guards. Per-agent modes remain later extensions.

Default software-gles is headless SwiftShader/OpenGL ES with guest Vulkan disabled. Software
retains software Vulkan; host explicitly selects hardware. No hidden fallback; all modes require
KVM for CPU. Hardware headless rendering needs profile-owned display bridge rather than assuming
render-node EGL suffices for emulator GLX; no host GUI/socket access is required by software
default.

Phone 1080×1920/420dpi; tablet 800×1280/160dpi preserves tablet dp layout below automatic
large-screen RAM floor. Each 2560 MiB guest plus 1024 MiB runtime, 512 MiB yard reserve totals
7680 MiB; fixed presets, never silent resizing. This admission budget does not guarantee
that two active emulators fit alongside the yard and its other processes. Software-GLES
acceptance uses one 8 GiB/40 GiB VM: one active emulator, a safe capacity refusal for a second,
and sequential device/API and standalone-viewer checks. Simultaneous native lease isolation
requires separate capacity and is outside this acceptance scope; synthetic fencing/busy checks
remain required. The separate nested-broker pair requirement does not apply. See
[Android](../android.md) and [emulator
source](https://android.googlesource.com/platform/external/qemu/+/refs/heads/emu-main-dev/android/android-emu/android/main-common.c).

<a id="staging-and-qa"></a>

## Staging and QA boundaries

Development tests are distinct from live provider/bot tests. Application-specific staging launch
details/credentials belong to local owning-profile configuration, never public generic profile
values. A staging zone and a coding project are different identities. Existing live-bound
application test workflows may include uncommitted/submodule changes and build writes back to
the source tree; Subyard does not promise frozen source artifacts or independent per-run
application state. Optional canonical application baselines are outside core lifecycle
guarantees.

Production identity/config/state/bot must remain distinct and be validated by the owning
application before live testing. Secrets belong to runtime rather than build, but receiving code
can read its token. Rootful execution must not claim rootless UID credential isolation. A
separate runner can enforce shared-resource arbitration and guard/teardown boundaries; it is not
inherently required for one agent. Simulated after-hours approval tests need restartable
gateway/durable state/clock-TTL simulation, not a long-running service. These are integration
constraints, not a generic shipped staging service or CLI promise.

Gateway lock (one config process), active-runner (one shared-state writer), and scarce bot lease
(one poller identity) are distinct. Multiple agents need bot pool or serialization; TTL alone
cannot fence stale runtime, so the owning lifecycle must stop the holder before next grant.
Subscription model auth needs manual private writable single-writer storage, not a read-only
OAuth copy. Native credential distribution does not hide tokens from receiving workers.

<a id="profile-boundaries"></a>

## Shipped profiles and extension ownership

Core stays generic; profiles own dependency versions/images/cache/env/devices/native
handlers/tests. Project Dockerfile/lockfile is source authority for project toolchains; do not
duplicate project pins or bake private workspace paths into public profile. Nonsecret profile
contract may be committed; secret input is ignored/read-only target material, never injected
through Docker environment. Desired configuration union requests L1 capabilities and separately
supplies L2-only mounts.

Separately delivered external profile packages are not planned: profiles ship with Subyard. The
profile boundary stays independent of core regardless, so core never depends on a specific profile.

Shipped profile.json schema 1 extends existing package contract, not another planner/executable
registry. Core loads only shipped roots, validates unknown versions/fields/unsafe
paths/collisions and common types, owns orchestration/confirmation/protected storage. Profile
owns native hooks/credential mappings/setup/tests. Separate declared binaries are built, not
linked into main engine. Existing persisted keys/service paths/activation IDs remain compatible.
Interactive snapshot is rechecked before apply. Typed settings/runtime/guest hooks use same
operation-local catalog and config loader.

`yard provision <profile>` enables/reconciles that profile on the selected yard under one
confirmation; a new selection is saved locally even with registered Git source, preserving other
profiles. Profiles without install hooks still reconcile prerequisites, subject to
dedicated-role restrictions. Dedicated test yards are separately configured resources. Special
no-coding-tools capability retains profile broker/keys/inner resources. Core tests use synthetic
contracts; profile-specific acceptance belongs to profile and must remain release-covered. See
[Profile extensions](../control-plane.md#profile-extensions) and
[provision](../cli-reference.md#provision).

Test VMs are an explicit core exception: the `testvmsruntime` adapter stays in core while the
`test-vms` and `test-vms-client` profiles own their packages and tests. The broker is the same
engine binary reached through hidden `_test-vms-*` commands, it relies on host systemd units, and
release updates change it in place (#193). An architecture test pins the
adapter's current importers, so no new core code depends on it.

Hermes profile is substrate only: users/permissions/network/persistence/generic OS
prerequisites. Operator/upstream owns app
installation/version/layout/update/config/auth/components/gateway/voice/cron/dashboard; profile
never reads/modifies/runs its dev-owned tree as root. App state/rootfs survives ordinary
provision/start-stop/reboot until assessed teardown. Tailscale ends on L0; SSH or explicit typed
owner-address proxy reaches loopback, with no direct L1 ingress or app-auth inspection.

Amnezia explicit init installs prerequisites but leaves fresh VPN stopped until first explicit
yard start. After VPN down, provision/init/start/reboot preserve disabled intent until VPN up.
Selecting profile alone never publishes VPN; external exposure follows confirmation policy. See
[Amnezia](../amnezia.md).

Local collection is a separate optional `telemetry` profile, independently runnable
without Subyard. It uses the official OTLP HTTP/protobuf receiver and local SQLite;
an analytics product is not an ingestion dependency. Native events retain supported
structure after the capture policy runs before durable storage. Explicit execution,
session, process and generation-owned allocation identities remain distinct.
Temporal evidence determines attribution; shared work and unavailable counters are
not fabricated into per-agent totals. Commit-before-ack, bounded queues/storage,
independent owner cursors and versioned export/replay preserve auditable provenance.
See [collection contracts](agent-telemetry.md) and the [operator guide](../telemetry.md).

<a id="decision-47"></a>

## Provision backend: Go and Bash

Go owns preparation, typed observations, planning, orchestration, and verification. Bash and
profile adapters own the required system operations. Ansible is not an additional in-yard
backend: another runtime, playbook, inventory, and check/apply path would add lifecycle
complexity and risk a second desired-state authority without replacing the existing operation
boundary.

Package, mode, and service drift belong to typed component observations in the same Go
check/plan/apply/verify path. Reconsider another backend only when a substantially larger
recurring declarative slice demonstrates which production paths it removes, preserves one
authority, and supplies a complete release, offline, and uninstall contract. That includes
dependency integrity and licensing. YAML convenience alone is insufficient.

## Go package layers

Use cases live in `internal/application/*` behind ports and reach no adapter; pure release-gate
verdicts live in `internal/releasegate`. `internal/cli` parses, admits, prints, serves Yard RPC and
composes the use cases. `internal/architecture` tests enforce the import rules. The following stays
in `internal/cli` on purpose:

- **Release activation owners.** Moving them needs about 500 lines of new boundary and wide test
  changes on the riskiest path, and removes no code.
- **The RPC handler.** It is presentation like the command line and shares prepared commands, gate
  admission and the root session with it.
- **Gate admission.** It depends on the command family and arguments, so it is a stage of the invocation.
- **`finishRegisteredInitMigrations`.** It runs a whole `migrate` in the process and changes the
  admission of the running `init`.
- **`initPlatform`.** One runtime builder serves init, activation, update, temporary disk space and
  profiles.

Reconsider one of these only when moving it removes code or a second caller needs it.

<a id="veranda-direction"></a>

## Veranda: separate client repository

Veranda, the native desktop client, lives in its own public repository,
[subyard/veranda](https://github.com/subyard/veranda). It is versioned and released separately
from Subyard and is tested in its own CI against published Subyard releases; Subyard does not run
Veranda tests and is not gated by them. The client's UI, resource budgets, connection/trust store
and delivery decisions are recorded there. Subyard keeps the Yard RPC contract
[`api/yard-rpc/v1`](../../api/yard-rpc/v1/README.md) and its server and is responsible for
providing that API without breaking it.

<a id="client-install-update"></a>**Installation and update.** The release installer and the engine
remain the only code that installs or updates Subyard; a client starts them and shows their data. It
[runs the installer](release-publication.md#installer-contract-for-clients) with fixed arguments and
files that it verified itself, and updates through the ordinary `operation.plan` and
`operation.execute`. The host's state comes from `subyard-install.sh --check --json` before the
installation and from `host.check` after it. A session never changes anything for a release that is
no longer active: after an update the client reconnects.

<a id="veranda-engine-window"></a>**Client compatibility.** Compatibility is by API, not by
Subyard release. The negotiated protocol range is hard admission; capabilities are the runtime
gate: a required capability admits an engine and a feature capability enables a function. Clients
do not infer support from an engine version, which they only show in the UI, refusals and logs.
`rpc.negotiate` reports the engine's `contractRevision`; revision 3 (0.34.0) is the oldest supported
contract and an engine without it is older. A client may refuse
an engine below its minimum revision and uses the comparison to name the outdated side; features
stay capability-gated and there is no upper bound.
The engine stays client-agnostic: negotiation parameters stay empty and Go keeps no client version
list. There is no fallback through CLI output.

The owner's profile projection uses current shipped optional schema 1 and descriptorless/resource-only
profiles without depending on a future registry. It separates selection from observed provision;
deselection does not delete artifacts. Product/schema/capability mismatch must give actionable
guidance toward a supported release rather than client-side migration or fallback.

<a id="evidence-and-acceptance-scope"></a>

## Evidence and acceptance limits

Acceptance proves only the candidate and boundary exercised. Host-free checks do not prove installed
lifecycle, packaging does not prove immutable publication, and VMs do not prove real Desktop/VPN or
external-account behavior. Skipped external checks remain `not-run` without implying a PASS.
Required core/profile VM gates and optional live checks follow the
[release contract](release-publication.md); choose checks using
[Subyard dev-flow](../../.agents/skills/subyard-dev-flow/SKILL.md#choose-checks-by-risk) and allocation
using the [VM allocation guide](../testing.md#choose-the-vm-allocation).

Security exemptions must be current graph-specific triage, never copied permanently from
historical counts. Client-only Incus import does not make daemon-side findings runtime client
vulnerabilities; new/changed affected-symbol findings require fresh triage and block release
until resolved. Current toolchain/dependency versions belong to source/lockfiles, not stale
decision snapshots.

<a id="glossary"></a>

## Glossary

| Term | Meaning |
| --- | --- |
| Subyard | Development isolation product; yard CLI, sy alias |
| Veranda | Native desktop client in the separate [subyard/veranda](https://github.com/subyard/veranda) repository; reaches owners only through Yard RPC |
| OwnerHost / HostID | Physical owner authority and its stable operator-controlled identity |
| YardRef / YardSelector | HostID+yard identity / user selection input |
| AccessKind / YardKind | Local-remote transport relationship / container-VM runtime kind |
| Yard (L1) | Owner-scoped Incus environment; runtime instance/image is not identity |
| Incus project | Restricted runtime namespace, distinct from code project |
| Project / workspace | Owner-registered source copy/bind/clone under canonical project identity |
| ProjectID | Canonical name for new records; retained legacy IDs/paths stay compatible |
| ProjectEnv (L2) | Project Docker environment, distinct from the coding agent it runs |
| EnvironmentProfile | Dependency/image/cache/env/device and owning-hook contract |
| CodingToolIntegration | Selected coding-tool integration; requested roots differ from effective dependencies |
| Effective configuration | Typed shipped defaults, persistent settings, and command overrides resolved with provenance |
| Configuration root | Storage root with separate settings/secrets/consumers/state/tool roles |
| Desired / observed | Requested authoritative state / rechecked actual facts |
| Exact operation plan | Owner-built bounded reviewed effects and conditions bound to authorized execute |
| Conditional step | Preauthorized scope whose apply/skip is decided after prerequisite observation |
| Recovery journal | Durable intent/evidence/authorization, not a disposable status file |
| Pool / slot / lease | Shared-resource capacity/unit/exclusive bounded allocation |
| Fencing | Preventing stale holders from using resource after transfer/revocation |
| Shared writable cache | Deliberate trusted-peer cache, subject to tool concurrency rules |
| Gradle home | L1-shared or L2-private writable cache; never cross-L2 writable mount |
| AVD | Android virtual device with clean per-allocation state and retained downloaded bases |
| Idmapped mount / shift | UID/GID-compatible host/guest bind mapping |
| Proxy device | Incus host/guest forwarding; loopback or explicitly assessed exposure |
| scrcpy / ADB proxy | Android viewing/control via ADB and scoped forwarding |
| Host session | Operator-supplied account identity; not shared mutable credential file |
| Static credential ledger | Signed/encrypted host authority, separate from coding OAuth stores |
| Materialized consumer | Protected runtime file derived from authoritative settings/ledger |
| Agent memory | Upstream/profile-selected shared or private data, not Subyard lifecycle entity |
| Staging zone | Shared named live-test configuration/lifecycle, independent of coding project identity |
| Token distributor / hider | Gives worker credential payload / separately retains real token behind proxy |
| Canonical / ephemeral | Optional baseline / current uncommitted live-bound test execution |
| GUI passthrough | Optional disabled host-display debugging, not baseline agent access |
