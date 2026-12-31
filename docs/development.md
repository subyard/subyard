# Development

Subyard's control-plane engine is a native Linux Go binary. Shell remains the system-adapter and
safety layer, so contributors need both the Go and shell toolchains.

`make build` also builds package-owned native executables declared by profiles
and coding integrations. Outputs remain separate under `.build/profiles/` and
`.build/agents/`; runtime packaging includes both for the selected architecture.
Plain source copies need no Git metadata. Native integration helper bytes bind
assessments: rebuild before planning and obtain a fresh plan after rebuilding.
Observation does not build a missing helper.

The same build also stages normal Go tooling under `.build/runtime/`.
It reuses the runtime packager's complete asset inventory and sealed-image
verification; `.build/runtime/current` selects an immutable versioned stage. The stage's
Go helper must match `.build/yard` exactly. Ordinary source admission uses the Go read-only implementation and needs no Rust executable.
The tooling program never changes which exact release owns a transition.

## Toolchain

`go.mod` is authoritative: the module's minimum language baseline is Go 1.26.0 and its `toolchain`
directive selects Go 1.26.12 for development and CI. A recent Go bootstrap can fetch that toolchain
automatically. CI uses `actions/setup-go` with `go-version-file: go.mod`; it does not carry a second
version constant.

`make lint` checks closed release-transition states and their consumers with golangci-lint
v2.15.0 and its `exhaustive` linter. `make verify` and CI's `verify-go` job
include this gate. The runner downloads checksum-pinned official Linux amd64/arm64
binaries into `.build/tools/`; Go build and module caches remain shared. A fail-closed
`default` branch does not satisfy exhaustiveness when a checkpoint state is added.

On Debian, install the normal build prerequisites with:

```sh
sudo apt-get update
sudo apt-get install -y golang-go gcc make shellcheck jq ripgrep binutils curl ca-certificates systemd python3-websocket nodejs
```

Inside a yard dedicated to Subyard development, enable the `subyard-dev` profile and run `yard
provision subyard-dev` from the owner host. The profile installs the Debian Go bootstrap,
ShellCheck, Go build prerequisites, `pipx` and Node.js 24 with npm from nodejs.org in L1. The direct provision hook's `--rust` option
(and `--check --rust`) explicitly adds experimental Rust tooling. Existing distro Rust is preserved. When Rustup is
missing, its official installer is downloaded and SHA-256 verified, then run as the developer.
Rustup uses Cargo and Rustup
homes beneath that developer's home; its readiness check reads installed toolchains without
downloading them. `go.mod` still selects the exact Go compiler and shared Go caches live under
`/srv/cache`.

The profile publishes absolute `GOCACHE` and `GOMODCACHE` through PAM's
`/etc/environment`, `/etc/profile.d/subyard-dev.sh`, and an `environment.d` file.
New SSH/login shells and IDE/agent command shells that source `/etc/profile` therefore
keep the same caches with a separate application `XDG_CONFIG_HOME`. Future user-manager
processes inherit the same defaults. Provisioning does not restart existing sessions or
services; a system service that does not launch such a shell must pass the cache environment
explicitly. The standard Go user configuration is still written to the developer's
`~/.config/go/env`, independently of the provision caller's XDG settings.
`/etc/profile.d/subyard-dev.sh` also puts `~/.cargo/bin` on the developer's `PATH`.

The profile installs a dev-owned Go cache trim service and system timer, scheduled four times
daily with up to 30 minutes of randomized delay and persistent catch-up. Set
`SUBYARD_GOCACHE_LIMIT` in the profile configuration (default `30G`, positive integer
with optional binary K/M/G/T suffix), then provision again to apply it. Above the
limit, the helper removes oldest entries, including cached executable directories,
toward 80%, retaining entries whose mtime is newer than two hours before trim
started. Go coalesces mtime updates hourly, so this cutoff includes a safety margin
beyond that granularity. Protected entries can keep usage above the target until
a later run; this is a periodic limit, not a hard quota. Root permissions and other filesystems
are preserved. Manual soft cleanup retains its existing behavior.

A separate dev-owned service and timer on the same schedule trims Cargo target directories.
Set `SUBYARD_CARGO_TARGET_LIMIT` the same way (default `30G`). The helper finds directories
tagged by Cargo's `CACHEDIR.TAG` below `/srv/workspaces` and `/srv/cache/cargo-build`, at most
six levels deep, without following links or crossing filesystems. A unit is one profile
directory (`<target>/[<triple>/]<profile>`) holding a Cargo lock file. Above the limit it
empties the oldest units toward 80%, keeping the lock files. It takes Cargo's own build
locks without waiting and skips busy units, units changed within two hours before the run,
and units that change during it. Other target contents count toward the limit but are kept.
Cargo cleans its registry and Git caches itself (`cache.auto-clean-frequency`). The profile
leaves `CARGO_INCREMENTAL`, debuginfo and other compiler settings alone so that each
project's `Cargo.toml` stays in charge. A rollback to a release without this helper leaves
the timer installed and running, which is harmless.

A second dev-owned daily timer runs the shared run-root helper `dev/test-run-temp.py`; the
profile ships a byte copy that its host-free test keeps identical. It removes only unlocked
run roots in `/tmp` with valid receipts that were created more than seven days ago; it
touches nothing else in `/tmp`.

For new ad-hoc checks, inherit these shared roots even when isolating HOME or XDG. Do not
copy a previous attempt's Go caches beside evidence or install a new toolchain per run.
Cold-cache capacity checks and fixtures with a separate UID keep their intentional isolation.
Old frozen runners retain their recorded settings.

Debian 13 currently ships an older bootstrap Go than the Incus client requires. That is acceptable
for source development because Go follows the module's `toolchain` directive. Confirm the selected
compiler with `go version` after the first build. The `github.com/lxc/incus/v7` v7.6.0
client requires Go 1.26.9 or newer; it does not change the daemon release line.
The daemon minimum is 6.0.6: it remains supported, is never refused for its version and
is not upgraded automatically. The recommended and tested version is 6.0.7, used by
disposable test fixtures. Distributions below the minimum install from Zabbly LTS-6.0,
which serves the latest 6.0.x. After an upgrade from Incus 6.0 to 7 with running yards, reboot
the host: proxy processes of the old version can keep the yards' host ports.
Incus v6 audit exemptions were removed with the client migration; see the
[dependency audit policy](testing.md#static-checks-and-dependency-audits).

Profiles whose services start after the guest agent should declare the optional
[`startup_readiness` hook](control-plane.md#profile-extensions) in `profile.json`.
Its read-only response must distinguish transient startup from stable repairable drift;
keep its implementation and tests in the owning profile. See the
[profile startup contract](control-plane.md#profile-startup-readiness).

## Downloads in product scripts

Host and guest scripts download only through `subyard_download_https_atomic` in
`scripts/lib/download.sh`; its header describes the options and exit codes. Pass the checksum when it is
known: only then can a large file continue after a stall. A profile hook gets the helper as `download.sh`
beside it, and an agent hook gets it in front of its own text. `dev/lint-downloads.py`, part of
`make lint`, refuses another `curl` or `wget` call and lists the exceptions with their reasons.

## Pull requests

PR conventions live in the [development workflow](../.agents/skills/subyard-dev-flow/SKILL.md#pull-requests).
The PR statistics block comes from the dev-flow skill's `scripts/pr-stats.py`; `dev/pr-areas` maps paths to code areas.
For a behavior-preserving refactor slice, `make litdiff-check LITDIFF_BASE=REF` (or
`python3 dev/litdiff.py --base REF`) lists the Go string literals of non-test code whose count
changed across `internal/cli` and the packages its code moves into, so a moved literal counts as
unchanged; its host-free test is `bash tests/litdiff.sh`. CI runs it for pull requests labelled
`refactor`; the label counts from the next push after it is added. Such a slice also keeps the
`CLI.Run` and RPC goldens in `internal/cli/testdata/` unchanged;
`go test ./internal/cli -run TestGolden -update` rewrites them for an intended behavior change.
These golden tests skip on a host with the `incus-admin` group, whose host lock they would read;
CI runs them.

Repository settings the workflow expects:

- a branch ruleset on the default branch and `release/**`: pull request required (0 approvals),
  required status checks `verify`, `compatibility` and `native-engine-arm64` without "require
  branches to be up to date", "Do not require status checks on creation" enabled, force pushes
  and deletions blocked, no bypass for the GitHub App;
- "Require review from Code Owners" in that ruleset: a pull request that changes a path in
  [CODEOWNERS](../.github/CODEOWNERS) merges only after the owner's approving review;
- merge options: squash merging only, squash commit message "Pull request title", auto-merge
  allowed, head branches deleted after merge, merge queue disabled.

Without required checks, `gh pr merge --auto` merges immediately.

## Yard RPC contract revisions

`api/yard-rpc/revisions/revisions.json` pins the tree digest (SHA-256 of the sorted
`sha256sum` listing) and lists the releases of each Yard RPC v1 contract revision
on its own line. Only the latest revision can be unreleased.
`api/yard-rpc/revisions/released/` holds the contract of the latest released
revision. After any change under
`api/yard-rpc/v1/`, including its README, run
`python3 dev/rpc-contract-revision.py pin`. It opens the next revision if needed,
sets `since` and `deprecated` for new entries and deprecations, and regenerates
the Go vocabulary. The one-line pin makes concurrent changes to the same revision
conflict. After resolving the conflict, rerun `pin` on the combined tree.
`make rpc-vocabulary-check` rejects stale generated files.

`TestYardRPCContractRevisions` enforces additive vocabulary changes and keeps
released schema files. It validates fixtures from the latest released snapshot
against the current schemas, including request parameters against
`methods.schema.json`. It validates current response and event fixtures against
the latest released schemas after dropping unknown members. The current and
latest released plan request fixtures must reach operation preparation.
Review changes to the meaning of schemas and method parameters.

After publication, [freeze the published version](reference/release-publication.md#agent-release-workflow).
CI runs `python3 dev/rpc-contract-revision.py verify --fetch origin`. It checks the
latest snapshot against its pin and release tags, fetching any missing tags for
that revision. It checks every pin's digest format and requires a recorded
revision for every published baseline since 0.34.0. It compares older pins with
their tags when those tags are available locally. To recover an older snapshot, use
`git archive vX.Y.Z api/yard-rpc/v1` with a release listed on its revision's line.

## Build and test

`make cli-docs` builds the current CLI under `.build/cli-docs/` and regenerates [the command
reference](cli-reference.md) from its actual public command help and `config/commands.registry` from
`internal/command/table.go`; it does not republish `.build/yard` or `.build/runtime/current`. `make
cli-docs-check` verifies that the checked-in reference and registry are current, and CI runs this
check. Generation uses a temporary home and public configuration, without operator settings.

```sh
make build
make verify
```

`make build` writes the ignored developer candidate `.build/yard` atomically and builds declared
profile binaries under `.build/profiles/<name>/`. It also publishes the complete Go tooling
runtime under `.build/runtime/current`. `make test` and `make verify` stage a source-compatible test version before Go consumers;
targeted source-repair tests require `make build VERSION=0.42.0-test` first. A delivery gate may instead supply its
once-built normal runtime through `SUBYARD_SOURCE_QUERY_TOOLING_ROOT`.
These fixtures check the runtime version before creating any directory and normally use
test-owned temporary storage. Set `SUBYARD_KEEP_FAILED=1` to keep a failed test's detached
`/tmp/subyard-current-source-*` root for diagnosis; the test log names its path.
`make verify` runs core and profile host-free
checks together. Packaging builds the same declared binaries for the target architecture, excluding
profile Go sources and test directories from runtime bundles. Packaging enumerates current public
files using the repository ignore rules, including uncommitted and untracked public inputs; it also
works from a plain source copy without a Git index. The source-tree
`bin/yard` launcher uses that explicit candidate and never compiles or downloads a toolchain at
runtime. Production does not use the source checkout:

```sh
curl -fsSL --proto '=https' --tlsv1.2 \
  https://github.com/Subyard/Subyard/releases/latest/download/subyard-install.sh | bash
exec "$SHELL" -l
```

This requires `curl`, `sha256sum`, `tar`, `gzip`, Python 3, and `flock`; it asks once before changing the host,
links `~/.local/bin/{yard,sy}` to the verified runtime, and configures login PATH and completion.
The standalone runtime installer also uses Python 3 and `flock` to retain installation ownership
and serialize publication with setup, updates, and full uninstall.

`make package VERSION=<version>` writes amd64 or arm64 Linux engine artifacts and a complete
`subyard-<version>-linux-<arch>.tar.gz` runtime under `.build/release/`, each with a detached SHA-256,
compatibility manifest and provenance. It also writes the
[Yard RPC contract](../api/yard-rpc/v1/README.md) as `subyard-<version>-yard-rpc-v1.tar.gz` with a
detached SHA-256. Runtime releases use the
[prepare → accept → publish flow](reference/release-publication.md). CI builds the exact assets
and publication verifies the immutable release. With a schema version 2 catalog, each release lane
runs at its [declared placement tier](reference/release-publication.md#release-levels) or stronger,
and a full release uses VMs for every physical check except the
[`CI_HOSTED_RUNNER` checks](reference/release-publication.md#hosted-release-checks),
which run on the hosted runner. Release smoke runs on three VM images, and
eligible VM checks run through Release VM checks on GitHub-hosted runners.
Local VM checks use slots 1–4 by default.
Use `--slots slot-2,slot-4` for an exact set or `--slot-count 2` for the first two slots.
[Live external checks](reference/release-publication.md#external-checks) are optional. `yard update`
verifies all release inputs, applies the candidate's migration registry, publishes an immutable
release directory and atomically rotates
`current`/`previous`. See [release migrations](control-plane.md#release-migrations) for the runtime
contract and [real-host acceptance](real-host-acceptance.md) for its test lane. First install and
runtime execution require no Go or source checkout; interrupted or incompatible releases cannot
replace the working runtime. Source installations before v0.11.0 require verified full uninstall and a separate clean installation;
the bootstrap refuses before first runtime publication. Retained anchor-series journals continue
through their exact sealed owner and keep its original assets and evidence. See the
[legacy support policy](reference/legacy-migration-support.md).

Profile provisioning keeps downloads and temporary files in operation-owned disk scratch under
`/var/lib/subyard/profile-operation-v4`. A private temporary mount catches direct
`/tmp`, `/var/tmp` and `/dev/shm` writes. One operation runs per guest;
completion removes scratch, and the next invocation removes leftovers with a valid
durable ownership receipt after SIGKILL or reboot. Incomplete initialization or
ambiguous ownership is preserved and refused for inspection.
The operation needs Linux mount/PID namespace support and verified disk storage.

Profile extraction uses the same lifecycle in guest disk storage under
`/var/lib/subyard/profile-operation-v4`, with one operation per guest. Controller stderr
is drained with a 64 KiB capture limit. An optional profile `provision-tmp-paths`
file lists exact existing temporary directories needed by migration hooks; symlinks
are refused. Other temporary files remain private. The original guest `/proc` stays
visible for guards that inspect existing workloads.
Version 4 receipts bind opened filesystem IDs and inodes across reboot; live descriptor/path
checks still bind device IDs and inodes. Filesystems without a usable filesystem ID refuse.
The previous v3 directory remains a coordination bridge: both versions share its lock, and an
exactly authenticated v3 receipt mirrors the worker's durable active-process identity. Its data
is never cleared by v4. A valid v3 receipt whose device identity changed is preserved unchanged;
v4 uses its independently owned directory without adopting the old data. Old helpers remain
usable when their original v3 ownership checks pass. No receipt is reset to repair ambiguous
ownership, and incomplete initialization remains a refusal.
Hooks that call `systemctl` need the guest's existing system bus; the worker sets
the [documented `SYSTEMCTL_FORCE_BUS=1` route](https://github.com/systemd/systemd/blob/v257.13/docs/ENVIRONMENT.md)
across the PID namespace, preserving
existing bus addresses. This does not install or start a bus.
Descendant cleanup covers spawned processes, including detached sessions; intentional work requested through
external daemons retains those daemons' lifecycle. No per-operation RAM, byte or
inode quota is imposed; the existing yard RAM boundary still applies.

After activation or rollback and configuration refresh, `yard update` reinspects the exact selected
release without fetching another version. Its final human-readable summary reports readiness and
the active and previous releases, with blockers and next steps when needed. An unsuccessful final
check exits nonzero and records a failed update; `yard update --check` prints indented JSON; add `--json` for compact machine output.

If the protected transition requires repair of the active release, `yard update` first repairs that
release and ends the invocation before checking for a newer version. Its preview and final result
identify the repair explicitly; after a successful repair, run `yard update` again to check for and
install a newer release.

Structured update history is durable outside the installed runtime. Each committed activation or rollback,
plus direct preparation failures and declined confirmations, records a structured attempt under
`$SUBYARD_HOME/logs/updates`; the newest 30 attempts are retained. `yard logs --updates [-n N]`
shows their phase progression, verified source and target versions when available, and safe terminal
status codes. It deliberately excludes installer output, error text, environment values, and recovery
journal JSON; detailed diagnostics remain on the invoking console. `yard logs --audit [-n N]` reads
the host command audit log across the current file and five 1 MiB rotations. Both local viewers work
without a usable yard configuration or Incus, as does the viewer of
[failed init and provision runs](control-plane.md#output-of-failed-runs), while an explicit `-Y`
selector preserves ordinary owner routing. `yard logs` without a selector continues to show the selected yard's runtime log.

Verify a built candidate with the unmodified supported updater before release:

```sh
python3 dev/verify-release-upgrades.py --release-dir .build/release --version <candidate-version>
```

Build those assets from the current public worktree with `dev/package-engine.sh`, using the
same version and output directory supplied to the verifier. Its pinned historical inputs are
self-contained; earlier temporary fixture directories are unnecessary. A pass on a published
baseline does not establish acceptance of a dirty or untracked current candidate.

Small contracts precede that full gate. `tests/agent-skills.sh` and `tests/release-candidate.sh`
cover delivery and the actual wrapper's strict transport. Native source-inventory parity and
prepared-source tests remain in `internal/adapters/reconcileruntime`;
`TestHistoryReadinessContract` in `internal/testkit/cmd/empty-incus` connects the actual public
readiness producer to its nonexecuting migration-history consumer. The package-local
`config/skills/package.py` owns Python inventory and canonical transport modes: directories
`0700`, regular files `0600`, independent of checkout, private installed or frozen `0500`
source modes. Native Go admission keeps its independent inventory.

`TestEvidenceOracleContract` in `internal/releasetransition` connects real POSIX writer cuts
to the Python compatibility oracle through a bounded process handshake. Published evidence
retains its complete identity. A captured `.pending` file may complete only at its allowed
journal step/checkpoint destination with its inode, mode and prefix preserved; successful
retry removes staging. The normal transition validator still proves the full record's content.
These local contracts complement the complete packaged compatibility gate below. Native ARM
acceptance remains a CI result; cross-building does not establish it.

This Linux check needs Python 3 and Go for its empty-instance Incus API fixture.
It runs the checksum-pinned v0.36.0 caller through read-only update inspection and
an update to the packaged candidate, requiring completed transition state and
unchanged retained settings and data. `--baseline-dir` reuses verified official assets.
All mutable fixtures remain under `/tmp`; CI caches pinned downloads.

Published release tests install versions from the v0.36.0 update anchor, plus v0.35.0 for the
Periodic refusal check. Earlier migration,
rollback and original-owner process corpora remain frozen in the v0.28.0 tag.
Current Go tests retain V2 journal, checkpoint, frozen projection, evidence and
recovery reader contracts. The published-upgrade lanes from the anchor, the hop and later releases cover the
installed transition on disposable VMs. The host-free verifier does not claim those
physical contracts.

Before preparing fixtures, the verifier compares available `/tmp` bytes and inodes with the
selected archives' known unpacked lower bound. Unknown downloads, build overhead and total peak
remain explicit; passing that floor neither reserves capacity nor proves enough space.

The packaged bootstrap supports pinned staging without loading broken configuration:

```sh
bash subyard-install.sh --publish-only --version <chosen-version>
```

It uses the normal download/checksum/manifest/provenance verification and reports the exact immutable
candidate identity and path, then stops before activation, stable links, shell setup or source changes.
Invoke that candidate's `bin/yard` for explicit supported source repair. Staging is preparation, not
installation or release readiness; it cannot retroactively upgrade retained caller capabilities.
Publishing or operator installation requires the separate delivery authorization.

Future persistent schema changes must retain a compatible reader or provide a typed migration and
capability boundary. Keep generalized alias authoring safety and actual released-caller regressions
for both completed history and retained unfinished history; rebuilding an old binary is insufficient.

The [legacy migration support policy](reference/legacy-migration-support.md) requires installed
v0.36.0 or newer for direct update, which is also the oldest rollback target. Sources from v0.11.0
to below v0.36.0 first run the chain of published releases that the refusal prints. Earlier sources retain the
full-uninstall route. Exact unfinished transitions retain their original owner and bindings.

Choose local checks with the [dev-flow](https://github.com/Dmitry-Borodin/dev-flow) check kinds and the Subyard parameters in
[Subyard dev-flow](../.agents/skills/subyard-dev-flow/SKILL.md#choose-checks-by-risk).
`./tests/run.sh` is the full unprivileged suite. It runs formatting, vet, race-enabled Go tests, a
short fuzz smoke, the static binary build, and all Bash unit/contract/integration tests. It
requires the `systemd-analyze` binary for unprivileged unit parsing, but does not require root, a
running systemd manager/PID 1, the host Incus socket, real credentials, SSH peers, or external
services.

CI additionally installs `openssh-server`, downloads the pinned age/SOPS artifacts through the
checksum-verifying project installer, and runs the temporary loopback contracts under
`tests/real-host/`. Those tests use synthetic payloads and an ephemeral non-system sshd; dedicated
container/VM and two-owner-host acceptance run separately. The commands are
`dev/e2e/p0-acceptance.sh --slot N` for release smoke and `--lane full` for the full matrix;
their selection criteria live in the skill.

Live platform and release acceptance run in disposable E2E environments, including VMs. The
Release VM checks workflow runs eligible release checks on GitHub-hosted runners. See
[real-host acceptance](real-host-acceptance.md).

On a trusted KVM-capable host, the two-instance portion can run in an opt-in container yard through
[`yard test-vms`](test-vms.md). Its lifecycle, lease fencing and heartbeat expiry are covered host-free by
`tests/test-vms.sh`; actual VM boot and SSH remain an E2E VM gate.
