# Subyard workflows

Subyard organizes development into two runtime levels:

- **L1 — Yard:** a persistent Incus container or VM where agents and project workspaces live.
- **L2 — Project environment:** an optional Docker-based environment selected by a project profile.
- **Profiles:** reusable project toolchains and resources under `config/profiles/`.
  Yard templates and coding-tool integrations are selected independently; see
  [named yards](../config/yards/README.md).

The canonical entity chain is `OwnerHost → Yard → Project → optional ProjectEnv`. A project can run
directly in its yard, or it can select a profile with `--target <profile>` and use `yard up`, `down`,
and `info` for the optional L2 environment.

Each yard can select `YARD_KIND=container` (the default) or `YARD_KIND=vm`, its own
`YARD_IMAGE`, and optional `LIMITS_CPU` / `LIMITS_MEMORY`. The shipped system images are Debian 13
with Ubuntu 24.04 as fallback; provisioning expects Debian-family package tools. VM yards require
hardware virtualization exposed by the owner host. A VPS must provide the relevant devices to run
VM workloads; see [host prerequisites](getting-started.md) and the [test VM pool](test-vms.md).

## Put a project in a yard

Subyard supports three admission modes:

| Command | Result | Relationship to the source |
| --- | --- | --- |
| `yard sync [path]` | A snapshot in yard-owned storage | Later edits on either side are independent. |
| `yard clone <url>` | A Git clone created directly in yard-owned storage | The repository remote remains the source relationship. |
| `yard bind [path]` | An explicit Incus disk mount at the project workspace | Yard processes read and write the selected host directory directly. Local yards only. |

A new project's safe name is also its project ID and its workspace directory under
`/srv/workspaces/<name>/src`. The source basename or repository name is used by default. If it is
already taken, Subyard allocates `<name>-2`, `<name>-3`, and so on. Pass `--name NAME` to `sync`,
`bind`, or `clone` when the identity should be explicit.

Repeated `sync` and `clone` commands create independent copies, even when their source is the same.
They do not update an earlier copy. An explicit name must be available instead of silently replacing
an existing project.

`yard clone` probes and clones the repository with ordinary Git as the selected yard's developer,
using that user's Git configuration and authentication inside the yard. An active
[managed SSH grant](ssh-agent.md#git-access) supplies SSH access; the opt-in
[GitHub broker-first and broker-last modes](github.md#ordinary-git-with-original-authentication-fallback) also apply
through the yard's ordinary Git configuration. Clone does not enable either mode automatically.
Credentials available only in an interactive shell or a controller's SSH session are not guaranteed
to be available to clone; configure access for ordinary Git inside the selected yard.

For a synced project, `yard export [project]` compares the original host directory with the current
yard copy, excludes `.git`, and writes a portable patch under Subyard's protected data directory.
It does not overwrite the host checkout. Bound and cloned projects cannot be exported through this
command.

`yard remove [project]` detaches a bind without deleting its host directory. For yard-owned projects,
normal removal deletes the yard workspace; `--soft` keeps that copy after removing its registration.

## Everyday commands

| Command | Purpose |
| --- | --- |
| `yard check` | Inspect the installation read-only; `--json` for scripts. |
| `yard check --host` | Verify that the owner host can run a yard. |
| `yard init` | Install or reconcile the yard and its core configuration. |
| `yard start`, `yard stop` | Manage the selected yard instance. |
| `yard status` | Summarize every known yard, or show details for an explicitly selected yard. |
| `yard security` | Audit static and available live host-boundary invariants. |
| `yard sync`, `yard bind`, `yard clone` | Add a project using one of the modes above. |
| `yard list` | List registered projects across the selected inventory scope. |
| `yard shell [project]` | Open a development shell, optionally in a project directory. |
| `yard code [project]` | Open a project with VS Code Remote-SSH. |
| `yard codex export` / `yard codex open` | [Export every project of one selected yard to Codex Desktop](codex-desktop.md), optionally requesting import. |
| `yard export [project]` | Create a patch from a synced yard copy. |
| `yard remove [project]` | Detach or remove a project. |
| `yard provision [profile]` | Enable a profile, reconcile its yard prerequisites and install its toolchain. |
| `yard up`, `yard down`, `yard info [project]` | Manage or inspect an optional L2 project environment. |
| `yard space [--refresh]` | Show disk usage for local yards. |
| `yard test-vms <command>` | Inspect or manage the retained nested test-VM pool. |
| `yard keys <command>` | Manage the host-side encrypted credential ledger. |
| `yard ssh-agent <command>` | Grant, inspect, or stop temporary SSH-key access. |
| `yard host <command>` | Register and manage remote owner hosts. |
| `yard config <command>` | Inspect, author, synchronize, and apply configuration. |
| `yard update`, `yard migrate` | Change the installed release or finish its migrations and repairs. |

Use [temporary SSH access](ssh-agent.md) when Git inside a yard needs one of the owner's SSH keys.

## Static web previews

Run this inside a project's Git checkout:

```sh
subyard-preview dist
```

The directory is relative to the Git workspace root. For container and VM yards, the helper
prints `Preview: http://<owner-ip>:<preview-port>/`. It prefers the owner's active Tailscale IPv4;
without one it uses the private IPv4 source address of the owner's default route. Public owner
addresses are never published automatically. Open or share the printed URL from a device that can
reach that network; a Tailscale URL also requires Tailnet policy access. Agents can keep the
foreground helper running through their usual background process mechanism. File edits appear on
the next request. The helper must stay running for the URL to work. A yard has one preview: a new
run stops the previous helper of the same user and serves its own directory at the same URL.

The owner proxy uses only the selected address. Its default port is the yard's SSH host port plus
30000, wrapping into `1024..65535` if needed: SSH port `2222` gives preview port `32222`.
Set `WEB_PREVIEW_HOST_PORT` to choose another owner port, then repeat `yard init`.
Repeat `yard init` after owner address or proxy configuration changes. Private-network publication
makes the preview reachable to other devices on that network.

If the owner has no eligible address, the helper prints `Preview: http://127.0.0.1:8765/`.
That endpoint is local to the yard. When an operator requests a tunnel, run this on the operator's
machine, choosing a free local port and the operator's yard SSH alias:

```sh
ssh -S none -N -L 127.0.0.1:<local-port>:127.0.0.1:8765 <yard-alias>
```

Open `http://127.0.0.1:<local-port>/` and keep the tunnel and helper running. The same recipe is
available in `subyard-preview --help`. Find `<yard-alias>` in the `Host` entry of the operator's
`~/.ssh/subyard*.config`: local aliases come from `SSH_HOST` during `yard init`, while remote aliases
come from the registration described in the [CLI reference](cli-reference.md).
An agent inside the yard cannot infer the operator's remote alias; provide this recipe only when
requested, with the alias and free local port supplied by the operator.

Preview directories must be readable and contain static files; the helper does not build the
project. Symlinks, parent traversal, `.git`, special files and directory listings are rejected.
`yard code` opens the ordinary yard SSH alias and does not reserve or forward preview ports.
Repeat `yard init` to refresh older local SSH snippets, or `yard remote add` to refresh remote
registration. Saved VS Code recent entries using `ssh-remote+<alias>.code` must be reopened through
`yard code`; the retired `.code` alias is removed on refresh. Remote projects require the owner
registration described below (`yard host add`).

## Select local and remote yards

One owner host can run several independent local yards, each with its own instance, persistent
`/srv`, SSH port, host-mount root, and projects. Use `-Y <yard>` or the first-token `@<yard>` shorthand
to select one:

```bash
yard -Y default init
yard @default status
yard status
yard space
yard @default space --refresh
```

Without a selector, most commands use the default yard. Bare `yard status` and `yard list` are
inventory views across known owners and yards; selecting a yard scopes them. The `yard status`
summary and local yard detail show the [credential rotation hint](keys.md#post-quantum-encryption)
when the local credential network is ready for post-quantum rotation. Bare `yard space` reads
the latest cached measurement for every local yard. `--refresh` synchronously recalculates running
local yards, while `-Y` or `@name` limits the read or refresh to one local yard. Remote yards do not
support `space`.

Register another owner host over SSH, then address its yards by the stable `<HostID>/<yard>` identity:

```bash
yard host add me@srv1
yard host list
yard list
yard -Y owner-host/default list
```

Replace `owner-host` with the authoritative HostID reported by `yard host add`. A short yard name is
accepted only when it identifies one known yard; when owners contain the same name, use the full
selector. Remote yards support project `sync` and `clone`. `bind` remains host-local because it
mounts a path from the yard's physical owner.

Read [configuration](configuration.md) for OwnerHost registration and trust, and [named yards](../config/yards/README.md)
for local-yard definitions.

## Let another computer into a yard

On the owner host, or for a remote yard through `-Y`, add the public key of the other computer:

```bash
yard access add --key "ssh-ed25519 AAAA..." --label laptop
yard access list
yard access revoke SHA256:...
```

The added line opens the yard as its developer user, only through the owner host's SSH relay and
without agent forwarding. A line that someone added by hand for the same key keeps its own limits,
and sshd still accepts it; the plan and the result say so. The plan shows the key's type, fingerprint, label and allowed source before it
asks. Adding a key again with another label replaces its line. The command does not set up a route
from the other computer to the owner host.

- The yard must be running. `list` shows only keys added this way and counts the others. The yard's
  own users can edit the file, so an edited line shows as `changed`.
- `revoke` does not close SSH connections that are already open. A line added by hand for the same
  key keeps that computer's access; the plan and the result say so.
- After the owner's address on a VM yard's bridge changed, its keys show as `stale` until `yard init`.
- A recreated yard has no added keys. Release 0.42.1 and earlier keep the keys working after a
  rollback but cannot list, revoke or renew them.
- A yard that runs the test VM service admits only its owner's key.

## A service in its own yard

Agents in one yard can build and run a service in another yard of the same host. They log in there
with plain `ssh`, and the service's yard gets no way back. Here the agents work in the yard `agents`
and the service runs in `web`:

```bash
yard network isolation on
yard -Y web init
yard -Y web start
yard -Y web access add --from-yard agents
```

Isolation restarts the running yards. Without it every yard can connect to every other one, so the
last command refuses. It shows one plan: a key pair made inside `agents`, the
[network pair](control-plane.md#yard-network-policy) `agents -> web tcp/22`, which restarts `web`, one
line in `web`'s `authorized_keys`, and the SSH alias in `agents`. It ends with a test login. After
that `ssh yard-web` works in `agents`; the result names the alias.

- **When to use a VM.** A container shares the host's kernel. Give a service that the internet reaches
  its own kernel: before the first `init`, write `~/.config/subyard/yards/web/config.env`
  (directory mode 0700, file mode 0600):

  ```bash
  YARD_KIND=vm
  SSH_PORT=2232
  LIMITS_CPU=2
  LIMITS_MEMORY=4GiB
  YARD_TEMPLATE=''
  ENVIRONMENT_PROFILES=''
  CODING_TOOL_INTEGRATIONS=''
  ```

- **View the service from `agents`.** The grant forwards no ports. Run `ssh yard-web curl -s http://127.0.0.1:8080`,
  or open one more port with `yard network link agents web --port tcp/8080`.
- **Reach it from the internet.** Start an outbound tunnel inside `web`, such as `cloudflared` or an SSH
  tunnel to your own server. The host opens no port, and the tunnel's credential stays in `web`.
- **Check and repair.** `yard -Y web access list` shows the access as `active`, `stale` (that yard is gone, or its
  address or pair changed) or `changed` (the line was edited). Repeat `access add` after you recreated
  either yard; until then the login fails. Without changes it neither asks nor restarts anything.
- **Take everything back.** `yard -Y web access revoke --from-yard agents` removes the line, the alias, the key
  pair and the network pair, and restarts `web`. A pair or link that existed before stays. A pair that
  `access add` created belongs to it until the revoke, also when you unlinked it and linked it again in
  between. If `agents` is stopped or gone, the command still removes the line and says what stays behind.
  If an error keeps something in place, the command does the rest, names what stays and fails; repeat it
  after the repair. The result lists what was removed and says whether the network policy still opens port
  22 of `web` to `agents`, and why; `yard network status` shows the links and pairs. If `agents` is not
  registered on this host, the command removes only the line in `web`.

What `web` can do with this access is in the [security notes](security.md#access-between-yards).

## Product environments and shared staging

A yard can host agents, their project checkouts, and shared environments for the services they
are developing. A project environment supplies a checkout's runtime; a shared resource can serve
several agents or checkouts in the same yard. Profiles define the toolchains, dependencies, and
resource lifecycle needed to reproduce the product and verify its behavior.

Use these environments to run services, reproduce failures, inspect logs, and exercise integration
or end-to-end tests. Services and test resources may stay available for reuse or be started and
stopped as needed. Some resources use broker leases for exclusive access. The concrete
profile or resource defines its prerequisites, sharing rules, and lifecycle; the following
integrations are examples of that model.

### Project environments

Use `yard sync --target <profile> PATH` or the corresponding option on `bind` or `clone` when a
project needs an L2 environment. `yard info PROJECT` displays its contract; `yard up PROJECT` builds
or starts it, `yard up --rebuild PROJECT` rebuilds it, and `yard down PROJECT` stops it. Project
profiles can also contribute L1 requirements, reconciled by `yard init`, and named resources
managed through their own lifecycle commands.
The [control-plane guide](control-plane.md#profile-resources) documents that extension contract.

To enable a profile and prepare its tools in one operation, run:

```sh
yard provision android
yard -Y default provision subyard-dev
```

An explicit profile is recorded in the selected yard's local `ENVIRONMENT_PROFILES_ADD`, or appended
to its `ENVIRONMENT_PROFILES` list when it has one, including when a configuration sync source is
registered. `--scope host` or `--scope shared` records it at that
[level](configuration.md#adding-and-removing-profiles-by-level) instead. Other profiles and host-wide settings are
preserved. The command plans profile selection, yard initialization and toolchain installation
together, then asks for one confirmation. Profiles without a `provision.sh` hook still enable
their yard requirements. Dedicated profiles continue to require their matching named-yard preset.
Resource service bring-up remains a separate operation. Repeating the command reconciles drift;
after a partial failure, rerun it to finish the already selected profile. A fully converged run
does not prompt. To save the selection in Git, follow the
[local and Git profile settings workflow](configuration.md#enabling-a-profile-with-a-registered-source).
Temporary `ENVIRONMENT_PROFILES` overrides are not persisted by this command.

Without an explicit profile, `yard provision` retains its toolchain-selection behavior and
does not change persisted profile selection. `yard provision --list` lists installable hooks.

### Resource examples

The `test-vms` profile is specifically an agent E2E facility. Its root-owned broker leases an
explicit slot containing a retained pair of nested VMs. Ordinary lease release fences access, trims
and stops the pair while preserving its disks. The broker API is limited to that test pool and its
lease lifecycle.
Follow the ownership, allocation, and recovery rules in the [Agent E2E VM pool guide](test-vms.md).

Use [`yard keys`](keys.md) for selected static staging and QA credentials. The ledger stays on the
owner host and materializes only an authorized consumer file; it does not synchronize coding-agent
OAuth or session stores.
