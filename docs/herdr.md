# Herdr

Herdr Core runs in a container yard, without the desktop app. Herdr Desktop on a
Linux computer with Subyard connects over the yard's own SSH access, for a local
yard and for one added with `yard remote add`. Phones and computers without
Subyard connect through SSH over the yard owner's tailnet.

## Enable and connect

```sh
yard herdr up
yard herdr connect
```

Run `connect` on the computer with Herdr Desktop, also for a yard on a server:

```sh
yard -Y HOST/YARD herdr up
yard -Y HOST/YARD herdr connect
yard herdr connect --all
```

`connect` adds the yard to Herdr Desktop as the machine `<host-id>-<yard>`,
lowercased, such as `owner-host-default`. The connection needs neither Tailscale nor
pairing: the machine uses the yard's SSH alias, and no key is copied. The yard must run and its
Herdr Core must be started with `up`; `connect` never starts Core in the yard. `hc`
starts Herdr Core on this computer when it is stopped.

`--check` shows what would change without changing anything. A yard whose Core is
already a machine, under any name or route, stays as it is. `connect` never replaces
or removes a machine: it refuses when the name connects elsewhere, or when the machine
was added for a Core that has since been recreated, and names the `hc` command that
resolves it. When the name is not a valid Herdr machine name, it shows the `hc machine
add` command for a name of your choice. The first SSH connection to a yard can ask to
trust its key; `--check` refuses an unknown key instead. With a `HOST/YARD` selector,
`--check` can store this computer's route to the owner, as `shell` and other session
commands do.

`--all` connects every yard that `yard yards` lists and prints one line per yard. A
failed yard does not stop the others, but the command exits with status 1. VM yards
and yards that are not created are skipped, and so is the default yard of a computer
without Incus that only controls remote yards.

## Phones and computers without Subyard

These clients need the official Herdr app and access to the owner's tailnet. When the
owner host has Tailscale, `yard herdr up` also publishes Herdr's SSH endpoint there.
Without Tailscale, `up` starts Core only and `status` shows the endpoint as not
published, which is not a fault. After installing and connecting Tailscale, run
`yard init` and `up` again to publish it. Tailscale that is installed must be
connected: otherwise `up` fails, and `status` reports a published endpoint as
unavailable.

The guest OpenSSH server must allow public-key authentication and use the
development user's `.ssh/authorized_keys`. `up` installs a global Herdr drop-in
and verifies that password and keyboard-interactive authentication are disabled
before publishing the owner proxy. Every proxied client reaches the guest from
loopback, so on OpenSSH 9.8 and later the drop-in exempts `127.0.0.1` and `::1`
from per-source penalties; one client's failed logins do not lock out the
others. An earlier `PerSourcePenaltyExemptList` must include both addresses.
Remove any overriding directives from the guest SSH configuration. Herdr is unavailable on
VM and nested E2E yards. Alternate OpenSSH configs set through `SSHD_OPTS` are
outside the supported setup.

```sh
yard herdr pair --key 'ssh-ed25519 AAAA...' --name laptop
```

Pairing prints the host, port, user, Ed25519 host-key fingerprint, an `hc machine
add` command and an SSH config `Host` block. Herdr names a machine only on the
client, so both suggest `<host-id>-<yard>`, lowercased, such as
`owner-host-default`. The label is omitted when it would not be a valid Herdr
machine name: at most 32 characters of `a-z`, `0-9`, `.`, `_` and `-`, starting
with a letter or digit. In desktop Herdr, use Add Machine with `user@host:port`. On mobile,
copy the public key from the app for pairing, then enter the printed host, port
and user. Verify the host-key fingerprint when prompted. Use a separate key per
client. `yard herdr pair --list` lists non-owner SSH grants and distinguishes
Herdr labels from unmanaged lines. `yard herdr pair --revoke SHA256:...` removes
matching Herdr grants for future authentication. Both commands work after `down`
while the yard is running. Connected sessions can persist.

To reuse keys that may already log in to the owner host account, run
`yard herdr pair --from-host`. It lists each key in that account's
`~/.ssh/authorized_keys` with a label derived from the key comment and one
status:

- `new`: the key can be paired.
- `granted`: the key already has a Herdr grant; the label is the grant's.
- `unmanaged`: the yard already accepts the key through a line outside Herdr.
  Pairing refuses it and leaves that line unchanged; `--list` shows it the same
  way.
- `unknown`: the guest grants could not be read, for example before `up`
  installed the helper. Pairing still checks the guest when it applies.
- `skipped:owner`, `skipped:options` or `skipped:certificate`: the key is never
  offered.

Lines that are not public keys are reported as `line N  unrecognized`.
`yard herdr pair --from-host --all` pairs every new key after one
confirmation, and `--from-host SHA256:...` pairs only the listed fingerprints.
Only bare public-key lines are offered. Lines with options such as `from=`,
`command=`, `restrict` or `cert-authority`, certificates and the Subyard owner
key are skipped, because Herdr bypasses the host's SSH policy. To pair a skipped
client key, review it and use `--key`, which also sets a custom label. Removing
a key from the host file does not revoke its Herdr grant; use `--revoke`. Keys
from `AuthorizedKeysCommand`, other `AuthorizedKeysFile` paths or Tailscale SSH
are not read.

The preferred owner port is `6768`. The allocator can choose a different port.
Use `yard herdr status` to find the endpoint and machine label and grant TCP access to that port in
your Tailscale policy. Restrict the grant to the clients that need yard access.
`HERDR_ADVERTISE_HOST` and `HERDR_HOST_PORT` override discovery and allocation.

## Spaces and lifecycle

Each registered project gets a named space for `src` without a waiting shell.
Every other checkout gets its own space, named after the project and the path:
each Git repository below `src` at any depth, including nested repositories,
submodules and linked worktrees, as Orca finds them, as `Project/private`, and
each Git repository directly in the project directory beside `src`, such as a
sibling worktree, as `Project/wt-feature`. Repositories inside a sibling
checkout get no space. Herdr's sidebar nests worktrees under the checkout they
share a Git directory with.

Project hooks, `up` and `sync` recheck the known checkouts and list each project
directory for sibling repositories, without searching below `src`. A guest timer
searches there 15 seconds after boot and 60 seconds after each run ends, so runs
never overlap and a new nested clone usually appears within about a minute. The
search includes `.build` but not directories named `.cache`, `node_modules`,
`vendor`, `.venv`, `venv` or `__pycache__`, `.git` contents or directory symlinks;
a checkout there that already has a space keeps it. A search stops after 45 seconds
and the next one goes in another random order. The journal of
`subyard-herdr-discovery.service` names a stopped search, and gives the number and
first three paths of directories that cannot be searched, new repositories that Git
could not verify and paths that are not UTF-8. None of these removes a space or stops
the others from being reconciled.

A checkout proven deleted loses its space together with its tabs once no
terminal in it is live; until then `yard herdr status` reports pending cleanup.
A scan error, a missing `src` or a checkout that lost its `.git` removes nothing:
the other checkouts are still reconciled, and `sync` and readiness report the
error. `up` still finishes Core, the timer and ingress before it reports the error.
When a whole project is removed, its checkout spaces follow the same rule, and
the `src` space stays while it has user layout or live terminals. No terminal is
stopped. Closing a space in Herdr closes its terminals. Use
`yard herdr sync --restore` to reopen closed spaces for present checkouts.

Core keeps terminals alive when clients disconnect. `yard herdr update` selects
the latest supported protocol generation release and keeps live terminals across
handover. `yard herdr update --force` selects Subyard's pinned release. An update
leaves Core running as-is when Core already runs the installed selected release. `up`
repairs a Core below the supported minimum. The startup marker in `status` is a
hint. Use `yard herdr restart` to refresh Core's login environment.
Detailed `yard status` shows what an enabled Herdr needs repaired, such as a stopped or outdated
Core, an inactive discovery timer or the missing startup marker, as `drift` rows with the command.

`yard herdr down` removes the managed listener and SSH drop-in, disables the
checkout discovery timer, then leaves the yard's SSH configuration to its
remaining settings. It stops the whole Core,
including running programs. Project layout, authorization lines and the project
groups file are retained.
A local Herdr command or a separately authorized SSH connection can start Core
again. That includes a machine added with `connect`: while it is connected, `down`
fails and names the fix, and `yard stop` refuses because of its open SSH connection.
Close Herdr Desktop or remove the machine with `hc machine rm` first. A guest reboot loses running processes. Kept panes can return as shells.

When `yard init` applies a profile selection without `herdr`, it takes Herdr down
as `yard herdr down` does, and a connected client fails it the same way. `yard migrate`
and `yard update` then still finish the release and the other yards, but exit with status 1
and name this yard and its `yard init`.
The installed files remain. Select Herdr again and run
`yard herdr up` to start it.

When plain `yard init` applies a `DEV_USER` rename, it stops Core and checkout
discovery, then installs their units for the new login and starts an enabled Core.
Close live Herdr terminals before the rename; a terminal opened while init runs
ends with Core. If the rename does not finish, Herdr stays stopped until the next
`yard init` starts it again; detailed `yard status` shows a `core-stopped` drift row that names
`yard init`. Use the new login in clients that connect over SSH.

## Project groups in Herdr Desktop

With the [Grouped Spaces](https://github.com/Dmitry-Borodin/herdr-grouped-spaces) mod,
Herdr Desktop shows each registered project as one foldable group on the yard
machine: the `src` space first, then nested repositories and worktrees. Install
the mod on each desktop; in a terminal inside Herdr, ask your coding agent:

```text
Read ~/.config/herdr-app/AGENTS.md, then add this layout: https://github.com/Dmitry-Borodin/herdr-grouped-spaces
```

The mod's README also describes `install.sh` and how to update. You install and
update Herdr Desktop and the mod on each desktop; Subyard maintains the yard's Herdr
Core and the groups file, schema 1. Subyard writes
its groups into the mod's groups file, `~/.config/herdr-grouped-spaces/groups.json`
of the development user, whenever it reconciles spaces: `up`, `sync`, project
hooks and the discovery timer. Each registered project gets a group with its
project ID, its name as the title, `src` as the main checkout, the project
directory as the folder, and an `x-subyard` field that marks it as Subyard's and
names the project; the folder places all of the project's spaces. The file is
replaced atomically with mode `0600`, only when Subyard's groups change. A removed
project's group goes at the next reconcile; a space kept for its layout or live
terminals then shows outside Subyard's groups. A scan problem that hides a project
keeps its group. Mobile clients and desktops without the mod ignore the file.

The file can hold groups from other writers too, as the mod's
[several writers](https://github.com/Dmitry-Borodin/herdr-grouped-spaces/blob/master/docs/groups-file.md#several-writers)
rules describe. Only a group's `x-subyard` field makes it Subyard's. Every other
group keeps its content and place, other top-level keys stay after `groups`, and
Subyard's new groups go after the existing ones, sorted by project ID. When another
group already uses a project's ID, Subyard's group gets a hashed ID instead. A file
that is not a JSON object, has no `schema` of 1 or no `groups` list, is a symlink or
is over 1 MiB stays unchanged, and `yard herdr status` names it; status otherwise
counts Subyard's and other groups. Sync refuses a change that would make the file
larger than 1 MiB. `down` keeps the file: it is inert without the mod, and the
groups stay in place when Core starts again.

Desktop Herdr has an upstream telemetry setting under Settings → Privacy.
Protocol and desktop acceptance exercise the connection path. Official clients
on a physical phone are outside the Subyard test coverage.
