# Subyard configuration

Subyard combines immutable settings shipped with its runtime, persistent local settings, and
temporary command overrides into one effective configuration. Use the CLI to inspect that result;
the files remain the source of truth.

```sh
yard config fields
yard config fields SSH_PORT
yard config show
yard config show SSH_PORT
yard -Y default config show
yard config paths
```

`config fields` is the public typed field reference. It reports the shipped default, kind, type,
allowed scopes, syncability, merge mode, application mode, domain owner and a one-line summary from the same catalog
used by the production resolver. Optional profiles declare their typed scalar fields and defaults
in shipped `profile.json`; these declarations join the core catalog for each operation. `config show` lists effective non-secret settings, their winning
scope and source, and how they are consumed. Passing one setting name shows every applicable layer
as `effective`, `overridden`, or `unset`. Wrong scopes and invalid values fail closed; an
unknown setting fails closed in shipped defaults and authoring commands and is ignored in operator
files ([Settings of newer releases](#settings-of-newer-releases)). Secret inputs and unrelated
environment variables are not settings.

At creation, a yard inherits the server's timezone when that zone is available in the guest, and otherwise keeps the default UTC.

## Storage roles

The default configuration root is `~/.config/subyard`. It contains several roles, not one monolithic
configuration:

| Path | Role |
|---|---|
| `overrides/shared/config.env` | Local explicitly shareable scalar settings |
| `.sync/settings/` | Offline Git fallback settings and file assets, managed by sync |
| `config.env` | Host-wide scalar settings |
| `overrides/shared/` | Explicitly shareable non-secret file settings |
| `overrides/host/` | File settings specific to this owner host |
| `yards/<name>/config.env` | Yard definition and scalar settings, including `default` |
| `yards/<name>/overrides/` | File settings specific to one yard |
| `.yard-reset-<name>` | Local ownership marker suppressing previous nonlocal yard fallback after an explicit reset |
| `secrets/` | Secret inputs, not settings |
| `generated/` | Materialized consumers, not settings |
| `keys/` | Encrypted credential ledger and its state |
| `projects/` | Runtime project state |
| `tools/` | Subyard-managed support tools |

Run `yard config paths` to resolve these roles for the current installation and selected yard.
Immutable shipped defaults stay in the installed runtime and do not belong in the configuration root.

Managed configuration paths must be real (not symbolic links), operator-owned files and directories.
A yard whose local settings file or `yards/NAME` directory is a link is registered but broken: it is
refused with the reason, also when Git settings define the yard.
Subyard rejects any managed path that is writable by its group or by other users. The operator may
choose the group and other read bits for existing files; Subyard does not treat those read bits as a
confidentiality policy. New sensitive files are created with mode `0600` by default, without
silently changing the mode of existing files during update or apply.

## Resetting one yard

Ordinary `yard teardown` preserves the selected yard's definition and local settings.
`--keep-data` also retains its project, volume and shared infrastructure. To recreate a named yard
with a fresh preset, use:

```sh
yard -Y demo teardown --reset-config
yard -Y demo init --profile <profile>
```

`--reset-config` cannot be combined with `--keep-data`. It removes the captured selected-yard local
registration, legacy local flat definition and all local overrides after physical cleanup verifies.
An interrupted physical cleanup retains the configuration for retry; overrides are removed before
registrations so an interrupted settings cleanup retains the original target identity. Active SSH
sessions block teardown; an unfinished guest without SSH or an unavailable guest agent does not
require a separate stop. An unavailable Incus daemon remains an error.

The reset preserves HostID, credentials, shared and host settings, neighboring yards, and shared
bridge/pool resources still in use. It preserves Git-authored definitions and their offline cache.
A protected local marker prevents their yard scalars and
file assets from silently reactivating the removed registration or influencing its replacement.
A new local registration keeps that boundary; shared and host fallback still applies. Sync can
refresh the retained Git source without registering the reset yard again.

The default yard supports the same local reset and remains the implicit default context. Named
yards disappear from configured inventory after reset. A repeated completed reset is available on
the owner host with the same explicit local command; remote inventory cannot select a removed name.
Recreate the yard on its owner before selecting it through remote inventory again.

## Scalar settings

Common portable values may go in `overrides/shared/config.env` only when `config fields` lists the
`shared` scope. Host-wide values go in `config.env`:

```sh
DEV_UID=1000
```

Each yard has its own settings, including `default`:

```sh
# ~/.config/subyard/yards/default/config.env
SSH_PORT=2222
```

Each local scope has one settings file. An existing flat `yards/NAME.env` can also
supply local settings for any yard, including `default`. If both local yard paths
exist, merge their settings into one file and remove the other before loading
configuration. Scalar and integration edits use the existing file. Unsetting its
final assignment leaves the file in place.

Move settings from any old checkout overlay into the corresponding local or Git
configuration before upgrading. For host settings from `private/config.env`, use
the host file under the configuration root or the Git host layer. For a definition
from `private/yards/NAME.env`, use the local or Git yard layer.

Scalar precedence is:

```text
shipped defaults, named-yard derivations and selected shipped profile
  -> Git shared -> Git host -> Git yard settings
  -> local shared -> local host -> local yard settings
  -> current command environment
```

The default yard accepts scalar overrides in `yards/default/config.env`, after host-wide
settings. Its optional override file does not register another yard or apply to named yards.
`yard config set NAME VALUE --scope yard` selects this layer when `-Y` is omitted.
A command environment value is temporary and has the
highest precedence. It is never persisted by config sync. A release transition loads persisted
settings, so `yard update` refuses a command-only setting, such as `SUBYARD_KEYS_SYSTEMD_DIR`, whose
value differs from the shipped value the update uses. `yard [-Y <yard>] config show <SETTING>`
is the authoritative explanation of the actual chain, including derived values. Start from
[`config/settings.env.example`](../config/settings.env.example).

User settings files at shared, host and yard scope accept literal values only. This applies to
local overrides and Git settings. A reference such as `$NAME` or `${NAME}`, including a conditional
default, causes a read error that identifies the file and line. Replace the expression with the
value you want to save. To include dollar text literally, use single quotes around the value.
Shipped release defaults still support parameter expansion.

Inside a quoted multiline scalar value, line endings are part of the value.
Both LF and CRLF are preserved. Older readers normalized CRLF to LF, so
converting an existing multiline settings file between line-ending styles
can now change its values.

`YARD_MOUNTS`, `YARD_CAPS` and `YARD_DEVICES` belong to environment profiles. Only a selected
profile's own `profile.conf` declares them, and operator values never reach its evaluation:
select the profile instead. `config set` refuses to assign them. The loader ignores a value
already in a host, shared, yard or Git settings file, or in the command environment, as it
ignores retired settings. The literal-value rule still applies to assignments in settings files.
`config show`, `status`,
`yard update --check` and the `init` plan report each non-empty one as configuration state, not
as a warning, with its file and line and its removal:
`yard -Y NAME config unset NAME --scope SCOPE --local` (or `--git`) when that command writes the
file, otherwise the line to remove from that file. The JSON report of `update --check` lists
ignored literal assignments in its `configuration` array.

### Settings of newer releases

A host, shared, yard or Git settings file, the Git source, and a selection can name something this
release does not know, for example after a rollback or when hosts on different releases share Git
settings. Loading does not refuse it:

- An assignment of an unknown setting is ignored. It never reaches the evaluated environment,
  hooks or the yard. Its value is still refused when it looks like secret material, and a name over
  128 bytes is refused.
- An unknown profile in `ENVIRONMENT_PROFILES` or `ENVIRONMENT_PROFILES_ADD`, or an unknown integration in
  `CODING_TOOL_INTEGRATIONS` of an operator settings file or Git source, is dropped from the
  effective selection. The rest of the selection keeps its authority: dropping a name never selects
  a default profile or another integration. A malformed name, and an unknown integration in a
  shipped yard template or a command override, are still refused.
- An unknown file under a Git `overrides/agents` directory is synced unchanged and read by nothing.
  Only its content is checked for secret material.
- An integration that another release shipped and installed in the yard, and this one does not
  ship, is not installed evidence: the installed view drops it with its recorded `AGENT_<id>_*`
  settings. A release repair keeps its installed records; the pending init lists its removal in
  `CODING_TOOL_INTEGRATIONS`, and `yard init` removes them. An installed custom integration stays
  in the view after it leaves the configuration.

`config show`, `config validate`, `status`, `yard update --check` (also in its JSON `configuration`
array, with `reason` and `message`) and the `init` plan list each ignored assignment, selection
entry and file as `ignored:` configuration state with its file and line, never its value or a
selected profile or integration name. Activation plans count the ignored selection entries. It is not a warning and changes no exit status. The
release that defines the name reads it again without changes. `config set` and `config import`
still refuse a name this release does not know, and `integration enable` and `disable` write the
selection without an unknown integration.

Expressions such as `LIMITS_MEMORY="${YARD_DEVICES:=2GiB}"` or `${YARD_DEVICES:?}` cause
a configuration read error under the literal-value rule. If an old profile-only assignment
supplied a device, the `init` plan names each
device that the extras stage now detaches; while the yard's instance cannot be read, it states that
any attached `yx-*` device no selected profile requests is detached. A VM yard does not apply a
profile's container-only `YARD_DEVICES`; the `init` plan reports each entry as not applicable to VM
yards on the converged extras stage.

`init` validates the effective `INCUS_PROJECT` before confirmation or host changes, including
with `--reset` and `--configs`. Incus project names cannot contain underscores, must start and
end with a letter or digit, and must be 2–64 bytes long. Named yards default to `subyard-<yard>`;
set an explicit valid `INCUS_PROJECT` when that derivation is invalid. Names are preserved exactly.
Configuration inspection and editing remain available to repair existing settings. An underscore
in the yard name also requires a valid `YARD_INSTANCE_NAME` override because Incus instance names
use hostname rules.

Host/shared values for `INCUS_PROJECT`, `YARD_INSTANCE_NAME`, `SSH_HOST`, `SRV_VOLUME`,
`HOST_BASE` and `RESTRICTED_DISK_PATHS` are inherited by every yard as before. Generic
values keep their existing named-yard derivations. Loading or initializing a yard never
changes its resolved addresses automatically.

Two local configured yards cannot share a project/instance pair or a project/`SRV_VOLUME`
pair. The implicit `default` is always included; remote registrations are
excluded. Init, release activation, teardown, hard cleanup, config status and config apply refuse every
known collision, naming both yards, keys, source files/scopes and any already known marker
owner. Set the conflicting keys at yard scope for the non-owner. When ownership is
unknown, inspect the instance marker before choosing which yard to reconfigure. For a
shared `/srv` volume, separate its data before changing the volume address. A foreign `user.subyard.name` marker also refuses guest
inspection and power metadata writes. No live yard or data is renamed, moved, deleted or
relabeled automatically.

### Yard identity and rename

Every locally registered yard has a stable ID in `yards/<name>/identity.json`, which `yard update`
and `yard init` record. The ID lives with
the yard's registration: `teardown` keeps the yard definition, including its ID, so a yard
recreated from it is the same yard. `teardown --reset-config`, `teardown --full` or deleting
`yards/<name>` ends it, and a yard created later under the name is a replacement with a new ID.
Controllers keep their state under the name. A refresh follows a rename only when the name it
knew is gone and the ID it saw under that name in its previous snapshot now belongs to exactly
one served yard; otherwise the name wins and existing state stays.

`yard -Y OLD rename NEW` renames an owner-local yard; `--check` shows the plan without changing
anything. Where per-yard records live is decided in
[per-yard record keys](reference/decisions-and-glossary.md#per-yard-record-keys). The yard keeps its ID, projects, running instance and its native Incus project,
instance, `/srv` volume, host base and SSH host: the rename pins the values derived from the old
name at yard scope. Before it moves `yards/OLD` to `yards/NEW`, it keys the yard's network links,
isolation binding and network ACL label and its saved resource endpoints by the yard's ID (the
enforced rules and open connections stay); these then need no move. It relabels the Incus
ownership markers and locks the yard's SSH-agent grant. Running project
environments keep the old `SUBYARD_YARD_NAME` until they restart. Controllers follow the rename
on their next inventory refresh: the route, routing state, a local alias's `OWNER_YARD_NAME` and
the yard of each SSH credential peer at that owner move to the new name. An alias from the Git
settings source stays as the source has it, and the refresh warns with the `OWNER_YARD_NAME` edit
to make in the source. When the new name is already taken, controllers
keep the old state and print a warning.
A refresh interrupted during the move fails and keeps its previous snapshot, so the next refresh
finishes it. The SSH client config gets the `Include` of the new snippet before the
yard moves; afterwards the snippet moves and the old `Include` goes. A symlinked
`~/.ssh/config` is read through its link and replaced by a regular file, as `init` does.

Profiles whose owner services keep per-yard state, such as the GitHub broker, are removed under
the old name and applied again under the new one; their services are unavailable for a few
seconds. If a service cannot be applied under the new name (or, when an interrupted rename rolls
back, under the old one), the rename still finishes and prints a warning that asks you to fix the
problem and run `yard -Y NAME profile enable PROFILE`. A yard that only uses test VMs keeps its client state inside the guest, and a lease it
holds stays valid: the lease is bound to its credentials, and its yard name is a label recorded
when the lease was granted. Exclusive credentials this host assigns to the yard by name are
assigned to its ID with their next assignment epoch, and peers follow on their next sync. The plan you confirm is bound to the
state it shows: if the yard changes before the rename starts, it stops and asks you to review
the new plan.

The rename never writes the Git configuration source. A yard with settings in its synced copy
refuses, with its other refusals: rename `yards/OLD` to `yards/NEW` in the source repository, run
`yard config sync`, then run `yard -Y OLD rename NEW`. That sync moves only the synced settings:
the yard stays registered as OLD with its instance (a yard defined only by the source keeps an
empty local registration), sync records the pending rename in `.sync/pending-yard-renames/OLD`,
every later sync and `yard config sync status` name it instead of an init of NEW, and the rename
adopts the settings already under `yards/NEW`. If the source already holds an unrelated
yard named NEW, the rename merges OLD's local settings into it. Sync recognizes the pending rename
only when it removes exactly one yard definition and adds exactly one; otherwise it deletes the
removed yard as usual, which a yard with state still refuses.

The rename refuses the `default` yard, remote aliases, flat registrations, service
yards, credentials another host governs, per-yard profile state without an owner service (such
as the test-VM route a yard that runs the test-VM backend publishes under its name), pending
developer-identity, activation or reset work, a pending release transition, configuration sync,
HostID rename, hard cleanup or owner-inventory journal, a persist transfer of a running yard
that `init` has not finished, Incus ownership markers or a network ACL of another yard, a yard
whose teardown is removing it from the network policy, and any existing trace of the new name,
including a network link. A yard without its own stable ID, and one whose instance marker
names another ID while the network policy names the yard, are refused too.
It reports every refusal it finds; after these checks pass, a rename that has moved `yards/OLD`
always finishes. The journal `.sync/yard-rename.json` blocks other mutating
commands until the same rename command runs again: before `yards/OLD` moved it rolls back and
retries, afterwards it finishes the rename. Edits made in the meantime are kept.
Incus cannot change the network ACL of a running isolated yard, so a running yard whose ACL still
carries its name is refused: restart it with `yard -Y OLD stop` and `yard -Y OLD start`, which
labels the ACL with the yard's ID, then retry. A stopped yard's ACL is relabelled by the rename.

When every release gate blocker is a native-target collision or foreign marker, local
`config set` and `config unset` of `INCUS_PROJECT`, `YARD_INSTANCE_NAME` and `SRV_VOLUME`
remain available at yard or host scope. Other blockers and Git/shared-scope writes retain
their ordinary admission checks.

For a new named yard under custom host values, create its protected `config.env` definition
and set its native addresses at yard scope before init:

```sh
yard -Y demo config set INCUS_PROJECT subyard-demo --scope yard
yard -Y demo config set YARD_INSTANCE_NAME yard-demo --scope yard
yard -Y demo config set SSH_HOST yard-demo --scope yard
yard -Y demo config set SRV_VOLUME yard-srv-demo --scope yard
yard -Y demo init
```

An unmarked existing instance is preserved; a conflicting definition still requires the
same explicit yard-scope repair.

### Passwordless sudo inside the yard

`DEV_SUDO` takes one of three values:

| Value | Effect after `yard init` |
| --- | --- |
| `prompt` (default) | The yard's developer account runs commands as guest root without a password. Claude, Codex and OpenCode ask for approval before `sudo`, `su`, `doas`, `pkexec`, `sudoedit` and `run0`. |
| `yes` | The grant stays as with `prompt`, and the agents run sudo without asking. |
| `no` | Subyard removes its managed sudoers grant and installs no sudo approval rules. Docker group access remains; see below. |

Set `DEV_SUDO` at shared, host or yard scope, or for one command, and run `yard init` to apply it.
Hermes and Amnezia yard presets explicitly set `DEV_SUDO=no`.

The earlier values `1` and `0` are deprecated aliases of `yes` and `no`. An existing assignment
keeps its behaviour across `yard update`, and a yard whose `0` becomes `no` has nothing to
reapply. `yard check` and `yard config validate` report each such assignment with its file, its
line and the replacement. Any other value is refused. Runtimes before v0.31.0 refuse `yes`, `no` and `prompt`, so replace `1` and `0` only after every
owner host that reads the file runs v0.31.0 or later, for example
`yard -Y <yard> config set DEV_SUDO no --scope yard --yes`.

Absent `DEV_SUDO` meant no grant in v0.30.0 and means `prompt` since v0.31.0. After an
update from v0.30.0 through v0.42.0, release activation reprovisions the coding agents of each running yard without an
assignment with the default `prompt`, so they ask before sudo from then on; the grant itself
appears on the yard's next `yard init`. Stopped yards stay unchanged until the release reaches
them, at the latest on their next `yard init`. Set `no` there to keep the yard without sudo and
run `yard init`.

Older runtimes refuse `DEV_SUDO` at shared scope: publish a shared value only after all owner
hosts are updated, and until then keep it at host or yard scope.

`prompt` is a guardrail against casual escalation, not a security boundary. It covers commands
an agent writes directly. Scripts, Make targets, aliases, setuid binaries and access to the
Docker or Incus socket bypass it. `no` removes only Subyard's managed sudoers grant: the developer
account stays in the guest's `docker` group, which is root-equivalent inside the guest, so remove
that access as well when the agent must not become root. Provisioning reconciles the sudo
rules independently of [Git approval](#commit-and-push-approval-prompts):

- Claude: `permissions.ask` entries in the root-owned `51-subyard-sudo-approval.json`
  drop-in, plus the managed hook's sudo gate.
- Codex: `prompt` prefix rules in `51-subyard-sudo-approval.rules.inc` under `/etc/codex`,
  projected into the native requirements alongside the managed hook's sudo gate.
- OpenCode: `ask` entries from `51-subyard-sudo-approval.jsonc` in the shipped home template
  `~/.config/opencode/opencode.jsonc`. This policy lives in the developer's home, not a root-owned
  file. A custom `AGENT_opencode_CONFIG` source gets no sudo ask entries, and OpenCode's project,
  agent and UI permissions, including an `always` answer, can allow sudo again.
- pi: unsupported; it has no per-command approval gate.

On a yard that had no grant, `yard init` publishes the `prompt` grant only after the selected
agents' approval policies are installed and verified, so an interrupted init leaves the yard
without sudo rather than with sudo and no prompts.

For Claude and Codex, the hook applies the [Git approval rule](#commit-and-push-approval-prompts)
to `sudo`, `su`, `doas`, `pkexec`, `sudoedit` and `run0`. A word that names one of them, also as
a path such as `/usr/bin/sudo` or after `=`, is a mention. Use the bare command, such as
`sudo apt-get install …`, at the start or after a plain prefix, to reach the prompt. Commands such
as `rg sudo src | head`, `which sudo`, `du -su` and `cat /etc/sudoers` run as usual, and
`git commit` counts as a listed command here, so `git commit -m 'Fix sudo'` does too. Expected
false positives include `man sudo`, `grep sudo . 2>/dev/null`, a heredoc file that mentions sudo,
`gh pr create --title 'Fix sudo'`, `ssh host 'sudo …'`, and a word that glues a name after `=`
or `,`, such as `--user=su` or `a,su`. For Codex the whole command must be
plain, because Codex would otherwise run it without asking. The Git approval limits apply here
too. In addition:

- Claude blocks a Bash call if the hook fails or times out. Codex continues its normal
  permission flow on hook failures and timeouts, so only its direct sudo prompt rules remain.
- OpenCode has no hook; its ask patterns match only the bare command.

`yard status` names the configured mode, and its Codex rules line reports the installed sudo
prompts; `claude-policy-check` reports the installed Claude rules. Existing sessions keep their
loaded policy until restarted.

After an upgrade, an existing yard that inherits the shipped default gets the grant on its next
`yard init`. Release activation leaves the guest sudoers file alone. `yard config show DEV_SUDO`
shows the desired value and `yard status` names it. `yard config status` does not inspect guest
sudoers, so it can report a clean yard while the grant still awaits `yard init`. The installed
record keeps `yes` and `no`; an installation without one, also from an older runtime, counts as
`prompt`. A change of mode is listed as a pending init-owned setting, but release activation and
`yard integration` also reprovision the agents and record the new mode without reconciling sudoers.
After `yard config set DEV_SUDO no` and then `yard update`, for example, pending init and
`yard status` look clean while the old grant remains; a change from `no` to `prompt` likewise
leaves the yard without a grant. Run `yard init` after every `DEV_SUDO` change.

To disable the grant across owner hosts, publish a shared override in the connected private
configuration repository:

```sh
yard config set DEV_SUDO no --scope shared --git
```

Run `yard config sync pull` on the other owner hosts, then run `yard init` for each yard where
you want to apply the change. Host, yard and command values follow the scalar precedence above.
Restrict write access to the configuration repository to trusted operators.

Upgrade all owner hosts before publishing a shared `DEV_SUDO` assignment. Runtimes before v0.31.0
reject the shared scope and the values `yes`, `no` and `prompt`.

### Git identity

`GIT_USER_NAME` and `GIT_USER_EMAIL` are syncable string settings. Set them in shared,
host or yard scope, or override them for one command. `yard init` writes each nonempty
setting to the developer's global Git `user.name` or `user.email` inside the yard. Its
`git-identity` stage observes and repairs drift only for those configured identity keys;
other Git settings remain untouched, apart from the existing `safe.directory` policy.
An unset or empty setting keeps the host Git identity fallback, without owning that key
or reporting identity drift.

Save portable identity settings in shared scope and synchronize them through the existing
private config Git workflow. Run `yard config sync pull` on each owner host, then
`yard init` to apply the identity changes; there is no automatic pull. Host-side commits,
including config sync and typed writers with `--git`, continue to use the host's Git identity.

The former `$DATA_HOME/gitconfig` drop-in is no longer supported. Release readiness refuses
activation while it exists, suggests commands to import its identity keys, and lists other
keys for manual preservation. Move or delete the file after preserving its settings;
Subyard never edits or deletes it during migration.

### Yard resource limits

`LIMITS_CPU` and `LIMITS_MEMORY` are optional Incus resource limits for both container and VM
yards. A nonempty value is applied at creation and reconciled on existing yards by `yard init`.
Changing a value in configuration takes effect on the next init; readiness checks report a
differing local instance limit as drift.

Before changing a limit on a running yard, init stops it through the existing guarded lifecycle
and then uses the normal temporary-power and finalization flow to restore its desired power.
An intentionally stopped yard returns to stopped after init. Matching limits are left untouched.
Empty or unset values leave manually installed and inherited Incus limits in place; clearing a
setting does not remove a previously applied limit. Subyard imposes no default CPU or memory cap.

`VM_CPU_WEIGHT` optionally assigns a VM a host CPU scheduling weight from 1 to 10000.
The normal Linux cgroup weight is 100; larger values receive a larger relative share under
competition. The owner persists this policy and reapplies it through init, start, network
reconciliation and host boot. It requires systemd and cgroup v2 with unrestricted source
ancestors: Subyard refuses to bypass operator service or slice ceilings. Unset values retain
an installed policy. A direct external Incus restart requires a subsequent product start or
init to restore the scheduling scope.

## File settings

Known file settings, such as coding-agent configuration and rules, start with a shipped file and may
be replaced by the matching file under `overrides/shared`, `overrides/host`, or a yard's
`overrides` directory (including `yards/default/overrides`). Git-derived files are cached under
`.sync/settings/` using the same relative paths. Their precedence is shipped, Git shared/host/yard,
local shared/host/yard, then a command override. A local shared file therefore overrides a Git yard file.

These directories currently override known file settings only. They are not generic scalar
configuration directories.

For a coding-agent `CONFIG` whose destination ends in `.json` or `.toml`, Subyard owns the fields in the
selected template and preserves fields added by the running tool. This includes Orca's Claude
`hooks` and `statusLine`, and Codex's `hooks`, `projects` and `tui`, when the template does not define
them. The destination selects this policy;
importing a template from a renamed source does not change it. `RULES`, JSONC and other formats
keep exact byte replacement and comparison.

JSON objects merge recursively. Arrays, scalars and `null` replace the whole value at their path;
an empty object requires an object but preserves added children. A later template removes fields
owned by the previous template, preserving unrelated siblings. Changing an object to a scalar or
array replaces that entire field. Removing a template's field before its first recorded application
cannot remove an older default automatically: first adoption preserves fields absent from the
current template.

TOML tables follow the same field ownership rules, including nested tables; arrays are owned as
whole values. Runtime additions and formatting changes do not cause drift, but changes to managed
values or TOML scalar types do. Applying an already matching TOML document preserves its text;
when managed values need changing, serialization normalizes formatting and removes comments while
preserving unmanaged values. TOML parsing uses Python 3.11 or newer in the yard, and the writer is
embedded in the release, so existing yards need no extra Python package for observation or repair.

`yard init --configs`, `yard config apply`, provisioning checks and release activation share this
ownership contract. Read-only checks compare managed fields and their ownership baseline,
so runtime additions do not trigger a release migration. The first application records a root-owned
baseline under `/var/lib/subyard/config-materialization` inside the yard. It contains only asset
identity, schema version, template digest, owned paths and a digest of the owned values, never
configuration values. A missing or
outdated baseline requires application even if the managed values already match.

Legacy TOML baselines bind the original template's exact bytes, including comments.
An integration can ship historical templates in `config/agents/<id>/legacy-config/*.toml`
so initial integration adoption can verify an unchanged older document after the template changes.
The historical file must match the baseline's SHA-256 and owned paths, and the document must still
match all historical owned values. Runtime additions remain untouched. Unknown templates and
changed owned fields remain conflicts; the new template alone is not proof of prior ownership.
For releases that wrote JSON/TOML before baselines existed, the complete file must instead match a
shipped historical template byte for byte. It must be a developer-owned regular file with mode
`0644`, one hard link, no prior lock or receipt, and no historical owned paths missing from the
current template. Assessment is read-only; ordinary application then publishes ownership evidence.
JSON predecessors use `legacy-config/*.json` in the owning integration. A raw config can pin one
historical digest in `legacy-config/<destination-basename>.sha256`; it is accepted only during
confirmed initial adoption with the usual file metadata checks, and is not persisted as ownership.

Subyard serializes its own writes per asset and replaces a destination only when the guest still
holds the bytes that the refresh was planned on, before updating the baseline. Replacements preserve
the existing file mode. New documents use mode `0644`. An already converged file keeps its bytes and
gets its owner and mode back, unless another name links the same file. Retrying an interrupted
application converges. Invalid JSON or an invalid baseline fails without overwriting it; diagnostics omit
configuration contents. Running tools do not share Subyard's lock: a file that a tool changed after
the plan is kept and reported as changed, the other files of the refresh are still written, and
`yard -Y NAME config apply` plans again on the new bytes. A destination that is not a readable
regular file, such as a symlink, is kept; `yard -Y NAME config status` and the refused apply name it
with the step to replace or remove it. Such a yard, or one whose files cannot be assessed, is refused
alone: `config apply --all-local`, `config sync --apply` and a release activation repair still refresh
the other yards and report the refused yard with its files and next step. Invalid TOML, like invalid JSON, fails
without overwriting the current document or printing its contents.

## Per-yard coding tool selection

```sh
yard integration status --json
yard -Y default integration enable codex
yard -Y default integration disable codex
yard -Y default integration status codex
```

`CODING_TOOL_INTEGRATIONS` selects the complete requested set through profiles and
persistent configuration. Integration enable/disable writes a yard override in
`yards/<name>/config.env`. An empty assignment explicitly selects no integrations;
an absent assignment remains distinguishable from empty. The compatibility input
`AGENTS=none` means empty. Duplicate IDs and dependency cycles are errors, and so are unknown
IDs, except in an operator settings file or Git source, which drops them
([Settings of newer releases](#settings-of-newer-releases)).
Dependencies declared with `AGENT_<id>_DEPENDS` are computed separately: enabling such an
integration also makes its dependency effective, and disabling a dependency that a selected
integration still requests is rejected. Status reports the requested
set, effective set, dependency reasons, configuration source and observed yard readiness.
An ID filters membership and dependency details; readiness describes the whole yard.

For an absent named yard, `yard -Y example init` creates a protected local definition and
chooses an available owner-local `SSH_PORT` in its confirmed plan. It explicitly saves empty
`YARD_TEMPLATE`, `ENVIRONMENT_PROFILES` and `CODING_TOOL_INTEGRATIONS`, so the new base yard
selects neither a preset, environment profiles nor coding tools. These are independent settings.
An existing yard's plain init preserves its saved selections and endpoint; an interrupted init
resumes through the same command. `--profile <name>` retains its named-yard preset behavior.

For registered yards, `yard init` uses the selection resolved from profiles and persistent configuration;
no tool-selection argument or explicit per-yard assignment is required. Default and
named yards inherit `claude codex pi` unless their profiles or
settings select another set. OpenCode stays available: select it explicitly, for example
with `yard -Y NAME integration enable opencode`. Init preserves inheritance, so later profile changes
remain effective. It only canonicalizes an explicit local legacy `AGENTS` assignment;
registered configuration sources are consumed without a local selection write.
Subyard does not infer intent from installed binaries or change other yards during
adoption. The default yard uses the same scalar and file configuration layout as
named yards. An explicit empty selection stays empty. A local selection overrides the Git fallback;
use `config set CODING_TOOL_INTEGRATIONS "<requested tools>" --scope yard --git` to save the
selection in the registered source and immediately commit and push it.

Enable and disable require an existing, running yard with its core substrate ready.
A stopped or missing yard fails before confirmation or configuration changes. The
command never starts the yard. A running-state and exact-plan recheck also prevents
applying a plan after the yard has stopped. Remote changes are planned and executed
on the authoritative owner over one RPC session; the controller confirms the owner's
plan once. An older owner without the exact-plan capability must be upgraded first.

A confirmed operation saves desired configuration with a compare-and-swap guard,
then reconciles only the integration packages, configuration, links, hooks and owned
services. Full init uses the same integration reconciler. Failed application keeps
the requested set and returns an error; repeating the command repairs pending state.
An unchanged selection is a no-op only when the runtime is also converged. A temporary
selection override that conflicts with persistent configuration is rejected.

Disable stops only proven-owned services and removes only unchanged owned wiring.
Credentials, session history, session storage targets, explicit operator links,
unmanaged binaries and user CLI sessions are preserved. JSON/TOML retirement removes
owned fields while retaining the document and unrelated fields. If owned fields changed after
Subyard applied them, for example an operator removed, edited or replaced one, they no longer
prove which values Subyard wrote. Retirement then releases their ownership and leaves the
document byte-for-byte unchanged instead of refusing. A missing document, or a missing parent
directory, is released the same way: there is nothing to remove and nothing is created. This
includes a document the operator renamed or moved away. `yard integration status` and the
`yard init` plan warn which file is released and which owned fields stay in it. The
command that performs the release prints a result line naming the yard, the file and the fields
left in place, which Subyard no longer manages; when the list is too long it states only their
number. Remove those fields by hand if they are unwanted. A later enable applies the shipped
fields again with fresh ownership. A release records its reason, bound to the recorded fields,
before any ownership write and keeps it until that fresh ownership. Once its pending-retirement
receipt is written, an interrupted release resumes as the same release and never edits the
document, even if the operator restored Subyard's values in between. An interruption before that
receipt decides again from the document: restored values are then retired normally. An
interrupted ordinary retirement still accepts only the exact recorded before and after fields;
if its document is deleted meanwhile, it completes without a notice when nothing owned was left
in it, and otherwise refuses. A reason left behind by an older runtime after a rollback is
ignored when its recorded fields differ from the current retirement. It still counts when both
recorded no remaining owned field, for example a missing-document release followed there by an
ordinary retirement of the same document; the only effect is a release notice for that
retirement. While an installed configuration still selects a released document, for example
after an init interrupted before it stored its applied settings, `yard migrate` refuses and names
`yard -Y NAME init`; the installed view never writes a released document, whether it is changed,
invalid, missing or replaced by a link. A symlink or invalid document at the destination, ownership evidence recorded for a
different destination path, and missing or unproven ownership evidence still block retirement.
A disable after such a change or removal while release activation is stale stores only the
selection. `yard migrate --check` then names `yard -Y NAME init`, and `yard migrate` refuses,
because its installed-view repair would first restore the owned fields. Run `yard -Y NAME init`
to perform the release; a yard left in this state by an earlier release recovers the same way.
Materialization baselines keep the v0.14.0 format for retained-runtime rollback; extra
retirement evidence, including a release's reason, uses protected companion records under the
same lock. A corrupt release record refuses retirement and apply instead of being discarded. To
recover, inspect the record in the yard as root: it is
`/var/lib/subyard/config-materialization/<id>.release`, where `<id>` is the digest that
`printf '%s\0%s' dev /home/dev/.claude/settings.json | sha256sum` prints for the yard's
developer user and the destination. Remove only that file and retry; Subyard then decides from
the document and its ownership records alone.
The root-owned inventory under `/var/lib/subyard/integrations` records artifact identity and digests;
it is ownership evidence, not another desired-state store. Missing, legacy, corrupt
or changed ownership evidence can block cleanup with a conflict instead of deleting
unproven artifacts. After inventory initialization, newly created unrecorded runtime
files remain unmanaged and are preserved; selecting an integration does not authorize
replacing an occupied unowned file or link. Fix reported conflicts before retrying.
The shared project-hook dispatcher and hook list can acquire inventory evidence when
their bytes exactly match the desired core files, or the dispatcher matches its known
published predecessor, and their ownership, modes and parent directories are protected.
Ordinary legacy yards can establish their first inventory through a confirmed
`init` or release update when the persistent selection is unchanged. The plan
lists the paths it will manage. Existing plain files and links must match the
selected templates, targets and metadata exactly; existing JSON/TOML documents
also need a protected matching materialization baseline or the exact pre-baseline JSON/TOML proof
described above. Unrelated fields and
session targets remain preserved. Unknown or changed state fails before adoption.
`yard integration status` assesses this same initial adoption without changing files or
creating inventory. Matching legacy artifacts appear as pending work; a conflict identifies
every independently determinable artifact or prerequisite that prevents adoption.
Release activation reconciles running ordinary yards before refreshing their configs,
including unfinished inventory application. Stopped yards remain unchanged.
Integration enable/disable does not perform this initial adoption. Interrupted
release updates resume within the same approved desired artifact scope.

A retired integration ID stays valid in authored settings: it is filtered at load, listed as
retired and ignored in `yard integration status`, and its old settings are discarded without
rewriting the file. `yard integration enable <id>` and `yard config set` refuse it, while
`yard integration disable <id>` removes it from the yard's selection. A dependency that only the
retired integration requested stops being effective, keeps its binaries and authorization, and
can be selected again, for example with `yard integration enable codex`. Removed integrations have no guest cleanup hooks. Existing
files and services remain untouched, and retirement never starts a stopped yard. See the
[retired input contract](reference/shipped-integration-contract.md#retired-package-compatibility).
A previously accepted `AGENT_<name>_CLEANUP` value is ignored in the same way.

When an update is blocked before activation, its diagnostic names the downloaded candidate's
`bin/yard-engine` directly. Use that printed command on the owner host: the active older `yard`
may not support cleanup yet. After cleanup, repeat the update.

Cleanup uses a read-only observation followed by the shared typed confirmation and an exact-plan
recheck. Subyard sends the hook to the running yard and invokes it as
`sh -eu -s -- observe|apply DEV_USER DEV_UID EXPECTED_FINGERPRINT`. Observation writes exactly one
JSON object with a lowercase SHA-256 `fingerprint`, a `changed` boolean and public-safe `steps`.
A meaningful failure may instead write an object containing a safe-name `code` and bounded,
public-safe `message`. Apply receives the observed fingerprint, must recheck it before mutation,
and may return the same observation shape; Subyard observes again afterward to verify convergence. Hooks must not include
credentials, configuration contents or other secrets in fingerprints, steps, errors or output.

Integration enable/disable saves the requested selection locally, including when a Git source is
registered. `config sync --apply` refreshes file consumers and does not replace the integration
lifecycle. To publish the selection, use `config set CODING_TOOL_INTEGRATIONS "<requested tools>"
--scope yard --git`; a pre-existing local selection remains effective until it is unset.

`integration status [--json]` lists the whole coding-integration catalog for the selected yard.
Each row explains requested and effective selection, dependencies, role suppression and the
winning and overridden sources. Component health is inspected only for selected components;
the top-level `observed` field describes yard convergence (`observed_scope: "yard"`). A ready
yard does not establish that an unselected component is running. `profile list [--json]` lists
all shipped environment profiles, including provision hooks, resources and role-forbidden
profiles. Its selection reasons distinguish declared defaults, explicit empty lists
and inherited Git selection from local overrides. For each profile it also names the settings level that selects or
removes it and what that level overrides; see [profile levels](#adding-and-removing-profiles-by-level).
When no setting names a profile, only eligible profiles declaring this yard in `default_yards`
are selected. An explicit empty `ENVIRONMENT_PROFILES` list selects no profile, provision hook,
resource or extras. A profile without a
descriptor must be selected explicitly. The same resolved effective set governs provision,
extras, resources and project target admission; project settings cannot silently expand it.
Activate a profile before importing or starting a project that targets it. Existing projects
can still be stopped or removed after their profile is deselected.

#### Adding and removing profiles by level

`ENVIRONMENT_PROFILES` is a complete list. `ENVIRONMENT_PROFILES_ADD` and
`ENVIRONMENT_PROFILES_REMOVE` change the set by name instead, so a yard keeps following the
defaults and the shared settings. Subyard walks the levels in the ordinary order (Git shared,
Git host, Git yard, local shared, local host, local yard), starting from the profiles that declare
the yard in `default_yards`. At each level:

1. an `ENVIRONMENT_PROFILES` list, where one is saved, replaces the whole set;
2. the names in `ENVIRONMENT_PROFILES_ADD` are added;
3. the names in `ENVIRONMENT_PROFILES_REMOVE` are removed; a name in both is removed.

A higher level can therefore bring back what a lower one removed. Rules to know:

- At `shared` and `host` scope the two settings reach only the yard `default`. Another yard,
  including one made from a template, takes them only at its own `yard` scope.
- A list hides everything below it. Subyard never converts or removes a saved list:
  `yard profile list` says that it hides the lower levels and prints the commands that
  [replace it](#replacing-a-full-profile-list) without losing a profile.
- `ENVIRONMENT_PROFILES` itself is not allowed at `shared` scope, and neither addition nor removal
  can come from the command environment.
- A profile that this release does not ship, or that this yard's role does not permit, is left out
  when it comes from a shared or host addition; `yard profile list` shows why. The yard's own list or
  addition that its role forbids is refused.
- A profile that needs hardware a machine lacks stays selected there. Remove it for that host.

```sh
yard profile enable git-fetch                       # this yard only
yard profile enable git-fetch --scope shared --git  # every machine that syncs the settings repository
yard profile disable git-fetch --scope host         # except this host
yard provision android --scope host                 # a profile with a toolchain, for this host
yard profile list
```

`yard profile enable`, `yard profile disable` and `yard provision PROFILE` write these settings. They
edit the list instead when the level has one. A change that a higher level would hide is refused before
anything is written, with the name of that level. The profile's service or toolchain changes only on
the machine that runs the command. Elsewhere `yard config sync` names the newly selected profiles;
`yard init` or `yard provision PROFILE` installs them.

Releases through 0.42.1 ignore both settings with a notice: after a rollback, or on a host that is not
updated yet, additions are absent and removed defaults are selected again. To keep the set across a
rollback, save it as a full list first:
`yard config set ENVIRONMENT_PROFILES "<effective names>" --scope yard`, with the names that
`yard config show ENVIRONMENT_PROFILES` prints as effective.

#### Replacing a full profile list

Removing a saved `ENVIRONMENT_PROFILES` list on its own deselects every profile that only the list
names; their services keep running unselected. Save those names as additions first. Run the commands
that `yard profile list` prints, in their order, for example:

```sh
yard -Y default config set ENVIRONMENT_PROFILES_ADD 'android github' --scope yard --local
yard -Y default config unset ENVIRONMENT_PROFILES --scope yard --local
```

`config set` replaces the value, so the printed additions include the ones already saved. They also
include listed names that this release does not know, for the release that does. When the
list holds nothing beyond the defaults and lower levels, only the second command is printed. Defaults
that the list left out are selected afterwards; keep one out with
`yard profile disable PROFILE`.

A list at `host` scope (`--scope host` in the second command) also applies to the other yards of the
host, including yards made from a template. `yard profile list` covers only the yard `default`. For
every other yard without its own list, first save the profiles that it needs with
`yard -Y NAME config set ENVIRONMENT_PROFILES_ADD '<names>' --scope yard`, then remove the host list
and compare `yard -Y NAME config show ENVIRONMENT_PROFILES` with the set before.

The shipped `test-vms` role has `ALLOWS_CODING_TOOLS=false`. Its inherited tools are
suppressed, explicit nonempty selections fail, and agent-only utilities such as
`ccusage` are excluded. Cleanup of an existing running test yard uses the same ownership
checks and preserves broker keys, inner VMs, profile resources and test data. The role
does not restrict arbitrary software installed or launched by the operator. GitHub
remains an optional environment profile; Orca remains a profile resource. `ccusage`
is a core utility in ordinary yards, not a selectable integration.

## Capability skills inside the yard

Provisioned capabilities install user-level skills available from any project, including projects
without a Subyard checkout. Descriptions let agents select relevant guidance: core provides static
web preview, Android provides toolchain and broker-managed emulator use, and GitHub retains its
existing temporary authorization workflow. Skill presence records successful provisioning;
bounded live probes establish current readiness separately.

Codex discovers `~/.agents/skills`, Claude Code `~/.claude/skills`, and OpenCode
`~/.config/opencode/skills`. These directories link to one canonical installed copy per skill.
Links are ready before installing a client and persist through client enable/disable. Successful
profile provisioning registers profile skills. Static refresh updates content and removes disabled
providers without restarting capability services. In an installed runtime, missing links or other
skill drift can require a fresh assessed repair: run `yard migrate --check`, then `yard migrate
--yes` on the owner host without a yard selector. Completed release history does not authorize
ordinary initialization to repair core runtime drift. Foreign skills and conflicting paths are
preserved and diagnosed.

Preview guidance has moved out of global instructions, and Subyard no longer copies host
instruction files into a yard. An unchanged instruction copy that an older release made is
removed at the next refresh; changed content is kept and requires inspection. Agent
instructions come from the [user-dotfiles](user-dotfiles.md) profile, selected by default in the
`default` yard. See the
[delivery contract](../config/skills/README.md) for provider integration and ownership details.

## Coding-agent compatibility

Codex, Claude Code, OpenCode and pi can run directly in the yard. Their versions are not a
Subyard compatibility allowlist. In a measured default yard an idle OpenCode session held about
0.6 GiB of RAM and peaked at about 1.1 GiB; count that per running session when you size
`LIMITS_MEMORY`.

Agent versions belong to the agents. When Claude or Codex is selected and the developer has no
`~/.local/bin/claude` or `~/.local/bin/codex`, provisioning runs the agent's official installer as the developer:
`https://claude.ai/install.sh` or `https://chatgpt.com/codex/install.sh`. Each installer resolves the
current release and verifies it against the release's SHA-256 manifest. Claude lands in
`~/.local/share/claude/versions` behind `~/.local/bin/claude`, and Codex in
`~/.codex/packages/standalone/releases` behind `~/.local/bin/codex`. From then on each agent updates itself
in that location with its own updater, as upstream ships it: Claude offers and applies updates itself, and
Codex checks at startup and `codex update` replaces the installed release. Provisioning never replaces or
removes the developer's command; its check requires that the command answers `--version` as the developer,
and for Codex also `app-server --help`. `yard status` only reads it.

The installer download uses curl's own retries for transient failures, at most five within two minutes.
An installer that fails runs again, three times in all, because its own downloads may have no retry.
When the download or the last run fails, provisioning fails and the next `yard init` tries again. The Codex
installer resolves releases through `releases.openai.com` or GitHub's anonymous REST API.

Each upstream updater bounds its own disk use. Claude's keeps the two newest versions besides the running
and locked ones and removes the rest after an update and at startup. Codex's installer keeps the selected
release, the one before it and any release a running Codex uses, and removes the rest after each install
or update; it skips that cleanup while it cannot inspect every running Codex. Each version takes roughly
430 MB.

Legacy `CODEX_VERSION` and `CODEX_SHA256_*` assignments are ignored when loading existing
settings; new writes to these retired fields are rejected.

Claude and Codex are the developer's commands: a login shell finds them through `~/.local/bin`, which comes
first on the developer's `PATH`, and `yard shell -- CMD` puts `~/.local/bin` first too. A shell opened before
the install finds them after a new login. A developer rename moves the home; the yard init that completes the
rename reprovisions an agent whose check then fails. A paired Orca terminal
and Orca's native chat run the developer's commands, and an explicit path to another executable runs that
executable.

Claude can also be enabled after Orca has already installed and run its own copy.
The confirmed `yard integration enable claude` or `yard init` plan adopts only the
integration's declared persist directories (`~/.claude/projects` and
`~/.claude-memory`), and only where a real directory exists. Adoption never stops
sessions, never replaces a target entry and never crosses a mount point. The source and
an existing target must be owned by the developer and not writable by group or others:

1. Preflight lists every refusal at once: unsafe roots, unsafe, special or unreadable
   entries, a mount point in the source or the target, a source and target that are the
   same directory or contain each other (compared by directory identity, not by path),
   unsupported renames on either filesystem and missing space (the source size plus a
   1 GiB reserve on the sessions volume). Nothing is written before it passes.
2. It records the transfer in `<directory>.subyard-transfer.json`, copies every entry
   into a flat stage `.subyard-stage-<yard>-<id>` beside the target under new names
   created exclusively, then makes one catch-up pass that copies changed files again.
3. It renames the copies into the target without replacing anything. The target wins:
   an entry that already exists there is not transferred, and where the target has a
   non-directory in place of a source directory, that whole subtree is not transferred.
   The plan counts the entries that already exist in the target and gives an `ls`
   command for the target; their source copies are deleted with the backup. Entry names
   come from the yard and are not rendered. Only directories the transfer
   creates get the source modes; existing target directories are never changed. If the
   target refuses entries (permissions or space), every refused path is reported as
   pending configuration and there is no exchange; the next `yard init` restarts it.
4. One atomic exchange replaces the directory with a link to the target; the original
   directory lands at `<directory>.subyard-backup-<id>`. The path is never absent.
5. Finish removes the transfer's own stage copies, the backup and the record. Nothing
   is deleted or overwritten before the exchange.

Accepted limits: lines a session writes after the catch-up pass, or through a
descriptor held across the exchange, are lost with the backup, as are source entries
that were not transferred because the target already had them. A session that opens its
files by path writes into the target after the exchange. A foreign file deliberately
given the transfer's random copy prefix inside its stage is removed with the stage. Mount
points are recognized by mount identity on each opened descriptor, so a bind mount of the
same filesystem counts. The configured roots and their ancestors are trusted: root inside
the yard mounting over them during an operation is outside this guarantee. Process
interruption is tested; power-loss durability rests on the fsync order. The exchange
requires `renameat2(RENAME_EXCHANGE)` and `RENAME_NOREPLACE`. ZFS-backed yards are
unverified.

Finish deletes a backup only while it is still the recorded original directory on its
parent's mount. It never follows a link or enters a mount. Anything finish cannot remove
(a changed backup, a mount inside it, foreign entries in the stage, or a filesystem error
such as a denied access) is kept and the record is removed anyway. `yard integration status` lists each retained
`<directory>.subyard-backup-*` and `.subyard-stage-<yard>-*` by its declared directory and name
prefix, a short digest of its name, its size (or unknown) and a `find` command for it; remove it
manually once its data is no longer needed.
Retained items are state, not a warning, and never block activation, init or deselection.

Transfer state is independent of the selection. An adoption interrupted before the
exchange restarts on the next `yard init`: its stage copies are discarded and the transfer
starts again; copies already in the target stay and win. If the integration is deselected
first, the transfer is cancelled: the directory is unchanged, staged copies are discarded
and copies already in the target are kept. An adoption interrupted after the exchange is
finished by init, deselection or release activation. After deselection finish also
removes the link, but only while the transfer record names it and it points to the
recorded target; the data remains in the target. A link that a finished transfer
published but an interrupted reconcile never recorded as an owned artifact is removed by
init or disable of the deselected integration, disclosed in the plan, only while it is the
developer's link to exactly the configured target; release activation leaves it. Release activation finishes a
committed transfer but never starts or restarts one; finishing there is best-effort, and
another pending item can defer it to the next `yard init`, which completes it. A new
adoption stays pending configuration until `yard init`; release repair (`yard migrate`) defers
that yard and repairs the others, while an update stops before activation. That plain `yard init` of the yard is admitted as the release repair even
without configuration drift, when every pending item names the init of a yard as its next step
and one names this yard. Each typed transfer conflict is pending configuration with a next step and none blocks
unrelated commands. Transport failures and program crashes stop the operation as inspection failures.
`yard init` binds the transfer it disclosed: if the source, target, operation or the
listed existing entries change before provisioning executes it, nothing is transferred
and the next `yard init` shows the new plan. A plan that went stale in other ways stops
that operation and is not pending configuration. A repeated run without changes does nothing.

The destination JSON settings retain foreign fields, including Orca hooks, model
and theme, while Subyard applies `autoMemoryDirectory` and its `permissions` fields.
A document containing only foreign fields can be adopted without a historical
baseline. Invalid foreign documents, unsafe metadata and changed ownership
evidence still require explicit inspection or moving the foreign file aside.

Orca's agent-view command (`claude --plugin-dir …/orca-agent-view`) uses the same
developer command as its terminal and native chat. The Orca profile replaces a custom Claude
Command with its launcher; see [Orca projects and lifecycle](orca.md#projects-and-lifecycle).

When Claude is not selected, `yard integration status claude` and detailed
`yard -Y NAME status`
report the Claude that Orca runs as **unmanaged**: the developer's `~/.local/bin/claude` or an
Orca-installed copy. It remains self-updating and receives
no managed commit gate, persist links or instructions. This is informational state,
without a readiness refusal or warning. Orca does not depend on or automatically
enable the Claude integration.

Both agents update themselves alongside the managed policy. Codex's daemon also updates itself from
OpenAI, as upstream ships it.

#### Where Codex runs

An interactive `codex` from an SSH or VS Code shell prefers upstream's shared app-server daemon:

- **Plain `codex`:** the client is `~/.local/bin/codex`, but its turns, tools and model requests run on a
  copy of the package in `~/.codex/packages/app-server-daemon`, owned by the developer. The first plain
  client makes that copy and starts the daemon, which keeps running after the client exits. Later clients
  join it. If the daemon is stopped, the next plain client starts it again from the selected copy, not from
  `~/.local/bin/codex`.
- **`codex --no-daemon`:** runs entirely on the installed release. So does `codex exec`, including while a daemon
  runs.
- **Orca:** terminal and native chat launches add `--no-daemon`, run the installed release and do not start a
  daemon. Its launcher skips that for `agents`, `queue` and `--remote` launches, and for every launch when the
  server sets `ORCA_CODEX_ISOLATE=0`; those use the daemon as a plain client does.
- **Disconnects:** when a plain client's terminal dies during a slow tool, the tool finishes on the daemon
  and its result reaches the model. Under `--no-daemon` the tool stops with the client.

When Codex or Claude Code is selected, yard setup runs Bubblewrap as the yard developer and checks
that it can create user and network namespaces. If the probe fails in a container yard on a host
with AppArmor user namespace restrictions, provisioning loads the distribution's `bwrap` and
`unpriv_bwrap` profiles in the yard's verified AppArmor namespace. The host-wide restriction stays
enabled. Setup only creates this policy for a selected Bubblewrap consumer and continues to
reconcile any existing Subyard-owned policy after that consumer is deselected.

The boot loader verifies the two profiles against the Subyard ownership record in
`/var/lib/subyard/bwrap-apparmor-ownership` before loading either one. Setup repairs missing boot
registration and missing live profiles. Administrator overrides, unrecorded policy installations,
and missing or changed owned files require operator review. When a release update or
`yard migrate` refuses while inspecting this policy, the refusal names the yard, states that its
policy cannot be verified or reconciled and points to `yard -Y NAME integration status`; the
finding text comes from the yard and is not rendered.

To opt out, remove `codex` from the yard's `CODING_TOOL_INTEGRATIONS`, set `BWRAP_APPARMOR=off`
in the yard's settings, and run `yard init` for that yard. Setup refuses this setting before
changing the yard if Codex is still selected. With the opt-out approved, setup disables the boot
loader and unloads the two verified profiles, attachment first. Stop any affected sandbox jobs
before opting out.

#### Codex version drift

The daemon and the command can run different versions. `codex app-server daemon version` reports both, as
`appServerVersion` and `cliVersion`.

- Provisioning a new release moves the command only. Open sessions and new plain clients stay on the running
  daemon, and a newer client warns that the background service is older.
- With no `~/.codex/app-server-daemon/settings.json`, the updater is on and replaces the daemon with OpenAI's
  latest release, so the daemon can then be newer than the command. Open sessions survived this.
- `updater.autoUpdateEnabled` in that file is yours to set. Provisioning does not read or change it, or stop
  or remove the daemon. With `false`, the daemon stays on its version until `codex app-server daemon update`
  installs the latest release.
- A daemon update or restart waits for running work only briefly, so it can stop a long tool. Open sessions
  stayed connected.

See `codex app-server daemon --help` for the commands.

The approval policy held on every daemon version tested (0.162.1, 0.165.0, 0.166.0): a `git commit` prompted
and named the command, a declined one kept history, and an approved one added one commit. That includes a
daemon started before the policy was installed and a client on a different version. It remains a Codex
command policy, enforced by the Codex process, and plain turns run that process from a copy the developer owns.

#### The shared Codex daemon environment

All plain clients share one daemon, and their tools see the environment of the client that started it, not
their own. A variable set for one client did not reach its tools, and every other client's tools saw the
starter's value. Under `--no-daemon`, each client's tools see its own environment. Subyard's default
credentials do not depend on this: the default `SSH_AUTH_SOCK` is the stable `~/.ssh/subyard-agent.sock`,
GitHub tokens are per `subyard-github run` process, and Orca tokens go only to `--no-daemon` launches. A
forwarded per-session agent socket (`FORWARD_SSH_AGENT=1`) is captured from the starter and can go stale
when that session ends; use `codex --no-daemon` for work that needs it.

To keep one client out of the shared daemon, use `codex --no-daemon`. To turn off daemon auto-start for a
yard, `[features] daemon_auto_start = false` in the requirements file is honored and user configuration
cannot override it, but Subyard does not ship that, it does not stop a running daemon, and `codex agents`
still starts one.

#### Codex disk use and daemon recovery

Each release is about 430-520 MB under `~/.codex/packages/standalone`. Each selected daemon copy adds about 470 MB in the developer's
home under `~/.codex/packages/app-server-daemon/releases`. Replaced copies are not removed automatically.

If `~/.codex/packages/app-server-daemon` is removed while its state files remain, plain `codex` fails and
`--no-daemon` still works. Stop any daemon, then remove `~/.codex/app-server-daemon/daemon*` and
`~/.codex/app-server-control`; the next plain client copies the package again.

#### Converging existing yards

Provisioning installs the approval policy before it runs an installer and before it changes
anything in the developer's home, so no state below can prevent the policy.

Releases before this one installed root-owned agents: Claude at `/opt/subyard/claude/claude` and Codex under
`/opt/subyard/codex/releases`, behind `/usr/local/bin/claude` and `/usr/local/bin/codex`, and locked their
updates with `48-subyard-update-lock.json` and `check_for_update_on_startup = false`. `yard update` sees the
changed provisioning hooks and converges each yard: it removes both locks, installs the developer's own agent
as above, then removes the root-owned command. The root-owned binaries and releases go once no
process of that agent runs, whichever copy it runs; otherwise the next provisioning removes them. If the
installer cannot run, provisioning fails, the root-owned agent stays in place and the next `yard init` tries
again. An existing `~/.local/bin/claude` or `~/.local/bin/codex` stays as it is. Removal touches only the
command links, binaries and release and staging directories earlier releases created; an
installation directory that is a link or writable by another user stays as it is.

`yard update --rollback` runs the retained release's hooks. They install the root-owned agents and locks
again and remove a `~/.local/bin` link of the shape their installers made. The developer's version
directories stay until removed by hand, and updating forward again converges the same way.

Readiness trusts the installed checks. Running an earlier release's hook by hand on a current yard installs
its own layout and a check that passes, so `yard status` stays ready, and `yard init` repairs neither.
Copying the current release's `config/agents/claude/provision.sh` and `config/agents/codex/provision.sh`
into the yard and running them as root restores the current layout and both checks.

### Processes agents leave running

Claude Code and Codex can exit while commands they started still run. Provisioning registers a
`SessionStart` hook for both, in `/etc/claude-code/managed-settings.d/52-subyard-agent-processes.json`
and `/etc/codex/requirements.toml`. The hook moves a new session into a cgroup of its own and starts a
small watcher. When the agent ends, also after a crash or `SIGKILL`, the watcher ends what is left in
that cgroup: `SIGTERM`, then `SIGKILL` after two seconds.

- **After `/clear`** Claude's own background tasks go on, and everything that has left the agent's
  process tree ends.
- **Never ended:** other running agents with what they started, and shared daemons that a selected
  profile lists: Gradle, Kotlin, `adb` and emulator connections with `android`, VM lease keepers with
  `test-vms-client`. Without the `android` profile a Gradle daemon ends with the agent that started it.
- **Deliberate background jobs** end with the agent too, including `nohup` and `setsid`. Start a job
  that must outlive it from your own terminal or as a systemd service.
- **Not covered:** sessions that were already running when the update arrived, and the shared servers
  of `claude --bg` and plain `codex`. Each `claude --bg` session is covered. For Codex the full
  guarantee holds with `codex --no-daemon`, `codex exec` and Orca.

The cgroup is a scope of the developer's systemd user manager. Provisioning turns on lingering for the
developer so that this manager also runs without a login. A run measured by telemetry and an agent in a
[user service](#memory-limit-of-an-agent-session) get an inner cgroup where they are instead. If the
cgroup cannot be created when the agent starts, the agent works as before and what it leaves keeps
running; `/clear` does not try again. The report shows such an agent as not owned; the reason is in
`journalctl -t subyard-agent-processes`.

The report lists running agents and processes that no running agent has in its process tree any more,
including ones that a running session detached. It ends nothing by itself:

```sh
yard shell -- python3 /usr/local/share/subyard/skills/subyard-cleanup/agent-processes.py status
```

End a listed process with `kill PID` in the yard. A process started as root, for example with `sudo`,
survives the watcher; end it as root.
The report recognizes processes by the variables that Claude and Codex set for their commands, so one
that cleared its environment is missing from it.

### Memory limit of an agent session

The same hook limits the memory of each new Claude Code and Codex session, together with everything it
starts. A session above the limit is ended as a whole, and other sessions, terminals and services go on.
Workers of the `subyard-agent-bridge` skill have a limit of their own, and a nested agent shares the
limit of the session that started it. The settings are shares of what the yard shows in `/proc/meminfo`:

| Setting | Values | When empty |
| --- | --- | --- |
| `SESSION_MEMORY_PERCENT` | 10 to 100, or `off` for no limit | 75 |
| `SESSION_SWAP_PERCENT` | 0 to 100 | 25 |

```sh
yard -Y <yard> config set SESSION_MEMORY_PERCENT 60 --scope yard
yard -Y <yard> init
```

`yard init` applies a change without a restart; it holds for sessions that start afterwards, and until
then the change is listed as a pending init-owned setting.

The limit counts the page cache too, but the kernel drops cached files before it ends a session. It
cannot drop files in a tmpfs such as `/dev/shm`. A session close to its limit, from 95 % on, becomes slow
before it is ended.

- **When a session is ended,** its terminal shows
  `Subyard: this session and all it had started ended by its memory limit of 6144 MiB.` Resume the
  conversation with the client's own command. The report above lists the last five cases. If the kernel's
  counters were gone before they could be read, the text names both possible causes: this limit or a
  shortage on the whole machine. In that case there is no reason at all if the user cannot read their
  entries in the yard's journal.
- **When no limit can be set,** the client shows the reason at the start, and the report marks the agent
  with `no memory limit`. If the user manager answers too late, the limit may still arrive; the next
  `/compact`, `/clear` or resume starts the watcher.
- **When the whole host runs out of memory,** sessions are marked so that the kernel and `earlyoom` choose
  their processes before services.
- **Where it ends:** all sessions of a shared Codex daemon have one limit together, and so has everything in
  a tmux server that an agent started. If that server outlives the agent, a later end by the limit is not
  explained in the terminal or the report. Not covered are Docker containers that a session starts, coding
  tools without this hook, and sessions that were already running at the update.
- **An agent in a user service,** or in a user scope with a memory limit of its own, stays there without
  this limit and says so, because that unit ends or limits its own processes. Only from a service with
  `KillMode=process` or `none` and without a memory limit, such as Herdr's, does the agent move to a scope
  of its own with the limit.

### Commit and push approval prompts

`CODING_TOOL_GIT_APPROVAL` is a syncable setting with the values `off` (default) and `prompt`.
It governs Claude, Codex and OpenCode. Provisioning writes the Git prompt rules and hook
registrations for Claude and Codex to their root-owned managed drop-in and managed requirements,
respectively. Their home defaults carry no Git rules. OpenCode uses the shipped
`~/.config/opencode/opencode.jsonc` home template. To enable prompts for one yard:

```sh
yard -Y <yard> config set CODING_TOOL_GIT_APPROVAL prompt --scope yard
yard -Y <yard> init
```

Shared or host scope applies the choice to more yards. After an upgrade, the next
`yard init` removes the managed prompts on yards without an explicit `prompt` setting.
Until `yard init` applies a change, it is listed as a pending init-owned setting.
`off` removes the Git prompt rules. Claude and Codex keep their single Bash hook registration while
either policy is active. The hook reads which policies are installed and evaluates them together.
The Codex approval policy, reviewer and `rm` rule stay. `claude-policy-check`, `codex-policy-check` and `yard status` verify the installed
mode and accept either correctly installed policy. Existing sessions keep their loaded policy until restarted.
With prompts off, the remaining boundary for pushed changes is the remote's branch protection.

In `prompt` mode, Claude and Codex also use a managed Bash `PreToolUse` hook. It refuses a
literal mention of `git commit` or `git push` unless the client's own prompt covers it. A mention
is a `git` word, also as a path such as `/usr/bin/git`, followed by words that resolve to `commit`
or `push` after Git global options such as `-C` and `-c`, or a `git-commit` or `git-push` word
such as `/usr/lib/git-core/git-push`. Quotes, escapes and `$'…'` escapes are decoded first, and
a name inside braces or after `=` or `!` counts, as in `{git,} push`. The hook finds it anywhere
in the command text, including quoted strings, heredoc bodies and comments, without running or
expanding anything:

- A command without a mention runs as usual.
- A direct command reaches the client's prompt: it starts literally with `git commit` or
  `git push`, either at the start or after a plain prefix, as in `cd <directory> && git push`.
  Plain means simple commands of words joined by `&&`, `||`, `;` or `|`, without `$`, backticks,
  redirects, parentheses, newlines, comments or `&`, and not starting with a reserved word such
  as `if` or with an assignment.
- A mention in a plain command that starts with `echo`, `printf`, `grep`, `rg`, `which`, `type`,
  `ls`, `cat`, `head`, `tail`, `wc`, `cut`, `uniq`, `cd` or `true` is text, as long as every
  command of its pipeline is one of these or a direct command: `rg 'git push' docs | head`.
- Anything else is refused with a message that names the direct form.

Claude prompts once for a whole call, so the check ends at its first direct command. Codex
matches its prompt rules only against a whole plain command, so for Codex the whole command must
be plain: `git push 2>&1`, a variable or a `$(…)` substitution in the same command is refused.
Codex also runs a command with a glob such as `*` without asking, so for Codex unquoted words use
only letters, digits and `_@%+=:,./-`, and quoted words contain no `$`, backtick or backslash.
Commands such as `git stash push`, `git log --grep commit` and `git rebase` mention neither
action and continue through the normal permission flow. Expected false positives are commands
that only name an action outside that list, such as `gh pr create --title 'git push fix'`,
`grep 'git push' docs 2>/dev/null`, `ssh host 'git push'`, `git-push` in a URL or a man page
name such as `man git-push`, or a heredoc or comment that contains `git push`; use a plain form
or write the text with a separate command.

OpenCode's `prompt` template asks for direct `git commit` and `git push` commands. The `off`
template removes those ask patterns. Config refreshes also apply the template for the selected
mode. Custom config sources and OpenCode's project, agent and UI permissions retain their
usual precedence. Use `opencode-permission-check` in the project to inspect the resolved V1 defaults.

Limits:

- The hook is a client guardrail. It sees only names spelled literally: variables such as
  `$cmd push`, globs, aliases, scripts, Make targets and combined options such as `env -iSsudo`
  are outside its coverage, as are options that make a listed command run another one, such as
  `rg --pre`.
  Subprocesses and direct writes to `.git` are outside it too. Other Git subcommands such as
  `merge`, `cherry-pick`, `commit-tree` and `update-ref` retain existing behavior.
- The hook refuses a command longer than 256 KiB, whatever it contains, so that its scan always
  finishes within the client's hook timeout. Write longer scripts to a file and run the file.
- Claude is configured to block a Bash call if the hook fails or times out. Codex continues
  its normal permission flow on hook failures and timeouts, including its direct Git prompt rules.
- When Claude runs under an organization's server-managed settings, the yard's drop-in is not the
  effective source, so that policy must carry the commit/push ask rules and hook itself.
- A release without this setting refuses it wherever it is set, and refuses an installed snapshot
  that records `off`. Before switching to such a release, run
  `yard -Y <yard> config unset CODING_TOOL_GIT_APPROVAL --scope <scope>` at every scope that sets it
  (add `--git` for a synced assignment). Apply `prompt` with a command-scoped override
  for the final init (`CODING_TOOL_GIT_APPROVAL=prompt yard -Y <yard> init`) to clear the
  recorded `off` without leaving a persistent assignment.
- Updating an installation older than v0.14.0 (Codex) or v0.23.0 (Claude): agent sessions started
  after the home defaults are refreshed and before that agent's provision hook writes the managed
  policy get no commit/push prompt. Hooks run in the yard's agent order and stop at the first
  failure, so a failed earlier hook extends this until the next successful `yard init`.

### Codex permissions across projects

The default yard configuration permits local edits, builds, tests and network access without
approval, including ordinary Git commits and pushes. In `prompt` mode, managed rules classify
canonical direct `git commit` (including
`--amend`) and `git push` as requiring user approval across projects. Repeated single-use approval also depends
on the client's response behavior:

| Client | Yard mode | Approval evidence |
| --- | --- | --- |
| Terminal | Run `codex` without permission overrides. | The owning VM scenario checks local work, denial and repeated commit/amend/push prompts. |
| VS Code Codex extension | Select **Custom (config.toml)**. | Loads the yard defaults; client-specific denial and repeated single-use approval still need acceptance. |
| Orca terminal | Use **Manual** with empty Codex arguments; Subyard also removes the stock YOLO argument. | The owning VM scenario exercises the paired terminal, including denial and repeated Git prompts. |
| Orca built-in Codex chat | Use **Manual**; the Subyard adapter reads the effective Codex configuration for the chat directory. | The managed relay exposes only single-use choices and cancels session or rule-amendment responses. The owning fixture exercises the stock native-chat approval RPC and reconnect; the graphical Desktop UI is not separately certified. |

The terminal and Orca checks belong to the profile's
[`codex-permissions` VM scenario](test-vms.md).
Its coverage does not certify every installed client version or active session. In particular,
the Orca terminal and built-in chat are separate approval surfaces.

Codex provisioning installs root-owned `/etc/codex/requirements.toml` using Codex's native
[managed requirements](https://learn.chatgpt.com/docs/enterprise/managed-configuration).
It requires `on-request`, the `user` reviewer and, in `prompt` mode, commit/push prompt rules
independently of the home rules. Project settings, profiles, alternate `CODEX_HOME` and client flags cannot remove
these requirements. Incompatible overrides such as `never` or automatic review cannot take effect.
Subyard combines the independently reconciled Git and sudo rule fragments and the single hook
registration into the requirements file Codex loads.
The home config supplies the existing `danger-full-access` yard sandbox default; stricter sandbox
choices remain available. Use **Custom** in clients that offer permission presets: unrestricted
filesystem access and mandatory command approval are separate settings.

The home rules explicitly allow `rm`, including recursive cleanup of build fixtures. Without a
matching allow rule, Codex can still request approval for removal commands under `on-request`,
even with `danger-full-access`. The allow rule relies on the yard as the isolation boundary;
it does not limit removal to the current project. In `prompt` mode, the managed Git rules apply
independently.

After updating Subyard, run `yard init` to reconcile existing yards, then start new Codex sessions.
Existing sessions must be restarted to load the policy. `codex-policy-check` verifies the contents,
ownership and permissions of the requirements and the registered hook. `yard init` repairs managed
drift. Provisioning refuses to overwrite an existing requirements file owned by another policy.

This is a Codex command policy, not an OS boundary against another executable, alternative Git
spellings or direct writes to Git metadata. Yard root can change the requirements. Enterprise-managed
requirements can also have higher precedence; their effective policy needs separate acceptance.
The native terminal UI offers single-use approval for these managed rules. A raw app-server
client can submit `acceptForSession` even when the request advertises only `accept` and `cancel`;
a native probe confirmed that the next matching commit then runs without another prompt.
This is protocol behavior, not evidence that a terminal or IDE offers that choice. Managed
clients must preserve single-use responses. The Orca managed relay filters both offered decisions
and responses, cancels unsupported responses, rejects duplicate/stale approval IDs, and terminates
the native child when its client disconnects with an unresolved approval. It does not save approval
rules. Unknown approval protocols fail closed. VS Code's actual approval UI remains unverified;
**Custom** alone does not establish its single-use guarantee.

`yard status` runs the installed policy check and one offline Codex rule check in a running yard:

| State | Evidence |
| --- | --- |
| `rules-ok` | The installed policy, including its commit/push prompt rules in `prompt` mode, passed readiness; Codex's native home-rules matcher left the checked local commands ungated. The hint names the mode. |
| `incompatible` | Installed policy drifted, the native command failed, or the home rules did not meet the contract. Run `yard init` or review the rules. |
| `unverified` | Claude, OpenCode and pi have no supported offline approval check in Subyard. |
| `missing` / `?` | The CLI was not found, or the check was unavailable, timed out, or not run because the yard is stopped. |

The probe runs as the developer user with the default home CLI directories followed by system
directories on `PATH`. It uses the CLI capability directly, without interpreting its version
number. Standard guest utilities bound execution time and captured output. Raw CLI output and
configuration never appear in status; the guest returns only a result code. No model APIs,
agent sessions or updates are started by the check.

Codex uses its offline [`execpolicy check`](https://learn.chatgpt.com/docs/agent-configuration/rules)
to check that `git status` and `sh dev-check.sh` are not gated by a home rule. The commit/push
rules are verified by the installed policy check; an operator's own home Git rule is accepted.
These commands are arguments to the matcher; Git and scripts are never
executed. All default-home `*.rules` files participate.

`rules-ok` proves installed policy readiness and the home matcher result. Subyard does not inspect
active sessions or prove that a client displays approval requests. Other Git spellings such as
`git -C` and `git -c` are outside this check; matching raw `bash -lc` input also does not model
Codex's runtime shell decomposition. Single-use approval and denial require runtime acceptance.

### Other agent permission modes

For Claude, OpenCode and pi, status states the missing active-client evidence without launching
sessions. Installation checks do not certify an interactive approval UI:

| Backend | Shipped yard setting | Limit of the evidence |
| --- | --- | --- |
| Claude Code | `permissions.defaultMode = "bypassPermissions"`, with Bash allow. Native managed commit/push ask rules are enabled only in `prompt` mode. | Native SDK checks cover bypass/default, repeated Git approval, session allow updates, local/project allows and preservation of user/project denies. Those checks also cover `auto` with a synthetic classifier and the installed managed binary; they use the client's own classifier requests, so server-side auto-mode review is not covered. A native terminal fixture with explicit ask settings exposes only Yes/No and repeats the prompt. The Orca `managed-agents` lane covers stock Orca terminal arguments and Orca's built-in Claude chat with a synthetic model. Other IDE clients remain unverified; Subyard publishes no single-use guarantee for them. |
| OpenCode 1.x and 2.x | Global allow by default. In `prompt` mode, `permission.bash` adds commit/push ask patterns. | **Unsupported for the strict single-use contract.** Native `once` prompts again; `always` permits a later matching command without another prompt. Project/agent/UI overrides can weaken the defaults. Direct launch remains available. |
| pi | `defaultProjectTrust = "always"`. | **Unsupported for the strict single-use contract.** Project trust is not a per-command approval gate; Subyard supplies no verified outer gate. Pi support is partial. Direct launch remains available. |

`bypassPermissions` is the standard Claude mode in a yard, with `autoCompactEnabled: true`. Claude Code can offer on first launch to make
auto mode the default, with **Yes** preselected; decline it. Accepting writes
`permissions.defaultMode = "auto"` to `~/.claude/settings.json`, which `yard config status` reports as drift
and `yard config apply` restores. Declining leaves `yard config status` clean.

Claude provisioning installs root-owned drop-ins under `/etc/claude-code/managed-settings.d/`.
The Bash hook registration lives in
`49-subyard-approval-hook.json` and the Git and sudo ask rules in their respective `50-` and
`51-` drop-ins. Provisioning preserves other managed
files and user/project denies and
refuses foreign files at its own managed path. It does not enable `allowManagedPermissionRulesOnly`,
which would discard those user/project restrictions. `claude-policy-check` verifies that
the developer's `claude` answers its version, the drop-ins and hook, the managed instructions
`/etc/claude-code/CLAUDE.md` (delete only by literal absolute path), and that no update lock remains;
it does not show that an active client loaded the policy. Both `claude-policy-check`
and `codex-policy-check` report every refusal they can determine.
In a new client, inspect `/status` for the managed file/drop-ins source and `/permissions` for
the effective rules. A higher-priority enterprise policy or a CLI without native drop-in support
needs its own native acceptance; file presence does not prove that the client loaded it.

The rollback plan and result list the affected yard paths and manual recovery instructions.

Use `claude --permission-mode default` and one-time approval when inspecting native terminal behavior; the yard's
standard bypass mode is also covered by the SDK fixture. A native CLI terminal check using
`--permission-mode default --settings <fixture>` offered only Yes/No, approved two separate
commits only after two Yes responses, and retained the original HEAD after two No responses.
This terminal check used explicit ask settings; the installed managed-drop-in precedence and
session-update checks use the SDK. In `auto`, the same checks prompt for commit, amend and push, and
those commands appear in no request to the classifier.

Claude launched from Orca has its own acceptance under the installed drop-in, with a synthetic
model. A paired Orca terminal running the stock `claude --dangerously-skip-permissions` command shows
a prompt naming each commit, amend and push. An approved commit adds exactly one commit and an approved
amend adds none, a declined command keeps `HEAD` and the commit count, and the process image is the
managed binary. Orca's built-in Claude chat raises a pending approval naming each Git command, with
**Allow**, **Allow for session** and **Deny**, through Orca's agent session interface, with the same
commit counts. **Allow for session** does not suppress the next commit or push prompt.

Push is checked only as far as the prompt. The fixture remote is unreachable, so these checks show
neither a completed push nor that a declined push would otherwise have reached a remote. They also do
not cover real accounts or the rendering of Orca's desktop window. The prompt checks decline the auto mode
offer; a separate launch accepts it only to read the drift it causes. No other IDE selection has completed client
acceptance, so Subyard publishes no single-use guarantee for those clients.

Orca's Claude hook install and terminal launch keep `autoMemoryDirectory` and `permissions` in
`~/.claude/settings.json`. If those keys drift while Claude is selected, `yard config status` reports
drift and `yard status` shows `release NOT OK (migration-required)`; `yard config apply` restores them.

Claude's [SDK permission evaluation](https://code.claude.com/docs/en/agent-sdk/permissions)
checks explicit ask rules before permission-mode defaults. Native managed rules still prompt after
the SDK submits session allow updates; that evidence does not establish the layout or choices of
another terminal configuration or an IDE. See [managed settings](https://code.claude.com/docs/en/managed-settings)
for drop-in precedence and `/status` inspection. OpenCode's
[permissions](https://opencode.ai/docs/permissions/) include automatic approval and an `always`
response; a client that permits persistent approval does not provide the single-use contract.
Run `opencode-permission-check` in the intended project to inspect its native resolved V1 defaults
without printing configuration. It reports configured protected/ordinary decisions and the count
of agent permission overrides, then exits 3 with `unsupported-single-use` even when all checked
Git commands ask. An unavailable native config/schema exits 2 with `unverified`; OpenCode 2.x always
gives this result, because it no longer has the `--pure` option. This diagnostic
uses `opencode debug config --pure` (external plugins disabled), bounds native output to 1 MiB
and ten seconds, and emits only fixed decisions (`allow`, `ask`, `deny`, `unknown`). It does not inspect saved session
approvals, enforce rules, or certify an active client. In direct OpenCode, choose `once` or reject
each request; `always` and auto approval are outside the contract. OpenCode 2.x reads the shipped V1
permission format and applies its ask patterns. V2 plugins are not a managed Subyard surface. These limits also apply when Orca launches OpenCode.
Direct use remains available. Unsupported approval guarantees do not mean an agent cannot run,
and none of these settings creates an OS security boundary.

## Applying changes

Settings are resolved on every `yard` command. The `APPLIES` column in `yard config show` identifies
the consumer:

- `next command` means the resolver uses the new value on the next invocation;
- `yard init` means the value controls infrastructure or provisioning reconciled by `yard init`;
- `config apply` means a file setting can be refreshed in a running local yard with
  `yard config apply`.

Settings marked `yard init` store desired intent. On an initialized yard, changing
them does not require `yard migrate` or block ordinary commands before application.
Run `yard init` to reconcile the desired settings. Release readiness retains recorded installed
init-owned values while checking current helper bytes, protected receipts and ownership.
Repair after a completed release transition, including a completed rollback, uses that
installed view. An interrupted repair whose source equals its target retains the same view;
ordinary unfinished updates and rollbacks keep their desired view.
The repair direction does not change this choice. The installed view covers the integration
applied snapshot, including identity, profiles and effective integration selection, and core-guest
receipts, including recorded provisioning inputs such as `CCUSAGE_PROVISION`. Complete integration
snapshots also record absence. Init-owned values without an installed record, including
profile-owned settings, remain desired in both approving and resuming processes, including their
ordinary failures. Repairs by their owning runtimes use ordinary plan steps; these values are not
listed as pending init. Pending integration detection shares the activation yard loader's installed
overlay. Test-yard route inspection retains its ordinary desired configuration loading.

After the release is ready, fresh and resumed repairs list pending init-owned integration
settings and run ordinary `yard -Y NAME init` for the disclosed yards. Detection covers effective
integration selection, recorded integration inputs, identity and profile selection, and core
guest receipts. It does not detect resource limits or other init-owned changes outside those
records; apply those with explicit `yard init`, as before. Stopped, absent and unavailable yards
are listed without inspection. An unreadable desired integration source makes that yard
unavailable for pending detection; this inspection does not add a release blocker.
Uninspected yards are listed even when none is pending. Ordinary configuration loading,
including the outer update command, keeps its existing source validation.

Before each post-repair init, the listing is compared with the confirmed listing. Unchanged
settings use that confirmation; explicit `--yes` or `ASSUME_YES=1` also approves changed settings.
Otherwise changed settings require init's own interactive confirmation, or a printed continuation
command when no terminal is available. Ordinary admission and guards apply; all refusals are
reported while release repair stays complete. Settings irrelevant to effective consumers do not
remain pending after successful init. See [Release migrations](control-plane.md#release-migrations).

A retained shipped provisioning path follows the active release only when the current value is
that release's own copy; operator paths stay exact. A path captured through a process handle
follows that release's copy of the same shipped file even while another value awaits init.
When a recorded shipped hook moves to the active release this way, the integration's `AGENT_<id>_COMMAND`
and `AGENT_<id>_CHECK` take the values that release declares, or none. A recorded value stays only
when the current configuration sets the same value and its current hook is that shipped file.
A recorded value with a different one pending also takes the declared value until `yard init`:
the record does not show whether it was an earlier default or an operator override.
`yard profile enable` and `yard profile disable` record only the owner-service profile they apply.
Release repair restores the recorded installed profile selection; pending desired selection belongs to
ordinary init. Corrupt installed artifacts and unsafe configuration retain their existing guards.

| Installed consumer | Settings applied by `yard init` |
| --- | --- |
| Preview endpoint | `WEB_PREVIEW_HOST_PORT` |
| Guest usage reporter | `CCUSAGE_VERSION`, `CCUSAGE_SHA256_AMD64`, `CCUSAGE_SHA256_ARM64` |
| Coding tools and skills | `CODING_TOOL_INTEGRATIONS`, `CODING_TOOL_GIT_APPROVAL`, `ENVIRONMENT_PROFILES` with `_ADD` and `_REMOVE`, `ALLOWS_CODING_TOOLS`, `DEV_USER` |
| Memory limit of new agent sessions | `SESSION_MEMORY_PERCENT`, `SESSION_SWAP_PERCENT` |
| Custom integration inputs | `AGENT_<id>_COMMAND`, `_CHECK`, `_HEALTH`, `_PROJECTS_CHANGED`, `_DEPENDS`, `_PERSIST` and configured provisioning paths |
| Credential tools | `SUBYARD_AGE_VERSION`, `SUBYARD_SOPS_VERSION` and their `SHA256_AMD64`/`SHA256_ARM64` pins |

A failed `integration enable` leaves that yard's integration drift. While it remains, the yard
admits only its repair commands, so `integration enable` is refused; after the hook is repaired,
run `yard -Y NAME init`, which applies the same integration with a fresh native plan and retains
the completed release journal.
The protected integration inventory retains validated non-secret applied inputs.
A failed apply keeps the previous baseline; successful verification publishes the
new one. Before editing an older installation without that baseline, authoring
captures its independently verified current configuration. Start a stopped affected
yard first; an unverified or conflicting legacy installation must be reconciled
before its old settings can be adopted. Host-scoped writes check every affected
local yard, including whether its own override masks the change.
Changing `DEV_USER` on an installed yard is reconciled by plain `yard init`; no
release migration is required. The confirmed plan renames the verified existing
account and its private primary group, keeps their numeric UID and GID, and moves
the canonical home in place. Managed profile owners rebind their own account
references; user data and unrelated configuration remain intact. Owners of the
applied profile selection and deselected profiles that are still installed take part;
a profile selected in the same init is installed afterwards for the new login.
`DEV_UID` changes
are not account migrations. For a stopped yard, the same plan may temporarily start
it for inspection and restores its desired power afterwards.

The rename briefly stops the managed SSH listener and affected profile services.
Existing developer processes must exit first; init refuses to kill them. Systemd
lingering moves to the new login; while it is enabled, init refuses as long as the
developer's user manager runs services other than idle profile services that the
rename stops. Foreign accounts, homes, shared primary
groups, nested mounts, unsafe ownership and installed owners without rename support
refuse before the account changes.

If interrupted, retry plain `yard init` with the same desired configuration and
installed source; other mutations stay blocked until it completes. `teardown --full`
remains available for complete removal. Once the rename is committed, a later init
hook failure leaves the new account usable; rerun init for the remaining settings.

Changing `ENVIRONMENT_PROFILES`, `ENVIRONMENT_PROFILES_ADD` or `ENVIRONMENT_PROFILES_REMOVE` takes effect for project admission on the next
command. Retained project cleanup, yard stop and shell access remain available
when only the saved guest-facts selection awaits application. A valid current
facts snapshot with a different `selected_profiles` list does not make the release
unready. Run `yard init` to apply the selection and refresh the snapshot; saving a
setting does not write guest facts. Version, identity, integrity and incomplete
helper-refresh failures remain release readiness failures.

`yard config status [--all-local]` checks only materialized file settings in running local yards.
`yard config apply [--all-local]` refreshes those consumers after confirmation. Neither command is a
Git transport command. Configuration readers (`fields`, `show`, `paths`, `status`) remain available
while a release transition needs attention. If a completed, verified release needs only materialized
configuration repair, `config apply` can perform that bounded repair after its normal confirmation.
It rechecks the protected release state before writing and requires release readiness afterward.
Repair uses persisted configuration; differing command overrides are rejected before confirmation.
An unfinished or invalid release transition still requires `yard update`; config apply does not
perform unrelated activation work. When several yards drift, use `--all-local` to cover them all.

Use the typed persistent writers to save locally or in Git:

```sh
yard config set <SETTING> <VALUE> [<SETTING> <VALUE> ...] --scope shared|host|yard [--local | --git [--pull]]
yard config unset <SETTING> --scope shared|host|yard [--local | --git [--pull]]
yard config import <FILE_SETTING> <path> --scope shared|host|yard [--local | --git]
yard config edit <FILE_SETTING> --scope shared|host|yard [--local | --git]
```

Select a non-default yard with `-Y <yard>` before using `--scope yard`. Each writer validates the
catalog type and scope, rejects secret-looking content and asks before changing the persistent
configuration. `config edit` requires `VISUAL` or `EDITOR` to name one executable.

Persistent set/unset writers canonicalize every member of the selected legacy alias family,
including removal of all aliases on unset. They preserve unrelated records, comments and existing
permissions. Each setting change edits only the requested key in the selected file. A batch
applies all its pairs atomically to that same file. Local yard writes use an existing flat
registration when it is the selected definition. Before consent, the writers validate the draft through the normal
resolver, including every affected local registration for host/shared changes. Relevant source,
profile and asset dependencies are bound by content and filesystem identity and rechecked before
publication; changed inputs require a fresh assessment. Transient selection overrides cannot hide
invalid persistent profile or integration constraints.

`yard config validate [--all-local] [--json]` checks scoped schema without requiring a successful
initial default-yard load. It is read-only and does not claim materialized configuration or release
readiness. `config status` reports materialized assets only; use release assessment for release readiness.

A refused configuration load, `config set` or `config validate` reports every independent
classified refusal in stable order: source diagnostics, yard-role and profile constraints,
setting, port and context checks, shipped package and configuration-root states, each with its
fixed next step. These texts name
profiles and settings but never their values; any other cause is summarized by a generic
"invalid or unavailable" tail.

A conflicting literal legacy/canonical source can prevent ordinary loading and release assessment.
Choose the desired value explicitly; verified installed or separately staged tooling exposes a bounded
source repair before those gates:

```sh
yard -Y default config repair-alias ENVIRONMENT_PROFILES '' --scope yard --local --check
yard -Y default config repair-alias ENVIRONMENT_PROFILES '' --scope yard --local --yes
```

Repair accepts one to four explicit canonical setting/value pairs in one local scope/file, limited to
`YARD_IMAGE`, `YARD_IMAGE_FALLBACK`, `ENVIRONMENT_PROFILES` and `CODING_TOOL_INTEGRATIONS`.
An actual change needs a related literal legacy assignment; canonical-only inputs permit exact desired
repetition. Dynamic assignments, remote/inventory selectors, arbitrary source paths, Git authoring,
identity/routing/sensitive settings and foreign shipped assets are excluded. A source checkout cannot
perform this ingress. Preview and diagnostics identify keys and scope without displaying values.
The repair validates all affected configuration, requires its own consent and preserves protected release
history and links. Its result is load-valid source, with a separate release assessment still required.
Supported unfinished activation-only history also requires a schema-2 capability probe of its exact
sealed original owner. That owner subsequently needs separate fresh consent for changed-input recovery;
staging newer tooling does not add capabilities to an old caller. Unsupported metadata or unresolved
intent requires its exact original owner or the reported supported bridge, without editing journals.

An optional activation hook can fail while an update activates a new release. When that
journal has no unfinished migration steps and its source release differs from its target, reduce
the persistent selection with an explicit local source change; preview it first:

```sh
yard -Y default config reduce-selection CODING_TOOL_INTEGRATIONS '' --scope yard --local --check
yard -Y default config reduce-selection CODING_TOOL_INTEGRATIONS '' --scope yard --local
yard migrate --check
yard migrate
```

This source-only operation requires its own consent and leaves the interrupted journal and
runtime links intact. It admits only a reduction of the current persistent optional list, with
all affected yards validated, a complete original migration ledger, no unfinished migration
steps and a supported capability probe of the exact sealed original owner. Temporary optional
selection overrides are rejected. Typed local selection `config set`, integration disable and
profile disable use the same boundary when activation blocks ordinary mutation. A subsequent
activation recovery needs a newly assessed plan and separate consent from its sealed owner.
Exact operation planning and remote/RPC source reduction are unavailable; run the explicit
owner-local preview above. Ordinary configuration apply retains its completed-history gate.

An unfinished repair of the already active release applies the installed selection that `yard init`
recorded, not desired configuration. `reduce-selection` refuses it before writing anything and
names that installed selection: fix the failing component and run `yard migrate`. A profile runtime
that declares a yard failure scope holds neither kind of activation: its typed failure completes the
release and leaves that yard pending `yard -Y NAME init`: fix the failing component and run that
init, or use the exit its profile names, such as `yard -Y NAME orca remove` followed by init. See [yard-scoped runtime failures](control-plane.md#yard-scoped-runtime-failures).

After a completed transition, local selection `config set`, integration disable and profile
disable can also reduce desired source while materialized configuration is stale. They use
ordinary configuration authoring with fresh consent, validated terminal history and sealed
assets; other activation resources must remain current. The write preserves release history,
links, file modes and unrelated settings, and does not run hooks or materialize an intermediate
inherited selection. Run a separately assessed `yard migrate` to apply the final desired state.
Temporary overrides and any effective selection expansion remain blocked at this boundary.

`SSH_PORT` is an owner-local listener setting. New Git authoring is rejected. Static literal
legacy Git assignments remain readable until explicit cleanup; dynamic legacy assignments are
blocked. The release settings migration pins each affected local yard's existing persistent
effective port, preserving winning local files and leaving external Git source and managed cache
untouched. Command overrides do not participate. Explicit config sync transactionally removes
legacy SSH assignments from its owned cache and adds local pins when removal would change a
port. `config sync push` can remove them from the selected owner's source after consent, retaining
empty tracked yard definitions, other owners and assets. Run config sync separately when a
Git scalar edit requires migration of local settings.
Existing port collisions, permissions, ownership and stale-input checks still apply. Policies
for other listeners remain with their declaring core or profile settings; listener classification
alone does not make a setting portable.

The default is local storage; `--local` makes that choice explicit and needs no Git source.
`config set` accepts several `SETTING VALUE` pairs in one scope and saves them in one atomic
local write or, with `--git`, one commit and push. For example,
`yard config set GIT_USER_NAME 'Jane Doe' GIT_USER_EMAIL jane@example.com --scope shared`.
Every pair is validated before planning, and each setting may appear once. Constraints between
settings, such as a yard template that forbids coding tools, apply to the combined result.
Git commits use an automatic message that omits setting values and push to the exact upstream
immediately. Git authoring leaves unrelated local overrides private.
Local values still take precedence: an explicit empty
assignment is a value, while `config unset` removes the local assignment and reveals the Git
fallback. `config unset --git` removes the Git assignment and leaves any local value intact.
File settings have no `unset` command; removing a local file override requires an explicit file
removal. Secrets and runtime state never enter Git settings.

Register a remote owner once with `yard host add <user@host-or-ssh-alias>`. The confirmation includes
the concrete SSH server-key SHA256 fingerprint, authoritative HostID and discovered yards. Subsequent
refreshes use a controller-managed strict host-key pin; they never silently accept a changed key.
Use `yard host repair <HostID>` to review and explicitly accept a changed fingerprint (and an observed
HostID rename, if both changed). `yard host list` shows registered OwnerHosts, while `yard yards`
discovers their authoritative yards without creating controller-side yard aliases. `--all-local`
never changes remote owner hosts implicitly. The old `remote` command is an input-only compatibility
adapter for installations that still have per-yard contexts.
Legacy discovery snapshots remain untrusted. Confirmed `yard host add` upgrades an exact
same-endpoint, same-HostID snapshot atomically to managed SSH trust.

Ordinary remote commands also handle a missing SSH server key. Before sending the command,
Subyard shows the SSH target, key algorithm, SHA256 fingerprint and exact `known_hosts` namespace
and file. Missing keys along a ProxyJump route are reviewed together in one confirmation. For a
registered remote yard it checks the key against a scan through the owner using its existing or
proposed pin. Confirming first trust verifies the connection, saves only the reviewed keys and
continues the same invocation. Existing entries are preserved. Trust confirmation is a connection prerequisite;
it does not authorize a subsequent destructive command.

Declining, EOF or non-terminal input without `--yes`/`ASSUME_YES=1` leaves trust unchanged.
Automation consent still requires key verification and a successful login. Known keys need no
additional prompt. Changed keys remain blocked: use `yard host repair <HostID>` for a registered
owner or `yard remote repair-key <name>` for a compatibility yard route after verifying the change.
An authentication failure or an unreachable server does not trigger first trust.

## Entity and migration vocabulary

Subyard uses `OwnerHost → Yard → Project → optional ProjectEnv`. A yard is identified as
`<HostID>/<yard-name>`; `local` and `remote` describe access, while `container` and `vm` describe its
runtime kind. The desired L1 Incus image is separate from the image fingerprint observed on a
created instance. Project-environment Docker images are an L2 setting.

Canonical configuration names are:

| Legacy input (one-minor compatibility) | Canonical writer/output |
|---|---|
| `YARD_TYPE` | `ACCESS_KIND` |
| `INSTANCE_TYPE` | `YARD_KIND` |
| `INSTANCE_NAME` | `YARD_INSTANCE_NAME` |
| `REMOTE_DEST` | `OWNER_ENDPOINT` |
| `REMOTE_YARD` | `OWNER_YARD_NAME` |
| `BASE_IMAGE`, `BASE_IMAGE_FALLBACK` | `YARD_IMAGE`, `YARD_IMAGE_FALLBACK` |
| profile-level `BASE_IMAGE` | `PROJECT_ENV_BASE_IMAGE` |
| `YARD_PROFILES` | `ENVIRONMENT_PROFILES` |
| `AGENTS` | `CODING_TOOL_INTEGRATIONS` |

Legacy names are accepted only while reading an old input. A file or command environment containing
conflicting old and canonical values is rejected. `config set`, generated context, JSON and RPC
writers emit canonical names only.

Saving or unsetting a canonical scalar replaces or removes its legacy assignments in the same
target file, preserving unrelated settings and comments. An existing conflict must be resolved
before commands can load that file; `config set` and `config unset` do not bypass validation.
If a conditional default in a preserved record would reintroduce the setting or its legacy alias,
authoring fails without changing the file; simplify that conditional assignment first.
For an existing literal conflict, use the bounded `config repair-alias` ingress described under
[Applying changes](#applying-changes), choosing the complete intended selection explicitly.
Then retry the scoped profile action and check its status to complete pending runtime work.

## Renaming an owner

The persisted `host-id` is authoritative after initialization. Changing the OS hostname does
not change this identity, SSH endpoints or runtime resource names.

`yard host rename NEW` previews the exact owner transition. With a registered Git source it
moves every tracked setting in `hosts/OLD/` to `hosts/NEW/`, preserving content and modes, and
includes a separate local Git commit in the same confirmation. It does not push. The source
must be clean, its applied commit current, Git identity configured, and the destination absent.
Local overrides, yard ports, credentials, projects and physical resources retain their identities.
A durable journal binds the source registration, HEAD, index, paths, manifest and local baseline;
interrupted execution resumes without overwriting unrelated edits or a foreign Git index lock.

To repair an earlier identity-only rename whose old subtree remains, explicitly select it:

```sh
yard host rename NEW --source-host-id OLD
```

This ingress validates the preserved source and local layers before loading the broken effective
configuration, and restores missing cache files. It never guesses another owner's subtree.
An exact completed recovery retry reports that settings are already migrated without another
commit or confirmation. Identity collisions with registered remote owners are refused.
Installed-runtime repair verifies sealed tooling, protected release metadata, ledger and links
again under the update lock. Unfinished legacy migration remains blocked. Unfinished forward V2
history admits only explicit source recovery when its exact sealed original owner supports the
existing activation recovery capability; release history and authority remain unchanged. Source
repair does not itself assert release readiness or execute the original release transition.

Connected controllers refresh trusted owner inventory on active `status`, `yards` and `list`
queries after the 30-second cache TTL. Thus an active query learns a same-key rename after cache
expiry, plus its bounded SSH request time; an idle or offline controller has no wall-clock
convergence guarantee. Offline queries report stale last-known data and reconnect queries retry
adoption automatically. Operator SSH aliases, Destination and ProxyJump stay unchanged. Older
controllers lacking authenticated adoption retain stale data or refuse the mismatch until updated;
the owner inventory protocol remains unchanged. Changed pinned keys require explicit repair.

## Versioned private configuration

Keep private desired settings in a separate clean Git checkout. Do not turn the entire
`$SUBYARD_CONFIG_HOME` into a checkout: it also contains project state, credential records, generated
consumers and support tools. `.gitignore`, a symlink farm or recursive `rsync --delete` is not an
ownership boundary.

Git is optional. `config set`, `config import` and `config edit` save locally by default, and
`yard provision <profile>` can add a profile locally whether or not a source is registered.
Use `--git` on a typed writer to save only that setting in Git with immediate commit and push.

Sync stores Git-derived scalar and file settings under `$SUBYARD_CONFIG_HOME/.sync/settings/`,
using their normal relative paths. The cache provides offline fallback; it never replaces persistent
local overrides. Local shared/host/yard settings take precedence over all Git settings. Absence
means fallback, while an explicit empty local assignment remains effective.

The next sync migrates an older whole-file import: files matching the recorded digest move to the
Git cache, and changed files remain local to preserve operator edits. Before changing a legacy
managed local file, complete this migration with `yard config sync` for a registered source, or
`yard config sync <checkout>` for an existing committed checkout imported directly. Restore that
checkout first if it is unavailable. Sync prints its plan and requires confirmation; `--yes`
provides explicit automation consent. Neither `--apply` nor a network pull is needed to separate
the storage roles. Runtime rollback verifies
that the retained release supports the installed Git cache before planning or executing the rollback.

Release installation and migration never ask for a Git URL or require network access. Connect the
private repository explicitly once on each physical owner host:

```sh
yard config sync connect \
  git@github.com:you/subyard-config.git \
  --host-id workstation-a
```

`sync connect` prepares the clone in a private temporary directory, validates its selected HostID
and exact adoption plan, then asks once before installing the checkout, registering its path and
applying that plan. The default destination is `~/.local/share/subyard-config`; use `--checkout` to
select an existing checkout or another destination. An existing checkout must have the requested
`origin`. A declined or invalid staged clone is removed.

Yard does not store Git credentials. Configure SSH or a Git credential helper on that owner host;
credential-bearing URLs, URL queries and fragments are rejected. Use `--init` only when connecting
an empty remote: after the same preview it creates and pushes a minimal initial manifest using the
operator account's configured Git identity. No background fetch, pull, commit or push runs
automatically.

The checkout root contains a tracked `subyard-config.json`:

```json
{
  "schemaVersion": 1
}
```

Its fixed managed layout is:

```text
subyard-config.json
shared/                         # optional common scope
  config.env
  overrides/
    agents/...
hosts/                          # optional host overlays
  <HostID>/                     # optional selected-host overlay
    config.env                  # optional host-wide scalars
    overrides/
      agents/...
    yards/
      <yard>/
        config.env              # required for an existing yard entry
        overrides/
          agents/...
```

`shared/` and the selected `hosts/<HostID>/` overlay are independent and optional. A source with
only the manifest is a valid empty desired state. A selected host directory may contain only
`overrides/` or `yards/`; its `config.env` is optional. An existing
`hosts/<HostID>/yards/<yard>/` entry for a non-default yard still requires `config.env`, because
the directory declares a yard that needs an unambiguous scalar definition. Scalar assignments must be syncable in their
exact shared, host or yard scope. Versioned file settings are regular, non-executable files below
`overrides/agents`; a path no file setting maps is synced but read by nothing. Path assignments in
`config.env` are rejected. The
source manifest schema is
[`config/subyard-config.schema.json`](../config/subyard-config.schema.json).

The first sync snapshots an owner-host ID. By default it uses the current hostname; set
`SUBYARD_HOST_ID=<safe-id>` for the first invocation to choose another value. The saved
`$SUBYARD_CONFIG_HOME/host-id` is local identity state, is never imported from Git and is not renamed
by later syncs. It is not published or added to the source automatically. Each host selects only
`shared` and its exact `hosts/<HostID>` overlay, so another host subtree is neither applied nor an
enrollment requirement. Two hosts may have yards with the same name without collapsing them.

After onboarding, use the bounded sync commands for transport and history. The registered path is
available through `config sync path`, and bare `config sync` imports the current checkout without
network access:

```sh
yard config sync status
yard config sync pull --apply
yard config sync push --apply
```

`sync status` fetches by default and reports registration, sanitized remote, branch/upstream,
checkout HEAD, dirty/conflict counts, ahead/behind/diverged relation, last fetch, applied commit,
generation and recovery state. `--offline` uses cached refs. A fetch/auth failure still prints the
available local diagnostics and exits non-zero. Automation is manual.

`sync pull` permits only a clean fast-forward of the exact upstream, validates the candidate before
one confirmation, then refreshes the Git cache transactionally. Its plan lists the received commits and
settings and has one line for each local yard: whether its agent config files are refreshed, which
newly selected profiles are not installed yet, whether the shared settings renamed it, or that nothing
changes. When a yard needs `yard init`, the plan names the changed settings; the pull does not run it.
A setting that a local value overrides needs no init. Without `--apply` the pull does not refresh the
files in the yards. A stopped yard is not refreshed either, and starting it does not write them: run
`yard -Y NAME start`, then `yard -Y NAME config apply`. If one yard fails, the others are still
refreshed and the received settings stay; retry with `yard config apply --all-local`.

`sync push` transports already
committed checkout changes to the exact upstream without force; it never exports local overrides
or creates a commit. Its optional `-m`/`--message` argument remains accepted for compatibility.
Use typed writers with `--git` to create and push a setting change. A commit that Subyard writes ends
with a `Subyard-Host: <HostID>` line that names the host that made it.

Dirty, conflicted, detached, upstream-less or diverged checkouts fail closed. Subyard does not merge,
rebase or resolve conflicts, and it never replaces the shared version. `sync pull --set-aside` takes
the shared version on a dirty or diverged checkout: it first stores the local commits and the
uncommitted and untracked files under a local name, `set-aside/<date>`. Subyard never sends it, and
neither does an ordinary `git push`, also with `--all` or `--tags`; `--mirror` does. Files are stored
as `git add` would commit them; a different staged version of a file gets its own commit. Ignored files
stay in the directory. The command refuses a merge, cherry-pick or revert in progress, conflicts, a Git
repository inside the checkout, and an ignored file that is in the way of the shared version. If it is
interrupted, run it again; if Git then reports a leftover `index.lock` and no Git process runs in the
checkout, remove that file first.

`sync status` lists the names. Use plain Git to look at them, take something back or delete them:

```sh
cd "$(yard config sync path)"
git for-each-ref refs/set-aside                          # the names
git log --stat @{upstream}..set-aside/2026-12-24         # what was set aside
git checkout set-aside/2026-12-24 -- shared/config.env   # take one file back
git cherry-pick <commit>                                 # put one commit on the shared version
git update-ref -d refs/set-aside/2026-12-24              # delete the name
```

Then publish with `yard config sync push`, or save a setting again with `yard config set --git`.
Subyard never deletes a name.

Git scalar edits require a clean checkout at its upstream commit and a cache that matches
the source outside the selected edit. Publish or reconcile pending checkout changes separately.
Run `yard config sync pull` to reconcile any other differences before retrying the edit.

When other hosts published changes and this checkout is only behind, an edit is refused, also with
`--yes`. With `--pull`, `config set --git` and `config unset --git` receive those commits and save
your change on top of them under one confirmation. The plan lists the received commits, the settings
they change on this host with the time each takes effect, and a received value that yours replaces.
Received changes pass the checks of `config sync pull`. Your value must also be valid with the settings
this host has now; if it needs a received one, run `yard config sync pull` first. A checkout that is
dirty, diverged or has unpublished commits is still refused, and so is a cache that differs from the
checkout. If the push fails, your commit stays in the checkout; publish it with `yard config sync push`.

`sync pull`, `sync push` and typed writers with `--git` fetch the upstream once to plan. A change
fetches it once more after confirmation, before its first write, and fails if the upstream moved;
the push itself never forces. A no-op makes no further remote request. Over SSH, one command
shares one OpenSSH connection per remote host across these requests, so a key without an agent
asks for its passphrase at most once, however long the confirmation waits. Git's first connection
authenticates with your usual OpenSSH configuration. Its master socket lives in a private
temporary directory and is closed when the command ends, including when the process is killed.
Only if both the command and its cleanup helper are killed with SIGKILL, or the connection's
process was never verified as the command's own, can the connection outlive the command; stop it with
`ssh -O exit -o ControlPath=<socket> <host>` or by ending its `ssh: <socket> [mux]` process.
Unless you set `ServerAliveInterval` yourself, the shared connection uses
`ServerAliveInterval=15`, so a connection dropped during the confirmation ends instead of hanging;
the next request then opens a new connection and asks for the passphrase again.
The decision uses the remote URLs after Git's `insteadOf` and `pushInsteadOf` rewriting. Subyard
leaves Git's SSH selection unchanged when `GIT_SSH_COMMAND`, `GIT_SSH`, `GIT_SSH_VARIANT`,
`core.sshCommand`, `ssh.variant`, or the remote's `uploadpack` or `receivepack` is set; when `ssh -G`, given the remote command Git runs
(`git-upload-pack`, and `git-receive-pack` for a push), reports your own `ControlMaster` or
`ControlPath`, or, for endpoints that resolve to the same control socket (for example two `Host`
aliases of one host, port and user), configurations that differ, such as a fetch-only deploy key and
a push key; or when no short private socket path is available. HTTPS and file remotes are unaffected.

`ssh -G` reports an explicit `ControlMaster no` or `ControlPath none` the same way as the default,
so such a setting does not prevent sharing. While the command runs, including during its
confirmation, other processes of the same user can open sessions through its master socket without
the key. To opt out, run the command with `GIT_SSH_COMMAND=ssh`, or set `core.sshCommand` in the
registered checkout, for example `git -C <checkout> config core.sshCommand ssh`.

Native `sync pull` and `sync push` remove group/world write permissions from the registered
checkout before importing it. Permission repair is included in their confirmed plan even when
the committed settings and live configuration already match. Declining leaves the checkout
unchanged.

Git does not store these write permissions. An external Git checkout or merge can recreate files
or directories with unsafe modes. After publishing source edits upstream, use `config sync pull`
to import them through the protected workflow. If bare `config sync` or `--check` reports
`source file is group/world writable` or `source directory is group/world writable` for a clean
registered checkout, use `config sync pull` to restore safe permissions and import the source.
The candidate must still pass source validation and unmanaged-target adoption checks before
permission repair can be confirmed. The read-only commands never repair permissions silently.

`--check` is read-only, never prompts, and exits non-zero when an apply or local manifest update is
needed. A changing sync prints the source commit and exact redacted managed-path plan, then asks once.
`--apply` composes the import with `yard config apply` for affected running local yards under the
same top-level confirmation. It does not run `yard init`, start, stop, teardown, project operations
or remote fan-out. Remaining follow-up commands are printed by application mode.

An existing unmanaged Git-cache target requires a reviewed first import with `--adopt`. Later cache
drift is restored only through the confirmed exact plan. A path removed from Git is deleted only
when the manifest owned its previous exact digest; local overrides remain untouched. Removing a
yard definition fails while its Incus yard or project state still exists; sync never becomes
teardown. Removing the selected host subtree removes only its previously managed cache paths,
subject to the same digest, drift and in-use guards.

The source must be an operator-owned Git worktree root with a clean selected subtree. Tracked,
untracked, ignored, unmerged, symlinked, hard-linked, executable or group/world-writable inputs fail
closed. `projects`, desired power, observed Incus state, SSH trust, secrets, keys, generated
consumers, exports, logs, storage and support tools are outside the source schema and local manifest.

To roll back desired settings, check out or revert the intended Git revision and run the same check
and sync commands. An interrupted confirmed transaction is recovered before the next mutating sync;
`--check` reports pending recovery without changing the live root.

When invoked for a registered remote yard, the `config sync` family runs on that owner host. For
example, for HostID `owner-host` and its `default` yard:

```sh
yard -Y owner-host/default config sync connect \
  git@github.com:you/subyard-config.git \
  --host-id owner-host
yard -Y owner-host/default config sync status
yard -Y owner-host/default config sync pull --apply
```

The checkout and Git authentication stay on the owner host; the controller does not upload or cache
the repository and there is no implicit all-host fan-out.

### Enabling a profile with a registered source

`yard provision <profile>` adds a missing profile to the selected yard's local settings, preserving
its existing effective selections, and provisions it under one confirmation. This works with or
without a registered source. An already selected profile can also be provisioned directly.

To select the profile in Git for every machine that shares the settings, save an addition. `config set`
replaces the value, so keep the names that `config show` lists for that scope:

```sh
yard -Y default config show ENVIRONMENT_PROFILES_ADD
yard -Y default config set ENVIRONMENT_PROFILES_ADD android --scope shared --git
yard -Y default provision android
```

The Git save commits and pushes immediately. A saved `ENVIRONMENT_PROFILES` list of the yard
hides the addition; [replace the list](#replacing-a-full-profile-list) to follow the shared
settings. `--apply` refreshes materialized file settings and
is not required for scalar profile selection. Remote writes and provisioning run on the selected
owner host.

Removed shipped integrations retain input compatibility only. Historical selections and
settings load without rewriting their source files; other choices and explicit empty selections
retain their authority. A removed disabled profile remains omitted from the effective selection.
No cleanup of its guest services, routes, telemetry leaves or retained data is performed.

## Full uninstall

`yard teardown` and its `uninstall` alias offer a scope menu in an interactive terminal.
The default removes only the selected yard. The second option removes this installation and
all its local yards on the owner host. Scope selection precedes the read-only inventory and
one final `Proceed? [y/N]` confirmation. `--full` selects the full scope explicitly;
`--yes` and `ASSUME_YES=1` never select it. Remote selectors cannot perform full removal.

Full uninstall is available without running or completing migrations, for every source version.
Pending or invalid V1/V2 migration metadata does not gate full removal. Its own ownership,
cleanup inventory, session, stale-plan and confirmation checks still apply. Selected-yard
teardown retains its ordinary release admission.

```sh
yard teardown --full
```

Full removal includes local settings, owned encrypted credential ledgers and identities,
SSH transport state, caches, logs, runtime releases, launchers, matching host services, and
installation-created host namespaces containing secrets, agent sessions and backups. Their
loss is irreversible. `--full --keep-data` is invalid; `--reset-config` is redundant with
`--full` and remains accepted. Ordinary teardown retains its selected-yard behavior.

The exact plan lists owned targets and preservation boundaries. Foreign Incus consumers retain
shared pools and backing data. Bound host projects, user Git repositories, unrecorded contents
inside custom roots, other installations, shared packages, account lingering and unrelated shell,
SSH and user-service state remain preserved. PATH entries serving other commands remain usable.
Unknown ownership or changed native identities cause a nonzero refusal; a captured directory
name alone does not establish ownership of all its contents.

Legacy installations may lack creation receipts for host directories. Exact native association
can establish a registered legacy yard's bounded project/instance/volume scope; unrelated native
resources or conflicting ownership refuse that scope. Unrecorded legacy host namespaces, including
backups, sessions and host mounts, and shared infrastructure without installation ownership remain
preserved and are listed in the plan and final result. Full removal does not claim those paths
were deleted. Modern receipt-owned namespaces retain their existing deletion and stale-plan guards.


After consent, full removal saves the exact plan and a private recovery runtime beside the data
root at `<data-root>.uninstall`. Producers stop synchronously before their data; yard resources
and data precede runtime removal. If interrupted, retain that directory and run the exact recovery
command printed by the failed operation. Its entrypoint remains usable after config/runtime loss:

```sh
/exact/data-root.uninstall/runtime/bin/yard _uninstall-resume /exact/data-root.uninstall
```

Retry uses the saved owner identity and approved paths, with a fresh confirmation. An ordinary
local `teardown --full` also detects this saved plan when its original data root is selected.
A plan saved by v0.30.0 or older (recovery schema 1) is refused without changes: resume it with
its retained launcher as above, or, if that launcher is gone or fails, install v0.32.0, the last
release that resumes it, and run `yard _uninstall-resume /exact/data-root.uninstall`.
The plan records the host boot its owner lock was held in. After a reboot, which may clear `/tmp`
and stops or starts yards, the same command still resumes it: it takes the lock again, checks that
every remaining yard is the approved one, and saves both before removing anything. Only the state
Incus rewrites when an instance stops or starts, such as its last power state and host interface
name, may differ; a yard changed in any other way is refused. Without a reboot, retry refuses a yard
that was started or stopped since the plan was saved, and a lock that was replaced or removed, because
an earlier removal may still hold the original. In both cases reboot the host and run the same command
again. A plan saved by a release that did not record the boot is refused once its lock is gone, also
after a reboot, and no supported command continues it. Such releases refuse a plan that has the record.
If a power loss left only an empty plan file, nothing was removed and retry starts a new uninstall.
The recovery directory disappears only after verified cleanup. Stable, secret-free account
coordination locks and atomic nonsecret epoch files under `/tmp/subyard-owner-locks-<uid>` and the shared host-network lock under
`/run/lock/subyard-network` remain: removing an active lock inode would let queued operations
bypass serialization. Queued mutations and late audit/cache writers recheck their original
installation generation before writing. Test runs alone relocate these files with
`SUBYARD_OWNER_LOCK_ROOT`; installations never set it.

### Finishing a full uninstall that blocks updates

A saved uninstall plan blocks `yard update` and the installer. If the installed release cannot finish
it, for example because 0.40.1 or older refused with `adapter context key ... is not allowed`, run a
newer release from its unpacked archive. Do this before rebooting the host: those releases did not
record the host boot in the plan. Run it as the same user, with any custom `SUBYARD_*` and `YARD_*`
paths still set; for a custom data root, replace the last path:

```sh
(
set -eu
case "$(uname -m)" in
  x86_64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) echo "unsupported architecture" >&2; exit 1 ;;
esac
bundle="subyard-0.46.0-linux-$arch.tar.gz"
url="https://github.com/Subyard/Subyard/releases/download/v0.46.0"
dir="$(mktemp -d "$HOME/subyard-uninstall.XXXXXX")"
cd "$dir"
curl -fsSLO "$url/$bundle"
curl -fsSLO "$url/$bundle.sha256"
sha256sum -c "$bundle.sha256"
mkdir runtime
tar -xzf "$bundle" -C runtime
(cd runtime && sha256sum -c --quiet runtime-files.sha256)
"$dir/runtime/bin/yard" _uninstall-resume "$HOME/.subyard.uninstall"
)
```

It checks the saved plan against the host and asks before removing anything. If it stops with
`installation artifact changed after confirmation`, an earlier `yard update` added files to the
download cache. Move that cache aside and run the block again:

```sh
mv "$HOME/.subyard/releases" "$HOME/subyard-old-downloads"
```

Afterwards the unpacked archive and the moved cache can be deleted.

### Adopting an existing yard

After completing the supported release transition, run `yard init --adopt`
through the installed local owner launcher to register an existing Subyard yard
for normal management. This is an explicit lifecycle operation, separate from
release migration. Review its single operation plan, which includes registration and ordinary
initialization; one confirmation authorizes both. `--yes` accepts this operation
only when `--adopt` is explicitly selected.

Adoption verifies protected persisted configuration, owner HostID, installed
source and completed release history, native instance UUID, dedicated project
inventory and the instance configuration keys of configured capabilities; ordinary
init validates capability devices and host sources.
Existing local devices are taken under management as they are, whatever their name, type or
options; ordinary init owns any later convergence. Device refusals remain for a missing or
different `srv` device, because reattaching it would change persistent data, the
`ALLOWS_HOST_ACCESS=false` boundary, a selected loopback or Tailscale resource device that fails
its recipe, a foreign or inherited resource receipt, a project root or NIC with a different type,
path, pool or network, and local and expanded devices that disagree. Selected owner-IPv4 routes,
their pending receipts and startup intent, and other project root and NIC properties enter as
found. Unknown workloads, snapshots,
uninventoried enabled namespaces, temporary configuration overrides and partial or foreign
ownership are refused. The existing project policy must already be converged. A refusal lists
every problem the assessment can determine.

Existing project bind devices are selected when the protected local registry
ties their exact generated name, source, destination and options to the selected
yard. Adoption binds those records before consent; other `ws-` devices are retained
without establishing project ownership, and an unsafe registry still refuses. Physical-memory
telemetry devices and markers are accepted in any state, as are volatile keys of existing local
devices and preview route markers. The registration substep leaves telemetry unchanged; the
same command then reconciles it through the ordinary init stages, which refuse what they cannot
converge.

The operation first atomically publishes complete project registration with
adopted provenance, preserving instance identity, disks, workloads and desired
power state during that substep. It then executes the ordinary init stages
already captured in the same plan, including their disclosed workload effects,
and restores desired power. No follow-up command is required. If initialization
fails after registration, the registration remains valid; rerun the same
`yard init --adopt` to assess and finish the remaining work. Registration creates
no resource-creation receipts: full removal
preserves shared infrastructure and unrecorded host namespaces whose creation
ownership was not proven. Its versioned ownership marker makes older releases
refuse the adopted project rather than infer creation ownership on rollback.

`--adopt` cannot be combined with `--configs`, `--reset` or `--profile`.
Snapshots are refused with their names: delete the ones you no longer need, then
run the same command again. An implicit default yard may use its existing
protected mode 0600 host configuration when the local yard record is absent;
assessment binds both facts and rechecks them after confirmation.

#### Yards with a legacy continuation record

Releases up to 0.42.1 could record permission to keep initializing an
unregistered yard instead of registering it. That record is
`ownership/legacy-continuations/<yard>.json` in the Subyard configuration
directory. Plain `yard init` of such a yard now performs the adoption above,
also after an interrupted init and with `--yes`. Its plan says that the project
becomes registered and that `yard teardown --full` may then delete it. The
record is removed only after the registration is verified; if init stops in
between, run plain `yard init` again. Until then `yard teardown --full` refuses
the yard and names `yard init` as the next step.

A record beside an already registered project has no effect; `yard init`,
`yard rename`, `yard teardown` and `yard teardown --full` remove it. A yard without a record
still needs `yard init --adopt`.

### Disposable profile caches

`CACHES` retains its project-environment sharing contract. A profile may opt a
safe subset into `yard cleanup --soft` with `CLEANUP_CACHES`, a space-separated
list of absolute directories referencing the same configured cache variables.
Paths must be below `/srv/cache` or a private developer-home subdirectory;
project, credential and runtime-state paths are rejected. Declare only data
that can safely be regenerated during an active build. Installed Go toolchains,
SDKs and browser runtimes must not be included, even when stored below a cache
root. Cleanup does not acquire cache-writer locks; affected builds may need a retry.
