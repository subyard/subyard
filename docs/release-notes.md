# Release notes

## Unreleased

- `yard -Y web access add --from-yard agents` lets the agents of one yard log in to another yard of the same host with
  `ssh yard-web`, and not the other way round. It needs yard isolation and restarts `web` once. `access list` shows such
  access and `access revoke --from-yard agents` takes it back. Revoke it before you go back to 0.47.0: that version keeps
  it working but cannot list or revoke it. See [a service in its own yard](workflows.md#a-service-in-its-own-yard).

## 0.47.0

- From this version on, `yard update` installs a release from GitHub only when it carries the signature of Subyard's
  release process. Otherwise it refuses and your current version stays active; do not install such a release by hand.
  The update to this version is not checked yet. `yard update --version` up to 0.46.0 still works, with a warning that
  the release is unsigned. See [origin of updates](security.md#origin-of-updates).
- Each new Claude Code or Codex session may use at most 75 % of the yard's memory and 25 % of its swap. A session above
  that is ended alone, with the reason in its terminal, instead of taking the yard down. Change the shares with
  `SESSION_MEMORY_PERCENT` and `SESSION_SWAP_PERCENT`. Sessions of a shared Codex daemon have one limit together; Docker
  containers and other coding tools are not covered. See [memory limit](configuration.md#memory-limit-of-an-agent-session).
- In a yard with systemd 259, such as Ubuntu 26.04, systemd no longer changes `$` in the commands that Subyard runs
  there, and an interrupted package installation is finished again.
- `subyard-test-vms-host-sink.service` no longer fails every minute when a yard without test VMs runs an older worker.
- An idle test-VM broker no longer makes this service read its whole event archive every minute. This starts when the
  update, or `yard init` of the test yard, installs the new broker.

## 0.46.0

- With the `user-skills` profile, agents in the yard can switch a single skill off and on. In an existing yard this
  starts after `yard init`; after a rollback the next `yard init` links every skill again. See
  [user skills](user-skills.md#switch-one-skill-off-or-on).
- `yard update --yes` and `yard migrate --yes` now also provision the selected profiles that do not match the new
  release, for example Android, instead of only naming the command. A failed provision does not fail the update.
  A stopped yard, or one whose check cannot be read, is skipped; the installer only names the command. This
  starts with the next update that this version runs, or at once with `yard migrate --yes`.
- `yard orca up` installs Orca 1.4.328 and restarts a running Orca once.

## 0.45.0

- The GitHub remote helper supports Git 2.43's object-format negotiation, SHA-256 repositories,
  and partial clones with on-demand object fetching and `git fetch --refetch`.
- With `GITHUB_GIT_MODE=broker-first` or `broker-last`, `subyard-github run -- gh pr checkout` and other `gh` commands that
  look for the repository in the Git remotes work. In an existing yard this starts after `yard migrate`.
- With the `subyard-dev` profile, new login shells of the developer and the agents started from them find `cargo`,
  `rustc` and `rustup` even when their dotfiles replaced the lines that Rust's installer wrote. In an existing yard
  this starts after `yard -Y NAME provision subyard-dev`.
- The GitHub profile can keep the App's installation tokens out of a yard: with `GITHUB_ACCESS_MODE=proxy`, `gh` and Git send their
  requests through the owner host's broker. The default stays `token`. Switch a yard with
  `yard -Y NAME config set GITHUB_ACCESS_MODE proxy --scope yard` and `yard migrate`. Only `gh` in `subyard-github run`
  and Git over HTTPS work in this mode, not other programs that read `GH_TOKEN`, `gh attestation verify` or
  `gh release verify`. Switching the mode, an update that
  changes the broker and stopping the yard cut running `gh` and Git transfers. A rollback to 0.44.0 turns
  token mode on again. See [proxy mode](github.md#proxy-mode-app-tokens-stay-on-the-owner).
- With the Android profile, Gradle 8.0 and newer keeps unused build outputs in the yard's shared cache for 3 days
  instead of 7; `GRADLE_CACHE_RETENTION_DAYS` changes it. In an existing yard this starts after
  `yard -Y NAME provision android`, which an interactive `yard migrate` also offers. After a rollback it stays in effect
  until you delete `/srv/cache/gradle/init.d/00-subyard-cache-retention.gradle` in the yard.

## 0.44.0

- When `yard init` cannot continue a developer rename because of the `git-fetch` or `telemetry` profile,
  it now names the reason, for example that the yard is not running.
- When Incus cannot be read, setup, start, stop, teardown and resource commands say so and stop. Before, some
  of them took the yard for a missing or stopped one, and teardown could skip its check for open SSH sessions.
- A repeated `yard teardown` now removes the firewall rules that an interrupted one left after it deleted the
  yard's network.
- A test VM request that the broker cancels now says why, for example that no keepalive came
  from its client for 15 seconds.
- The journal of the Android emulator service keeps the last lines of a failed SDK or image installation.
- Bash completion offers the verbs of resource commands such as `yard emu` after a leading yard selector.
- `yard keys move` is removed; since 0.43.0 no shipped profile could use it. To give an exclusive credential to another
  yard, [delete it and add it there](keys.md#automatic-synchronization).
- A deleted credential no longer removes the consumer file of the credential that replaced it, and no longer
  stops a yard rename.
- `yard keys materialize` and key syncs no longer remove the file of an exclusive credential assigned to another
  yard of the host.
- Subyard now keeps the output of an init or provision that failed or was interrupted. `yard logs --runs`
  lists the runs and `yard logs --runs RUN` prints the output of one; a failed command prints the
  command to use. For a remote yard add `-Y NAME`. Runs started from Desktop are kept too.
- Each yard keeps the last 512 KiB of its ten newest such runs, readable only by you, in
  `~/.subyard/logs/runs`. **Read an output before you share it:** installers of other
  projects may print a secret, and Subyard hides only credentials in URLs.
- Warnings of Subyard's host scripts now go to standard error, except those in a status report.
- Android emulators with the default `software-gles` graphics start in seconds from a prepared state after the second lease
  of a device and image. Such leases share the Android and advertising IDs; `--fresh` boots a new device. See
  [prepared emulators](android.md#prepared-emulators).
- Orca and Herdr find new nested repositories within about a minute and use much less CPU for the search.
  They no longer search directories named `.cache`, `node_modules`, `vendor`, `.venv`, `venv` or
  `__pycache__`; repositories already listed there stay, and `.build` is still searched. `yard orca status`
  no longer shows search progress; the journal of `subyard-orca-discovery.service` reports directories
  that cannot be searched.

### Isolated yards beside a deleted Incus project

- With network isolation on, a yard whose Incus project was deleted outside Subyard no longer stops the
  other yards from starting, also at boot. Before, each start failed with "yard NAME is missing its
  project/profile". `yard init` of another yard, `yard teardown` and `yard network reconcile` work again too.
- The saved network address of the missing yard stays reserved. `yard start` and `yard network status` name
  the yard; run `yard -Y NAME teardown` to remove its saved network settings.

### Init of a stopped yard

- `yard init` of a stopped yard now also applies changes that need the running yard, such as a new preview
  port or host address: it starts the yard, applies them and stops it again. Before, it failed with
  "agent did not become ready".

## 0.43.0

### The `openclaw` profile is removed

- Subyard no longer ships the `openclaw` profile, `yard staging` and `yard qa-pool`. A yard that still
  selects the profile updates, starts and is removed as before; the selection is ignored.
- If you use its staging gateway or QA broker, remove their containers before the update with
  `yard staging destroy ZONE` and `yard qa-pool destroy`; without `--purge` both keep the data.
- To remove the selection, run `yard -Y NAME profile disable openclaw`. If the profile is selected in
  the shared settings, add `--scope shared --git`. Until then `yard update`, `yard status` and `yard init`
  repeat this advice.
- Containers that you did not remove restart with the yard, and no Subyard command manages them. In
  `yard -Y NAME shell --root`, list them with `docker ps -a --filter label=subyard.staging=1` and
  `docker ps -a --filter label=subyard.qa-broker=1`, then remove each with `docker rm -f CONTAINER`.
- `/srv/env-secrets/staging-ZONE/staging.env`, and `secrets.env` and `pool.jsonl` in
  `/srv/env-secrets/qa-pool`, hold secrets in plaintext and stay after `docker rm -f`. Delete them in the
  same shell when you no longer need them; other files in `/srv/env-secrets` belong to your projects.
- Data in `/srv/staging` and `/srv/qa-pool`, the installed Node, pnpm and Python tools, caches, images
  and an optional rootless Docker service stay in the yard. Stop that service with
  `yard -Y NAME shell -- dockerd-rootless-setuptool.sh uninstall`.
- Credentials for `staging-env`, `qa-secrets` and `qa-pool` stay encrypted in the ledger and keep
  syncing, but their files are no longer written. `yard keys delete ID` deletes a credential with its
  file. `yard keys move` refuses an exclusive one: add the value again with `--consumer none`, then
  delete the old one. Your own files in `~/.config/subyard/overrides/host/staging` and `qa-pool` are not
  used any more.
- A project added with `--target openclaw` keeps its files. `yard down` and `yard remove` work; `yard up`
  is refused.
- After a rollback to 0.42.1 the profile and its commands work again.

### Orca 1.4.323

- Orca is updated from 1.4.291 to [1.4.323](https://github.com/stablyai/orca/releases/tag/v1.4.323).
  Run `yard orca up` in each yard after the update: it installs the new package and restarts a running
  Orca once. Terminals and chats of Orca 1.4.291 continue. Chats of an older Orca end and can be
  reopened.
- Orca now lets only a person change a chat's permission mode. If Subyard warns that saved Claude chats
  still have Full access, switch each of them to Ask in Orca Desktop or mobile, then run `yard orca sync`.
- `yard orca down` also stops the separate terminal host that this Orca starts.
- After `yard update --rollback` the new Orca package stays installed and keeps working. If a saved
  Claude chat still has Full access then, each `yard orca up` and `yard orca restart` of Subyard 0.42.1
  restarts Orca again until you switch that chat to Ask.

### Repeating an interrupted command

- `yard init` interrupted right after it created the Incus project now finishes when repeated. Before, it
  refused the project as not registered to this installation.
- `yard init` interrupted while it first set up the guest now finishes when repeated. Before, it stopped
  with "the guest facts hold no successful refresh of this yard's instance; run yard init".
- `yard init` interrupted between the first start of a new yard and its restart for disk-backed `/tmp` now
  makes that restart when repeated. Before, it failed and asked you to stop and start the yard.
- `yard cleanup --hard` interrupted while it deletes the yard now finishes when repeated and restores the
  projects from its backup. Before, every repeat could stop with "yard NAME is missing its project/profile",
  "yard network policy is not converged" or "operation plan is stale".
- `yard init`, `start`, `stop`, `teardown`, `cleanup` and `service`, repeated at once after Ctrl+C, now wait
  up to a minute while Incus still finishes the interrupted work. Before, the repeat could fail with
  `Instance is busy running a "create" operation`.
- `yard init` that renames the developer now continues whatever state its services are in, for example
  after a restart in between, and starts again the ones that ran.
- `yard bind` after a crash of the same `yard bind` continues at once instead of refusing for up to six hours.

### Background Git fetch

- The `git-fetch` profile now fetches each repository about every ten minutes instead of every five. An
  enabled yard changes with the update, and rollback restores the old interval.

### Agent downloads

- Installing OpenCode or ccusage no longer fails when the download server has a short outage: the
  download is retried for up to two minutes.
- The other downloads of `yard init` and the profiles, such as Docker's installer, Herdr, Orca, the Android
  SDK, Node and Rust, now wait out such an outage too. A failure names the address and the next step.

### The yard option after the command

- `-Y NAME` and `--yard NAME` now also work after the command: `yard status -Y work` is the same as
  `yard -Y work status`, and shell completion offers yard names there. Naming two different yards in one
  command is refused, also when both stand in front; before, the last one was used. Arguments behind `--`,
  of `yard usage` and behind the verb of a profile resource such as `yard emu run` stay with the inner
  program. `emu run`, `emu acquire` and `emu view` have their own `--yard` label, so name the yard before
  the verb there: `yard emu -Y work run`.
- An empty yard name, such as `-Y "$NAME"` with `NAME` unset, is refused. Before, it meant the default yard.

### One plan for a pull of shared settings

- The plan of `yard config sync pull` now shows, before you confirm it, the received commits and settings
  and one line for each local yard: what changes there, or that nothing does. It says when a yard needs
  `yard init` and for which settings, and names newly selected profiles that are not installed yet. Desktop
  clients get the same lines.
- `yard init` is no longer suggested for a yard when a local value overrides the changed shared setting.
- When refreshing one yard fails, the message says that the settings are published and how to retry.

### Renaming the yard developer

- `yard init` that continues a developer rename after a restart of the yard no longer fails now and then
  with `telemetry identity service intent changed` or a similar message about Orca or GitHub.

### Root password from a desktop client

- A client on the same computer can now run operations that need root, such as the first `yard init`,
  over Yard RPC without a terminal: it starts `yard rpc --stdio` with `SUDO_ASKPASS` set to its password
  dialog. Subyard asks once per operation, never reads the password and withdraws the permission when the
  operation ends. Clients without the variable and commands in a terminal work as before. See
  [Root password dialog](../api/yard-rpc/v1/README.md#root-password-dialog).

### Root password of a remote server from a desktop client

- A client can now run one confirmed operation that needs root on a remote server whose account has a
  password: it starts `yard rpc --root-password` over SSH and sends the password after the plan is
  confirmed. Subyard uses it for that operation only and stores it nowhere. A server that also asks for
  a one-time code still needs a terminal. See
  [Root password of a remote owner](../api/yard-rpc/v1/README.md#root-password-of-a-remote-owner).

### Ctrl+C stops all work

- Ctrl+C, SIGTERM and a closed terminal now stop everything a `yard` command started, on the host and
  inside the yard. The prompt returns when nothing of it is left, and the message names the command
  that continues. Before, a package installation inside the yard went on and could not be stopped.
- A second Ctrl+C skips the cleanup time of the running step; work inside the yard may then need a
  few seconds more to end, and the next command waits for it. A step that already runs as root on the
  host is not stopped midway: the command says what it waits for and starts nothing after it.
- `yard profile enable` and `disable`, profile setup, `yard rename` and the restart that moves a yard's
  `/tmp` to disk ask for the root password only when a step needs it, and before they start work on the
  host, not in the middle of it.
- A repeated command first finishes packages that its interrupted predecessor left half done inside
  the yard. Other unfinished packages stay as they are, also those that a command of an older release
  left: the command names them and what to run in the yard.
- During the update from an older release, that release still drives the update: after Ctrl+C the
  prompt can return up to about 20 seconds before the work has ended, and other commands wait for it.

### `yard init` after an interrupted init

- `yard init` now continues when an earlier one was interrupted while it created the instance, before the
  yard's first start. Before, it failed with `operation plan is stale`, or, if the yard had been removed
  with `yard teardown` before, with `applied identity hint belongs to another native yard`.

### Repeating an interrupted removal

- `yard cleanup --hard` can now be repeated after the removal of the old yard failed or was interrupted.
  Before, every repeat could fail with `operation plan is stale`; the project backup was kept, but the
  cleanup could not finish.
- `yard teardown` can now be repeated when only the yard's entry in the saved network policy is left.
  Before, the repeat failed with `action_policy_invalid`. The plan and the confirmation now list the
  removal of that entry and say when other running yards restart briefly.

### Installation without `jq`

- The installer no longer needs `jq`. The first `yard init` installs `jq`, `git` and `curl` if they
  are missing, and its plan names every package before it asks. Without `apt` it names the packages
  that you need to install.
- On a set-up host that lacks one of these packages, the next `yard init` can ask for root once to
  install it. Before, a missing `jq` stopped every changing command, also `yard init`, with a message
  about credential timer files. Now `yard init`, `yard stop` and `yard shell` run without `jq`, and
  the other commands that change a yard name the `yard init` that installs it.
- An update of a set-up host from which `jq` was removed, and `yard teardown`, are refused before any
  change, with the command that installs it. The updater of an older release still needs `jq`, and
  its `yard init` does not install it. On a computer without Incus, this release needs `jq` for neither.
- The installer no longer loads Python modules from the directory in which you run it.
- `yard check --host` and `host.check` name the packages that `yard init` will install.

### Oldest release for a direct update

- `yard update` and the installer now accept a direct update only from 0.36.0 or newer, the oldest
  release to which rollback is still possible. An older installation is refused before any change,
  and the refusal prints the command to run:
  - from 0.28.0 to 0.35.x: `yard update --version 0.42.0 && yard update`
  - from 0.11.0 to 0.27.x:
    `yard update --version 0.28.1 && yard update --version 0.42.0 && yard update`
- If an earlier update of such an installation is unfinished, the refusal prints how to finish it
  first.

### Updates keep the test VMs

- `yard update` no longer deletes and rebuilds the test-VM yard. It updates the broker in place: leases,
  VMs, base images, open SSH sessions and settings stay. If the broker itself did not change, only its
  executable is replaced. New leases use the new release at once; an old base image is deleted after
  its last lease ends.
- The update downloads the broker's packages first. If a package source does not answer, the broker
  keeps working as it was, the update finishes with a warning that names the failure, and
  `yard update` repeats the step.
- An Incus upgrade inside the test-VM yard no longer ends held leases. The update tells you when it
  waits for test VMs that are being created, at most 30 minutes, and refuses new leases meanwhile. If
  they take longer, the test yard keeps working as it was and `yard update` repeats the step.
- A test-VM request that is refused with `resource=disk` now also prints the reason, for example that
  Incus in the test yard does not answer or is being updated.
- `yard service install test-vms` after `yard service remove test-vms` no longer fails with "host
  namespace ownership could not be verified" for a test yard created before 0.26.0. If yours already
  fails, run `yard update`, then repeat `yard service install test-vms`.

### `yard start` without a password

- On a host with active NetworkManager, `yard start` and a start from a desktop client no longer ask
  for root only to read NetworkManager's settings. If part of them is closed to your account, the
  start still asks for root and names the closed path.
- A start that has other root steps asks before it changes anything and names them. If only the retry
  of a publication that waits for its address cannot be scheduled, the start now finishes with a
  warning instead of an error.

### Agents no longer leave processes running

- When Claude Code or Codex exits, crashes or is killed, the commands it left running now end with it.
  `/clear` ends them too, except Claude's own background tasks. Other sessions and shared daemons such
  as Gradle, Kotlin and `adb` keep running. This also ends `nohup` jobs: start a job that must outlive
  the agent from your own terminal.
- It applies to sessions started after the update and `yard init`. Plain interactive `codex` runs its
  commands on a shared server and is not covered; `codex --no-daemon`, `codex exec` and Orca are.
- If this cannot be set up when an agent starts, the agent works as before and what it leaves keeps
  running. A report lists such agents and the processes that agents left; see
  [Processes agents leave running](configuration.md#processes-agents-leave-running).
- Selecting Claude or Codex now turns on systemd lingering for the yard's developer.

### Claude and Codex downloads that break off

- When the official installer of Claude or Codex fails, provisioning now runs it again, up to three times in
  all. Before, one broken download failed `yard init` or `yard update`.

### Incus 7.7 and newer

- `yard init` applies changed settings again on Incus 7.7 and newer, whose client prints yard devices in
  another format. After a changed limit or a removed mount it had stopped with "device already exists",
  and mounts, devices and routes that the settings no longer named stayed in place.
- With such an Incus, `yard dashboard down` and `yard orca down` reported success while the port
  stayed published. If `yard init` or `yard security` now names a leftover route, run the `down`
  command from that message.
- A command that closes a published route succeeds only after Incus reports that the yard no longer
  has it.
  Otherwise it fails and says that the port is still published. A failed read of the yard's devices
  stops the command; it no longer counts as "no devices".
- `yard orca up` refuses before any change when a device of another owner has the name `orca-server`, and
  names the command that removes it. `yard orca down` and `yard orca remove` leave such a device alone.
- `yard init` detaches `/dev/fuse` at the first attempt when no profile requests it any more.

### Yard start after an Incus upgrade

- When a yard cannot start because one of its host ports is taken, the error now names the port and what
  to do. After an upgrade from Incus 6.0 to 7 with a running yard, old Incus processes can keep the
  port: reboot the host, then start the yard again.

### Yards registered through a symbolic link

- A yard whose `yards/NAME/config.env`, `yards/NAME.env` or `yards/NAME` directory is a symbolic link,
  or whose settings file is not a regular file, is no longer treated as unregistered. Before, a
  network change could close its approved public ingress, and another yard could be given its port.
- Links are still not followed. `yard network status` and `yard security` name the yard with the reason
  and check the others. Commands that need every yard, such as `yard update`, `yard migrate`, network
  changes, `yard init` of another yard and `yard teardown --full`, refuse before any change, and
  `yard yards` and `yard list` cannot refresh this host's inventory. Replace the link with the file or
  directory itself.
- This also applies when Git settings define the yard: the linked local file was silently ignored.

### Android provisioning beside running emulators

- `yard provision android`, also with a changed `EMULATOR_POOL_SIZE`, now waits up to 25 minutes for
  leased emulators and prints the slots and projects it waits for. Before, it gave up after 30 seconds, and
  new leases could keep it from ever finishing.
- Meanwhile leases continue as usual and new requests are refused as busy, with maintenance as the
  reason. Requests with `--wait` get a slot after provisioning, also across the restart of the pool.
- A refused, interrupted or killed provisioning opens the pool again at once. A quarantined slot is
  refused without a wait. The pool status shows `maintenance`. See [Pool size](android.md#pool-size).
- The first provisioning after this update runs beside the earlier pool service, which still gives out
  slots during the wait.
- As during any provisioning, other `yard` commands for all yards of the installation wait until it
  ends: `yard status`, `yard list`, `yard shell`, `yard provision --list`, new Yard RPC sessions and every
  command that changes something, such as `yard emu revoke`. `yard emu status` and agents inside a yard
  are not affected. Ctrl-C stops the wait.

### Node 24 in the subyard-dev profile

- The `subyard-dev` profile now installs Node.js 24 with npm from nodejs.org instead of the distribution's
  older Node. Run `yard provision subyard-dev` to get it in an existing yard. The distribution's package stays
  installed, and a Node 24 or newer in `/usr/local` that another profile installed is kept.

### Telemetry of emulator and test-VM leases

- On a busy machine, telemetry no longer loses which agent run used an emulator or test-VM lease.

### Herdr, Orca and Android commands for a remote yard

- `yard -Y YARD emu down` and `emu revoke` for a yard on another host now work. Before, they stopped
  with `exact resource mutations require a v2 native plan`.
- `yard herdr sync` and `yard orca sync` now show their steps and check the result. They still ask for
  no confirmation. If the project list changes while `orca sync` runs, it can stop and ask you to run it
  again.

### Herdr Core 0.1.23

- `yard herdr up` now installs Herdr Core 0.1.23. In a yard with an older Core, `yard status` names
  the repair: `yard herdr up` updates it and keeps its terminals.

### Yard RPC: apps of a yard and their clients

- `resource.list` returns every app of the shipped profiles with its state, the verbs that can be
  planned, the reasons why it cannot run in this yard, and what a client on another computer needs to
  connect.
- `session.prepare` with kind `ssh` returns the yard's SSH endpoint and pinned host key without a project.
- `operation.plan` accepts `sync` of Herdr and Orca.
- `yard.readiness` reports an app that is not installed as `absent`.

### Orca link from a desktop client

- A desktop client can now request the Orca pairing link without a terminal. It receives the link once,
  after the restart succeeded, and only when Orca uses a Tailscale address. The link enters no Yard
  RPC message, log or record.
- The plan of `yard orca pair` now says whether agents run inside the Orca service, which the restart
  ends. In a terminal the link is still the last line.

### GitHub setup from a desktop client

- A desktop client can now connect a GitHub App without a terminal, on this computer or on a connected
  host. The plan shows both identifiers and every host that can read the key; the key itself is sent
  only after the confirmation and never enters Yard RPC. See
  [Setup from a desktop client](github.md#setup-from-a-desktop-client). Terminal setup is unchanged.
- `profile.list` describes the fields that such a setup needs. The host needs this release.

### Yard RPC: network state

- `network.status` returns whether yards are isolated, the links and ports between them, the host and
  LAN services that stay open to them, whether the policy is applied, and the yards that could not be checked with the reason.

### Faster commands

- Every `yard` command reads the shipped profile packages once at start instead of three times.

### Waiting behind another command

- A `yard` command that waits for another one on the same host says so after a second, instead of
  staying silent.
- Ctrl+C ends that wait. `yard update` and `yard rpc --stdio` used to ignore it.

### Let other computers into a yard

- `yard access add --key KEY --label NAME` lets another computer into a yard by its public SSH key,
  `yard access list` shows which computers have access, and `yard access revoke FINGERPRINT` takes it
  back. See [Let another computer into a yard](workflows.md#let-another-computer-into-a-yard). A
  remote yard's owner needs this release too.
- Yard RPC contract revision 7 also adds `access.list`; add and revoke are exact plans.
- `yard init` and `yard remote add` no longer glue a new key to the last line of the yard's
  `authorized_keys` when that line has no newline. Neither key worked then.

### `yard init --continue-legacy` removed

- `--continue-legacy` is gone. A yard that was initialized with it needs nothing special: after the
  update, run plain `yard init`. It registers the project to this installation and removes the old
  continuation record. The plan says so before it asks: after that, `yard teardown --full` may delete
  the project. `yard init --yes` accepts this too.
- Until then `yard teardown --full` refuses such a yard and names `yard init` as the next step.
- An instance or volume snapshot stops the registration. The message names it; delete the snapshot
  if you no longer need it and run `yard init` again.
- An old continuation record beside a yard that is already registered no longer stops anything.
  `yard init`, `yard rename`, `yard teardown` and `yard teardown --full` remove it.

### Full uninstall when Incus keeps a yard's project

- When Incus does not delete a yard's project, for example because something else is still in it,
  `yard teardown` and `yard teardown --full` now stop with the project's name and the reason. The
  yard's network policy stays in place until the project is gone. The message also lists what the
  project still holds. Remove what does not belong to the yard, then repeat the command.
- When Incus does not delete the yard's instance, every teardown, also with `--keep-data`, now stops
  with its name and the reason, before it removes the yard's SSH access and state. If a full
  uninstall had already stopped the instance, the repeated command asks for a host reboot first.
- A repeated `yard teardown --full` no longer refuses such a yard with `operation plan is stale`.
  A project that was changed in any other way is still refused.
- A host already stuck there keeps the older release for the saved uninstall. Finish it with this
  release or a newer one from its unpacked archive, as described in
  [Finishing a full uninstall that blocks updates](configuration.md#finishing-a-full-uninstall-that-blocks-updates);
  use this release's number in place of the one shown there.

### Profiles for all machines, one host or one yard

- Two new settings, `ENVIRONMENT_PROFILES_ADD` and `ENVIRONMENT_PROFILES_REMOVE`, add or remove a
  profile at `shared`, `host` or `yard` scope without saving a full list. At `shared` and `host` scope
  they reach only the yard `default`. For example,
  `yard profile enable git-fetch --scope shared --git` selects a profile on every machine that syncs the
  settings repository, and `yard profile disable git-fetch --scope host` leaves one host out.
- `yard profile enable`, `yard profile disable` and `yard provision PROFILE` write these settings, so the
  yard keeps following the defaults. A saved `ENVIRONMENT_PROFILES` list stays as it is and is edited as
  before. `yard profile list` shows which level decides about each profile, says when a list hides the
  lower levels and prints the commands that
  [replace it](configuration.md#replacing-a-full-profile-list) without losing a profile.
- After a rollback to 0.42.1 or older both settings are ignored: additions are absent, and a default
  profile that you disabled is selected again. To keep it off, save a full list before the rollback:
  `yard config set ENVIRONMENT_PROFILES "<effective names>" --scope yard`, with the names that
  `yard config show ENVIRONMENT_PROFILES` prints as effective. A host that shares the settings and is
  not updated also ignores both settings.

### Settings

- `yard config fields` now says in one line what each setting does.
- The plan of `yard config set` and `config unset` now says when the change takes effect: with the
  next command, or after `yard init` or `yard config apply` of the yards it names.
- After a rollback to 0.42.1 or earlier, `yard update --rollback` cannot return to this release,
  because the older release does not read its profile descriptions. Return with
  `yard update --version VERSION`.
- `host.sync.history` lists the commits that a push would send, that a pull would bring or that the
  configuration repository already has, with the settings each one changes. `host.sync.status` names
  the changed files that block a sync.
- Desktop clients can distinguish connectivity, authentication, locked SSH keys and unverified SSH
  host keys when planning configuration sync or a Git-backed settings edit over Yard RPC.
- `yard config set --git --pull` and `config unset --git --pull` save a setting when other hosts have
  published changes: one plan shows the commits and settings that you receive and then your change.
  Without `--pull`, the change is still refused until you run `yard config sync pull`.
- `yard config sync pull --set-aside` takes the shared version when the local configuration checkout has
  its own commits or uncommitted files. It first keeps them on this host under a name such as
  `set-aside/2026-12-24`; nothing is deleted or sent. `yard config sync status` lists the names.
- `yard config set SETTING VALUE --git` now refuses the same values as a local save, such as an
  unknown or retired integration. `config unset --git` still removes such a value.
- Commits that Subyard writes to the configuration repository now end with a `Subyard-Host: HOSTID`
  line, which shows which computer made the change.
- Plans of `yard config sync connect`, `pull` and `push` no longer show a change for a step that
  changes nothing. A pull with only local commits showed the checkout moving to an older commit.

### Desktop clients see what a yard needs

- Yard RPC has a new query, `yard.readiness`: the recorded security and resource checks of a yard and
  its temporary SSH key access. Findings and release refusals name the command that repairs them in
  a form a client can plan, so it can offer a button instead of a text.
- `yard stop` with an open SSH connection is a typed refusal over RPC, and `yard ssh-agent lock` can be
  planned there. In the terminal, the last line of that refusal now says that an SSH connection is
  still active instead of `exit status 1`.

### Integration status of a remote yard

- `yard integration status ID` for a remote yard no longer ends with `owner returned an invalid
  integration status` when the yard runs its own copy of that agent and the integration is not
  selected. It now shows `unmanaged`, as on the owner. The computer you run the command on needs
  this release.

### Desktop clients

- A wrong value or unknown name of a setting is now the refusal `source-invalid` with the setting in
  `names`, in the errors of planned operations and in `settings.validate`. A configuration refusal
  about a known setting, profile or integration lists its name in `names`, and `vocabulary.json` lists
  the configuration and host refusal codes. A client of an older release shows a newer owner's refusal
  without its file and line: run `config validate` on the owner to see them.
- A confirmed operation that fails over Yard RPC now answers `operation_failed` instead of `internal`.
  The message does not change.
- Yard RPC contract revision 7 adds `settings.validate`, which checks the configuration of every
  local yard even when it does not load, `host.list`, which lists the connected hosts and their
  pinned SSH keys, and a `summary` in `settings.list`. The `yard.status` schema now declares
  the `endpoint` of a shared resource, which engines already send since 0.39.0.
- `migrate` run over Yard RPC no longer breaks the session: its printed result went into the protocol
  stream. `update --check` and `migrate --check` did the same and are now refused over RPC; the
  refusal names `release.readiness`.
- `settings.applied` says in which local yards a changed setting is already in effect, which yards
  still have the old value, and what could not be compared, for example because a yard is stopped.
  `settings.list` accepts `yard` to show the settings of another local yard.
- `yard config status` now says that the content of an agent's configuration file is unknown when it
  could not be read in the yard. Before, it said that the content differs.
- `credential.status` now identifies this host and its peers by key fingerprints, names the connected
  host behind a peer and classifies the last sync error.
- A desktop client can now add or rotate a credential without a terminal, on this computer or on a
  connected host. It shows the exact plan first; the value itself never enters Yard RPC. `keys import`
  and `--file` with a file on the owner host are now ordinary plans.

### Credential trust

- `yard keys trust @<HostID>` trusts a host added with `yard host add`, over its pinned SSH key only.
  `yard remote add` is no longer needed for it; peers trusted that way keep working.
- The plan of `yard keys untrust` says how many shared credentials it re-encrypts and where untrust
  may still have to run. The plan of `yard keys resolve` names the revisions it supersedes.
- After a rollback to 0.42.1 or earlier, a peer trusted by HostID is reached through the ordinary SSH
  configuration and `known_hosts`, without the pin.

### Root only when a step uses it

- `yard init` and turning on an app no longer ask for root when none of their steps uses it, for
  example in a yard that is already set up and running. Otherwise they ask once before the first
  change and name the steps. A step that only later turns out to need root asks right before it.
- `yard init` of a VM yard leaves its SSH relay alone when it is already current.
- Over Yard RPC, the plans of `init`, `provision` and an app say whether they need root, and a refused
  authorization is a typed refusal with its next step.

### Everything a command does, before you confirm

- `yard keys`, `yard host add` and `yard host rename` showed only the first line of what they do, and
  `yard test-vms recover`, `revoke` and `retire-legacy` only a general sentence. The confirmation now
  lists all of it: for example that `retire-legacy` deletes guest files that cannot be recovered, or
  that `yard keys untrust` does not erase values the peer already received.

### Credential plans

- `yard keys add`, `import`, `rotate` and `resolve --rotate` now say before you confirm whether the
  value is shared or local-only, and name every host that can read it. If that list changes before the
  write, the command refuses and stores nothing.
- An interrupted credential command no longer leaves a Git lock file that blocks every later one, and
  a command that waits for another credential change can be stopped.

### Teardown that keeps data

- `yard teardown --keep-data` of an isolated yard no longer ends with `teardown did not preserve an
  approved retained resource`. Every isolated yard was affected: on new hosts since 0.39.0 turned
  isolation on by default, and in earlier releases when it was turned on by hand. The teardown had
  succeeded and the data was kept. A retained resource that is really missing or changed is still
  refused, and the error now names it.
- After that error a `test-vms` yard kept its service registration, and teardown, `yard service
  remove` and `yard service install` refused it. Repeating the teardown now completes the cleanup.
  `yard service install test-vms --yard YARD` also replaces the leftover registration, including
  after `yard init` recreated the yard. A registration counts as leftover only when
  Incus can be read and no instance has its recorded UUID.

### Installation and updates from desktop clients

- `subyard-install.sh --check --json` reports what an installation would do, the active release,
  missing tools, root access and the reasons to refuse that show before the release archive is
  read. It changes nothing on the host.
- The installer names all missing tools at once instead of the first one, and checks for `flock`,
  which it always needed, before it starts.
- Yard RPC adds `host.check`, the host preflight as data, which also answers before the first
  `yard init`. A completed operation names what is still needed: a host reboot, a new login or a new
  session.
- After an update, an open Yard RPC session refuses further changes with `owner_context_changed`
  until the client reconnects; before, it planned them with the previous release.
- When Incus refuses an account whose login is older than its `incus-admin` membership, Yard RPC
  errors now say so with the refusal `incus-access-new-login`.

## 0.42.1

### Connected tests with Android Gradle plugin 9.5

- `connected*` builds with Android Gradle plugin 9.5 inside `android-broker run` ran 0 tests and still
  reported success. `adb` now finds the lease's emulator through its parent processes.
- After the update, run `yard -Y NAME provision android` for each Android yard while no emulator is
  leased. The update alone does not change the installed SDK.

## 0.42.0

### Network status beside a broken yard

- `yard network status` and `yard security` no longer stop at a yard whose registration does not
  load or differs from its saved network binding, or whose stable ID is unreadable or shared. They
  check the other yards, name each broken one with its reason and next step, and exit 1. Status then
  prints `converged=unknown`, or `false` when another yard drifted; JSON prints
  `"converged": false`. Network changes still refuse until every yard can be read, and now name
  every yard that does not load.

### Android emulator pool size

- `EMULATOR_POOL_SIZE` is now a setting of the Android profile, from 1 to 32 slots, by default 2. Apply
  it with `yard -Y NAME config set EMULATOR_POOL_SIZE 3 --scope yard` and `yard -Y NAME provision android`
  while no emulator is leased. See [Pool size](android.md#pool-size).
- An `EMULATOR_POOL_SIZE` line already in a host or yard `config.env` was ignored until now. It takes effect
  at the next `yard provision`; a value outside 1 to 32 is refused when the configuration loads.

### Encrypted-key tools

- `yard init` and updates wait up to two minutes when a download of age or SOPS is refused or
  interrupted, for example with HTTP 403 from GitHub, instead of failing after a few seconds.

### Stopping a stopped yard

- `yard stop` of a yard that is already stopped but recorded as running, such as one Incus left
  stopped at a guest reboot, now records it as stopped. Before, the host guest-reset watcher or the
  next boot could start it again. The command asks nothing and says that the yard was already stopped.

## 0.41.0

### Stuck updates with Claude or Codex

- A yard with Claude or Codex that was stopped during an update from 0.37.0 or earlier to
  0.38.0–0.40.1 could never finish it: after the yard started, `yard migrate` ended with
  `release transition recovering: code=dependency-unavailable` on every retry. To recover, start the
  yard, run `yard update --yes`, then `yard migrate --check`.

### Codex sandbox check

- The Codex readiness check and the Bubblewrap policy step no longer fail `yard init`, updates or
  repairs when an unrelated mount in the yard, such as `/run/user/1000` after a logout, goes away
  during them. A Codex readiness refusal now shows Bubblewrap's own error.
- After a rollback to 0.40.1 or older, `/usr/local/bin/codex-policy-check` stays at the new version. Run
  `yard init` in each affected yard to restore the older check.

### Codex Desktop export

- `yard codex export` and `yard codex open` for a yard on another host no longer fail with
  `operation plan is stale` when that host's periodic yard check runs during the command.

### CLI exit codes and audit

- Usage errors exit `2` and operation failures exit `1` in every command. Scripts that expect `1` for
  bad arguments need a change.
- Over RPC, usage errors are `invalid_params` and operation failures `plan_failed`, including `start`
  and `stop` when Incus is unavailable. Remote refusals stay `invalid_params`.
- Help and standalone queries such as `yard status` and `yard yards` write no command audit. A refused
  `yard teardown --full` is recorded on a best-effort basis, only while no uninstall is pending and
  the audit directory exists.
- `yard update --version X --check` records no update history.

### Full uninstall

- After an interrupted `yard teardown --full` and a host reboot, running the same command again now
  completes the removal. An uninstall started by 0.40.1 or older is not covered: it did not record
  the host boot.
- The resume still refuses if the reboot changed the device numbers of the host's disks, which can
  happen on btrfs or ZFS.
- `yard teardown --full` no longer refuses with `adapter context key ... is not allowed` when yards
  have different settings, such as a VM yard with a block `/srv` volume beside a container yard.
  If 0.40.1 or older already refused this way, `yard update` and the installer refuse too. Do not
  reboot the host; [finish the uninstall from the 0.41.0 archive](configuration.md#finishing-a-full-uninstall-that-blocks-updates).

### One installation per host

- A first installation is refused when the host's Incus already holds projects of another Subyard
  installation. The refusal names that installation and how to remove it. Existing installations
  keep updating, also on a host that already has two.

### Updates

- `yard update` refuses before any change when `SUBYARD_KEYS_SYSTEMD_DIR`, `SUBYARD_KEYS_TOOLS_DIR` or
  `SUBYARD_POWER_LIBEXEC_DIR` in its environment differs from the value the update will use.

### Security updates

- Built with Go 1.26.12, which fixes five vulnerabilities in the Go HTTP and multipart code that
  Subyard uses: GO-2026-7037, GO-2026-7039, GO-2026-7049, GO-2026-7051 and GO-2026-7052.
- SSH keys of the obsolete DSA type (`ssh-dss`) are no longer recognized. OpenSSH disables them by
  default.

### Yard temporary files

- Ageing of `/tmp` in container yards no longer stops while the yard has a zombie process. It now
  runs every six hours instead of hourly.

### Subyard development profile

- `subyard-dev` trims the oldest idle Cargo build output under `/srv/workspaces` and
  `/srv/cache/cargo-build` once Cargo targets exceed `SUBYARD_CARGO_TARGET_LIMIT` (`30G` by default).
  Output changed in the last two hours or in use by Cargo is kept.

### Herdr

- `yard herdr connect` adds a yard to Herdr Desktop as a machine over the yard's own SSH access, for a
  local yard, a remote one with `-Y HOST/YARD` or every yard with `--all`. Run it on the computer with Herdr Desktop;
  `--check` shows the plan. Existing machines are never replaced.
- The first `yard herdr up` no longer needs Tailscale: without it, Herdr runs unpublished and `connect`
  reaches it. Installed Tailscale must still be connected.
- `yard herdr down` names a connected Herdr client that starts Core again. In a yard with the profile
  disabled, such a client holds up only that yard, not the release activation of the others.

### Test VMs

- A base image build whose builder VM hangs while powering off no longer blocks the pool. After two
  minutes the broker stops that VM, keeps an incident and builds the image once more. Such a build
  takes about twice as long, and the pool error journal lists it as `base_builder.rebuild`.

## 0.40.1

### Guest reboot on Incus 6.0

- Incus 6.0 (seen with 6.0.7) can leave a VM yard stopped after a reboot from inside the guest. The
  new host unit `subyard-guest-reset-watch.service`, installed with the boot reconciler, starts such
  a yard again through the boot start, up to three quick restarts in a row. `yard status` names a
  yard left stopped by a lost reboot and `yard start`. The test VM broker restarts its slot VMs the
  same way.

### Herdr

- On OpenSSH 9.8 and later, the Herdr SSH drop-in exempts loopback from per-source penalties, so one
  proxied client's failed logins no longer lock out the others.

## 0.40.0

### Yard devices

- A container yard gets `/dev/kvm` only when a selected profile declares it (`android`) or the yard
  runs nested test VMs. `yard init` detaches the core `kvm` device that earlier releases attached to
  every container yard, without a restart, and its plan names the detach; an `android` yard keeps
  `/dev/kvm` through its profile device. Until then `yard security` lists the device as pending
  removal. In other yards, processes that already opened `/dev/kvm` keep it until they exit.

### Removed OpenLIT leftovers

- `yard update` removes what the OpenLIT profile of 0.19.0–0.29.0 left: the `openlit-dashboard`
  listener and its receipts, and in a running yard the `subyard-openlit` and
  `subyard-openlit-traces-workaround` containers, their networks, volumes and state directories, the
  `subyard-openlit*` units and the OpenLIT, ClickHouse and collector images no other container
  uses. Codex and Claude telemetry settings that OpenLIT set and that still hold its value, and
  exporters that point to `127.0.0.1:4318` or `127.0.0.1:4319`, are removed or restored to the value
  they had before OpenLIT; a changed setting is kept with a warning. The TOML file is rewritten
  without its comments. A stopped yard is cleaned by a later update while it runs.
  `OPENLIT_HOST_PORT` is ignored as unknown input.

### Android

- The browser viewer of `android-broker share --control` zooms: Ctrl+drag adds a second finger
  mirrored through the screen centre, Ctrl+wheel or a touchpad pinch pinches around the pointer, and
  on a touch screen each touch is its own finger. The wheel scrolls by the browser's full step.

### Amnezia

- An update sets `RESOURCE_XRAY_PORT` to 443 in a yard that does not assign it, so `xray up` in a
  yard created before 0.39.0 no longer needs `config set` first. A set value is kept.

### Shared credentials

- `keys move`, `sync`, `trust` and `untrust` hold the credential ledger lock only for local steps,
  so a slow or unreachable peer or old yard no longer blocks other `keys` commands on the host.
- A ledger write interrupted before its commit no longer counts; the next write removes it with a
  warning, and rerunning the interrupted command writes the value again.
- The plaintext credential input reaches SOPS in memory. Plaintext temporary files that earlier
  releases left behind are removed.

### Host network

- The NetworkManager guard pins only yard bridges, and setup narrows a guard written by an earlier
  release, so a foreign Incus bridge keeps its NetworkManager configuration. A rollback broadens
  the guard again.

### Uninstall

- A full uninstall waits for a running background yard check and stops its timers. A
  `subyard-yard-state-*` user timer left by a 0.39.0 or 0.39.1 full uninstall runs once within six
  hours and fails; a reboot also removes it.

### Agent bridge

- A worker stops when the Claude Code or Codex session that started or resumed it exits, and can
  be resumed. Ctrl+C or Esc that ends only a turn of that session leaves it running. `list --mine`
  shows the session's own workers. A Codex parent gets a `codex queue` message when its worker
  ends or waits for an approval.

## 0.39.1

### Amnezia

- An update copies `RESOURCE_VPN_PORT` in the local registration of a yard created before 0.39.0
  to `RESOURCE_AWG_PORT` unless that is set, so the AmneziaWG port and an open route are kept.
  `RESOURCE_VPN_PORT` stays for a rollback. A yard defined only in a Git source still needs the
  manual 0.39.0 steps.
- Such a yard has no `RESOURCE_XRAY_PORT`; `xray up` refuses and names the `config set` command
  until it is set. `awg up` and `xray up` no longer open a route on a default port when the setting
  is unset.
- `yard security` names an unset or invalid ingress port setting, and a failed provisioning offer
  after an update says the run did not complete instead of that the profile was not provisioned.

### Agent bridge

- A resumed Claude worker no longer finishes with `done` and an empty report when its previous turn
  left a background task running. Background tasks still running when a turn ends are listed as
  `background_tasks` in `result.json` and `events.jsonl`; the next `resume` or `stop` ends them.

## 0.39.0

### Orca

- Orca runs the developer's Claude in `~/.local/bin` through a yard launcher set as Orca's Claude
  Command, and the Orca service and its terminals use the developer's `XDG_DATA_HOME` and
  `XDG_STATE_HOME`, as in an SSH shell, so Claude keeps one copy. The Orca profile replaces a
  custom Claude Command. Orca's separate copy in `/srv/agents/orca/data/claude` (about 430 MB) is
  removed once no Claude runs from it.
- Data that tools started from Orca kept in `/srv/agents/orca/data` and `/srv/agents/orca/state`,
  such as OpenCode sessions, stays there; Orca no longer lists those sessions.
- Without the Claude integration, the developer's `~/.local/bin/claude` that Orca runs is reported
  as unmanaged.
- A rollback keeps Orca's Claude Command and launcher, but `claude` run in an Orca terminal uses
  Orca's data directory again and can install a new separate copy.

### Status

- Detailed `yard status` shows what an Orca or Herdr resource needs repaired as `drift` rows with
  the repair command, such as a changed Orca Codex Command or a Herdr Core stopped after a
  `DEV_USER` rename.
- Repair hints in detailed `yard status` of a local yard include the yard selector.
- The `security` line of `yard status` includes the network audit and shows `FAIL` exactly when
  `yard security` fails.
- The `yard status` summary shows a `drift` row for a local yard with resource findings or a
  security failure, with the time of the last check and the command for details. It reads the last
  check and never probes; a `yard` command whose yard was not checked since a change or for six hours
  starts a background check.
- The `yard status` summary shows the same `drift` row for a remote yard whose owner runs this
  release.
- Detailed `yard status` shows resource readiness from a check of the last 15 minutes when nothing
  changed since, with its time; `yard status --refresh` checks again.
- After a rollback to an earlier release, its full uninstall leaves `~/.subyard/yard-state`;
  remove that directory by hand.

### Yard network isolation

- Isolation is on by default on a new host, one without a saved network policy or any Incus
  instance in any project: its first `yard init` enables it before creating the yard, as
  `yard network isolation on` does, and its plan says so. `yard init --reset` and
  `yard cleanup --hard` of the host's only yard make it new again only when no saved network
  policy survives, so an explicit `isolation off` is kept. An updated host keeps its isolation.
  Run `yard network isolation off` after that init to disable it; on a new host that cannot
  isolate, such as one whose yard bridge has a foreign or unknown port or that lacks `nft`, init
  refuses, and `yard network isolation off` lets it continue.
- `yard status`, `yard network status` and `yard security` name a yard bridge port that no Incus instance
  owns, such as an attached uplink. Under isolation it refuses yard starts, `yard init` and `yard update`
  until the port is detached, as do bridge ports that Incus does not list or cannot read. A configured
  uplink that is not attached no longer refuses isolation.
- `yard network isolation off` keeps each yard's fixed IPv4, so a test-VM broker yard stays reachable
  at its published address. A broker yard whose isolation was turned off before this release has a
  new address; turn isolation on and off again to restore the published one.
- A drop-in for `nftables.service` applies the isolation table again after the service loads,
  reloads or stops its ruleset. If that apply fails, `yard status`, `yard network status` and
  `yard security` report the rules as not applied until `yard network reconcile`. A table removed
  another way, such as by `nft flush ruleset`, is not reported; `yard network reconcile` or a reboot
  applies it again.
- After a rollback to 0.38.0 the drop-in does nothing, and a full uninstall of 0.38.0 leaves
  `/etc/systemd/system/nftables.service.d/subyard-egress.conf`; remove it by hand.

### Amnezia

- The AmneziaWG resource and command are now `awg` (`yard awg`, formerly `yard vpn`), and its port
  setting is `RESOURCE_AWG_PORT` (formerly `RESOURCE_VPN_PORT`). `RESOURCE_VPN_PORT` is not carried
  over, whether `51820` or custom: in a yard created before 0.39.0 `RESOURCE_AWG_PORT` is unset, and
  `yard security` and `provision amnezia` refuse an open AmneziaWG route. The 0.39.1 update sets it;
  on 0.39.0, run `yard awg down`, set `RESOURCE_AWG_PORT` with `config set`, then `yard awg up`.
- A new `xray` resource publishes XRay on TCP `RESOURCE_XRAY_PORT` (default 443) of the owner IPv4.
- `init` and `start` no longer open the public VPN route; open each with `awg up`, `xray up` or
  `vpn-admin up`. A route the update left closed reopens the same way.
- Detailed `yard status` shows the published endpoint of `awg`, `xray` and `vpn-admin` as
  `IPV4:PORT/PROTOCOL` while the resource is up.
- Run `yard xray down` before rolling back to 0.38.0.

### Shared credentials

- `yard keys move` that stops after publishing the new assignment fails with "rerun keys move"; a
  rerun syncs and refreshes the previous holder and the target. A move started by 0.38.0 or older
  reruns for the target only; `yard keys sync --now` then delivers the assignment to peer hosts.

### Herdr

- The first `yard init` or update after this release takes down a Herdr that is installed but not
  in `ENVIRONMENT_PROFILES`: it removes Herdr's tailnet proxy and SSH drop-in and stops Core, ending
  its terminals. To keep Herdr, add `herdr` to `ENVIRONMENT_PROFILES` first.

## 0.38.0

### Coding agents

- Claude and Codex update themselves. A yard without `~/.local/bin/claude` or `~/.local/bin/codex` gets the
  agent from its official installer, run as the developer; provisioning removes both update locks. An
  installer failure fails provisioning, and the next `yard init` tries again.
- The update removes `/usr/local/bin/claude` and `/usr/local/bin/codex` once the developer's command exists,
  and the `/opt/subyard` agent files once no process of that agent runs. Shells opened before the update
  find the new commands after a new login.
- A rollback reinstalls the root-owned agents and locks; the developer's version directories stay.
- The Orca profile sets Orca's Codex Command to the yard launcher and replaces a custom Codex Command.
  A rollback keeps that Command; clear it in Orca's agent settings afterwards so new Codex terminals
  get the earlier release's launch preparation.
- A Claude that Orca launches installs and updates its own copy in `/srv/agents/orca/data/claude/versions`
  (about 430 MB), separate from the developer's `~/.local/bin/claude`.

### Yard network isolation

- A profile declares the host and LAN services its yards reach under isolation with
  `YARD_EGRESS_SERVICES`, for example `tcp/5432@gateway` or `udp/514@192.168.1.10`. Saving one
  applies the host egress rules through `sudo`. With UFW enabled, `yard network status` prints
  the `ufw allow` command a gateway service needs.
- Removing the last isolated yard removes the host egress rules.
- `yard security` reports isolation that is off, an unconverged network policy and the host
  services the saved policy allows the yard.
- `yard network isolation on` and service recreation work on a host that runs in an LXC container.
- A rollback to 0.37.0 closes saved services.

### Shared credentials

- A credential write or `yard keys sync` that races an inbound sync from another host retries
  up to three times and converges, instead of failing on a rejected push.

### Developer login rename

- `yard init` renames `DEV_USER` with Herdr selected: it stops Herdr Core and checkout discovery,
  then starts an enabled Core for the new login. Close live Herdr terminals first. If the rename
  does not finish, Herdr stays stopped until the next `yard init`.

### Orca

- `yard orca sync` retries a terminal inventory that Orca briefly refuses after closing a terminal,
  for up to eight attempts within the request deadline.

### Test VMs

- The test-VM broker builds a cold base after an upstream image update that Incus does not yet
  know, and backs off failed builds per recipe.

## 0.37.0

### Android emulators

- `android-broker share --lease-file PATH` prints a browser link to the agent's leased screen
  instead of `ssh` and `scrcpy` commands, also in VM yards. The link needs an owner that runs
  Tailscale with HTTPS certificates; otherwise `share` refuses and says why. For a VM yard,
  `yard init` installs an owner socket unit that reaches the yard over its SSH alias. `yard init` removes
  `/etc/subyard/ssh.json` from the yard, and `OWNER_SSH_HOST` and `OWNER_SSH_PORT` are ignored.
  Disabling the profile removes the route completely, so disable it before a rollback; a
  teardown after a rollback leaves the yard's serve entry and socket unit on the owner, and
  `docs/android.md` lists the commands that remove them.

### Post-quantum credentials

- New credential values are encrypted to post-quantum age recipients once every host sharing them
  is updated. An existing host adds its post-quantum identity at its first credential write or sync;
  new installations are post-quantum only. Existing values stay classic until rotated. Backups taken before the
  update lack `identity/age-pq.txt`. Rollback to 0.35.0 or older is refused.
- `yard status` and `yard keys status` show a `pq-classic credentials=N` hint when active shared
  credentials still use classic encryption and the credential network is ready to rotate them.
- `yard keys untrust @peer` keeps the peer's earlier history verifiable. A host that untrusted a
  peer on an earlier release recovers with `yard keys trust @peer`, then `yard keys untrust @peer`.

### Yard identity

- The network policy, network ACL labels, saved resource endpoints and exclusive credential
  assignments name yards by stable ID as they are written: a policy or endpoint change, the next
  start of a stopped isolated yard and `yard keys sync` convert them. Rollback to 0.35.0 or older
  is refused.

### Yard rename

- `yard -Y OLD rename NEW` renames an owner-local yard and keeps its projects, running instance and
  native addresses. Controllers follow the new name, including their credential peers, on their
  next inventory refresh. A running isolated yard whose network ACL still carries its name is
  refused until it restarts.

### Yard network isolation

- With isolation enabled, yards on the bridge no longer reach host addresses (apart from the
  gateway's DNS and DHCP), special-use ranges, or the prefixes of the host's interface
  addresses; on a public IPv6 LAN, a host `/128` alone does not cover the rest of the LAN.
  `yard update` applies this at once and cuts open yard connections to them. It covers every
  Incus instance on the bridge, including ones Subyard does not manage. A `yard network`
  command that applies or repairs these rules asks for `sudo`; when only the host's networks
  changed, only `reconcile` repairs them.
- A rollback leaves these host rules in place until reboot. Before rolling back a host with
  isolation enabled, run `yard network isolation off`.

### Yard network pairs

- `yard network link A B --port tcp/PORT` admits one directed yard pair under isolation, and
  profiles can declare pairs to a service yard.
  With isolation enabled and saved pairs, a rollback to 0.36.0 starts no yard, including at boot,
  until `yard network reconcile`. Before rolling back, run `yard network isolation off` (or remove
  the operator pairs and deselect the profiles that declare pairs); after rolling back, run
  `yard network reconcile`.

### Test-VM pool access

- Only yards that select `test-vms-client` reach the test-VM pool: the broker admits their client
  keys and attributes leases to the granted yard. The `default` yard selects the profile by
  default; enable it in a named yard with `yard -Y NAME profile enable test-vms-client`. The
  update plan names the yards that lose access and the stopped yards that get it at their next
  `yard -Y NAME init`. A broker of an earlier release, also after a rollback, admits every key
  until it is updated; a broker this release updated that a rollback does not revert, such as a
  stopped or foreign one, keeps its last grant list until `yard service update test-vms`.

### Test VMs

- Test-VM requests can specify vCPU count, memory and disk size.
- VM release, expiry and recovery finish a force-stop after the Incus client times out while the
  stop operation is still running.
- The test-VM broker's nested bridges start on kernels that refuse nftables payload rewrites from
  user namespaces, such as Ubuntu 26.04 from kernel 7.0.0-45. They run without Incus' own filter
  rules; the broker firewall still isolates slot networks. Setup converts existing bridges,
  waits for the inner Incus to start any that are down, and refuses to convert one with
  `ipv4.routing` off.

### Agent bridge

- The bridge surfaces worker approval requests and routes operator answers back to the worker.
  Sub-agent turn ends no longer finish the worker's turn.

## 0.36.0

### Update and rollback

- When the GitHub runtime needs root to enable systemd lingering or start the operator's user
  manager, `yard update` asks for the sudo password after confirmation and before any change.
  Without a terminal it refuses and names the command to run, such as
  `sudo loginctl enable-linger USER`, then `yard update` again.
- Subyard retires the 0.28-era migrations and blocks rollback to v0.31.0 and earlier.
  When upgrading from v0.31.0, a staged candidate can make `yard update` refuse with an
  unknown migration dependency. Run the verified standalone installer from the target release
  to finish the update.
  See [staged release recovery](control-plane.md#release-migrations).

## 0.35.0

### Yard provisioning

- Core installs Docker Engine with the Compose and Buildx plugins. The `subyard-dev` profile installs `pipx`, and the OpenClaw profile installs `python3-venv`. OpenClaw also installs `uidmap` and Docker rootless extras with `sandbox_tests`. Existing yards retain their installed packages.

- Codex release downloads retry HTTP 429 and every status from 500 to 999, including nonstandard
  ones such as 618. Codex packages in `/opt/subyard/codex/releases` stay after rollback to
  0.34.0. Run `yard init` in each affected yard to reconcile retained packages before restarting
  Codex sessions.

### Update and rollback

- A rollback to this release accepts a newer release's registry by its sealed digest, so a newer
  release that adds migration kinds this release does not know can roll back to it and return.
- When a release repair leaves records of an installed integration that this release cannot read,
  such as one a newer release installed, the pending init lists them in
  `CODING_TOOL_INTEGRATIONS`, and `yard init` retires them after confirmation.

### Yard identity

- Each local yard gets a stable ID in `yards/<name>/identity.json`, and its instance and owned
  project get the `user.subyard.yard_id` marker. `yard update` adds them to existing yards. `yard init`
  and `yard remote add` refuse new yard names in the form of a UUID. The previous release ignores
  the record and the marker after a rollback.
- After a rollback from the next release, which keys yard network policy, endpoints, network ACL
  labels, exclusive credential assignments and service history by yard ID, this release keeps
  reading them, starts isolated yards, reattaches a yard's network ACL that an interrupted relabel
  detached, and moves those credentials. While the next release stays
  the retained previous release, this release refuses an explicit update to an older release that
  the next release declares unable to read that state; `yard update --rollback` returns to it.

### Profile services

- When a release update recreates a profile service runtime that has live work at that moment,
  such as test-VM leases or SSH connections, it lists the work and asks a separate question with
  default no. `--yes` answers it yes. A no keeps the previous runtime with its warning and the
  rest of the update continues. The update from 0.34.0 asks on a terminal even with `--yes`, and
  without a terminal it proceeds, as that release's `--yes` already agreed.
- Yards see service recreations, their reason, result and their own interrupted or kept leases
  in `facts.py host-errors` (`services`). The snapshot schema is now 2; older guest helpers
  report it as unknown until the guest helper refresh.

### Telemetry

- Teardown and rollback recognize a telemetry unit that systemd is still starting, or whose
  manager process has exited, and judge its privileges correctly.
- When telemetry does not converge, the owner prints `telemetry: unconverged settings:` with
  each setting name and its installed state, without paths or values.
- Teardown resumes only the paused profile services that are still installed when a later step
  fails or is interrupted; each owner resumes independently, so one refusal leaves no later
  owner paused.
- A managed Codex run with `--scope-mode require` that cannot register with telemetry prints
  `Managed telemetry registration failed; native command was not started; reason=run_registration category=<refusal>`
  and exits with status 2.

### Remote controllers

- `yard remote remove` closes the alias's idle multiplexed SSH connection together with the
  alias. A teardown that stops on a remaining SSH session explains that
  an idle connection of a `yard remote add` controller closes itself within 60 seconds.

### Preview

- A new `subyard-preview` run stops the same user's previous preview with SIGTERM and serves its
  own directory at the same URL; a listener held by another process is still refused. A preview
  that ends with SIGTERM (exit 143) was replaced by another run.

### Agent bridge

- Codex workers started with `--role` pick the newest available Sol (developer), Astra (reviewer)
  or Luna (observer) from the app-server model catalog instead of a pinned version. When the
  catalog returns an error or no match, Codex uses its configured default and state and results
  carry `model_fallback` (`no_match` or `error`). `resume` keeps the thread's model. Explicit
  `--model` still wins.

### Android emulators

- `android-broker share --lease-file PATH` prints `ssh` and `scrcpy` commands that show an agent's
  leased screen on any computer that can already SSH to the owner; `unshare` or the end of the
  lease stops it. Yards get the owner route `/etc/subyard/ssh.json` on `yard -Y NAME init`;
  `OWNER_SSH_HOST` and `OWNER_SSH_PORT` override detection.
- With `software` or `software-gles` graphics (the default), each emulator slot reserves 1 GiB
  more memory: a phone or tablet slot goes from 3.5 to 4.5 GiB. Running emulators keep their
  previous limit until their lease ends.

## 0.34.0

### Yard provisioning

- New yards leave `yq` installation up to you. Existing yards keep their installed copy.

### Telemetry

- Producers sanitize records before taking the data-directory lock, so the
  collector can publish its capture policy while sanitization runs. Producer gaps distinguish
  `producer_spool_lock_contention`, `producer_spool_unavailable`, and
  `producer_spool_capacity`. Legacy markers keep the capacity label. Counts in the
  new ledgers while an older collector runs become visible on the next upgrade.

### Rollback configuration

- Before rolling back to a release older than 0.33.0, Subyard checks each yard for settings and
  explicit profile or integration selections the target cannot read. A refusal lists the
  affected inputs and how to remove them. The target release still inspects the rollback plan.
- When a retained release refuses rollback with a public diagnostic, `yard update --rollback`
  shows its reason and next step. The refusal also includes any declared agent cleanup paths
  and recovery instructions.

### Runtime release retention

- After a verified update, Subyard retires unreferenced older releases under `runtime/releases`.
  It keeps the current and previous releases and any named by transition or recovery records.
  In steady state, this leaves the current, previous and up to two older releases.
- The first update with retention also retires eligible releases installed before it.
  An older release staged with `--publish-only` is retired if an update or migration converges
  before the staged release is used.
- Pending cleanup adds a readiness warning with its cause. The next `yard update` retries
  cleanup and finishes interrupted removals.

### Test VMs

- The broker offers `system-container` leases for one or two unprivileged Incus containers
  from a pinned base. Release fences access and removes the containers.
- VM base rebuilds wait for the guest agent after a staging reboot. Failed builds capture
  guest logs and Incus events for operators, and successful builder stops report their duration.
- Rebuilt bases drop the APT IPv4 override and use the guest's default route. Toolchain failures
  record bounded route, DNS, and mirror diagnostics before the builder is removed.
- Yard provisioning and updates remove the exact legacy Subyard setting at
  `/etc/apt/apt.conf.d/99force-ipv4`. Use a different filename for a byte-identical operator
  setting. On IPv4-only networks, APT failures can lead with the expected IPv6
  “Network is unreachable” message before reporting the IPv4 failure.

### Herdr

- Herdr writes `~/.config/herdr-grouped-spaces/groups.json` in the yard, one group per registered
  project, for the [Grouped Spaces](https://github.com/Dmitry-Borodin/herdr-grouped-spaces) desktop mod.
  Subyard marks its groups with `x-subyard` and changes only those: groups from other writers
  or written by hand keep their content and place, and other top-level keys stay, following the
  mod's several-writers rules. A file that is not a JSON object, has no `schema` of 1, has `groups`
  that are not a list, is a symlink or is over 1 MiB is left alone and named in
  `yard herdr status`.

### User skills and dotfiles

- Every `yard init` updates the [user skill](user-skills.md) and [dotfiles](user-dotfiles.md)
  clones in the yard to their sources' default branches, like `git pull`: a clean clone on that
  branch is fast-forwarded, and newly added skills are linked. A clone with local changes,
  another branch or diverged commits, or a source that cannot be reached, is left as is with a
  warning, and init completes. The dotfiles install does not run again after an update.
- The `user-skills` profile links each skill source's `agents/*.md` into `~/.claude/agents`
  where the destination is free. Linking and cleanup skip harness directories reached through
  a symlink. Links older releases created in those directories stay until removed by hand.

### Yard lifecycle and networking

- Yard initialization and runtime refresh wait for the VM guest agent after a network-policy
  restart before running guest commands. Teardown keeps the yard's approved network binding
  reserved until it retires the binding, even after live ingress is gone.
- Core operation plans for network binding, project hooks and init identity check the state
  each step depends on, reducing invalidations from unrelated changes.
- Repairs in the Git fetch, GitHub and Orca profiles check the state each step depends on.
- Nested yard creation inside an unprivileged host uses a regular file for the Docker AppArmor
  mask. Teardown that removes yard data deletes the managed mask file once no yard uses it.
- `yard init` summarizes long paths and settings in operation plans so they fit the plan's text
  limits.
- When an active SSH or VS Code session blocks a stop, the refusal includes connection and
  process diagnostics.

### Preview

- The preview server handles requests concurrently, so a slow request can run while other
  requests are served.

### Android

- Provisioning accepts Google Android SDK licenses offline. Toolchain errors name the failed
  step, such as `install platform-tools` or `licenses`.
- The ADB relay works with long `TMPDIR` paths.

### Agent bridge

- Bridge `start --compact-window TOKENS` sets the automatic compaction threshold for Claude Code
  and Codex workers and keeps it when resuming the session.

### Release security

- Release assets carry GitHub [build provenance attestations](reference/release-publication.md#build-provenance).
  The [security policy](../SECURITY.md) explains how to report vulnerabilities privately.

### Yard RPC

- `rpc.negotiate` reports `contractRevision`, the Yard RPC contract revision the engine implements.
  This release's contract, revision 3, is the first supported one; 0.34.0 is the minimum engine
  for external clients. A client may refuse an engine below its minimum `contractRevision` (absent means older)
  and names the outdated side; features stay capability-gated.
- `command.list`, `context.get` and `system.ping` refuse unknown params with `invalid_params`, as
  their closed schemas declare.
- Golden fixtures cover the `operation.plan` invocation forms clients send, `operation.execute`,
  `operation.discard` and the `incus.lifecycle` event, whose payload has its own schema.
- Enumerated response values are open: schemas list the known values as `examples`, and clients
  treat other values as unknown. Frame types and the exact-plan decision fields stay closed.
- Each release publishes the Yard RPC contract as `subyard-VERSION-yard-rpc-v1.tar.gz` with a
  `.sha256`, so clients build against the exact contract of a release.
- Capabilities in `vocabulary.json` always carry `deprecated`: `null` or the deprecating revision.
  It replaces the former optional `deprecated` object with a `since` member, which no capability
  used; vocabulary readers that parsed that object read the revision number instead.
- Oversized responses return `query_too_large` and the session stays open. Oversized events
  leave a sequence gap and the session stays open.

### Veranda

- Veranda moved to its own repository, [subyard/veranda](https://github.com/subyard/veranda),
  with its own versions and releases, and is tested there against published Subyard releases.
  Subyard keeps the Yard RPC contract in `api/yard-rpc/v1`.

### Rollback to 0.33.0

- A rollback to a release without retention leaves any `.retired-*` entries in
  `runtime/releases` until the next update to a release with retention.
- `~/.config/herdr-grouped-spaces/groups.json` stays valid but stops updating; delete it in the
  yard if you do not want stale groups.
- `yard init` stops updating user skill and dotfiles clones; run `git pull` in them yourself.
- Existing Claude Code agent links in `~/.claude/agents` stay after rollback. Upgrading again
  restores automatic cleanup of stale links.
- The updated project hook dispatcher at `/usr/local/libexec/subyard/projects-changed` and
  Codex packages in `/opt/subyard/codex/releases` stay after rollback. Restore the target release's
  dispatcher and run `yard init` in each affected yard to reconcile hook wiring and retained
  packages. Preserve user authorization and operator-owned content.

### External source reliability

- Codex release metadata and GitHub reads while waiting for release workflows retry transient
  network errors, HTTP 429 and 5xx with growing backoff, at most six attempts within two minutes.
  Other HTTP 4xx responses stop immediately. Workflow writes keep their existing behavior.
  Numeric `Retry-After` values on 429 override shorter backoff when another attempt fits.
- Yard provisioning and disposable base images enable apt's own five download retries, as
  hosted CI runners already do. The setting in `/etc/apt/apt.conf.d/99subyard-retries` remains
  after rollback; remove that file to disable retries. No package installation or test is rerun.

## 0.33.0

### Before you update

- **Yards that do not select `user-dotfiles` lose their agent instruction files.** The profile is
  selected by default only in the yard named `default`, and only while its `ENVIRONMENT_PROFILES`
  is unset at every scope. In every other yard the next init removes the unchanged host
  instruction copies that earlier releases made and installs nothing in their place. After
  updating, run `yard -Y NAME profile enable user-dotfiles` there to install instructions. The
  shipped source installs generic instructions in every selected yard, including `default`; to
  keep your own, set `USER_DOTFILES_SOURCE` to your repository first; see
  [agent instructions from a dotfiles repository](#agent-instructions-from-a-dotfiles-repository).
- **Select OpenCode explicitly to keep it.** The shipped default no longer selects OpenCode, so
  otherwise the update retires it in running yards that inherit the default, and the next
  `yard init` retires it in stopped ones. To keep the previous set:
  `yard config set CODING_TOOL_INTEGRATIONS 'claude codex opencode pi' --scope host --local`.
- **Some effects cannot be undone by a rollback:**
  - Above `TELEMETRY_DISK_BUDGET` (default `30GiB`) the telemetry collector prunes the oldest raw
    OTLP, session correlations and samples, never ones younger than 30 days, until the store fits
    the budget. Raise the budget before updating to keep them.
  - Running yards delete unused `/tmp` content older than two days every hour. Move anything you
    keep in a yard's `/tmp` elsewhere before updating.
  - Test yard provisioning deletes an earlier release's `/srv/incus-e2e` pool directory from a
    `/srv` volume kept by `teardown --keep-data`, once no inner pool uses it.

### Owner failures readable in the yard

- Agents in a yard can read a value-free summary of the owner's recent failures with
  `python3 /usr/local/share/subyard/skills/subyard-environment/facts.py host-errors`: failed
  RPC requests (method and code), update attempts and `yard setup` attempts with refusal codes
  and setting names. It never holds error text, request IDs, values or paths, or another
  yard's setup and RPC records; RPC failures logged before this release carry no yard and
  appear in every yard's snapshot until the log rotates. The owner refreshes it after `init`, `start`, `update`, `migrate`
  and RPC failures; a stopped yard keeps the previous snapshot.
- The owner now records each `yard init`/`yard setup` attempt in `$SUBYARD_HOME/logs/setup`
  (newest 30 per yard, an interrupted attempt stays `unfinished`). RPC error records carry the
  yard the request operated on. Rollback ignores both; the yard keeps the last snapshot file
  `/etc/subyard/host-errors.json`, which older releases neither read nor refresh.

### Yard disk and memory use

- Yards no longer keep downloaded APT packages. Provisioning writes
  `/etc/apt/apt.conf.d/99subyard-no-archive-cache`, so `apt-get` removes downloaded archives
  after a successful install, and clears the archives that earlier provisioning kept.
  Rollback leaves the file in place; delete it in the yard to keep archives again.
- An idle OpenCode session holds about 0.6 GiB of RAM and peaks at about 1.1 GiB; count that per
  running session when you size `LIMITS_MEMORY`; see
  [coding-agent compatibility](configuration.md#coding-agent-compatibility).
- **Running yards age `/tmp`.** The hourly `subyard-tmp-age.timer` removes `/tmp` entries older
  than two days by every timestamp. It skips entries any process still references, flocked files,
  sockets and mounts, `/tmp/subyard-disposable`, and the usual system entries (current-boot
  `systemd-private-*`, SSH agent directories, X server locks and socket directories). Its first
  run is 15 minutes after boot or install; installing it removes nothing. On `noatime` mounts,
  reading a file does not keep it.
- An interrupted boot-time `/tmp` cleanup no longer blocks yard readiness; the hourly ageing
  removes what it left. Provision verification names every unmet condition, not only the first.

### Test VMs

- On x86_64, test-vms broker VMs enable Free Page Reporting on their virtio balloon, so RAM
  a guest frees returns to the host instead of staying resident in QEMU. A VM that is
  running during the update gets the setting when it next starts.
- On x86_64, test-vms broker VMs have no emulated display, so a guest's framebuffer console
  cannot stall its power-off. A VM that is running during the update keeps its display until
  it is deleted at release.
- The test yard's inner Incus pool lives at the Incus default path on the yard root instead of
  `/srv/incus-e2e/storage`, which newer Incus cannot mount read-only inside a nested container.
  Existing test yards keep their pool. Provisioning removes a stale `/srv/incus-e2e` directory
  from a `/srv` volume kept by `teardown --keep-data` once no inner pool uses it.
- **Repeatedly quarantined slots are held.** The fifth release or acquire quarantine of a slot
  within an hour keeps it `quarantined` until `hold_until`: 2 hours at first, doubling up to 24
  hours, reset after a quiet day. `yard test-vms status` shows the hold, and
  `yard test-vms recover --slot N` lifts it at once.
- The broker keeps a value-free journal of pool failures (failed or slow release steps,
  quarantines, failed recoveries, slow Incus calls) for 30 days. The `subyard-test-vms` skill's
  `client.sh errors [--slot N] [-n N] [--json]` (`dev/agent-e2e.sh --errors` in a Subyard
  checkout) reads it, and status shows the 24-hour count. Clients need an updated broker for it.
- A quarantine tells the lease owner its cause and incident ID and names
  `yard test-vms logs --slot N` for the operator. Quarantine incidents also record the guest's
  systemd jobs and recent journal.
- Test-VM bases mask `apt-daily.timer` and `apt-daily-upgrade.timer` and send apt over IPv4;
  existing bases get this on their next rebuild. See [test VMs](test-vms.md).

### Telemetry disk budget

- **Above `TELEMETRY_DISK_BUDGET` (default `30GiB`) the collector now prunes automatically.**
  It removes the oldest raw OTLP, session correlations and samples first, never ones younger than
  30 days; usage, lifecycle and resource records stay. Below the budget nothing is pruned.
- **Raw OTLP is no longer refused near the budget.** Only a data partition short of its reserve
  still refuses it. A store held above the budget by the last 30 days keeps growing, and
  `stats`, `yard status` and `yard profile status telemetry` show the `storage-capacity` warning,
  which now points to `stats` for the cause; `stats` reports `over_budget_since`.
  See [usage and attribution](telemetry.md#usage-and-attribution).

### Init on a busy yard

- **`yard init` no longer fails with "operation plan is stale: project hook inputs changed" while
  agents work.** Creating or removing worktrees, build outputs or unregistered directories under
  `/srv/workspaces` during the prompt or provisioning no longer invalidates the plan. For a running
  yard, init still refuses when, after confirmation, a registered project root is removed or
  replaced, its `.subyard-meta.json` changes, or an installed project hook is added or changed.
- **Init of a stopped yard, and init that continues after a developer identity change, no longer
  refuses while `/srv/workspaces` holds directories that are not registered projects.** A missing
  registered project root still refuses. A stopped yard binds its project roots and metadata from
  its first observation after the start.
- When workspace entries change at the moment the hooks start, init observes again and tries
  up to three times in all. If they keep changing, init names that cause instead of reporting a
  failed agent hook; retry when the activity settles.

### Coding tool default

- **The shipped default no longer selects OpenCode.** Yards without an explicit
  `CODING_TOOL_INTEGRATIONS` selection now inherit `claude codex pi`. OpenCode remains available:
  select it explicitly, for example with `yard -Y NAME integration enable opencode`.
- **Before you update, select OpenCode explicitly to keep it.** Otherwise the update retires it in
  running yards that inherit the default, and the next `yard init` retires it in stopped ones.
  The plan lists each step. As with `yard integration disable opencode`, the OpenCode binary,
  credentials and the session database in the host agent-sessions store are preserved, while
  Subyard's OpenCode configuration fields, managed instructions and session-database link are
  removed. To keep the previous set:
  `yard config set CODING_TOOL_INTEGRATIONS 'claude codex opencode pi' --scope host --local`.
- After a rollback to 0.32.0, inheriting yards select OpenCode again; run `yard init` in any yard
  where it is not provisioned yet.

### Claude managed instructions

- Claude provisioning installs `/etc/claude-code/CLAUDE.md`, which tells Claude to delete only by
  literal absolute path; `claude-policy-check` reports its absence and drift. Disabling Claude keeps it.

### Full uninstall recovery

- **A full uninstall interrupted on 0.30.0 or older is no longer resumed by this release.**
  `yard _uninstall-resume` and `yard teardown --full` refuse its saved plan without changes.
  Resume it with the launcher retained in the recovery directory:
  `<data-root>.uninstall/runtime/bin/yard _uninstall-resume <data-root>.uninstall`. If that
  launcher is gone or fails, install 0.32.0, the last release that resumes such a plan, and run
  `yard _uninstall-resume <data-root>.uninstall`. The refusal prints the exact command.

### Agent instructions from a dotfiles repository

- **Host instruction files are no longer copied into yards.** `HOST_CLAUDE_MD`,
  `HOST_CODEX_AGENTS_MD` and `HOST_OPENCODE_AGENTS_MD` are retired and ignored; `yard check`
  names each line to remove. The next
  init removes an unchanged copy that an earlier release made; an edited copy is kept and its
  path is refused until you move it away.
- The new [`user-dotfiles`](user-dotfiles.md) profile follows the dotfiles convention of GitHub
  Codespaces and VS Code Dev Containers: it clones the yard's own minimal dotfiles repository,
  separate from host dotfiles (`USER_DOTFILES_SOURCE`), and right after the first clone runs its
  install script once (`USER_DOTFILES_INSTALL_COMMAND`, or the first of `install.sh`, `install`,
  `bootstrap.sh`, `bootstrap`, `script/bootstrap`, `setup.sh`, `setup` and `script/setup`;
  without one it links the repository's top-level dot entries into `~`). Disabling the profile
  runs the repository's `uninstall.sh` when it has one and keeps the clone. Like
  [user skills](user-skills.md), it is selected by default in the yard named `default` while its
  `ENVIRONMENT_PROFILES` is unset, so the next init there installs the shipped source
  `https://github.com/subyard/yard-dotfiles`, which links its `agents/AGENTS.md` to
  `~/.claude/CLAUDE.md`, `~/.codex/AGENTS.md` and `~/.config/opencode/AGENTS.md`. Set
  `USER_DOTFILES_SOURCE` to use another repository (a private one needs Git access in the
  yard), or run `yard -Y default profile disable user-dotfiles` to opt out. Subyard never
  updates the clone: after `git pull` in it, run its install script again yourself. For
  [user skills](user-skills.md), no `yard init` is needed after a pull.
- Rolling back to 0.32.0 or older needs manual steps first; see
  [rollback to 0.32.0](#rollback-to-0320).

### User skills

- GitHub skill sources clone in yards with the GitHub profile. Its Git wiring sends github.com
  URLs through the `subyard-github` broker transport, which the user-skills clone did not allow,
  so these sources were skipped with a clone warning. Run `yard init` or
  `yard profile enable user-skills` after updating to clone them.
- Apply re-checks a stale skill link after moving it aside and removes it only if it is still
  Subyard's; anything else found there is moved back, or kept beside the path with a warning
  when it cannot be.

### Herdr

- `yard herdr pair --from-host [--all | SHA256:FINGERPRINT...]` offers the keys in the owner
  host account's `~/.ssh/authorized_keys`, labelled from their comments. Keys with options,
  certificates and the Subyard owner key are never offered; pair a reviewed client key (for a
  certificate, its plain public key) with `--key`. Removing a key from
  that file does not revoke its grant; use `--revoke`.
- Pairing suggests the machine label `<host-id>-<yard>` for `hc machine add` and an SSH `Host`
  block; `yard herdr status` shows it.
- Every Git checkout below `src`, and every repository directly beside it, gets its own space,
  such as `Project/wt-feature`. A new clone appears within about a minute and a half through
  `subyard-herdr-discovery.timer`. A checkout proven deleted loses its space once no terminal in
  it is live; no terminal is stopped, and `yard herdr sync --restore` reopens closed spaces.
  Orca and Herdr share the checkout discovery library. See [Herdr](herdr.md).

### Logs and clients

- `yard logs --rpc [-n LINES]` shows the newest failed `yard rpc --stdio` requests with their
  request, operation, method, code and full error text, from `~/.subyard/logs/rpc-errors.log`
  (two generations of 256 KiB, mode 0600). Veranda keeps its own value-free RPC error log in its
  private store.
- RPC errors carry up to 32 typed, value-free refusals from configuration and release gates, and
  Veranda shows them. Older clients ignore them.
- Veranda accepts the current and previous Subyard engine lines (0.33 and 0.32) instead of one
  exact version, and refuses others as `incompatible_engine` with the supported lines. A Veranda
  built for 0.32.0 accepts only 0.32.0; update it together with the owner.

### Update recovery

- A repair `yard migrate` after a failed core-guest-runtime apply, such as a guest file collision,
  no longer deadlocks on the unfinished guest facts. A `yard profile disable` on unfinished facts
  now holds the installed view until `yard init` completes the refresh.

### Android emulator

- Give a yard that runs the Android emulator at least 3 vCPUs. With 2, the emulator's own two
  vCPUs starve the yard, and boot runs into the 20-minute readiness limit.

### Rollback to 0.32.0

- **Before rollback,** in each yard that uses `user-dotfiles`, run
  `yard -Y NAME profile disable user-dotfiles` (it runs the repository's `uninstall.sh` and keeps
  the clone) and move any file or link left at `~/.claude/CLAUDE.md`, `~/.codex/AGENTS.md` or
  `~/.config/opencode/AGENTS.md` away. Unset `USER_DOTFILES_SOURCE` and
  `USER_DOTFILES_INSTALL_COMMAND` wherever you set them
  (`yard -Y NAME config unset SETTING --scope SCOPE`, with `--git` for a setting saved with
  `--git`); for 0.31.0 or older, also unset `USER_SKILL_SOURCES` and complete
  [rollback to 0.31.0](#rollback-to-0310). A rollback to 0.31.0 or 0.32.0
  that misses a step is refused with "the retained release cannot provide a safe rollback plan"
  and this recovery, and one to 0.30.0 with a setting left with "cannot read the yard settings".
  After rollback, run `yard init`, then restart agent sessions.
- After a rollback to 0.32.0, inheriting yards select OpenCode again; run `yard init` in any yard
  where it is not provisioned yet.
- **What survives:**
  - `/etc/claude-code/CLAUDE.md` stays active and is listed in the rollback plan output and
    result; back it up and remove it in each affected yard if you do not want the rule.
  - `/etc/apt/apt.conf.d/99subyard-no-archive-cache` stays; delete it to keep archives again.
  - `subyard-tmp-age.timer` keeps ageing `/tmp`, because 0.32.0 neither refuses nor manages it.
    To stop it, run `systemctl disable --now subyard-tmp-age.timer` in the yard; after checking
    that the files are Subyard's (exact content, root-owned), remove
    `/etc/systemd/system/subyard-tmp-age.timer`, `/etc/systemd/system/subyard-tmp-age.service`,
    `/usr/local/lib/subyard-guest-tmp-age` and `/etc/subyard-guest-tmp-age.conf`, then run
    `systemctl daemon-reload`.
  - `subyard-herdr-discovery.timer` keeps firing, but its condition skips every run; checkout
    spaces remain as unmanaged spaces, and 0.32.0's `yard herdr down` leaves the timer enabled.
    To remove it, run `systemctl disable --now subyard-herdr-discovery.timer` in the yard and
    remove `/etc/systemd/system/subyard-herdr-discovery.timer` and
    `/etc/systemd/system/subyard-herdr-discovery.service`, then run `systemctl daemon-reload`.
  - `~/.subyard/logs/rpc-errors.log` stays and is ignored.
- **After updating again,** set the unset settings again before
  `yard -Y NAME profile enable user-dotfiles`, or, if the yard inherited its selection before,
  run `yard -Y NAME config unset ENVIRONMENT_PROFILES --scope yard` to return to the default
  selection; see [user dotfiles](user-dotfiles.md).

## 0.32.0

### Before you update

- **Dead private-overlay references are removed automatically.** Update removes a host
  `AGENT_*` file assignment only when it uses the exact
  `$SUBYARD_CONFIG_DIR/../private/agents/...` reference (or its braced form), names a
  declared artifact, points to a confirmed missing path, and has a protected host file
  override. `yard update --check` and `yard config validate` identify the line to remove
  and the file-settings source that takes precedence. Update preserves the settings
  file's owner and mode. Other `$NAME` and `${…}` references still require literal values;
  verify their intended source before replacing them.
- **Legacy telemetry cleanup accepts materializer ownership.** Home agent files owned
  by the developer's `uid:uid` need no group change before updating. The developer's
  primary group remains supported; a foreign owner is reported with the expected owner
  and a repair command, alongside specific unsafe-file or parsing failures.

### Update and boot recovery

- Service recreation checks the replacement's host network safety before opening a release
  transition or deleting the old runtime. It records an unbound NetworkManager guard first;
  when a reboot is required, reboot once, then rerun `yard update`. Recreation retains the shared
  bridge, storage pool, guard binding and power reconciler so reinstalling the last yard does not
  require another reboot. The power stage updates the retained unit; recreation does not try to
  remove an older release’s unit using the new release’s template.
- `yard init` on a stopped yard accepts newly visible project-hook counts after its temporary
  identity inspection start; a new resource or operation step still refuses as a stale plan.
- Boot power reconciliation retries failed attempts every 30 seconds, including storage that
  becomes available only at login, without relying on Incus error text. NetworkManager guard
  failures still prevent starts. The journal and `yard status` name the required init or reboot;
  desired-running yards start automatically after the cause is resolved.

### Agent approval policies

- Git and sudo approval policies are provisioned independently for Claude, Codex and OpenCode.
  Existing combined policies migrate on reprovision; the configured approval behavior stays the same.

### Rollback to 0.31.0

- **Agent cleanup is manual and does not refuse rollback.** Stop agent sessions before rollback.
  The plan output and result list the surviving files from the
  [sealed cleanup declaration](../config/release-rollback.json):
  `/etc/claude-code/managed-settings.d/48-subyard-update-lock.json`,
  `/etc/claude-code/managed-settings.d/49-subyard-approval-hook.json`,
  `/etc/claude-code/managed-settings.d/51-subyard-sudo-approval.json`,
  `/etc/codex/49-subyard-approval-hook.toml`, `/etc/codex/50-subyard-git-approval.rules.inc`, and
  `/etc/codex/51-subyard-sudo-approval.rules.inc`. After rollback, back up and remove only these
  Subyard-managed files in each affected yard, then run `yard init` before restarting agents.
  The surviving Claude hook and sudo rules otherwise remain active; Codex's fragments are inert.
  Preserve operator-owned policies and account for custom installation paths. See
  [agent permission modes](configuration.md#other-agent-permission-modes).

### NetworkManager guard

- Fix yard startup after host reboot on NetworkManager hosts using a decimal-comma locale
  (such as German or Russian). In 0.31.0, the guard record could fail to match the unchanged
  guard file, leaving yards stopped. Updates recognize these existing records without manual
  repair or an extra reboot. Update and boot reconciliation keep valid legacy records bound
  without rewriting them. Init and guard publication canonicalize their identity while
  preserving their boot and read state; a failed canonicalization keeps the existing binding.

### Rollback to v0.30.0

- Complete the 0.31.0 cleanup above as well as the following steps.
- **Agent cleanup is manual and does not refuse rollback.** Stop agent sessions before rolling
  back. The rollback plan output and result list the surviving files from this release's
  [sealed cleanup declaration](../config/release-rollback.json):
  `/etc/claude-code/managed-settings.d/50-subyard-git-approval.json`,
  `/etc/claude-code/subyard-git-approval-hook`, `/etc/codex/requirements.toml`,
  `/etc/codex/subyard-git-approval-hook`, `/usr/local/bin/claude-policy-check`,
  `/usr/local/bin/codex-policy-check`, `~/.codex/config.toml`, and
  `~/.config/opencode/opencode.jsonc`, and
  `/usr/local/libexec/subyard/projects-changed` (`~` is the yard developer's home).
  After rollback, back up these files in each affected yard, remove only Subyard-managed
  approval hook and policy files, restore the target release's agent configuration and project dispatcher, and run
  `yard init` before restarting agents. Preserve operator-owned content and account for custom
  installation paths. There are no agent integration rollback hooks or automatic cleanup.

## 0.31.0

### Before you update

- **Settings overlay.** A checkout's `private/config.env` and `private/yards/*.env` no longer
  apply. Move each file whole only when its destination is absent: `private/config.env` to
  `~/.config/subyard/config.env`, `private/yards/NAME.env` to `~/.config/subyard/yards/NAME.env`
  when neither that file nor `yards/NAME/config.env` exists. If the destination exists, the
  overlay was not in effect: delete it or merge it by hand. Do not move it key by key with
  `yard config set`.
- **Literal settings only.** User settings files refuse `$NAME` and `${…}` references, including
  `${NAME:=value}`; replace live references with their intended literal value. Later updates
  remove proven dead private-overlay file references automatically, as described above. See
  [scalar settings](configuration.md#scalar-settings).

### Default changes

- **`DEV_SUDO` defaults to `prompt`** (v0.30.0: no grant). A yard without an assignment gets
  passwordless sudo on its next `yard init`, and Claude, Codex and OpenCode ask before sudo. To
  keep a yard without sudo, set `DEV_SUDO=no` and run `yard init`. `1` and `0` still work as
  aliases of `yes` and `no`; switch to the new values only after every owner host is updated.
  See [passwordless sudo inside the yard](configuration.md#passwordless-sudo-inside-the-yard).
- **Downgrading with `DEV_SUDO`.** Remove every `DEV_SUDO` assignment first; a yard that applied
  `yes` or `no` also runs `yard init` without it, which publishes the grant. Run `yard init` for
  every yard right after the downgrade to remove it; to keep sudo, set `DEV_SUDO=1` after the
  downgrade and before that init.
- **Git commit and push approval prompts are off by default** from the next `yard init`. Set
  `CODING_TOOL_GIT_APPROVAL=prompt` to keep them. See
  [commit and push approval prompts](configuration.md#commit-and-push-approval-prompts).
- New yards inherit the server's timezone, otherwise UTC.

### Telemetry profile

- **Codex 0.170.0 or later is required**; an older Codex's exports are rejected. Check with
  `codex --version`.
- **The store is archived and reset.** The first update from v0.30.0 keeps the old database
  read-only as `archive/telemetry.sqlite` and starts an empty store. The seven-day retention is
  gone: the store grows up to `TELEMETRY_DISK_BUDGET` (default `30GiB`) unless you remove old
  data with the collector's `prune --older-than`. See
  [usage and attribution](telemetry.md#usage-and-attribution).

### Rollback to v0.30.0

- `yard update --rollback` to v0.30.0 works with the telemetry profile installed. It refuses
  while telemetry is enabled in a local yard, because v0.30.0 cannot open this release's
  telemetry store; run `yard -Y NAME profile disable telemetry` first. The first rollback
  command then converts the telemetry runtime to the v0.30.0 format, and the second one rolls
  back. No telemetry data is moved or converted, and telemetry stays disabled on v0.30.0. See
  [telemetry](telemetry.md#enable-and-migrate).
- After a rollback, v0.30.0 refuses its own `--rollback` back to this release, because it rejects
  `advisories` in the telemetry `profile.json` and `approval_sources` in
  `config/agents/opencode/integration.json`; return with `yard update --version` and this
  release's version. Rollback to 0.29.0 or earlier stays refused.

### New

- `yard check` is a read-only installation check; the old host preflight is
  `yard [-Y NAME] check --host`. See [installation check](control-plane.md#installation-check).
- The `subyard-agent-bridge` skill lets Claude and Codex run a worker of the other vendor.
- On hosts that restrict user namespaces through AppArmor, such as Ubuntu 24.04, `yard init` loads
  `bwrap` profiles into the yard so Codex sandboxes work. See
  [where Codex runs](configuration.md#where-codex-runs).
- `test-vms` leases accept `--image debian-13|ubuntu-24.04|ubuntu-26.04`; Debian 13 stays the
  default. See [the agent E2E VM pool](test-vms.md#agent-e2e-vm-pool).
