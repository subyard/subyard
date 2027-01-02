# Security boundary

## Threat model

Don't keep hostile agents in your backyard. A yard is for your own agents: it protects the host
and personal data from their mistakes, and it favors efficient use and reuse of compute
resources over full isolation. A wrong command, a broken dependency or a runaway process affects
one yard, and a damaged yard can be deleted and recreated without cleaning the host.

Subyard is not designed to contain an agent that turns hostile, for example after memory
poisoning or prompt injection from a repository, web page or tool output. Container yards share
the host kernel, and caches, session history and services inside a yard are shared on purpose.
Such an agent can use everything the yard was given: project files, forwarded or delivered
credentials, GitHub authorization, network access and shared session history. Commit and push
prompts belong to the coding tool and are not a credential boundary.

Run untrusted code or untrusted input in a separate yard without credentials, or in a
[disposable VM](test-vms.md). See the
[trust boundary decision](reference/decisions-and-glossary.md#subyard-model) for the rationale.

## Container boundary

Subyard's default yard is a restricted, unprivileged Incus container. This separates the yard's
users, files, processes, devices, and managed network from the owner host while mapping container
root to an unprivileged host identity.

A container is not a virtual machine: it runs on the owner host's Linux kernel. Unprivileged Incus
policy reduces what a compromised yard process can do to that kernel, but it does not create a
separate guest kernel. Subyard also supports an explicitly configured Incus VM yard when that
separate guest-kernel boundary is needed.

Run the audit at any time:

```bash
yard security
```

The command checks the declared configuration and, when Incus is reachable, the live project,
instance, devices, proxies, relevant syscall policy and, for a local yard, the yard network
policy: isolation, whether the policy is converged and the recorded host egress rules match it,
and the host services the saved policy allows the yard. If Incus cannot be reached it reports a
static-only result rather than claiming to have checked the running boundary; if Incus answers
without the yard's project, the network policy is still checked. Use
`yard security --require-live` when absence of live evidence must fail the audit. A registered yard
that cannot be read fails the audit, which still reports the findings of the others.

Same-host yard network isolation is on after the first `yard init` of a new host: each yard
reaches the internet, its linked and paired yards and the host and LAN services its profiles
declare. An updated host keeps the isolation it had; `yard network isolation on|off` changes it.
See [yard network policy](control-plane.md#yard-network-policy).

## Host files and control sockets

Managed host mounts must stay under the selected yard's `HOST_BASE`. Named yards derive separate
host-mount roots. Subyard rejects `/` as a managed in-yard mount target and rejects Docker, Incus,
and LXD control sockets in both yard and project-environment mount declarations.

`yard bind PATH` is the deliberate exception to the managed-root rule. It attaches exactly the
selected local host directory as an Incus disk at that project's workspace. Yard processes can then
change the host files in that directory, so the command warns that encapsulation is reduced. Bind is
local-only; a remote yard must use `sync` or `clone`.

Do not manually attach host control sockets or broad host paths to a yard. Such unmanaged devices
can bypass the policy that `yard security` is designed to verify.

## Origin of updates

`yard update` installs a release from GitHub only with a signature by Subyard's release key, which one
CI job gets after the owner approves that release. Someone who can only change files, tags or
releases on GitHub cannot give a host another version; at most they can hide a new release. A refusal
leaves the current version active.

The signature does not protect:

- the first installation and every rerun of the downloaded installer, which could be false itself;
  [check it by hand](reference/release-publication.md#release-signature);
- the update from 0.46.0 or older, because those versions do not check, also after a rollback to them;
- against harmful code that was merged: the signature proves where the release comes from and that the
  owner approved publishing it, not that its code is harmless. Most product changes are merged without the
  owner's own review and reach the hosts with the next release;
- `--version` up to 0.46.0, which only warns, and files the operator supplies with `--offline` or a
  `file://` source;
- against a stolen key, until the host has the release that withdraws it.

## GitHub access

The [`github` profile](github.md) gives a yard the permissions of your GitHub App. By default a wrapped
command receives an installation token, which anyone who obtains it can use for up to an hour.
With [`GITHUB_ACCESS_MODE=proxy`](github.md#proxy-mode-app-tokens-stay-on-the-owner) the key and the tokens stay on the
owner host and the broker makes the requests. This keeps them out of the yard; GitHub's
answers pass unchanged and may contain signed links or other values that GitHub issues. Proxy mode does
not limit what an agent may do on GitHub while the yard is connected. The App's permissions and repositories
do that, so grant only what the work needs, and not Administration, which can create lasting keys.

## SSH credentials

Opt-in SSH agent forwarding permits git push and other host access from inside the yard
using a forwarded, write-enabled credential while the SSH session is active.
No private key is copied into the yard, but any process that can reach the forwarded agent
can use that credential; agent ask-rules are a UX safeguard, not a security boundary.

The managed [per-yard SSH agent](ssh-agent.md) narrows this grant to one selected yard and one
encrypted key with a required lifetime. You choose it with `--ttl`, and the limit of 2147483647 seconds is
about 68 years, so keep it as short as the work allows. The grant still delegates signing capability to
processes running as the yard's developer user until the grant expires or is locked. Locking prevents
new authentication but cannot terminate connections or transfers that are already established.

Subyard protects the owner-host boundary. It does not isolate credentials between agents or
processes operating as the same user inside one yard. Use separate yards when workloads must not
share a delegated credential or other in-yard state.

### Access between yards

`yard -Y B access add --from-yard A` lets every process of A's developer user into B as B's developer
user: the key has no passphrase and is not limited to one agent or project. The private key is made in
A and never leaves it. B's line accepts the key only from A's fixed address and forwards no agent, port
or X11. A keeps B's host key and refuses another one. A `Host *` block with `StrictHostKeyChecking no`
in the `~/.ssh/config` of A's developer wins over that managed setting.

Whoever was logged in to B may have left another key or a listening service there, which `access revoke`
cannot recognize. The revoke removes what `access add` made and reports whether the network policy still
opens B's port 22 to A.

B cannot connect to A, which needs [yard isolation](control-plane.md#yard-network-policy). But what A's agents
read from B, such as files, logs and command output, is untrusted input: a compromised B can put
instructions for an agent there. Do not let agents run what they copied from B.

## Project environments

A project targeting an active environment profile runs in its own L2 Docker container inside
the yard. The runner uses the yard developer's non-root UID/GID and enables `no-new-privileges`;
older containers need an explicit rebuild before they can start under this policy. Images must
support that identity and provide any required toolchain and writable home. The profile's
workspace and protected input file are mounted only into that project's container. The input
file has mode `0600`, is read-only inside L2, and its contents do not enter environment variables
or the public manifest.

Writable `CACHES` entries must be clean directories below `/srv/cache/`. Existing paths with
symlink ancestors or another UID/GID are refused before container creation or replacement.
Installed dependencies such as `node_modules`, virtual environments and Docker runtime data
remain private to the project. `ENV_MOUNTS` accepts only explicit read-only dependency/toolchain
assets below `/srv/cache/`, `/opt/`, `/usr/local/` or `/usr/lib/`; resolved sources cannot escape
those roots. Reserved project, runtime and credential paths cannot be replaced by these mounts.
Declarations naming Docker, Incus or LXD control sockets are rejected through both mount paths.

Choose the execution boundary to match the workload:

- The fast lane uses project containers for cooperating builds and ordinary tests. Shared
  dependency caches are disposable shared state. A profile that shares a writable cache owns its
  lock; tools that do not take that lock must keep private caches. A writable shared cache is not protection from deliberate deletion.
- Serialized operations use the owning cache lock or [resource lease](reference/resource-leases.md).
  Destructive maintenance excludes installs, and stale leases cannot release or stop a successor.
  SDK maintenance and emulator state remain under their owning profile's locks and lifecycle.
- Tests requiring hostile-code, kernel, user-namespace or stronger network/credential isolation
  use a separately leased [disposable VM](test-vms.md), with private state and explicit grants.

L2 containers use the yard Docker bridge. There is no general L2-to-L1 egress firewall contract;
the host NetworkManager guard and inter-yard network policy protect different boundaries.
Session history is deliberately shared where configured and must not contain credential files.
Neither a shared session store nor a cache is a secret store. These restrictions do not strengthen
the same-user L1 credential boundary described above.

Selected static staging and QA secrets belong in the [host-side encrypted credential ledger](keys.md).
The ledger root stays outside repositories, `HOST_BASE`, and every managed yard mount. Its whole store
is never mounted into a yard; only files authorized for the selected consumer context are
materialized. It intentionally does not manage coding-agent OAuth or session stores.

## Host devices

A container yard gets `/dev/kvm` only when a selected profile declares `YARD_DEVICES=kvm`, as the
Android profile does, through its own `yx-dev-kvm` device, or when the yard runs nested test VMs
(`NESTED_E2E_VMS=1`), through the core `kvm` device. `yard init` detaches the core device that
earlier releases attached to every container yard, and `yard security` reports it as pending
removal until then. A `kvm` device inherited from an Incus profile, a `/dev/kvm` device under any
other name, or a `yx-dev-kvm` that no selected profile declares fails `yard security`.

## Nested test VMs

A trusted yard with the `test-vms` profile can opt in to a root-owned pool of nested Incus VMs. This
widens the yard's device and syscall boundary enough for that dedicated facility, but does not give
the yard the physical owner's Incus socket or L0 management access.

Agents receive only a broker lease for one explicit slot and the VMs or system containers created for
it. Lease release or expiry revokes forwarding and guest keys and deletes these instances with their
disks; the next lease starts from a fresh base. If the deletion fails, the slot is not leased again
until recovery has deleted them. Only guests kept by an old broker that reused its VMs stay until
the operator retires them. See
[Agent E2E VM pool](test-vms.md) for the exact ownership, fencing, network, lifecycle, and cleanup
contract.
