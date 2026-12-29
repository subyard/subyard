# GitHub App access

The `github` profile installs the ordinary `gh` CLI and a small Subyard client for short-lived
GitHub App installation tokens. With [`GITHUB_ACCESS_MODE=proxy`](#proxy-mode-app-tokens-stay-on-the-owner) the
App key and the installation tokens stay on the owner host. The profile is available by default to the default yard when
`ENVIRONMENT_PROFILES` is unset, and the Hermes preset selects `hermes github`. An explicit
`ENVIRONMENT_PROFILES` list remains authoritative: keep its entries and append `github` when the
profile is wanted. An explicit empty value disables it for that yard.
Named yards do not receive the profile unless their explicit list includes `github`.
The `test-vms` backend does not receive the broker profile.

For a fresh yard, run `yard init` once to create its core configuration. For an existing running
yard, enable or disable the broker independently:

```sh
yard -Y default profile enable github
yard -Y default profile status github --json
yard -Y default profile disable github
```

Enable and disable preserve the other selected profiles and write the change locally, including when
Git supplies the previous selection; `--scope` and `--git` choose another
[level](configuration.md#adding-and-removing-profiles-by-level). It invokes only the GitHub
profile's owner/guest hook; it does not run general yard initialization or reconcile other profiles.
Enable and disable require an existing running yard and never start it automatically. Repeat the
same command after an interrupted installation: the desired selection is retained for repair.
Ordinary init still reconciles selected profiles as part of its broader work.

Status reports `enabled` (effective profile selection), `configured` (valid protected owner
connection), `runtime` (profile hook convergence) and `ready` (all three ready). A stopped or missing
yard reports runtime `unavailable`; status never starts it. Readiness does not test repository
permissions against the real GitHub API.

Disable removes this yard's broker service and managed guest client/skill. It preserves the shared
App connection, encrypted credentials, other yards and ordinary `gh` authentication. Already issued
tokens remain valid until their expiry or external revocation; disable stops new issuance here.

Implementation, owner-service hooks, setup declarations and tests live in
[`config/profiles/github/`](../config/profiles/github/). The profile ships its own native broker/client
binary; the core invokes it through the [profile extension contract](control-plane.md#profile-extensions).

## First-time setup

Run `yard -Y default profile enable github` in a terminal **on the owner host**. If the App
connection is missing, enable offers a short setup conversation before its single confirmation.
To prepare the connection separately, including while the yard is stopped, run:

```sh
yard -Y default profile setup github
```

Setup does not select the profile or change the yard runtime. The connection is shared by enabled
yards on this owner; a second yard reuses it. Ordinary interactive init also offers this setup for
selected profiles. Profile commands run on the owner host, where the protected download is available.
A desktop client can connect the App without a terminal, also on a connected host; see
[Setup from a desktop client](#setup-from-a-desktop-client).

1. Create a GitHub App, choose its repository permissions, install it on the intended repositories,
   and download its RSA private key. Follow [GitHub’s App setup](https://docs.github.com/en/apps/creating-github-apps/registering-a-github-app/registering-a-github-app).
2. Enter the numeric **App ID** from the App settings (not the client ID), then a positive
   default **installation ID** from an installation URL, for example the numeric suffix of
   `https://github.com/settings/installations/12345678`.
3. Enter the downloaded PEM's path on that owner host. `~/` is supported. If the encrypted ledger
   already has the complete connection, setup restores it without asking for identifiers or another
   download. A legacy key-only entry can reuse the protected local App settings.
4. Review the connection/profile plan and confirm once. Setup protects the selected PEM and stores it
   together with both identifiers in one encrypted revision. It materializes the complete connection
   as one mode-`0600` owner-side JSON file.

No manual JSON, import flags or separate materialization command is needed. Input collection
reads source metadata only; the downloaded key is read and its permissions tightened only after
confirmation. The source must be an operator-owned regular file, not a symbolic or hard link.
The original download is kept. The complete connection follows the ledger's normal synchronization
to trusted credential peers; use `--local-only` when adding or importing it if it must stay on this host.

Enter at any field postpones setup; run interactive profile setup again to resume. Enable does not
change the selection when required setup is skipped. End-of-input cancels
preparation without applying setup. Existing valid settings are reused, and missing default key
material can be restored without duplicating a ledger entry. Existing malformed settings or
unsafe key files are reported and preserved for explicit repair. Connection rotation remains a
`yard keys rotate` operation.

`--yes`, `ASSUME_YES=1`, non-interactive runs, ordinary RPC sessions, `init --configs` and `init --reset`
do not collect setup input. A synchronized connection can be restored non-interactively, and
ordinary init can migrate a valid legacy key plus protected local settings under its existing
confirmation. When required inputs are missing, non-interactive init reports how to finish setup
on the owner host. Non-interactive profile enable/setup require a complete connection or a ledger
entry that can be restored without input. A terminal command for a remote yard does not ask for a
local download.
For a fresh Hermes yard, its preset already selects `hermes github`; after creating the yard,
plain `yard -Y hermes init` also resumes any postponed setup.

The approved key setup runs before Incus provisioning can restart init in a new group session.
If later provisioning fails, the saved App setup remains available to the next init. Invalid PEM
contents are rejected before publishing a connection; source permissions may already
have been tightened. Setup validates the local key and config, but does not contact GitHub or mint
a token. Verify actual installation permissions afterward with a wrapped command against an
intended repository, as shown below.

### Setup from a desktop client

A client gives both identifiers as arguments of the plan and shows that plan, which names every host
that can read the key. Only after your confirmation does it send the key, over the
[protected-input stream](../api/yard-rpc/v1/README.md#protected-input). The key goes from the
computer of the client to the owner host you connect, over that host's pinned SSH connection when it is remote. The
owner stores it as terminal setup does; the client keeps nothing and the key never enters a yard,
an argument or a log. The client then enables the profile with an ordinary plan.

The host needs its credential ledger, which `yard init` creates. An existing connection is not
replaced: rotate its key with `yard keys rotate`. Local settings or a key-only file of an older
setup need the terminal command above.

## Manual setup and automation

The `github-app-key` consumer uses zone `global` and materializes the complete connection at
`$SUBYARD_KEYS_CONSUMER_ROOT/github/connection.json` (normally
`~/.config/subyard/generated/github/connection.json`). It contains one coherent version of the
identifiers and private key:

```json
{
  "schema_version": 1,
  "settings": {
    "app_id": "123456",
    "installation_id": 12345678
  },
  "private_key": "<complete RSA private-key PEM, with JSON-escaped newlines>"
}
```

`app_id` contains digits and `installation_id` is a positive integer. The example above shows the
schema; replace the private-key placeholder with the complete PEM. Keep an import file as an
operator-owned, non-symlink mode-`0600`/`0400` file and import it through [yard keys](keys.md):

```sh
chmod 0600 /secure/path/github-connection.json
yard keys import /secure/path/github-connection.json --label github-app --consumer github-app-key
yard keys materialize global
```

Interactive `yard profile setup github` initializes the encrypted ledger when needed; ordinary
`yard init` also initializes it. The broker reads the generated connection directly,
including a custom consumer root. Import keeps the original file; remove that duplicate separately
after verifying the consumer.

The whole connection uses existing encrypted ledger synchronization: enroll an owner peer with
`yard keys trust @peer`, then run `yard keys sync @peer --now`, or let the enrolled automatic route
sync it. The peer materializes the same App ID, installation ID and key without manual setup.
The installation ID selects the default for commands without a repository target. The same App
may be installed on personal accounts and multiple organizations; targeted commands discover the
matching installation with the owner-side App key, without another connection or key import.
Default and Hermes yards on one owner share the connection. Use `--local-only` on import to keep
the whole connection out of peer sync. Plaintext connection files and the ledger identity stay
outside guest delivery, config sync, host mounts and backups that enter a yard. The App key never
enters L1; broker commands, status,
service logs and diagnostics do not print it. A wrapped command still controls its own output.

Existing key-only ledgers and `$SUBYARD_CONFIG_HOME/github-app.json` remain supported migration
inputs. `yard profile setup github` and ordinary `yard init` combine a valid protected local JSON and the existing key into the
encrypted connection, preserving its credential ID and local-only scope. Repeating init does not
publish another migration revision. After verifying a matching legacy connection, setup replaces
its local settings with the protected delegation marker `{"use_credential_settings":true}` so later
revisions can change identifiers and key together. Invalid files or conflicting local and
synchronized settings are preserved for explicit repair. Local absolute `private_key_file` overrides remain supported;
their paths and transport settings are not included in the synchronized connection.

Use `yard keys list` to find the credential ID. Rotating with a raw PEM keeps both identifiers;
rotating with a complete connection JSON changes all three values together.
After `yard keys rotate <id> --file <new.pem>`, run
`yard keys materialize global` locally and `yard keys sync @peer --now` for peers. The broker reloads
the complete connection on each request. `yard keys revoke <id>` removes the local consumer;
synchronize to propagate revocation. Missing or invalid key material makes status unconfigured
and rejects new token requests.
Revoking a ledger entry does not revoke the key in GitHub or tokens already issued; remove the old
App key in GitHub when retiring it. Removing peer trust cannot erase copies already received.
Concurrent ledger conflicts retain the last verified consumer until resolved, as described in
[merge and recovery rules](keys.md#merge-and-recovery-rules).

`yard init` reconciles the selected profile. It installs the client and ordinary `gh`, provides an ephemeral Git HTTPS helper, and enables the owner-side
`subyard-github-<YARD>.service`. The service uses a pinned yard identity over its protected reverse
SSH transport, starts again after stop/start or reboot, and does not require an interactive owner
SSH session. The profile also installs the short local skill for supported agents.
Readiness checks both the persistent boot link and the user manager's loaded
`default.target` dependency. Human profile status reports a fixed diagnostic code
when boot registration, service activity or transport readiness is missing.
Setup and activation repair restore registration and reconnect an inactive broker.
When an installed release reports `migration-required`, `yard migrate` assesses
and authorizes that repair. When the installed payloads and running broker
are current, registration repair preserves the process and the App connection.

## Ordinary Git with original-authentication fallback

The opt-in yard modes `GITHUB_GIT_MODE=broker-first` and `GITHUB_GIT_MODE=broker-last` route
ordinary system Git `clone`, `fetch`, `pull`, `push` and `ls-remote` for canonical `https://github.com/owner/repo`,
`git@github.com:owner/repo` and `ssh://git@github.com/owner/repo` URLs (with optional `.git`).
Choose `broker-first` to prefer App authentication, or `broker-last` to prefer existing Git/SSH access.
Enable the profile on the owner for a running yard, then set the mode and authorize runtime repair:

```sh
yard -Y default profile enable github
yard -Y default config set GITHUB_GIT_MODE broker-last --scope yard
yard migrate
yard -Y default profile status github --json
```

Inside the yard, `subyard-github status --git` reports the effective Git mode and whether a
custom global-config location overrides the managed wiring. This local check mints no token.
To turn routing off while retaining the broker and `gh` wrapper:

```sh
yard -Y default config set GITHUB_GIT_MODE off --scope yard
yard migrate
```

Changing the mode changes the desired installed runtime. Run `yard migrate` after setting it;
ordinary mutations remain gated until that fresh assessment and confirmation reconcile the wiring.
Use the same repair command for managed fragment drift reported by profile status.

The mode defaults to `off`. `yard profile disable github` removes this yard's managed router,
include and fragment as well as its broker. Repair and release activation use the same profile
lifecycle; repeated application preserves current files. The owned include is in the developer's
`~/.config/git/config`; its fragment is `~/.config/subyard/github-git.conf`. Delivery of
`~/.gitconfig` preserves that include. Foreign settings and credential helpers remain intact;
conflicting GitHub rewrites or unsafe owned paths refuse installation. `GIT_CONFIG_GLOBAL` or a
custom `XDG_CONFIG_HOME` can bypass this standard XDG location; inspect `status --git` from the
same environment as the affected command. Command and repository configuration retain Git's
ordinary precedence. Aliases and other hosts are outside this routing scope.

With `broker-last`, ref discovery first tries the original transport, including ordinary HTTPS
credentials or anonymous access, and SSH keys/configuration. Successful original discovery never
requests broker access or a token. Only failed discovery tries the broker; cancellation stops
selection. If that broker attempt fails, the command fails without retrying the original transport.

When tried, the broker checks the selected repository's installation and effective token
permissions: in token mode through `/git-access/v1`, in proxy mode with the ref discovery itself. Reads require Contents read
or write; pushes require Contents write. A push that changes workflow files also needs
Workflows write, which GitHub enforces and reports for that push. Missing or unknown grants,
an unavailable/unconfigured broker, an old broker, or failed read-only broker discovery choose
the original transport in `broker-first` before refs reach parent Git.
Targeted requests never retry the default installation, and token scope remains installation-wide.

Broker HTTPS uses stock Git isolated from ordinary credential helpers, stores, authorization headers
and `.netrc`, including inherited command configuration. In token mode an ephemeral credential helper
gives it the token; in proxy mode it sends its requests to the broker without one. Original
HTTPS retains its existing credential configuration; original SSH uses native
Git and the developer's SSH command, config, agent and host trust. Saved remote URLs, push URLs
and refspecs are unchanged. After publishing refs, the selected identity stays fixed: rejection,
partial push, cancellation or a lost response is an error, with no automatic replay under another
identity. Atomic pushes, explicit leases and push options retain native Git semantics.
Switching authentication prints a fixed reason without upstream details. Tentative discovery is silent;
after selection, native progress and errors are shown with broker credentials redacted.

Parent Git runs `pre-push` once, but its second argument is the effective
`subyard-github::...` helper URL. Hooks that parse this URL, including Git LFS integration, require
separate compatibility work; transparent LFS/custom-hook support is not promised. The helper
supports fetch/push/option rather than connect/stateless-connect, so `fetch --negotiate-only`
is unsupported and HTTPS always uses Git protocol v0, whatever `protocol.version` selects.
Git's pack engine remains native. Submodules allow only the narrowly validated
`subyard-github` protocol; the profile never broadly enables arbitrary protocols. Live GitHub
permission policy and external authentication still require verification with the intended account.

Explicit `subyard-github run -- git ...` retains its earlier policy in either mode: HTTPS uses
only the broker and SSH uses its original transport. For other wrapped commands, such as `gh` or a
script, Git skips the routing rules, so that `gh` recognizes the repository's remotes; the same policy
applies to their transfers. In token mode, not isolated there are an authorization header configured for a narrower GitHub
address, `.netrc` with Git older than 2.46, and a credential helper passed with `git -c`.

## Proxy mode: App tokens stay on the owner

By default (`GITHUB_ACCESS_MODE=token`) a wrapped command receives an installation token that stays
valid for up to an hour, also outside the yard. With `GITHUB_ACCESS_MODE=proxy` the yard's `gh` and
Git send their requests to the broker on the owner host, which adds the App token there. The App key and
the installation tokens stay on the owner host. Set the mode for a yard on its owner host:

```sh
yard -Y default config set GITHUB_ACCESS_MODE proxy --scope yard
yard migrate
yard -Y default profile status github --json
```

Until `yard migrate` finishes, profile status is not ready. If it was interrupted, run it again: status
compares the mode that the running broker loaded, not only its files. The diagnostic
`loaded-configuration-mismatch` means that the broker still runs with earlier settings. `yard config
set GITHUB_ACCESS_MODE token --scope yard` and `yard migrate` switch back. Tokens issued before the
switch to `proxy` stay valid until they expire, at most an hour.

A broker restart cuts the `gh` and Git transfers that are running in the yard. It happens when you
switch the mode, when an update changes the broker and when you stop the yard. Repeat the command; after a
cut push, first check the result on GitHub.

What proxy mode protects, and what it does not:

- An agent cannot take the App key or an installation token out of the yard. **While the yard is
  connected, it can still do everything the App may do**, for example push or delete a release. App
  permissions and the repositories of its installation remain the limit.
- Answers of GitHub pass unchanged. They may contain signed download links and whatever GitHub issues
  on request, for example a runner registration token. Such a value works without the broker until it expires.
- Do not give the App the Administration permission. With it, a request can create a deploy key or a
  similar credential that keeps working after the yard is disconnected.
- Every process of the yard's developer user can use the broker, not only wrapped commands.
  The password of the local Git bridge only keeps other users of the yard out.
- The repository of a command selects the installation, as in token mode; it does not restrict the
  command to that repository.

The commands stay the same: `subyard-github run -- gh ...`, `subyard-github run -- git ...` over HTTPS,
and ordinary Git with `GITHUB_GIT_MODE=broker-first` or `broker-last`, with the same order of
identities and no repeated push. These differences remain:

- `GH_TOKEN` in the child only names the repository. Other programs that read it, such as curl
  scripts, SDKs or release tools, do not work. `gh` outside `subyard-github run` is not covered.
- `gh` runs with a temporary private configuration, so your `gh` aliases and settings do not apply
  inside `run`. It is removed when the command ends; one left by a killed command is removed by the
  next `run`.
- `subyard-github credential get` is refused. Git LFS is not proxied.
- `gh attestation verify` and `gh release verify` also need the Sigstore servers, which the broker does not
  proxy. Run them on the owner host or in a yard in token mode.
- Git inside `run` reads a public repository without the App: when no installation covers the repository,
  the broker sends clone and fetch requests without a token. Pushes and `gh` still need the App there.
- A repository that was renamed on GitHub must be addressed by its new name.
- Inside `run`, Git reaches `https://github.com/OWNER/REPO` through the broker; there it shows the address
  as `http://github.com/...`, the saved remote does not change. Entries of `NO_PROXY` that cover
  `github.com`, also `*`, do not apply inside `run`; the others stay.
- Git rewrites an address only once. An `insteadOf` rule that turns `git@github.com:` or `gh:` into HTTPS,
  or an address with a user name (`https://user@github.com/...`), therefore does not lead to the broker. Such
  a transfer fails before it reaches GitHub, and a `subyard-github:` line names the likely cause.
- Your own routes stay yours: SSH addresses and rewrites to SSH, a mirror on another host, a proxy set for
  one remote (`remote.NAME.proxy`) and one set for a narrower address than `https://github.com/` do not use the
  broker. Remove such a setting if the repository should go through it.
- Inside `run`, Git reaches the broker over loopback `http`. If you set `GIT_ALLOW_PROTOCOL` or `protocol.*.allow`
  there, include `http`. With `broker-first` and `broker-last`, ordinary Git needs only `subyard-github`.
- Downloads that GitHub redirects to its storage are followed by the broker without credentials and
  only to public addresses. The proxy variables of the owner's environment are not used, so the owner
  host needs direct access to GitHub.

The broker keeps tokens in memory, one for each repository and kind of access, and reuses a token until
five minutes before it expires or until GitHub answers 401. It drops all of them when the App connection changes or is revoked. A transfer has no total
time limit, but one that moves no data for five minutes is ended.
A yard can have 32 GitHub requests in progress. The broker refuses a further one with status 503 and says so;
repeat the command when others have finished. The broker writes one line to its journal for each request that it answers itself with
an error, without paths, queries or content. Errors that GitHub answers are not recorded.

The mode needs a matching client and broker. A client that expects proxy mode never asks an older broker
for a token and tells you to run `yard migrate`; an older client gets no token from a broker in proxy mode.
**A rollback to 0.44.0 or older turns token mode on again**, because that release does not know the setting.
The setting is kept, and proxy mode returns with the next update and `yard migrate`.

## Use and verify access

Use the client wrapper for GitHub CLI commands against a repository available to the App:

```sh
subyard-github status
subyard-github run -- gh repo view owner/repo
subyard-github run -- gh run list -R organization/repo
subyard-github run -- gh api repos/organization/repo/actions/runs
subyard-github run --repo organization/repo -- sh -c 'gh run list'
```

`subyard-github status` reports `{"configured":false}` until protected App settings are installed. No token is minted by this check.

Direct `gh` commands select from `-R`/`--repo`, the repository argument of `gh repo view` or
`gh repo clone`, or a literal `repos/owner/repo/...` API endpoint (also as an
`https://api.github.com/repos/...` URL). Native `repos/{owner}/{repo}/...` placeholders use
the selected `GH_REPO`. Otherwise commands use `GH_REPO`,
then the current checkout's `origin`. SSH origins are used only to identify a repository;
their transport is preserved. Conflicting explicit repository selectors are rejected.
For other programs, aliases, shell scripts or ambiguous targets, pass the wrapper's
`run --repo owner/repo -- COMMAND`. This also sets `GH_REPO` in the child, so nested `gh`
commands use the selected repository. With no target, commands use the configured default
installation. A token serves one installation; run separate wrappers for `gh` commands against
repositories in different installations.

For Git HTTPS, use `subyard-github run -- git clone https://github.com/owner/repo.git` (or
wrap `git fetch` / `git push`). In token mode the wrapper supplies an ephemeral credential helper through the
child process environment, and direct Git commands obtain tokens only through it; they do not mint
an initial `GH_TOKEN`. In both modes each GitHub URL selects its own installation, including
when a command accesses multiple remotes. Pass `run --repo owner/repo` if a Git hook also
needs GitHub CLI authorization. With the default `GITHUB_GIT_MODE=off`, ordinary unwrapped commands keep their existing
authentication. The GitHub CLI auth store is unchanged. The optional mode below owns a separate
Git configuration include. Token requests have no per-call approval or
permission overrides: GitHub App installation permissions determine the accessible
repositories and actions. Repository selection uses
[GitHub's App-authenticated installation lookup](https://docs.github.com/en/rest/apps/apps#get-a-repository-installation-for-the-authenticated-app),
so every repository granted to this App can select its personal or organization installation.
A missing installation or unavailable repository fails without falling back to the default.
Installation lookup and token rejection have separate diagnostics; a successful mint does not
prove an operation's permission. In token mode each token request creates a new token, including when a previous
one is still valid. Those tokens expire after one hour; rerun the wrapper to refresh authorization
for a later command. See [GitHub’s installation-token contract](https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/generating-an-installation-access-token-for-a-github-app). The read-only status surface reports a configured boolean; it does not
expose token material or per-request authorization details.

Use matching owner and guest profile versions for repository routing. A new client fails closed
against an older broker that accepts only empty token requests; it never retries against the
default installation. Existing empty requests retain their default-installation behavior.

`yard -Y default profile disable github` removes the profile wiring and service. Tokens already
issued remain valid until GitHub expiry or [explicit GitHub revocation](https://docs.github.com/en/rest/apps/installations#revoke-an-installation-access-token). The owner service loads the
protected connection for each request, so materializing a new revision takes effect on
the next request without placing credentials in the yard.

For transport failures, inspect `systemctl --user status subyard-github-default.service` on the
owner host. For installed-runtime drift, run `yard migrate` with fresh authorization;
repeat `yard -Y default profile enable github` to resume profile installation when release readiness permits it.
Remote controllers use the same `init` path on the owner; no App credential belongs on the controller.
