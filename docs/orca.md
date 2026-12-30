# Orca remote server

Subyard runs a pinned stock Orca server inside a selected yard. The public resource
profile at `config/profiles/orca/resources/orca.res` declares its endpoint defaults
and first-run bootstrap. Tailscale and SSH stay on the physical owner host.

## Repository admission safety

Subyard pauses new registrations when the native Orca catalog has 1,000 repository
records, including folder roots and records on other execution hosts. Unconfirmed
additions in the same runtime reserve slots because a lost response can still finish
later. Existing records remain editable at or above the limit; this policy does not
evict repositories or discard saved terminal tabs. Safe removal of confirmed missing
checkouts can free capacity for a subsequent sync.

`sync` and `status` report deferred registrations and return an incomplete result
while new roots cannot be admitted. At capacity, rejected roots reuse the catalog
instead of issuing a fresh native request and Git probe for each path. Subyard also
avoids creating empty groups for entirely unadmitted new projects.

This is a limit on Subyard's registration calls. Native clients can independently
add records, and the limit does not modify Orca or promise performance at 1,000
repositories. The explicit [VM diagnostic](test-vms.md#extendedmanual-orca-load-diagnostic)
checks admission and cleanup while reporting stock runtime CPU and RPC behavior.
Automatic registration does not poll worktree inventories; it reads repository/group
catalogs and validates Git roots. Periodic discovery leaves Codex settings checks to
setup and project-event synchronization.

## Connect over Tailscale

Install Subyard on the server and Orca Desktop on the laptop. Connect both machines
to Tailscale and allow the laptop to reach the server's selected TCP port under your
tailnet access policy. On the server, run:

```sh
yard orca up
yard orca pair
```

These commands use the default yard. Add `-Y <yard>` for another registered yard.
`up` adds Orca to that yard's profiles without replacing existing selections, runs
the required yard initialization, installs Orca and registers existing projects.
It shows one combined plan before applying changes. Repeating it converges the same
configuration and preserves server state.

The profile enables systemd user lingering for the yard's development user and
orders Orca after that user's manager. Running agents and their terminals survive
closing every SSH or other login session, including a temporary SSH outage. A yard
reboot still ends those processes.

On an existing running yard, `yard update` enables lingering;
a stopped yard gets it at its next `yard init` or `yard orca up`. When the release changes the
installed service unit, such as its ordering or environment, `yard update`, `yard migrate` and
`yard init` list an Orca restart in their plan and, after confirmation, install the unit and restart
a running service once. The restart keeps the endpoint installed by `up`; a changed
`ORCA_ADVERTISE_HOST` or `ORCA_HOST_PORT` still applies through `yard orca up`. Agents whose daemon
still runs inside the service end with that restart, so confirm it at a quiet moment.
`yard orca up` also restarts a running service once when it installs a new pinned Orca package,
and its plan says so; agents and chats that the previous Orca runs inside its service end then.
Until then, `yard orca status` warns that the service runs an outdated unit.
Repeating `up` also repairs lingering if it was disabled later.

Renaming `DEV_USER` restarts the service, and core moves lingering to the new login.
`yard init` refuses while agent terminals, the Orca daemon or other user services run,
because the rename would end them; close them or run `yard orca down` first. It also refuses when the service still has the
ordering from an earlier release: restore the previous `DEV_USER`, run `yard orca up`, then
rename again.

`yard orca status` reports this protection. It warns separately when lingering is
disabled, when the service ordering is pending, when the daemon or a local terminal runs
inside the service, and when the service or the user manager cannot be read. It changes
nothing; the warning names the repair where `up` provides one. Status sees running processes
only, so it cannot tell that Orca fell back to local terminals before the first one starts.

`yard update` also refreshes the project-registration files of existing Orca
installations in all running local yards, including named yards. The refresh includes
the Codex chat launcher and its login environment, so updated chat permission helpers
are used by newly started or reopened chats. This does not
install Orca in other yards, change endpoints or start a stopped Orca service.
Registration-only changes do not restart the service; a changed service unit does, as described above. Stopped yards are left
stopped; after starting one, run `yard init` to repair its installed handler before
project hooks execute. This repair also runs when provisioning is already current.
`orca sync` refuses a stale registration contract and points to `yard init`.

`yard -Y NAME orca remove` takes Orca out of one yard, also when an update left it half applied or
its service is broken: it removes the owned route, stops and then disables the Orca service and
discovery units, and removes the fixed Orca hook, registration helpers, markers, lock, Codex launch
wiring and unit files. The ingress guard and every Orca unit file go only after the main unit is
inactive, and a unit's file only once that unit is no longer enabled. The one exception is an alias:
a unit name that systemd resolves to another unit is not an Orca unit, so its link is removed at
once, without stopping or disabling the unit it names, while a same-name link at a unit path is the
Orca unit itself, stopped and disabled before the link goes. One fixed-path list serves this
removal, the runtime observer's link check and the refresh's link refusal: a symbolic link at any of
those paths is a stale installation that the refresh refuses inside the yard. It never invokes an
installed Orca helper itself; the only guest helper that runs is the main unit's own `ExecStopPost`
(`orca-ingress down`) while systemd stops it, and it touches no other path. An `orca-server` device
without a receipt goes only when it has exactly the shape Orca publishes; `orca down` decides the
same way. Any other one belongs to someone else: it stays with a warning that its port may still be
published and the command that removes it, and is not an unmet item. `orca up` refuses beside such a
device before it changes anything. An unowned nft table, including one
without Orca's marked input chain, is left untouched with a warning, and Orca daemon scopes are stopped on a best-effort basis inside the
guest, while a yard that Incus cannot reach is a non-zero result. Orca state under
`/srv/agents/orca`, the `orca-ide` package and lingering are kept. It exits zero only when the
route, Orca's own ingress table, the three units and every fixed path are gone, and a failed Incus
read is never taken as absence; otherwise it lists every unmet item, and rerunning it is the retry.
When an update leaves a yard pending its init because of an Orca failure, the failure names this
exit: run `orca remove` and then `yard -Y NAME init`. `orca up` installs Orca again.

When rolling back to Subyard 0.14.0 or 0.13.13, the older updater leaves the newer,
backward-compatible registration handler installed. This legacy rollback does not
undo a defect in that handler. An explicit `orca up` on the older release reinstalls
that release's handler. A subsequent update to a release with handler refresh
converges either state to its own registration files. Server data and client grants
are preserved; rollback does not restore previously pruned catalog entries.

A Subyard rollback keeps the installed Orca package. After `orca up` on the newer release
installed its pinned Orca, the older release keeps running that newer Orca and syncs projects
with it. Its `yard orca status` then warns `pinned release missing or corrupt`, and its
`orca up` does not converge because the package manager refuses to downgrade Orca; the running
service is left unchanged. Updating to the newer release again converges `orca up`.

Paste the final `orca://pair?...` line into **Settings → Remote Orca Servers → Add
Server** on the laptop. This is a private single-client capability: do not put it in
config, shell history, tickets or logs. Generate a separate link for each laptop, and use it
before you request the next one: a link nobody has used stops working when Orca restarts.
`pair` briefly restarts the service; existing grants and server state survive. Agents that run
inside the Orca service itself end; the plan says whether there are any now.

A desktop client can ask for the link without a terminal: it shows the same plan, and after
the confirmation it receives the link once and passes it to Orca. Subyard keeps the link in no log or
record. This needs a Tailscale address; with the loopback setup below, run `yard orca pair` in a terminal.

For another client computer, run `yard orca pair` again on the server and import the new
link on that laptop. Existing clients may briefly disconnect during the restart,
but keep their saved access. Ordinary reconnects do not require another pairing.

Orca connects directly over Tailscale. SSH over Tailscale is sufficient for running
these server commands; an SSH port-forward is only needed for the alternative
loopback setup below.

## Connect Orca Mobile

After updating Subyard, run `up` once to install the current pairing wrapper, then
request a mobile link on the owner host:

```sh
yard orca up
yard orca pair --mobile
# With an explicit selector for the default yard:
yard -Y default orca pair --mobile
```

Install [Orca Mobile](https://www.onorca.dev/docs/mobile) on iOS or Android and
connect the phone to the owner's Tailscale network. In the app, choose **Pair**
and paste the final `orca://pair?...` line. Connect that phone before requesting
a link for the next one: Orca reuses a pending invitation until a client connects,
then issues a new link. Keep these access capabilities out of config, shell
history and logs.

Mobile pairing briefly restarts the existing server and synchronizes project
groups and checkouts. Connected clients may disconnect temporarily; their saved
grants, projects and server state survive. The mobile request applies to that
startup only. Ordinary `yard orca pair` continues to issue Desktop links.

The phone must keep network access to the advertised owner address and selected
TCP port, including any automatically allocated nondefault port. For a Tailscale
endpoint, keep Tailscale connected on both phone and owner. An explicitly selected
loopback endpoint requires an SSH tunnel on the phone. A pairing link does not
create a tunnel. The pinned headless Orca server does not initialize Orca Relay;
this profile does not provide an automatic relay through Orca's Internet servers.

### Allow the owner port in Tailscale

An access policy allowing SSH (`tcp:22`), HTTPS (`tcp:443`) or ICMP does not allow
Orca's preferred `tcp:6768` port. In Tailscale **Access controls**, allow your client
group to reach your owner-host tag on the selected TCP port. Using a tag covers
other owner hosts with that tag and port without a separate rule for each IP.

For example, if your policy already defines `group:developers` and `tag:orca`, add
this entry to its existing `grants` array:

```json
{
  "src": ["group:developers"],
  "dst": ["tag:orca"],
  "ip": ["tcp:6768"]
}
```

Use your existing group and host tag, and replace `6768` if `yard orca status`
reports another port. See the [Tailscale policy reference](https://tailscale.com/docs/reference/syntax/policy-file).
Subyard configures the host-to-yard proxy; the tailnet administrator controls this
network access policy.

If Desktop reports **Host unavailable**, run this on the laptop, replacing `HOST`
and `PORT` with the endpoint from `yard orca status`:

```sh
curl --noproxy '*' --connect-timeout 5 --max-time 10 -sS -o /dev/null \
  -w 'HTTP %{http_code}\n' http://HOST:PORT/
```

A response from the owner host itself only verifies its local route into the
yard. The laptop must also reach the port. A successful `tailscale ping --tsmp`
does not prove policy access: it stops before the access-policy check, as described
in [Tailscale's policy diagnostics](https://tailscale.com/kb/1338/acl-edit).

## Endpoint defaults and overrides

On first bring-up, the profile discovers the owner's Tailscale MagicDNS name,
falling back to its Tailscale IPv4 address when no name is available or the owner
cannot resolve the name to its Tailscale address. It verifies
that the endpoint belongs to the active owner-host Tailscale interface. If Tailscale
is unavailable, bring-up reports how to configure the host or choose SSH forwarding.

The preferred owner port is **6768**, matching Orca's internal service port. If that
port is occupied or reserved for another yard, initial setup selects a subsequent
available port. Owner-wide allocation is serialized; if another operation changes
the proposed allocation while confirmation is pending, rerun `orca up` to obtain
a fresh plan.

The selected address and port are saved under the owner's
`$SUBYARD_HOME/resource-endpoints/`. They survive restart, `down`/`up`, and runtime
updates. They are local runtime state and are not transferred by configuration sync.
An occupied saved port produces an error instead of silently changing the endpoint.

Inspect the effective values and their provenance:

```sh
yard config show ORCA_ADVERTISE_HOST
yard config show ORCA_HOST_PORT
yard orca status
```

Explicit address and port settings take precedence independently. For example,
to select a different owner port:

```sh
yard config set ORCA_HOST_PORT 17678 --scope yard
yard orca up
```

`17678` here is only an override example. Per-yard overrides, including the default
yard's overrides, live in `yards/<yard>/config.env`; host-wide settings remain in
`config.env`. Changing an endpoint requires clients to connect to the new address;
`pair` refuses to issue a link until `up` has applied the endpoint settings.

`up` publishes only on the selected Tailscale IPv4 address or explicit loopback.
`status` reports profile selection, project-hook readiness, registered checkouts
and the owner route without returning a pairing capability.
Detailed `yard status` shows each of its warnings that a command repairs as a `drift` row
with that command, for an enabled Orca service.

## SSH forwarding

For ordinary SSH forwarding, explicitly select loopback before bring-up:

```sh
yard config set ORCA_ADVERTISE_HOST 127.0.0.1 --scope yard
yard orca up
yard config show ORCA_HOST_PORT
```

On the laptop, replace `PORT` with the effective port shown above and keep this
terminal running:

```sh
ssh -N -o ExitOnForwardFailure=yes -L PORT:127.0.0.1:PORT operator@owner-host
```

The laptop and owner ports must match because the pairing link advertises that
loopback endpoint. Then run `yard orca pair` on the server and import its link in
Desktop as described above.

## Projects and lifecycle

With the Claude integration selected, Orca terminals, native Claude chat and
agent view use the developer's self-updating Claude in `~/.local/bin`. The Orca profile sets
Orca's Claude **Command** to the launcher `/usr/local/libexec/subyard/orca-claude/claude` and
replaces a custom Claude Command. The Orca service, its terminals and SSH sessions share the
developer's `XDG_DATA_HOME` and `XDG_STATE_HOME`, so Claude started by Orca or by a script,
`make` or Codex in an Orca terminal keeps one copy in the developer's home and updates it there.
Orca keeps its own data in `ORCA_USER_DATA_PATH`, and Orca's per-account data directories still
reach the agents they belong to. The launcher also runs `~/.local/bin/claude` without the
`/srv/agents/orca` data directories that earlier Orca units set.
Without `~/.local/bin/claude`, the launcher runs the `claude`
on `PATH` with Orca's environment. `yard orca status` reports a changed Command as launch defaults
needing repair, and `yard orca up` restores it. Agent view appends its `--plugin-dir` argument to
the launch command. Earlier releases let Orca's Claude install a separate copy in
`/srv/agents/orca/data/claude`; Orca's project helper removes it and its update locks in
`/srv/agents/orca/state/claude` once no Claude runs from it or may run with Orca's data directory,
and `~/.local/bin/claude` no longer leads into it. Orca's hook installation preserves the managed settings. See [Claude configuration and adoption](configuration.md#coding-agent-compatibility).

Orca's stock Claude launch default is `--dangerously-skip-permissions`. In a native
Claude chat launched with that argument, Orca answers every permission prompt itself,
including the yard's commit and push approvals when `CODING_TOOL_GIT_APPROVAL=prompt`. Subyard therefore replaces that stock
default with an explicit empty argument setting, the same repair it applies to Codex:
Claude then reads the yard's settings, and native chat shows each approval to the user.
In `prompt` mode, Claude terminals keep the managed prompts with or without the argument. Choosing **Full
access** for an Orca chat, sending the argument from a paired Desktop or configuring it in
custom Claude arguments is an explicit opt-out: Orca then approves commit and push in that
chat without asking.

Orca saves each chat's permission mode when the chat is created, so chats saved under the stock
default keep Full access. The pinned Orca changes a chat's permission mode only for a person using
Orca Desktop or mobile, so Subyard cannot reset such a chat there: the repair changes nothing,
warns, and does not ask for a restart. Switch each such chat from Full access to **Ask** in an Orca
client, then run `yard orca sync`; the warning ends once no unreset chat has Full access. The
switch needs no Orca restart: it applies at the latest with the chat's next message, and a turn
that is already running may finish with Full access.
On an older Orca that is still installed, Subyard's launch-default repair resets each of
those saved Claude chats once, including running chats and ones whose tab is closed, to Orca's
default mode and reports how many it reset. A chat process that started with Full access keeps
it until Orca replaces it, so any reset attempt, including one whose result is lost, requires one
Orca restart. The `orca up` and `yard orca restart` plans show this as a saved Claude chat
reset step: they reset chats that still need it, restart Orca once, which ends running agents
and terminals in the service, and finish the reset in the new Orca. An Orca that keeps chats
running through that restart, such as 1.4.291, replaces a reset chat's Claude process with the
chat's next message, so a turn that is already running finishes with Full access. `yard orca sync` retries
the reset but never restarts Orca; while a restart is needed it succeeds with a warning naming
`yard orca restart` and `orca up`. Until the reset completes, the repair and `yard orca status`
warn that saved Claude chats may still run Git without approval. If an `orca up` plan showed
the reset step as already done but a reset then needs a restart while it runs, that `orca up`
does not restart Orca; it warns and leaves the restart to `yard orca restart`. After a Subyard
update, until `yard init` or `orca up` installs the current Orca project helper, `yard orca
restart` restarts Orca without resetting chats and says so, and `yard orca status` warns that
the reset state is unknown and saved Claude chats may still run Git without approval. The
repair runs after project registration is ready: on `yard init`, project events, `yard orca
sync` and an `orca up` whose registration or launch-default step applies; until registration is
ready it does not run. Each chat is reset at most once, so choosing Full access again in a chat
is respected.

The reset finds chats through Orca's open tabs and Session History. A chat that a listing does
show is reset even when the other listing fails or Session History is incomplete, including one
with an unrelated broken history entry. The reset completes only after a pass that saw a
complete listing, found nothing left to reset, met no refused chat and ran in a later Orca than
the last reset attempt. Until then, each repair and `yard orca status` warn that the reset is
incomplete; `yard orca sync` retries it. Orca can apply a reset and still refuse it, so a
refused chat also needs an Orca restart: the repair advises switching that chat's mode to Ask,
and each `orca up` or `yard orca restart` restarts Orca again until the chat is reset or no
longer has Full access. A refusal because the caller is not a person changes nothing and needs no
restart. A chat that never ran a turn and whose tab is closed appears in neither
listing, and coverage of chats in other workspaces and worktrees has not been verified.

The reset state is kept in `/srv/agents/orca/subyard-claude-chat-permissions.json` (mode 0600):
the chats already reset, the Orca runtime of the last reset attempt, and whether the reset is
complete. Passes run one at a time, and a pass that cannot finish within two minutes, for
example against a stalled Orca, stops and stays incomplete. If the file is unreadable or
invalid, the next repair warns, rewrites it and treats the running Orca as possibly holding a
reset chat: the next `orca up` or `yard orca restart` completes the recovery with one restart
and no manual step. Chats that were already reset before the file was lost may then be reset
once more.

Without the Claude integration, the Claude that Orca runs, either the developer's
`~/.local/bin/claude` that Orca's launcher runs, a copy from Claude's native installer under
`/srv/agents/orca/data/claude/versions` or Orca's own copy under
`/srv/agents/orca/config/orca/agent-runtimes/claude`, is reported as
**unmanaged** by `yard integration status claude` and detailed `yard -Y NAME status`: self-updating,
without Subyard's commit approval, persistence or instructions. Enabling Orca never
selects Claude automatically. Subyard leaves `disabledTuiAgents` untouched. Orca's upstream `disabledTuiAgents` setting can contain
`"claude"` to remove it from TUI launch choices; Subyard does not change that
preference. It does not prevent manually running Claude in a terminal. The setting
is defined by the [pinned Orca release](https://github.com/stablyai/orca/blob/4f816346f01766765b7f5898dac160e3fed0160a/src/shared/settings/global-settings-types.ts).

Orca's Fetch, Pull and Push actions use the yard developer's ordinary Git configuration.
The service keeps Orca's app profile at `/srv/agents/orca/config/orca` while Git reads
`~/.config/git/config` and `~/.gitconfig`. To use the GitHub broker for these actions,
enable [`GITHUB_GIT_MODE=broker-first` or `broker-last`](github.md#ordinary-git-with-original-authentication-fallback)
on the owner host (`broker-last` tries existing Git/SSH access first); enabling the `github`
profile alone leaves ordinary Git routing off.

Repository discovery runs once a minute in the yard, including ignored directories and
`.build`. Status, project hooks and release activation validate known repository roots
without scanning their files. Ordinary cache files do not consume a readiness budget;
there is no per-file watcher or global file-count limit. New registrations follow the
[repository admission limit](#repository-admission-safety).

The profile's systemd timer searches below each project's `src` again 60
seconds after the previous run ended, so runs never overlap and a longer run only delays the
next one. No file contents are read and no search state is kept. A search stops after 45
seconds with a warning; found and known repositories are still reconciled, nothing is removed
because of it, and the next run searches in another random order. The journal of
`subyard-orca-discovery.service` gives the number of directories that cannot be searched and of
new repositories that Git could not verify, with the first three paths. Neither stops registration
or cleanup.

Subyard replaces Orca's stock Codex YOLO launch default with an explicit empty
argument setting. With the default account, Codex then reads the yard's
`~/.codex/config.toml`, including
its approval policy and reviewer. The shipped configuration allows local work
inside the yard, including commits and pushes. Set `CODING_TOOL_GIT_APPROVAL=prompt`
to request approval for matching Git commands.
Orca may label this launch mode **Manual**; that label does not mean a read-only
Codex sandbox. On Linux, Orca also passes `-c disable_paste_burst=true` to the Codex
launches it builds on the server, so that prompts typed from another client are sent;
it changes only Codex's paste detection.

Paired desktops can also send their own stock YOLO argument. In the yard's
default Bash shell, an Orca-only login function removes that exact argument
before executing the native Codex CLI. This keeps remote agent launches on the
yard configuration too. SSH/VS Code shells are unchanged. A paired Orca terminal and
Orca's native chat run the developer's self-updating Codex in `~/.local/bin` and do not start the shared daemon, except `agents`, `queue` and `--remote` launches and any launch
when the server sets `ORCA_CODEX_ISOLATE=0`. Outside Orca, a plain `codex` runs its turns on upstream's
self-updating daemon; `codex --no-daemon` runs the installed release. See
[Where Codex runs](configuration.md#where-codex-runs). A desktop may
still display its local YOLO preference; it does not
describe the effective server launch. Custom shells and explicit executable
paths bypass this Bash integration, but the native Codex CLI still loads the yard's
`/etc/codex/requirements.toml`. In `prompt` mode, the managed requirements enforce
commit and push approval across projects, profiles and account-specific `CODEX_HOME` values.
See [Codex permissions across projects](configuration.md#codex-permissions-across-projects).

Codex terminals use Orca's per-terminal server isolation by default when the CLI
supports `--no-daemon`. The scoped launcher preserves Orca's hook preparation and
isolation behavior alongside the yard's approval settings. Isolation keeps status
events attached to the correct tab and prevents closing one tab from disconnecting
others. It uses more memory, and those sessions do not appear in Codex's shared
`codex agents` overview.

Orca's built-in Codex chat also follows the yard configuration. A scoped launcher
reads Codex's effective configuration for the chat's directory before starting or
resuming its thread, including the account-specific `CODEX_HOME`. This replaces
Orca's fixed Manual/YOLO thread permissions with the configured sandbox, approval
policy and reviewer. Stricter configured sandboxes remain effective; later turns
inherit the thread's permissions. Native managed requirements still enforce user
approval and command rules. If the effective permissions cannot be read, the chat
fails instead of guessing a permission mode.

After updating this integration, start or reopen the chat. For a yard that was stopped
during the update, run `yard init` after starting it to refresh the launch integration.
The Orca profile sets Orca's Codex **Command** to this launcher's absolute path,
`/usr/local/libexec/subyard/orca-codex/codex`, so the developer's `~/.local/bin` on `PATH` cannot
replace it. `yard orca status` reports a changed Command as launch defaults needing repair, the
`yard init` and `yard orca up` plans list its repair, and `yard orca up` restores it; detailed
`yard status` shows it as a `launch-settings` drift row. The launcher passes app-servers and `--version` and `--help` probes
to the developer's Codex unchanged. It prepares every other launch, such as an Orca terminal, like
`codex` in an Orca shell: it removes the stock `--dangerously-bypass-approvals-and-sandbox` argument
and adds `--no-daemon` under the rules below. Without `~/.local/bin/codex` it fails and names
`yard init`. SSH/VS Code launches do not use it.

The **Run each Codex terminal on its own server** setting belongs to the Orca host
that runs the terminal. Changing a paired Desktop's local toggle does not change
the yard server's preference. New terminals follow the server setting; setting
`ORCA_CODEX_ISOLATE=0` in their shell environment also opts out. Already-open
terminals keep their launch behavior.

The shipped Codex configuration uses `tui.fullscreen_transcript=false` so mouse
selection belongs to the terminal and works with **Copy** and **Ctrl+Shift+C**,
including Orca's Codex launch wrapper. This default applies when Codex
reads the yard configuration. To use Codex's fullscreen transcript instead, set
`tui.fullscreen_transcript=true` in an `AGENT_codex_CONFIG` override or pass
`-c tui.fullscreen_transcript=true` for one launch. After updating Subyard, run
`yard config apply` and start a new Codex session.

`orca up` repairs fresh and existing stock Codex and Claude defaults through Orca's
settings API. The installed project hook also checks them on `orca sync` and subsequent
`yard init` runs while Orca is active. Other settings and explicitly customized
Codex and Claude arguments are preserved; incompatible permission overrides cannot weaken native
Codex requirements. Use **Manual** with empty Codex arguments to follow the yard defaults.
Run `yard init` after updating Subyard and start new Codex sessions; existing sessions
are not reconfigured by this repair.

Each Subyard project has one Orca group containing its canonical
`/srv/workspaces/<project-id>/src` root and every nested Git checkout. The root is always
registered: as a Git repository when it is a Git root, or as a folder otherwise. The
group initially uses `<project> / <owner-host>` with the owner's Subyard HostID;
the root uses the Subyard project's name. Nested checkouts use paths
relative to the root, such as `private` or `packages/backend`.

Discovery includes ignored, hidden, `.build` and fixture directories, nested repositories
inside other repositories, initialized submodules and linked worktrees. It skips directory
symlinks, Git's internal directories and directories named `.cache`, `node_modules`,
`vendor`, `.venv`, `venv` or `__pycache__`. A repository in one of these is not added, but an
already registered one stays. Distinct linked-worktree paths remain separate
entries even when they share a repository or remote. Use Orca's native Git diff for each
checkout; Subyard does not create sessions automatically.

`up` and `pair` reconcile known roots and schedule discovery. Later Subyard clone, sync, bind and remove
actions invoke the same registration hook, adding their canonical root immediately. An explicit `init` repairs the common dispatcher and retries
installed hooks once for active resources, including when provisioning is already current.
Before hooks run, `init` restores missing `.subyard-meta.json` files from the selected
yard's authoritative owner registry. The same planned step repairs developer-owned root
group/other write permissions, preserving setgid and other mode bits, and sets otherwise
valid writable metadata to `0600` without rewriting its bytes. Present stale `yard`,
`identityVersion`, `target` and `importedAt` values are atomically restored from the owner
record without another prompt. Legacy root-owned bind layouts remain unchanged. Repeated `init`
and `orca up` preserve matching metadata, project identities, sources and server state. Unregistered guest directories
are not adopted. Remaining unsafe roots or metadata and conflicting project identity block the
whole operation. One inspection reports all refusing projects in ProjectID order, each with its
path and specific corrective action.
These hooks do not start a stopped Orca service. Run `orca up` to install or repair the
Orca component and register projects accumulated while it was stopped.

An ordinary nested `git clone` becomes visible after the next periodic run, usually within
about a minute. Explicit sync repairs known registrations without searching for new ones:

```sh
yard orca sync
```

Repeated sync preserves group IDs, manual names, colors and display order. Subyard owns
automatic group titles: sync adds the host suffix to legacy project-only titles and
refreshes it when the installed hook receives an updated HostID through `yard init`.
Manually renamed groups retain their titles. Subyard also owns
membership: project checkouts moved elsewhere are returned to the project's group. On
first registration, existing project checkouts in a mixed user group move into a dedicated
project group; unrelated entries and the user group's properties are preserved. Group
names may coincide or be renamed without merging project identities.

Subyard durably records each confirmed native repository ID with its exact path, before
subsequent naming or membership writes. When registration succeeds, sync removes proven
missing checkouts belonging to that project. A matching saved ID and path remain owned
after group membership or the group itself disappears. A replacement ID at the same
path is retained. For older state without repository IDs, membership in the recorded
local group still establishes ownership. If the whole project root is independently
proven missing, its exact saved root and remembered checkout paths also establish legacy
ownership, including ungrouped records. Missing paths without that prior association
are retained. Explicit membership in an unrelated group and remote records are left
alone. Project hooks, explicit sync and periodic discovery use this same mechanism.
Within an existing project, records with live terminals, other saved tabs or unverified tab
state are retained with a warning. Exposed agent sessions, launch drafts, chat leaves and saved
terminal buffers are also retained.

A project removed from Subyard loses its Orca sessions. When the project's whole workspace
directory `/srv/workspaces/<project-id>` is absent, sync closes every saved tab and live
terminal of that project's owned records and removes the records; processes in those
terminals end. Deleting a project directory inside the yard by hand counts as removal too.
Absence is checked below the same workspace boundary as the completed scan. A bare directory
left at the address without project metadata, such as an empty bind mountpoint, keeps the
record protected with its sessions. A remaining `<project-id>/src` leaves the checkout's absence
unverified, so its record stays undetermined. A missing `src` of a registered project alone,
a scan error or a changed workspace boundary closes nothing. Tabs are selected by the exact
repository ID, including linked worktrees of that record wherever their path is, and closed
by worktree and tab ID. Each live PTY of the record is first stopped through Orca's fenced
exact stop, which acts only while that PTY is still live in the record's worktree. When Orca
refuses that stop, the terminal is closed by native handle next, before any other stop or tab
close; remaining orphan terminals are also closed by native handle, after the tabs.
Ownership is decided by one rule. Every PTY ID, terminal handle and tab identity belongs to
each saved tab and terminal row that mentions it: the local repository its worktree names, or
an unknown owner for another execution host or an unregistered repository. A record is
cleaned only when every identity it mentions belongs to it alone; a PTY or handle shared with
another record, in a tab or a terminal row, keeps the record protected, nothing of it is
closed, and its next action names the shared session to close in Orca. Other repositories,
their terminals and processes are never touched.

Cleanup follows a plan computed from one read of the catalog, saved tabs and terminal
inventory. Before each request Subyard reads all three again, recomputes the plan and
requires the request's target still to be in it; it then checks the repository record, the
removal authority and the runtime, and sends with nothing read in between. Stock Orca has no
atomic fence for closing a tab or a terminal handle, so a change made in the instant between
the last read and Orca handling the request is not detected. When Orca definitively refuses
a close, a single readback decides: if the target remains, the record is kept as protected,
nothing more of it is closed and the pass can still settle, but `status` warns and its next
action asks to close that tab or terminal in Orca by hand. The refusal is kept in the
registration state: later passes, discovery and `status` keep the record protected and never
send that close again while its target remains. Once the target is gone, cleanup resumes. An accepted close, or one whose
reply was lost, is read back with backoff until the cleanup deadline; an unresolved one leaves
the record undetermined. The record is removed only once its plan is empty.
An absent checkout's terminal layouts can be removed when all belong to that exact checkout,
explicitly lack a terminal handle, and a fresh, complete local terminal inventory has no matching
worktree or saved PTY. This also checks orphan terminals. Saved tabs are read again before removal;
unavailable or incomplete terminal evidence stops cleanup. Subyard closes the exact stale parent
tabs through Orca's API before removing the repository, so cached layouts are also cleared.
Headless Orca saves no terminal content, so terminal tabs of a deleted checkout, empty or with
output, are not kept across a yard restart; saved agent chats are kept.
It repeats the snapshot, terminal, runtime and missing-path checks immediately before each close.
These reads and native close are separate operations: stock Orca does not provide atomic protection
against concurrent revival of the same null-handle tab. Orca's removal API then discards the record's
saved worktree metadata; no files on disk are deleted.
Empty groups of removed Subyard projects are also removed, unless they contain child groups
or native Orca folder workspaces. These rules apply to project hooks as well as explicit sync.
Repository ownership survives partial cleanup and is retired only after native readback
confirms removal. Removing an empty group does not discard outstanding repository identities
or unconfirmed creation intents. A failed project hook leaves enough state for the next sync
or periodic run to retry; the original project action is not rolled back.

`status` and `sync` include pending cleanup for removed projects, with the path, retention
reason and next action. Ordinary missing-record drift is reported as cleanup state. Each
record has a retention class. A record Subyard does not provably own is `protected`: another
execution host or project group, a replaced identity or path, or an unconfirmed legacy
identity. Cleanup still to perform is `pending`. A record without safe evidence, for example
after an incomplete pass or an unverified workspace boundary, is `undetermined`; an unknown
reason is never protected. Project hooks, periodic discovery, `orca up` and `orca pair`
succeed when the pass completed, no record is undetermined and only protected records of
removed projects remain.
Explicit `orca sync` stays strict: it fails until every removed project's record is gone.
`status` shows protected and pending records as information and warns about every
undetermined record, of a removed or an existing project, and about every record whose
close Orca refused.

A nonzero project hook exit means its pass failed or its state is undetermined. One hook
invocation shares a single 110-second budget below the dispatcher's 120-second limit. The
helper lock wait ends after 10 seconds. The required launch defaults converge first, within
40 seconds of the start; their failure fails the hook after registration still runs.
Registration and session cleanup follow, ending at 95 seconds or after 85 seconds of their
own. The saved Claude chat reset uses the rest; an interrupted reset warns and resumes on the
next apply. Waits for another registration invocation stay within the same budget. A pass interrupted by the budget keeps its
confirmed progress but never settles, and the next hook, sync or periodic run continues.

Cleanup is skipped on registration or workspace-boundary errors. An unfinished search or
an unreadable directory never proves absence: cleanup requires an independent filesystem check below the same
workspace identity. A registered project whose root is missing keeps its own records: its mount may
be temporarily unavailable. Other projects, including removed ones, are still cleaned. Missing paths are checked again before removal. Existing directories
that lose Git metadata retain their old records with a warning. Sync does not restore files or Git history.
Manually deleted Orca entries and groups for existing directories are registered again.
If the root gains or loses Git, its kind changes on the existing entry, preserving its ID
and session data.

### Legacy registration repair

After upgrading and refreshing the installed helper with `yard init`, inspect `yard orca
status` and run `yard orca sync`. Legacy registrations associated with a removed project's
saved paths are cleaned automatically under the same filesystem and session checks. Retry
sync after correcting an unavailable mount, catalog or runtime. Restarting does not authorize
discarding saved sessions; only the absence of the removed project's whole workspace directory does.

For a retained record without a prior Subyard path association, inspect its exact path,
native ID, host, group membership and sessions in the connected Orca client. Keep live
terminals, saved agent/chat state and linked worktrees until their contents have been handled.
Do not edit Orca's database or manufacture IDs in Subyard's sidecar.

For an explicitly selected local repo-backed setup with no remaining sessions, the pinned
[native project CLI](https://github.com/stablyai/orca/blob/4f816346f01766765b7f5898dac160e3fed0160a/src/cli/specs/project.ts)
supports this manual repair. Run it as the yard's development user against the managed server
profile, replacing `PROJECT_ID` and `SETUP_ID` with the inspected native identities:

```sh
yard shell
export XDG_CONFIG_HOME=/srv/agents/orca/config
/usr/bin/orca-ide repo list --json
/usr/bin/orca-ide project setups --project PROJECT_ID --host local --json
# Recheck the exact ID, path, locality and absence of sessions before removing it.
/usr/bin/orca-ide project setup-delete --setup SETUP_ID --json
/usr/bin/orca-ide repo list --json
```

`setup-delete` takes a setup ID, not a repository path or repository ID. A repo-backed setup
removal deletes its registration; an independent setup removal only deletes setup metadata.
Confirm the former repository ID is absent, then return to the owner shell and run `yard orca
sync`. If no exact local repo-backed setup matches, use the native client's registration
removal after the same checks. This manual action is separate from automatic reconciliation.

An individual registration failure does not undo a successful Subyard project action;
the command displays a warning and other checkouts are still attempted. Explicit `orca sync`
fails when known-root registration is incomplete. `status` reports missing entries, kind
mismatches and incorrect membership as registration failures. Unreadable directories
and a search that reached its time limit are warnings in the discovery journal, not in `status`.
RPC and registration calls remain bounded and report real failures. `down` stops periodic
discovery and `up` starts it again.

If a creation request has an unknown result, sync first checks the catalog. It avoids
sending another create while the first request could still finish. If the pending result
remains absent, run `orca restart` followed by `orca sync` to retry against a new runtime.

After adding a group, reopen an already connected Orca Desktop if needed to refresh its
group catalog. The reopened client should show the project root and every nested checkout.

Inspect or stop the service:

```sh
yard orca status
yard orca restart
yard orca logs
yard orca logs --follow
yard orca down
```

`restart` recovers the existing service without returning a pairing link. With the
service ordering in place, running agent terminals and their daemon keep running
through it, and so do native Claude and Codex chats, which the pinned Orca runs under that
daemon. New terminals then keep the environment the daemon started with: to apply
a service environment change to them, or to restart the terminal host, run `down` and
then `up`, which stops running agents. `logs`
prints at most the latest 18,000 journal lines; `--follow` prints the same bounded
history and then follows new entries.

`down` removes the owner proxy and stops Orca together with every Orca daemon and agent
terminal of the development user, including those of another Orca instance that user
started. It preserves the installed package, projects, saved session data and
paired-client state. User lingering stays enabled after `down`.

The profile pins [Orca 1.4.328](https://github.com/stablyai/orca/releases/tag/v1.4.328). After a Subyard
update, `yard orca up` installs it without adding Orca's APT repository and restarts a running
Orca once. Terminals and chats on a separate daemon can continue. Native chats running inside
an older service, as in Orca 1.4.244, stop and can be reopened. When the daemon protocol
changes, new terminals start on the new release's terminal host.

On Linux amd64, a separate [server update](https://github.com/stablyai/orca/blob/4f816346f01766765b7f5898dac160e3fed0160a/src/cli/runtime/launch.ts#L267-L295)
starts only when you request it in a paired client with host administration access,
including on a phone. The newer server stays active across restarts. `yard orca status`
shows both versions. Once Subyard pins a newer version than the running server,
`yard orca up` switches back to the packaged server.

The [1.4.291 release notes](https://github.com/stablyai/orca/releases/tag/v1.4.291)
say headless chats keep running through `orca serve` restarts on Linux. The [1.4.245 release notes](https://github.com/stablyai/orca/releases/tag/v1.4.245)
say that release starts a fresh terminal host for new terminals; terminals opened before
the update keep running on the previous host and stay attached. The
[1.4.254 release notes](https://github.com/stablyai/orca/releases/tag/v1.4.254) make pairing
codes single-use for updated clients and limit `orca serve` to localhost, LAN and Tailscale
sources by default. The Subyard owner proxy connects to the server over guest loopback.
These notes do not establish terminal compatibility across every older version.

Orca normally runs `orca serve` on its own Node runtime, which it downloads on the first
start of a new release. When that runtime is unavailable, Orca falls back to its Electron
runtime and logs `[serve] using Electron serve`. Only under that fallback can Orca share one
Codex app-server between chats when its upstream rollout enables it; a shared app-server starts
without Orca's per-chat launch token, so Subyard's Codex chat permission launcher does not
apply the yard configuration to those chats.

Account for terminal-host and saved-state changes before rolling back the package. The
[1.4.252 release notes](https://github.com/stablyai/orca/releases/tag/v1.4.252) warn that chats
that used Plan mode cannot be opened by 1.4.251 after a downgrade, and the
[1.4.224 release notes](https://github.com/stablyai/orca/releases/tag/v1.4.224)
warn that terminals started in 1.4.224 cannot be reached from 1.4.223 after a downgrade
until Orca is upgraded again.
