# Testing changes

Choose checks with the dev-flow skill and [Subyard dev-flow](../.agents/skills/subyard-dev-flow/SKILL.md#choose-checks-by-risk).
This guide documents how to run checks and interpret their evidence.

## Reading map by task type

Read only the sections needed for the task. Combine rows when more than one applies.
Test selection still follows the skill's risk-based policy.

| Task | Read |
| --- | --- |
| Documentation, formatting, or mechanical changes with unchanged behavior | No testing-guide or VM-guide sections are required; inspect the diff and use relevant syntax, link, or format validation. |
| Behavior changes, new tests | [Keep tests proportional](#keep-tests-proportional), the affected row in [Coverage ownership](#coverage-ownership), and [Run the core checks](#run-the-core-checks). |
| Long checks or observer work | [Execution and reporting principles](#execution-and-reporting-principles), including only your client's [Codex mechanics](#codex-mechanics) or [Claude Code mechanics](#claude-code-mechanics). |
| VM checks | [Running tests](test-vms.md#running-tests), [Test lanes and gates](test-vms.md#test-lanes-and-gates), and [Fixture preflight](test-vms.md#fixture-preflight). |
| Release preparation, acceptance, or publication | [Release publication](reference/release-publication.md), including the [agent release workflow](reference/release-publication.md#agent-release-workflow). |
| Test-VM pool setup, capacity, or client availability | [Pool facts for agents](test-vms.md#pool-facts-for-agents) and the [subyard-test-vms skill](../config/profiles/test-vms-client/skills/subyard-test-vms/SKILL.md). |

## Static checks and dependency audits

`make lint` runs golangci-lint with a curated gosec rule set over the Go code in `cmd`, `internal`,
`config`, and `keyanswer`, actionlint (including ShellCheck on workflow `run:` blocks),
offline zizmor over `.github/workflows`, Ruff's `F` rules over every tracked Python file, and
`make testing-docs-check` for the generated coverage tables.
Zizmor runs its regular audit plus medium and high severity auditor findings, including
references to secrets from jobs without an environment.
`make verify` and CI's `verify-go` job include this gate. The pinned official Linux amd64/arm64
tools are downloaded with SHA-256 verification and cached in `.build/tools`.
Run `bash dev/lint-workflows.sh` or `bash dev/lint-python.sh` for a focused check;
workflow linting requires ShellCheck on PATH.

## Required CI checks

Core CI runs `verify`, `compatibility` and `native-engine-arm64` on pull request opens, reopens
and head updates. GitHub evaluates the checks for the current PR revision, using the test merge
commit when available. Each new PR run cancels older CI for that PR. Scheduled CI checks
`master` daily at 02:13 and 10:13 UTC. Core CI also runs on pushes to `release/**`, including
branch creation, and supports manual dispatch. The workflow retains its `merge_group` trigger.
Merge group, push, scheduled and manual runs each use a unique concurrency group.
A PR sourced from a release branch can receive both a push and a pull request run.
Periodic E2E probes on `ci-probe/**` use their own push trigger.

The `verify` check requires success from `verify-go`, `verify-shell` and `verify-profiles`.
Each job builds its own runtime. The Go and shell jobs use `./tests/run.sh --go` or
`./tests/run.sh --shell` to select their checks. `verify-shell` is a matrix of parallel parts, each
running `--part I/N`; the `verify` check needs every part. The runner assigns each shell check of
the suite manifests to exactly one part, so a new test needs no other registration.
[`shell-seconds.txt`](../tests/suites/shell-seconds.txt) holds measured durations that only balance
the parts; refresh it from CI logs when one part runs clearly longer. Part 1 also runs the syntax,
preflight and manifest checks, ShellCheck and the adapter contracts. The profiles job runs
profile permission checks before its build and runs the full profile suites including the
installer prerequisite. Local verification uses the full `make verify` entrypoint; Release
preparation runs the same checks once across its parallel host-free parts.

The Security workflow runs Gitleaks over the full history of the checked-out commit: on pull
requests that is the merge result, on pushes to `master` and `release/**` the branch.
`bash dev/check-secrets.sh` needs `jq` and scans the history reachable from the current commit in
a full local checkout. Pass a revision range to scope the scan. The script prints fingerprints
with secret values redacted.

Add exceptions to `.gitleaksignore` only for confirmed false positives, with a reason. Drop the
commit SHA from the reported fingerprint to use `path:rule:line`. This form survives squash
merges and also suppresses a different finding at the same path, rule and line in a later commit.
When lines move, add the new entry and keep the old one: older commits still have the old line.

## Dependency audits

The Security workflow also runs GitHub's dependency review on pull requests. It fails on new
dependencies with known vulnerabilities reported by GitHub's dependency graph.

`herdr-mod-copy-check.yml` compares the Herdr Grouped Spaces schema pinned on Subyard's
default branch with the mod's `master` every Monday at 05:37 UTC and on manual dispatch.
It opens or updates a drift issue when the SHA-256 hashes differ and closes it when they match;
a failed check also reports in the same issue.

Dependency audits use current vulnerability databases separately from `make lint`/`make verify`.
`dependency-audit.yml` runs daily at 04:47 UTC, on manual dispatch, and on pushes changing
Go module files or the audit workflow. Run `bash dev/audit-go.sh` locally to audit Go dependencies.
Go audits block on every symbol-reachable ID outside
[`dev/govulncheck-allowlist.json`](../dev/govulncheck-allowlist.json), matching govulncheck's
default symbol-level policy: these are the called findings that make govulncheck's own text
mode exit 3. Module/package-only findings are shown but do not fail the job or require exemptions.
Analyzer, installation, malformed policy/report and invalid review-date
errors also fail. Every allowlist entry needs an `id`, a nonempty `reason` explaining why the
finding is accepted for Subyard's actual use, and a `review_by` date in `YYYY-MM-DD` form.
The date remains valid through that UTC day; every expired entry fails, even if its ID no longer
appears in the scan. Expiry alone turns the scheduled audit red the next UTC day without any code
change, so review and renew entries before their date. All unlisted IDs and independent policy errors are reported in stable order.
Allowlist IDs without a symbol finding in the scan produce warnings in stable order in the output
and step summary; these warnings alone do not fail the job.

Before adding or renewing an entry, run the pinned tool with `-show traces ./...`, inspect the
upstream advisory and the Subyard call sites, and check for a compatible fixed dependency.
The tool is cached as `.build/tools/govulncheck-1.1.4-$(go env GOVERSION)` after an audit run.
Document the affected path and why it is not exercised (or the accepted risk) in the reason;
set review no more than 92 days after the UTC run date; later dates fail the gate.
Remove entries when fixed or no longer needed.
Subyard uses the `github.com/lxc/incus/v7` client at v7.6.0; the former 24 Incus v6
allowlist entries have been removed. Client dependency audits do not cover the separately
installed daemon. The daemon minimum is 6.0.6: it remains supported, is never refused
for its version and is not upgraded automatically. The recommended and tested version
is 6.0.7. Distributions below the minimum install from Zabbly LTS-6.0, which serves the
latest 6.0.x. Disposable VM fixtures require at least 6.0.7; compatibility lanes exercise
the v7 client against that LTS daemon, rather than an Incus 7 daemon.
Run `TMPDIR=/tmp bash tests/lint-tools.sh` for the host-free policy and audit integration tests;
the core contract suite already includes this check.

CI publishes the full Go report and policy result in the job log; its step summary is
capped at 900000 bytes, with a truncation notice pointing to the full job log.
These checks need network access; tool downloads and
Go build/module caches are reused without adding tool dependencies to `go.mod`.

## Keep tests proportional

Use the skill's [risk-based selection policy](../.agents/skills/subyard-dev-flow/SKILL.md#choose-checks-by-risk)
for both adding tests and choosing which existing checks to run.

Rules for a new test:

1. Assert the result at the package's public boundary: files, exit code, refusal, question, or no
   change.
2. Do not test what a type, constructor, generator or linter already guarantees.
3. Each behavior has one owning level. Testing it at a second level needs a stated reason.
4. Name the product change that would make the test fail. If you cannot, do not add the test.
5. Do not assert source text, extracted functions or copies of constants, except in an explicit
   source-level contract. Pin refusal text only at `CLI.Run`, in `--check --json` and in contract
   fixtures; package tests use `errors.Is`, `errors.As` or the refusal code.
6. Tests of the test tooling cover only the honesty of its verdict, such as exit codes, candidate
   identity and lease cleanup, not its wording.
7. Put scale and combination matrices on pure functions; run one representative case with real
   processes.
8. Build the smallest environment that shows the behavior. Load the shipped configuration only to
   test that configuration.
9. Wait for an event, not for time: a delay of the process under test must not change the result.
   A limit that only ends a hang is 10 seconds or more. A limit that proves a product bound stays
   below the wrong result it must catch.

A fixture must not repeat a product command until it succeeds. Fix nondeterminism in the
product and assert the first invocation's result. Bounded waits for observable conditions
(such as a file, listener, or reboot completion) remain appropriate; they must not hide a
failed mutation by submitting another command.

Use `testkit.WriteFile` for exact file modes and `testkit.TempDir` for private
fixture roots. Shell/Python fixtures can use `install -m`, `chmod` on fixture inputs,
or `tempfile.TemporaryDirectory`. Keep raw creation calls when creation is the operation
under test; do not chmod its outputs to make an assertion pass.

`internal/cli` tests build their environment with `newFixture` in
[`fixture_test.go`](../internal/cli/fixture_test.go). `withCheckoutConfig()` makes `Root` a
fixture-owned copy of the checkout's tracked `bin/`, `completions/`, `config/` and `scripts/`
files, without links, `.git` or `private/`, and loads the shipped config from it; tests that
read other checkout files for reference use `repositoryRoot` read-only. The homes are fixed when
the fixture is built: `withEnv` and `withoutEnv` refuse the home, config and `PATH` settings,
so a test that needs another home passes `Options.Environment`. `Write` accepts a path below
`Root` or below the fixture's own directories. `withCommands` replaces external tools with
[`testkit.ExecFake`](../internal/testkit/execfake.go) shims that use only shell builtins: assert
their argv with `AssertCalls`; an unexpected call exits 127 and fails the test at cleanup. Create
the fixture before anything whose cleanup can still call a fake tool, because cleanups run in
reverse order.

A slice that moves tests onto the fixture keeps every assertion statement byte-identical: assign
the old local names from the fixture (`root, environment := fixture.Root, fixture.Environment`)
instead of renaming them. The only assertion changes allowed are removing the `New` error check
and the error checks of setup the fixture now does, and turning a stub-log compare into
`AssertCalls`.

The normal host-free entrypoints (`make test`, `make verify`, `./tests/run.sh`,
`bash dev/test-profiles.sh` and each profile's `tests/run.sh`) use baseline umask `0022`,
including their Shell/Python checks. This changes only the runner's process and children.
Live `dev/test-profiles.sh --e2e` keeps the caller's environment and mask.

Core permission checks run before builds and Go suites through
[`tests/suites/preflight.list`](../tests/suites/preflight.list). Profile runners own their
permission checks. Telemetry runs its permission matrix before its remaining producer checks
and uses the same collector build for both.

`./tests/run.sh` and `dev/test-profiles.sh` build the engine `.build/yard` once and export it as
`SUBYARD_TEST_BUILD_ENGINE`. A check that runs the source launcher reuses that engine and builds
its own in scratch when run standalone.

[`permission-umasks.sh`](../tests/helpers/permission-umasks.sh) runs only the supplied short
Shell/Python checks under `0022`, `0002` and `0077` in separate processes. It prints each
actual mask and selection. It rejects empty/missing selections; Python unittest modules
must contain cases and finish without failures or skips. A renamed/deleted module or an
empty module fails before expensive checks. Run one owning regression directly, for example:

```sh
bash config/profiles/telemetry/tests/permissions.sh
bash tests/agent-skills.sh
```

| Contract | Existing owner and selected coverage | Remaining baseline coverage |
| --- | --- | --- |
| Private root and durable private files, exact `0700`/`0600`, idempotent replacement | Telemetry `records-test.py` (9 cases), `resources-test.py` (26 cases): real record emission and missing-root `request → held`, durable intent retry | Launcher admission and guest initialization remain in the normal Telemetry suite |
| Public `0644`/`0755`, private receipt, replacement/repair and unsafe existing objects retained | Shared synthetic `config/skills/tests/delivery-test.py` (17 cases) and `guest-facts-test.py` (19 cases), checked under all three masks | Full packaging and installer contracts remain in core |
| Unsafe mode, owner, symlink and hardlink refusal | Existing owning Go permission selections and profile suites; selected shared delivery and Telemetry cases retain their refusals | Explicitly prepared unsafe fixtures retain full-suite assertions; a matrix is not a replacement for these |

The two Telemetry modules are a small selection from its full suite (35 cases per mask);
keeping these modules together preserves their existing fixtures without another case registry.
The shared skill delivery and guest-facts modules use three-mask coverage. Neither selection repeats
later in the same normal run. Together these checks normally take seconds, without installed
services, credentials or VM allocation.

Telemetry's `records.private_directory` guarantees and validates only its leaf. Its parents
must already satisfy their owning contract; recursive `mkdir` does not guarantee private
intermediate directories and never repairs unsafe existing parents. The real correlation
regression starts with an absent data root: `request` initializes it before `held` creates
nested sources/intents. Isolated held fixtures must explicitly provide the private data root.

The full core Go race suite runs uncached once under `0022`. Its explicit file-creation
selection in [`tests/run.sh`](../tests/run.sh) repeats only under `0002` and `0077`, preserving
private persistence and public output checks. The existing
[`go-permission-umasks.sh`](../tests/helpers/go-permission-umasks.sh) validates every selected
test name; update that selection when renaming a case or adding a distinct creation boundary.
Profile settings/descriptor Go checks run once under `0022` through `profile-go.sh`.
The GitHub profile repeats only its explicit broker protected-file checks under the extra masks.
Baseline runners do not wrap the selected-matrix children, so they cannot overwrite those masks.

## Coverage ownership

The GitHub owning release-activation fixture checks an authentic published predecessor upgrade,
delivery/restart interruption and fresh-consent retry on a synthetic successor, loaded broker/client identities, core helper
delivery, differing local profile selections, stopped-yard deferred convergence and retained data.
It also checks supported rollback between two compatible packaged fixture versions. The second
version contains explicit broker/skill/preview fixture deltas; it is synthetic compatibility evidence. Run its local `--preflight` before allocating a VM,
then provide the frozen public candidate bundle and SHA-256 to
`config/profiles/github/tests/e2e/release-activation.sh --slot N` as described in the VM guide.
The candidate identity comes from its verified frozen metadata; the predecessor uses the
`0.36.0` anchor TSV pin, with GitHub selected in the live yard and off in the named yard.
Periodic E2E schedules `profile:github/release-activation` on Debian 13; name it in a dispatch to
run it on another image.
This focused lane does not replace release publication or external GitHub-account acceptance.

Logical matrices belong to their unit or local integration owner. Physical E2E keeps
installed-runtime, real Incus/systemd, routing, reboot and retained-data evidence.
Choose the owning packages, scripts and lanes below by the changed contract, rather
than repeating their logical matrices in P0.

Published-release tests start at **v0.36.0**, the update anchor. No host-free compatibility job or release acceptance fixture
installs an older release. Periodic E2E installs one, v0.35.0 (`published:0.35.0`), to check that its launcher is refused with the hop command; synthetic state and frozen format/ownership contracts still cover its readers.

The published-baseline matrix defaults to no coding integrations. Its optional agent selection
(`published-upgrade.sh VERSION all`, or a quoted selection) exercises the published release's real
init before update, including structured configuration evidence and raw Codex rules when selected.
Every lane runs all agents. `vm:p0-power-systemd` checks that an update from v0.36.0 leaves yard network isolation
off on a host where it was never on; so does a run with a profile's rollback scenario, today
`profile:telemetry/published-rollback`.
The hop lane, v0.42.0, splits a retained combined Codex policy and repairs a removed materialized artifact with every release source unusable. The anchor lane, v0.36.0, keeps an
authored host Codex rules override through update, rollback and the update after it (`config
status`/`apply --all-local`). It kills the update after its rollback once the
candidate is active, stops the yard and finishes the same journal with a plain `yard update` while
the yard stays stopped. It then starts the yard, which is not Ready, and the next update repairs it.
Every lane makes the rollback round trip; a baseline at or below a declared refusing boundary (any
component but `agents`) would instead expect `yard update --rollback` to name every such boundary and
refuse without changing the runtime links.
Run selected agent
jobs at the ownership, manifest and provisioning boundaries described in the VM guide.

Bootstrap checks runtime ownership before interpreting checkout markers. Another runtime gets
`--runtime-root` guidance; only a dispatcher or valid pending recovery is classified as legacy.
A native-only checkout gets neutral guidance. The diagnostic environment value
`SUBYARD_SOURCE_INGRESS_V1_CLASS=legacy` accompanies its descriptor; it grants no authority.

Run `make testing-docs` after changing the [check declarations](reference/release-publication.md#acceptance-collector)
or the [coverage notes](testing-coverage.json). The generated tables use the declared check IDs,
including the Periodic aliases for split P0 lanes.

<!-- BEGIN generated coverage-ownership -->
| Contract | Owning unit checks | Local integration | Physical gate | Trigger |
| --- | --- | --- | --- | --- |
| Read-only installation check | `go:application`: `TestConformance*` golden JSON/text and contract errors; owning release, host, credential, config, project-store and journal inspection checks; `go:adapters/hostruntime`: `TestHostCheckPreflightGoldenAndInspection` pins `check --host` output | `go:cli`: `TestInstallationCheck*` with non-writable homes and every independent finding, admission and usage cases | `p0:peer`: `yard check --json` is `ok` on the clean release install | `yard check`, its owners or `check --host` changes |
| Incus AppArmor capability and nested Docker compatibility | `go:adapters/reconcileruntime`: `TestAppArmor*` | `tests/create-subyard-docker-apparmor.sh`: shell probe failure, exact mask (`/dev/null`, or an empty data-root file only on a host inside a user namespace) and restored-state convergence | Periodic-only `vm:incus-apparmor-probe`: installed candidate, real Incus/systemd transitions, failed probes preserve Docker and runtime, override restoration and teardown | AppArmor/nested Docker handling in `scripts/01-install-incus.sh`, `scripts/03-create-subyard.sh`, or AppArmor-related reconciliation in `internal/adapters/reconcileruntime/{apparmor.go,runtime.go}` |
| Yard KVM device ownership | `go:adapters/reconcileruntime`: `TestInstanceProbeOwnsVolumeAndNestedBoundary`; `go:adapters/securityruntime`: `TestSecurityRuntimeChecksKVMDeviceOwners`; `go:application/setup`: `TestInitPlanDisclosesRouteMountRemoval` | `tests/create-subyard-limits.sh`: a running container detaches the profile device, then the core `kvm` device, without a restart, re-attaches the profile device with its exact settings and repeats the stage after an interrupted detach | `periodic:operator-extras-upgrade`: core `kvm` of the published anchor detached on the candidate, and an `android` yard keeps `yx-dev-kvm` and opens `/dev/kvm` after its core `kvm` goes, both without a restart; `profile:android/full`: emulator on the profile device alone; `p0:real-incus`: nested `kvm` kept | `/dev/kvm` handling in `scripts/03-create-subyard.sh`, the instance probe, or the `yard security` device owners |
| Cache cleanup and project-preserving recreation | `go:cli`: soft and hard cleanup contracts | Cleanup assessment, registry round-trip, and interruption checkpoint tests | Periodic-only `periodic:cleanup-acceptance`: named and default containers, subyard-dev cache removal and Go rebuild, interrupted hard cleanup and recreation preserving projects, registrations, and power intent | Cleanup policies, recovery, or cache declarations |
| Operator terminal ownership of sudo | `go:cli`: `TestRootStepPrivilegesAuthorizeBeforeBoundedAdapter`; init asks only for root stages: `TestInitAsksForRootOnlyWhenAStepUsesIt`, `TestPlanStatesItsPrivilege`; `go:adapters/reconcileruntime`: `TestStageRoot`, the table of root stages; an RPC client's askpass program: `go:cli`: `TestAskpass*`, `TestCancelClosesTheDialog`, `TestLostClientClosesTheDialog`, `TestSSHSessionNeverOpensADialog`, `TestRefusedOperationAsksOnce`, `TestOperationEndsWhatWasObtainedInIt`, `TestOverlappingOperationsShareTheAuthorization` and `TestLongOperationKeepsTheAuthorization` with a real server process and a fake `sudo` that binds its authorization to the terminal's session; the password that a client sends: `TestRootPassword*`, `TestRootAnswerProtectsItselfFirst`, with a memory scan of the server process | `tests/runtime-privilege-reexec.sh`: dispatcher and elevated context; `tests/yard-keys.sh` and the owning profile tests: `--check-root` of the owner hooks | Periodic-only `periodic:sudo-terminal-ownership`: real sudo password retry and caching, no-terminal refusal, cancellation, the password of an RPC client over real SSH (wrong, beside a one-time code, right), and Incus lifecycle on a disposable VM | Root authorization, PTY forwarding, or privileged lifecycle changes |
| Agent Git and sudo approval prompts | `config/agents/shared/tests/git-approval-hook-test.py`, run by `config/agents/claude/tests/provision.sh` against the installed hook | `config/agents/claude/tests/provision.sh` and `tests/codex-agent-provision.sh`: managed policy, hook registration and drift | Optional Periodic-only `profile:orca/codex-permissions`: native Claude and Codex prompts, plus a probe of Codex with the hook stubbed that records which shell forms Codex runs without asking; `profile:orca/managed-agents`: prompts in Orca terminal and chat; `vm:published-upgrade/0.42.0`: ordinary init splits a synthetic retained combined Codex policy into the selected sudo-only policy | Hook or policy changes, and every Claude or Codex version bump: rerun `profile:orca/codex-permissions` and its probe, and update the hook's Codex word rule when the probe result changes |
| Managed Claude instructions (`/etc/claude-code/CLAUDE.md`) | — | `config/agents/claude/tests/provision.sh`: marker, mode, idempotent install, foreign file and symlink refusal before mutation, missing, mode and content drift reported with other findings, survives `--remove` | `profile:orca/codex-permissions`: the installed client sends the rule to the synthetic model; leased `claude-install --install-only`: root ownership, convergence and drift repair | Changes to the instructions or their provisioning |
| Newest Incus of the Zabbly stable channel | `go:adapters/testvmsruntime`: `TestSystemContainerPool` and the image tests read the default profile through the API | `tests/host-mounts-convergence.sh`, `tests/create-subyard-limits.sh`, `tests/yard-extras-convergence.sh` and the profile route contracts: devices come from the Incus API, and a failed read stops the operation | Periodic-only `periodic:incus-stable`: the leased host moves to the unpinned stable channel before it has a yard; init, repeated init, a changed limit, a removed mount, and a profile route whose port opens and closes | Incus client output parsing or device handling |
| Zabbly signing-key download and repository convergence | — | `tests/zabbly-download.sh`: retry, checksum, resume, refusal and atomic output of the shared helper; `dev/lint-downloads.py`: no product call beside it | Periodic-only `periodic:zabbly-download-smoke`: both callers fetch the real HTTPS key and verify ownership, mode, and repeat convergence | Zabbly repository setup or the shared download helper |
| Multi-hop update path | `go:releasetransition`: `TestUpdatePathTable*` table validation and hop selection; `go:adapters/releaseruntime`: `TestShippedUpdatePathTableMatchesSourcePolicy` | `go:adapters/releaseruntime`: `TestUpdatePath*` and `TestOfflineUpdatePathRefusesEveryMissingHop` redirect a verified synthetic multi-hop target to its first hop, report the path in `--check` and refuse every missing offline hop; `go:cli`: `TestUpdatePathContinu*` and `TestUpdateCommandWalksThroughTheHop` and `TestUpdateCommandResumesAnInterruptedHop` continue with the hop's launcher only after a ready hop, including after activation repair or after resuming the interrupted hop's exact journal, and report the remaining path otherwise | No published multi-hop path exists yet; the first boundary move with a hop above the walker release adds a published-upgrade chain through that hop | Update path table, walker or continuation changes |
| Retired source ingress refuses without mutation | `go:cli`: `TestSourceIngressIsRefusedByClass` | `go:cli`: `TestRetiredSourceHelpersDoNotWritePathsDuringRecovery` preserves filesystem/journal/entrypoints; `shell:engine-release`: pre-Go bootstrap refuses before publication; `go:migration`: `TestBootstrapRediscoversInterruptedSourceIngressFromRecovery` preserves recovery; `TestBootstrapSourceClassificationMatrix` enumerates marker, runtime, journal and path combinations before writes | None; retained source ingress has host-free bootstrap coverage only | Source ingress or bootstrap changes |
| Ordinary commands ignore retired V1 files | `go:cli`: `TestMutationGateIgnoresV1Files`, repair tests and V2 gate/RPC regressions; `go:migration`: source-history binding ignores V1 state and unsafe paths; `TestSourceHistoryBindsCommittedV1FilesAsAbsent` pins the candidate binding despite committed V1 history; `go:adapters/releaseruntime`: source policy ignores V1 files | `go:cli`: `TestFullUninstallDoesNotRequireMigration`; historical creator contracts remain migration-independent; `go:releasetransition`: `TestRetiredIngressStepsAreRefusedUnfinishedAndReadWhenComplete` refuses unfinished imports without writes and reads completed V2 provenance; `TestMutationGateRefusesUnfinishedV1ImportBeforeRetainedOwner` prevents sealed-owner execution, including the progress version probe after activation, and replacement publication; V2 evidence/checkpoint tests stay | Required `vm:p0-full-uninstall`, published anchor upgrade/rollback and `p0:newer-release` | V1 gate removal; supported installations are assumed to have no V1 journals, stray files are not read by ordinary admission |
| Source authorization, journal binding and recovery | `go:releasetransition`: journal codecs | `go:releasetransition`: ledger recovery and retired source steps over filesystem fixtures; `go:cli`: candidate process and source ingress refusal, and `TestUpdateBelowTheMinimumFinishesItsUnfinishedUpdateFirst` runs the commands a below-minimum refusal prints; `shell:engine-release`: installer/update/rollback | Published anchor update (`vm:published-upgrade/anchor`) and `p0:newer-release`: supported caller, retained data and unfinished-journal replacement; it also covers that an update after rollback, interrupted after activation, finishes with its yard stopped | Transition/installer changes |
| Runtime release retention | `go:releasetransition`: `TestRuntimeReleaseRetention*` and `TestReleaseReferencesReadEveryProtectedRecord`: candidate selection, kept newer publications, interrupted removal and retry, changed links, unexpected protected entries | `go:releasetransition`: `TestV2Transition*Release*` over filesystem fixtures: retirement after verified readiness under the update lock, none after a failed update, ready warning and retry | `p0:release-smoke`: the first candidate update retires a planted older unreferenced publication; no update or rollback reports pending retention and none leaves an unfinished retirement | Release retention, release store layout or protected record namespace changes |
| Config precedence, safe diagnostics and drift | `go:config`: `TestResolveIntegrationSelection` | `go:config`: precedence over persisted layers; `go:cli`: config paths/show/status/apply tests use persisted config fixtures and native materialization; `shell:engine-release`: installed process checks | `p0:init-settings`: config apply/status plus actual guest file hash | Config resolver/materializer changes |
| Installed configuration sync over SSH/Git | `go:configsync`: source validation, convergence and recovery | Configuration-source Go tests and `tests/cli-contract.sh`: shared onboarding, confirmation and retained HostID | Periodic E2E `periodic:config-sync`, via `dev/e2e/config-sync-acceptance.sh --slot N`: installed pair, two-way convergence, the incoming change over Yard RPC, a shared profile removal in effect on both hosts, and dirty/diverged/conflicted refusal without live settings or remote ref mutation, and a set-aside of a diverged checkout; outside release acceptance | Required for `internal/configsync`, configuration-source SSH/Git transport, or `config sync` / `config set --git` changes |
| Retained schema-1 Git settings on a supported release | `go:configsync`: `TestConfigSyncMigratesLegacySettingsWithoutLosingLocalChanges` | The same file-backed migration fixture checks unchanged, edited, mode-changed and missing inputs | `vm:published-upgrade/0.42.0`: synthetic retained settings survive candidate update; explicit `config sync` separates Git storage while yard identity, power and data stay intact | Legacy Git settings readers or the published-hop fixture |
| Status space cache freshness and selectors | `go:adapters/statusruntime`: `TestDescribeSpaceCache` uses fixed time and an injected refresh request | `go:adapters/statusruntime`: cache persistence and synchronous/asynchronous refresh contracts; `go:cli`: `TestStatusRoutesSummaryAndExplicitYardSelectors` and `TestSpace*` | `dev/e2e/status-fast-acceptance.sh`: real container refresh, separate `/srv` mount and verified same-inode storage allocation; `p0:real-incus` retains VM adapter compatibility | Status cache or space measurement changes |
| Profile resource readiness and the status security line | `go:resource`: `TestDecodeReadiness` and `TestResourceReadinessDeclaration` | `go:adapters/statusruntime`: `TestResourceReadiness*` run synthetic handlers for drift rows, unknown rows, the shared budget and descendant kill; `go:cli`: `TestStatusSecurityMatchesSecurityCommand` and `TestStatusRepairHintsCarryTheYardSelector`; Orca and Herdr `tests/run.sh` own each profile's findings and repairs | `profile:orca/managed-agents`: launch-settings and saved-chat restart drift rows in detailed status and their repair; `profile:herdr/lifecycle`: a stopped enabled Core row and its repair | Readiness contract, status rendering of resource rows, the shared security checker or a profile's readiness checks |
| Yard state snapshots and the summary row | `go:yardstate`: validation, freshness and store round trip with exact modes, counters, pruning and the worker lock | `go:adapters/statusruntime`: `TestResourceReadinessAddsDriftRowsWithRepair` checks records and rows come from one probe, `TestSecurityRecordListsEachFailure` the security findings; `go:cli`: `TestYardStatusReportsHostEgressDrift` reads the egress rules once per detailed status; `go:ownerinventory`: readiness only under `yard-readiness-v1`, a malformed member dropped; `go:cli`: `TestYardState*` write-through, current-snapshot reads and `--refresh`, worker, summary rows, the served inventory member and the change counters; `TestFullUninstallEndsTheYardStateRefresh` and `tests/full-uninstall.sh`: a full uninstall waits for the worker and stops both timer slots | `dev/e2e/status-fast-acceptance.sh` and the owning profile lanes keep detailed status; the detached worker on real Incus is not yet covered by a lane | Yard state store, summary row, refresh worker or change hook |
| Resource list, client data and planned verbs | `go:resource`: `TestResourceClientDescription` parses `PLAN_VERBS`, `YARD_KINDS` and `CLIENT` | `go:cli`: `TestResourceList*` over synthetic profiles: every app, all reasons of an unsupported one, plannable verbs against `operation.plan`, state, client name and endpoint; `TestBoundedWriteIsPlannedOnlyWhenDeclared` and `TestRemoteResourceVerbWithoutExactPlanRunsOnOwner` with a real owner engine behind a fake SSH; `TestOwnerSessionPreparation*`: kind `ssh`; Herdr, Orca and Android `tests/run.sh` own their descriptors | `profile:herdr/lifecycle` and `profile:orca/resource`: `sync` through its v2 plan; `profile:herdr/lifecycle`: `resource.list`, and kind `ssh` reaching Core with a key from `access add` | Resource descriptor fields, `resource.list`, `session.prepare` or the exact admission of resource verbs |
| Generic resource consent, exact plans and retained data | `go:resource`: `TestStructuredPrepareContract`; `go:cli`: stream prompt logic | `go:resource`: registry/assessment over descriptor files; `go:cli`: resource command/prepared tests execute handlers; `TestResourceExactTerminalConsentAndRetainedData` adds real files and PTY; shipped profile host-free checks own handler semantics | `p0:profile-resource`: bound-resource profile; shipped profile E2E gates own external services | Resource contract or profile changes (`profile-generic` and owning profile sets) |
| Herdr runtime, spaces and client SSH | `config/profiles/herdr/tests/run.sh` checks release installation with command fakes, Unix RPC, document conflicts, layout retention, nested checkout and worktree spaces through the shared discovery library, the checkout removal matrix, the Grouped Spaces groups file against the mod's pinned schema and Subyard's golden file (changes of the written format follow [`SOURCE.md`](../config/profiles/herdr/cmd/herdr-profile/testdata/grouped-spaces/SOURCE.md)), the discovery timer, runtime refresh after deselection, the machine label, client key handling, `up` without Tailscale and `connect` with a fake `hc`, SSH and yard command | The owning profile checks resource dispatch, auth-policy refusals and VM-yard refusal | Agents run `profile:herdr/lifecycle` on a leased VM. One installed container yard exercises `up` and `connect` without Tailscale, systemd, linger, SSH proxy and client key lifecycle including pairing from the host account's authorized_keys, reconnect over raw RPC with endpoint discovery from pairing, project spaces with a nested repository, a sibling worktree and its removal, the project groups file after `up`, project hooks and removal, handover from an older Core release and runtime refresh after `down`. Per-client focus is desktop-local and not observable over raw RPC, so it remains unproven. | Herdr pins, handler, document format or SSH ingress behavior |
| Shared checkout discovery library | `tests/checkout-discovery.sh`: discovery, the nested repository search and its limits, sibling roots and the JSON CLI | Orca and Herdr `tests/run.sh` run their installed copies | Agents run `profile:orca/projects` and `profile:herdr/lifecycle` on leased VMs | `scripts/lib/checkout-discovery` changes |
| RPC framing, skew, cancellation, EOF and ordered streams | `go:rpc`: in-memory framing/stream checks in `session_test.go` | `go:cli`: typed owner queries over config fixtures, protected-input stream over a real Git ledger; `shell:engine-release`: packaged version negotiation; `e2e:ssh-rpc`: real loopback SSH and selected-yard native settings | `p0:peer`: deployed selected-yard project query and reconnect snapshot, protected input over pinned SSH with a cut connection; `p0:transport`: real disconnect | RPC/SSH changes |
| Long temporary directories | Core Go runs `tests/helpers/long-tmpdir.sh` with selected cases under 249+ byte `TMPDIR` and `GOTMPDIR` values. It covers init facts, socket fixtures, source diagnostics, and the uninstall artifact envelope. | Android's pool tests exercise the real ADB relay with a long `TMPDIR`, verify socket and directory modes, and check cleanup. | The Android Gradle lane covers installed ADB relay use. | Init plan facts and Android ADB relay address selection |
| Exact owner plan binding, expiry and replay | `go:cli`: `TestExactOperationPlanExpiry` and `TestExactOperationPlanRejectsChangedBinding` use fixed time and in-memory plans | `go:cli`: `TestExactRPCPlanBindingAndSingleUse` retains handler refusal, no mutation and replay; `TestExactRPCRequiresCapabilityAndDiscardsOnDisconnect` uses `net.Pipe` | `dev/e2e/integration-remote.sh`: successful negotiated plan/execute over real SSH, remote enable/disable/status and retained data | Exact plan or owner session changes |
| Init-owned settings and `DEV_USER` rename | `go:adapters/reconcileruntime`: applied settings, developer identity plan and recovery, owner scope from the applied selection and its interruption sweep; `go:cli`: admission, prepared init and stopped inspection; owner `identity-test.py`, `tests/developer-identity.sh` | Owner runners of `github`, `git-fetch`, `herdr`, `orca`, `telemetry`; `test-vms-client` `grant-test.py` | `p0:init-settings`, including a rename that deselects telemetry in the same init; Orca `identity-rename` lane; `profile:herdr/lifecycle` renames with idle Core and checks it returns for the new login; the GitHub acceptance controller's `--identity-rename` phase | Init-owned settings, release readiness or account transition changes |
| Project copies, owner inventory and offline recovery | `go:application`, `go:ownerinventory`: decisions with in-memory ports | `go:state`: file-backed persistence/recovery; `go:cli`: `TestOwnerProjectStateConvergesWithoutLosingLocalSource`, `TestReadOnlyProjectListHonorsFreshCacheAndLiveForce`, copy/admission/consent matrices; `tests/project-registry-convergence.sh` and `tests/remote-projects.sh`: native RPC/transfer and removal boundaries | `p0:peer`: real concurrent copies, remote shells, offline stale inventory and refresh/deletion | Project admission/routing changes |
| Owner inventory read freshness | `go:ownerinventory`: `TestSnapshotFresh` uses fixed time for default/custom TTL boundaries and clock skew | `go:ownerinventory`: service cache/fetch contracts; `go:cli`: trusted owner rename and stale inventory checks | `dev/e2e/entity-naming-lifecycle.sh`: real SSH rename, key rotation, offline refresh and removal; fixture timestamps expire caches without wall-clock sleeps | Owner inventory cache or refresh changes |
| Host registration consent and trust | `go:cli`: `TestSSHTrustUsesTypedConsentAndDoesNotConsumeCommandPayload` covers interactive and automated consent | `go:cli`: `TestHostAddPinsFingerprintAndRegistersInitialSnapshotTogether` checks one confirmation and atomic trust/inventory registration | `dev/e2e/entity-naming-lifecycle.sh`: direct, alias and proxy SSH registration uses explicit `--yes` | Host registration or SSH trust changes |
| Stopping a command | `go:childwork`: a child and a grandchild that ignores signals are gone after cancellation, INT, TERM and HUP; a killed command keeps its lock until they are; orphans, the second signal, a named root step, a script that writes to or reads the terminal and a nested engine; `go:adapters/transport`: `TestCancelledOwner*` | `tests/guest-work.sh`: the guest scope with a fake service manager, a killed guard, unfinished packages, a package that must be reinstalled with and without an archive, the operator's own unfinished packages, a held package lock, and a late or missing system bus; `tests/lib-power-network.sh`: no password prompt from a background process group; `tests/provision-profile-check.sh`: packages finished before a profile hook | `periodic:interrupt-stop`: Ctrl+C during `update` and twice during `service install`, a closed terminal during `service install` and TERM during `init`, each while the yard installs packages; no process is left on the host or in the yard, and the repeated command finishes. `periodic:interrupt-walk`: Ctrl+C after each Incus change of `init`, `start`, `stop` and `teardown`, each repeated until it finishes and has its end state; `periodic:interrupt-walk/removal`: the same for `cleanup --hard` and `teardown --full` | `internal/childwork`, `scripts/lib/guest-work.sh`, signal handling or a new child that changes something |
| Yard adoption and legacy continuation records | `go:cli`: `TestYardAdoption*`, `TestPlainInitRegisters*`, `TestLegacyRecord*` (each record field, failed registration or verification, resumed init); `go:yardrename`: a record of an unregistered yard refuses | `go:cli`: prepared init removes a leftover record, `TestFullTeardownClassifies*` names every recorded yard; rename removes a leftover record | `periodic:yard-adoption`: a container and a VM adopted with `--adopt`; a record written by 0.41.0 refuses `teardown --full`, converts with plain init and is removed | Adoption, continuation-record, project-ownership or full-removal refusal changes |
| Owner-local yard rename and controller adoption | `go:yardrename`: interruption sweep, an out-of-band edit, profile and policy warnings, source-managed yard refusal and adoption, required hooks; `go:configsync`: sync after a source rename leaves it pending; `go:ownerinventory`: adoption plan, repeat and name-wins conflict, registrations read only for a rename, yard IDs only under `yard-identity-v1`; `go:adapters/credentialruntime`: SSH credential peers follow an owner yard rename; `go:yardnetwork`: policy rename of an isolated yard with its attached ACL, preflight; `go:adapters/incusclient`: marker relabel | `go:cli`: rename, recovery gate, local alias adoption and the Git source alias notice, network and rollback refusal, interruption sweep through the command with every store and owner, ID-keyed store contract; `go:adapters/incusclient` (`realincus`, `p0:real-incus`): the network ACL rules of the canonical host network fake | `dev/e2e/entity-naming-lifecycle.sh`: source-managed yard refusal, source rename, sync and adoption, live SSH session, exclusive credential, controller updated from 0.36.0, interrupted adoption and rollback; `vm:published-upgrade/anchor`: candidate rename refusal for a published yard without an instance and rename of a running isolated linked yard with an exclusive credential; the rollback target, its boot reconciler and the update after it read the ID-keyed policy, ACL labels and assignment; `dev/e2e/yard-network-policy.sh`: linked isolated yard; `profile:test-vms-client`: client yard rename | Yard rename, yard identity or rename adoption changes |
| Crypto and SSH adapter compatibility | Owning crypto, trust and transport packages | `e2e:adapter-contracts`, `e2e:credential-tools`, `e2e:ssh-credential-peer`, `e2e:pq-credential-peers`: pinned real tools and loopback SSH | `e2e:ssh-unknown-host`, `p0:peer`: separate host identities, routing and failure/reconnect | Adapter/tool/trust changes |
| GitHub broker status, loaded identity and issuer | Owning `config/profiles/github/broker` tests; required `TestConnectionFixtureIssuerLocal` and runtime skew/refusal cases | `TestClientHandlerAndFakeGitHubContractOverUnixSocket`: production handler/client plus synthetic upstream; `config/profiles/github/tests/run.sh --preflight` runs required cases once and checks JSON pass/skip counts | Owning GitHub acceptance: installed broker and client identities | Broker protocol/consumer changes; local Go/Python prerequisites, T0/T1 |
| Shared RPC implementations | `go:rpc`: shared frame contracts; `go:architecture`: `TestYardRPCContractLayout` | `go:cli`: `TestYardRPCGoldenFrames` checks the published fixtures against the production codec, plus typed owner queries over the published schemas | Clients such as [Veranda](https://github.com/subyard/veranda) test against published Subyard releases in their own repositories | RPC schema/server changes; Go, T1 |
| Installed credential timer ownership and intent | Owning credential/release adapter checks, including verified ancestor replacement | `tests/installed-runtime-refresh.sh`: production validator on exact-mode `/tmp` files; receipt/no-receipt, altered/foreign/symlink/mode refusal with no writes or manager calls; stopped/disabled intent | `config/profiles/github/tests/e2e/acceptance.sh --installed-worker --slot N`: real user manager, installed runtime admission, due worker and SSH/SOPS peer result | Keys unit/sandbox, installer/refresh or shared admission changes; local checks T0/T1, actual worker T3 |
| Periodic hosted VM image selection | `tests/workflow-real-adapter-gate.sh` checks the dispatch choices, all planned commands, pool boundary and Intel retry | Owning client and broker tests check lease request negotiation, grant validation and Incus alias selection | Periodic E2E on the selected OS, including the `periodic:nm-guard/fresh` lane | Changes to Periodic image routing, supported lease images or the NM guard fixture |
| Test-VM client handles and skill delivery | `config/profiles/test-vms-client/tests/run.sh`: host-access refusal and selection, skill/client delivery with Hermes links and deselection, session handles against a fake facade | `tests/agent-e2e.sh`: the runner built on the same client | `config/profiles/test-vms-client/tests/e2e/acceptance.sh --slot N`: installed candidate provisions the profile into a Hermes-preset yard, then deselection and init retire it; installed copy outside a checkout acquires, runs root commands in two calls of one lease, releases; runner `--verify-boundary` | Shared client, its profile hook or skill, or facade lease protocol changes |
| User skill sources and links | `go:adapters/reconcileruntime`: post-apply profile-services check sets `SUBYARD_PROFILE_POST_APPLY=1`; `go:profile` and `go:cli`: the synthetic `init_refresh` contract (selected declaring owners only, bounded, failures as init warnings on pending, hooks-only and converged inits) | `config/profiles/user-skills/tests/run.sh`: names, skipped sources (invalid, duplicate, unreachable) with warnings that name only the source position or the validated owner/repo, and retry; one-apply convergence when a source or winning skill folder is replaced; exact link text with trailing newlines; bracketed SCP hosts, clones through the GitHub broker transport while other helper transports stay refused, clone once, offline check and verify, refresh fast-forward of a clean clone with new skills linked, after a manual fetch, through the broker transport, following a renamed default branch, and warnings that keep a dirty, other-branch, diverged, unreachable or hanging (bounded) clone, links without replacing existing entries, string-exact ownership and unlinking on disable, removed sources, deleted skills and a missing store; the in-yard command: its delivery and repair, switching one skill, refusals, an unreadable choice and the lock | `config/profiles/user-skills/tests/e2e/acceptance.sh --slot N` (`profile:user-skills`): selection in a named yard, unreachable SSH source warns and both profile enable and init complete, retry links every harness, an upstream commit leaves the profile ready and the next converged init fast-forwards the clone and links its new skill, a skill switched off in the yard stays off through init and comes back, disable unlinks and keeps the clone. Default-yard lanes without a saved selection cover existing default yards gaining the profile: the Periodic `p0:power-systemd`, `p0:newer-release`, `p0-release-smoke`, `vm:published-upgrade/*`, `published:*`, `p0:nested-teardown`, `vm:disabled-components`, `profile:github` and `profile:orca/*` checks, plus the Periodic-only `periodic:proxy-address-boot` check on a leased VM | The user-skills hook, the post-apply profile-services check or the core `init_refresh` contract |
| User dotfiles clone and install | Owning hook test | `config/profiles/user-dotfiles/tests/run.sh`: skipped sources with warnings without URL text, the first install script run once in the clone, a configured install command, a missing one left unrecorded, `#!` lines of non-executable scripts, a failed install warned with its output and not retried, the dot-entry fallback that leaves existing paths and its own links on re-enable, `uninstall.sh` on disable or a source change with the clone and its edits kept, the warning without `uninstall.sh`, re-enable reusing the clone, an unreachable source retried, offline check and verify, and refresh that fast-forwards a clean clone without installing, keeps a dirty or unreachable one with a warning and never clones | `config/profiles/user-dotfiles/tests/e2e/acceptance.sh --slot N` (`profile:user-dotfiles`): no instruction copy after init, unreachable SSH source warns and both profile enable and init complete, retry installs once and its links reach all three agents, the next converged init after an upstream commit updates the clone without installing again, disable runs `uninstall.sh` and keeps the clone | The user-dotfiles hook or the core `init_refresh` contract |
| Broker slot quarantine, recovery and cross-slot isolation | `go:adapters/testvmsruntime` covers exact-slot identity, quarantine, automatic recovery, public status, release, pool resize and drain before broker recreation through `broker_pool_test.go` and the lease store and facade tests | `tests/test-vms.sh` checks the firewall rule. `config/profiles/test-vms-client/tests/client-handles.sh` checks busy wait and banner attribution | `vm:staging-reliability` checks installed quarantine, reaper recovery and lease context after guest reboot. Test-vms `memory-boundary` checks namespace TCP forwarding, held renewal, requester-death expiry and clean reuse | Broker release, recovery, slot identity, data access, firewall or lease-context changes |
| Stopped-yard runtime disclosure and test-VM pool grants | `go:adapters/testvmsruntime`: `TestBuildGrants*`, `TestGrantListAdmitsOnlyValidEd25519Grants`, facade attribution and delivery; `config/profiles/test-vms-client/tests/grant-test.py`: selection, stopped and deselected states, key validation and bounded delivery | `go:adapters/reconcileruntime`: `TestStoppedYardRuntimeObservationIsDeferredDisclosureOnly` (`observes_stopped`), `TestDeferredRuntimeReportNamesDisclosedWork`; `go:cli`: `TestDeferredRuntimeDisclosureIsPlannedWithoutApply`; `go:application/setup`: `TestInitPlanDisclosesRouteMountRemoval` | `profile:test-vms-client`: grant follows rename and deselection; `vm:published-upgrade/anchor`: the update plan names a stopped selecting yard and yards that lose access; `vm:p0-yard-maintenance`: a VM-yard init removes the undeclared route mount | Grant records, the broker grant list, `observes_stopped` or `SERVICE_ROUTES` |
| Profile runtime format and rollback hooks | `go:profile`: runtime `format`, `prepares_rollback_to` and `migrates_from` metadata; `go:releasetransition`: `TestPublishedRuntimeFormatsMigrate` against every supported baseline; `go:adapters/reconcileruntime`: `rollback-observe` and `rollback-apply` transport | `go:adapters/releaseruntime`: `TestRollback*` and `TestRollbackPreparation*` with synthetic owners: two commands, every refusal, rechecks, resume and owner next steps; `TestRetainedReleaseIgnoresInertIntroducedRuntime`: an `inert_for_older_releases` runtime the target lacks does not block rollback, one it has under any profile does | `vm:published-upgrade/anchor`: rollback, Ready, unchanged history and the update after it, over the inert `test-vms-client-runtime`; `profile:telemetry/published-rollback`: the same lane with telemetry enabled, which needs no preparation for the format-2 reader; the declared boundaries refuse rollback to v0.35.0 and older | Core rollback preparation, a declared runtime format, or a profile `rollback-observe`/`rollback-apply` hook |
| Broker bundled base recipe and supported upgrade | `config/profiles/test-vms`: `TestBaseRecipeInstallerContract`, both real archived environment recipes and installer with minimal context | Owning `tests/run.sh --preflight` runs the bundled recipe contract and checks required cases and skips. The core suite separately runs `tests/install-incus-data-home.sh` | `config/profiles/test-vms/tests/e2e/acceptance.sh --slot N --lane broker-cold-upgrade`: pinned actual update anchor → frozen candidate → cold acquire, new base/boot/SSH/release/cleanup | Recipe or archive producer, installer/called libraries, broker activation or release migrations; T0/T1 before T3. Synthetic rollback and full-uninstall remain separate required coverage |
| Frozen historical producer ownership | `TestHistoricalUninstallSourceIgnoresMigrationReadiness`: frozen public bytes and independent production hash oracle; unknown/tampered/unsealed/rehashed negatives | Existing release/uninstall filesystem contracts preserve refusal and retained journals | Host-free historical producer contracts; current full-uninstall lane for native deletion and checkpoint resume | Historical recognition/migration changes; owning frozen fixtures with provenance, T0/T1 |
| Memory limit of an agent session | `go:config`: `TestSessionLimitContract`; `go:adapters/reconcileruntime`: `TestGuestFactsUsesEngineVersionAndOwnEffectiveSelection` names set shares | `tests/agent-skills.sh`: `agent-processes-test.py` in CI with real processes and cgroups: shares, one limit per session, group kill, measured run, user services, a late scope, wrong shares, limit switched off; `agent-bridge-test.py`: the worker's limit without bus variables, the reason when it ran out of memory; `guest-facts-test.py`: changed shares await a finished init, in a file that older releases do not read | `periodic:session-memory`: settings reach new sessions without a restart; a process avalanche in a Herdr terminal ends that session alone and leaves the reason there; a build of 64 % with file traffic passes; in a shortage on the whole host the kernel and earlyoom end only processes of the check. The user manager, its bus, a user service, Docker and Herdr stand for all services; the GitHub broker does not run there | `agent-processes.py`, the worker scope in `bridge.py`, or delivery of `SESSION_MEMORY_PERCENT` and `SESSION_SWAP_PERCENT` |
| Static skill inventory, transport and readiness | `go:adapters/reconcileruntime`: `TestAgentSkillSourcesParityWithCapturedReadiness`, unsafe-source refusal and captured-source guest readiness; `tests/agent-skills.sh`: delivery under three umasks, and in CI the agent process owner with real processes and cgroups | `tests/release-candidate.sh`: actual wrapper against a strict nonexecuting shim, independent synthetic inventory, all checkout/private/frozen layouts and umasks, exact member/command mutants; `go:internal/testkit/cmd/empty-incus`: `TestHistoryReadinessContract` connects public runtime readiness through the native Incus adapter to the migration-history responder | `config/profiles/android/tests/e2e/acceptance.sh --slot N --lane skills`: packaged delivery, repeat refresh, discovery repair and disable with unrelated content retained; `profile:orca/codex-permissions`: native Claude and Codex killed in a real `yard shell` leave nothing | Shared skill producer, helpers, source admission or transport changes; local contracts before T3 |
| Published evidence and resumable staging | `go:releasetransition`: existing pending/store recovery and unsafe-link/refusal cases; independent Python oracle negatives | `TestEvidenceOracleContract`: actual POSIX publication cuts, Python-owned snapshot/handshake, public completion and no-op retry; published mode/inode/mtime/digest remain fixed while allowed staging retains its inode/mode/prefix | Go history/checkpoint reader contracts and the published hop lane (`vm:published-upgrade/0.42.0`) | Evidence writer, recovery or compatibility-oracle changes; prefix retention does not prove complete-record validity |
| Android toolchain selection and provision boundaries | Owning `toolchain-test.py`: explicit environment/architecture selection, pinned archives and retained-byte validation | Owning `tests/run.sh` executes the actual provision shell/Python CLI with ordinary and polluted caller environments/TMPDIR; shared fixture selection, native HTTP reset/resume and stall-retry tests and callable legacy-helper refresh preserve unrelated files; `pool-install-test.py` runs the real installer and pool state machine through growth, shrinking, busy refusals and repeats; `android-pool-test.py` runs the real provision wait beside leases, its refusals, its kill and a waiting client across a service restart | Existing owning Android acceptance lanes; `full` resizes the installed pool to three slots and back, `share` resizes it beside a held lease and a waiting request | Android selection, download, installation or helper-refresh changes; production architecture admission remains native x86_64-only |
| Android Gradle builds, ADB TCP relay and SDK additions | Owning `toolchain-test.py`: default package list, minor API levels, all manifest refusals, `package.xml` from the vendored repository entry for each pinned or retired archive, the installed `adb` wrapper and its receipt, the offline license hash from the vendored license text and the sweep of earlier marker-owned license staging | Owning `tests/run.sh`: `adb-wrapper-test.py` runs the wrapper below real process trees; `android-pool-test.py` runs the real client/pool over sockets for the uid-checked loopback relay, `host:version` preflight, `run`'s Gradle daemon guard, release closure and add-only `sdk install`/`sdk list` with aggregated refusals, partial-publication reporting, lock and license behavior; provision check covers license, metadata and default-package drift | `config/profiles/android/tests/e2e/acceptance.sh --slot N --lane gradle`: AGP 9.5 builds on defaults (37 minor 2, 35), broker-added `platforms;android-36.1`, `connectedDebugAndroidTest` through `run`, foreign-account relay refusal, repeat provisioning keeps the package | Client relay, SDK package list, license or broker install changes; host-free checks before the lane |
| Prepared Android emulators | `android-pool-test.py` `PreparedRuntime`: key inputs, files taken from a slot, lease files, proof of a load, end of downloads | `android-pool-test.py` `PreparedEmulators`: the real pool over fake emulators for scheduling, cancellation, fallback, limits, damage and restart | `config/profiles/android/tests/e2e/acceptance.sh --slot N --lane share`: phone, API 36, `google_apis`; cancelled and completed build, two leases at once, isolation, unchanged base, damaged base. Other APIs, the tablet and the Play Store image are not covered | Emulator flags, slot unit, image cache, lease scheduling or emulator version changes |
| Fixture preparation and retry | Core `tests/release-candidate.sh` owns archive/refusal/retry; GitHub `release-activation-test.py` owns metadata/version/architecture/checksum shape, synthetic successor, marker/init retry and partial cleanup | Existing `--preflight` includes the production Incus installer's package-only base-image call without installation identity; normal install still refuses missing/empty identity before writes. Release activation also executes its local probe and verifies frozen bundle checksum, engine identity and successor before allocation | Existing owning activation lane | Fixture/helper/artifact changes; Go/Python/jq/ShellCheck and exact artifact inputs, T0/T1 before T3 |
| Profile fixture lifecycle and private diagnostics | GitHub `release-activation-test.py` sources release/broker/connection operations and imports connection diagnostics; Hermes `e2e-capture-test.py` sources its operations and the existing SSH transport helper | Supported scoped disable retains connection bytes; failure/timeout/signal and cleanup exits stay distinct, including original exit 3. Hermes checks bounded runtime-only readiness, ordered scoped setters, capture-before-cleanup, private modes and native transport deadlines | GitHub broker acceptance, GitHub `--installed-worker`, and Hermes acceptance own their respective operations | Lifecycle/cleanup behavior changes require the owning lane; connection installer/refresh boundaries require installed-worker |
| Controller outcome and allocation ordering | `tests/agent-e2e.sh`, `tests/release-acceptance.sh` | Actual controller failure injection: missing/skipped/empty required cases stop before broker; native failure/signal/timeout and cleanup remain separate | Affected existing controller lane, preserving lease ownership and cleanup | Controller, phase, transport or cleanup changes; T1 before T3 |
| P0 fixture cleanup | `tests/p0-capacity.sh` checks marker ownership and interrupted cleanup | `tests/agent-e2e.sh` checks per-guest verification and cleanup failure propagation | `p0:peer` and `p0-release-smoke` verify cleanup after cross-owner fixtures; `p0:release`, `p0:nested-teardown` and `p0:power-systemd` verify cleanup after their VM fixtures | P0 fixture cleanup or its controller dispatch |
| Fresh default coding integrations | `go:config`: `TestResolveIntegrationSelection` | `tests/agent-e2e.sh`: isolated selection fixture cleanup; `tests/release-acceptance.sh` and `tests/workflow-real-adapter-gate.sh`: release/periodic registry contracts | `dev/e2e/integration-selection.sh default`: the three default integrations without OpenCode, repeated init and native teardown, registered as `integration-selection/default` for release acceptance and Periodic E2E | Default selection or its fixture/cleanup changes; normal package download access |
| Newer release replacing an unfinished journal | `go:adapters/releaseruntime`: `TestNewerReleaseReplacementSelectsOnlyExplicitNewerVersion`, `TestPrepareTransitionRoutesNewerTargetToReplacement` | `go:releasetransition`: `TestNewerReleaseReplacesActivatedJournalAndKeepsItsBytes`, `TestNewerReleaseReplacesJournalBeforeActivation`, `TestNewerReleaseReportsEveryRefusal` | `dev/e2e/release-transition-newer-release-replacement.sh` in the P0 `newer-release` lane, also part of smoke and `full`: published update anchor with the staged candidate's migration registry, named migration refusals without changes when the candidate carries migrations, withheld restart, replacement before and after activation, chained replacement, active launcher route | Journal replacement, its evidence or release selection |
| VM yard reboot lost by Incus | `go:incusqmp`: the QMP signature of a lost reboot; `go:guestreset`: admission (VM, managed, initialized, desired running, settled, unreadable log, restart limit with stable-run reset, the yard status line from the QMP log) and the event watcher (settle after an event, one pass per connection, reconnect backoff); `go:application`: the start-only boot pass, its restart limit and guard refusal without stops, and the stop commit under the power lock; `go:cli`: a stop of a stopped yard commits desired power stopped; `go:uninstall`: the watcher unit and its `incus.service` enablement as power producer artifacts | `tests/power-reconciler-systemd.sh`: the installer writes, enables and starts the watcher unit, which the real systemd parser accepts | Nested `periodic:disk-tmp-acceptance` VM leg: the installed watcher starts the yard again after a reboot from inside the guest and leaves a guest poweroff stopped | The guest-reset watcher, its unit or the boot start it shares |
| Guest temporary storage | `go:adapters/reconcileruntime`: `TestDiskTmpGuestPolicy`, `TestDiskTmpPolicyWaitsForGuestBoot`, `TestDiskTmpPendingDistinguishesReboot`, `TestDiskTmpCheckReportsEveryIndependentFinding`, `TestDiskTmpAgeingKeepsReferencedEntries`, `TestDiskTmpPolicyRollsBackToPublishedRelease`, `TestProvisionDiagnosticNamesEveryUnmetCondition` | `tests/create-subyard-docker-apparmor.sh`: ordinary creation, post-restart boot completion before VM network inspection, remote fixture image inputs in an isolated project, configured cloud-image user provisioning and existing-yard preservation; `tests/release-candidate.sh`: fresh native bootstrap context, failed inspection refusal and container/VM restart identities | `dev/e2e/disk-tmp-acceptance.sh`, Periodic-only nested `periodic:disk-tmp-acceptance`: installed minimal container/VM creation, safe active-tmpfs transition, native reboot, runtime ageing of unreferenced entries and policy rollback | Common guest storage policy/readiness changes |
| Disk-/tmp migration restarts | `go:migration`: safety before stop, approved session-interrupting stop, stopped-yard no-op, marker completion and identity/cancellation guards; `go:cli`: pre-execution decline, marker-derived readiness and retry; `go:releasetransition`: interrupted per-yard rows | `tests/agent-e2e.sh`: owned cleanup; `go:adapters/incusclient`: sealed-engine CPU helper | `dev/e2e/p0-acceptance.sh --slot N --lane yard-maintenance`: published anchor → hop update, then explicitly synthetic pending-marker/foreign-policy drift on both running VM yards and the frozen candidate's zero-step update and its current-release retry: upfront disclosure and decline, approved live SSH session interruption and the VM start policy grant, isolated guest preflight failure, ready warnings, UUID/data preservation, read-only check and marker-only retry | Disk-/tmp migration, CPU helper, selected guest init admission or maintenance lane changes |
| Same-host network policy: links, isolation, spoofing and reboot | `go:yardnetwork`: planner, policy, ingress and service contracts including clean bounded stops | `tests/init-network-convergence.sh`, `tests/lib-power-network.sh`: shell network convergence and boot ordering | `dev/e2e/yard-network-policy.sh --slot N`, Periodic-only `periodic:yard-network-policy`: on a fresh VM, which it refuses otherwise: installed frozen candidate, three real yards, isolation enabled by the first init on a new host, saved and isolated links, spoofing refusal, host reboot with resumed policy, isolated and final teardown | Network policy, ACL, NIC binding or network power changes |
| Full uninstall when Incus keeps a yard's project | `go:cli`: `TestFullTeardownFinishesAfterTheProjectWasLeft`: the first failure, the resume and refused foreign changes, also after an earlier release's policy cleanup | `tests/teardown-runtime-preservation.sh`: the physical leaf stops with Incus's reason; `go:adapters/incusclient`: the saved state rebuilds the approved bindings | `p0:nested-teardown` and `vm:p0-full-uninstall` remove projects whose default profile still has its devices | Project deletion, its order with the network policy cleanup, or what a resumed full uninstall accepts |
| Access of other computers and other yards to a yard | `go:yardaccess`: the key and line parser against hostile files with lines for computers and yards, untouched foreign lines, the client configuration as OpenSSH reads it, and the guest scripts run for real against links, interruption and concurrent edits | `go:cli`: `TestAccess*` covers plans, digests, refusals, staleness and older owners; `TestYardAccess*`: the plan with the network pair, one direction, no-op, each interruption, recreation and a missing source yard; `go:adapters/reconcileruntime`: the SSH stage renews the source; `tests/preview.sh`: the owner's key after an unfinished line | `p0:nested-teardown`: add, connect and revoke on a VM yard and on a container yard, with the source address each yard sees; then one isolated inner yard enters another: login by alias, refused reverse direction, no-op, recreation with repair, and revoke | The `access` command, its line format, the SSH relay or the bridge address of VM yards |
| Teardown that keeps data | `go:cli`: `TestTeardownKeepDataAcceptsOnlyTheNetworkPolicyCleanup`; the `TestLeftoverServiceRegistration*` tests cover the service registration that a late teardown failure leaves | `go:adapters/incusclient`: teardown inventory and physical guard bindings | `p0:nested-teardown`: `--keep-data` of an isolated inner yard exits 0 and keeps its `/srv` data, then an ordinary teardown removes the rest | Teardown verification or inventory, what the network policy restores at removal, service registration, or the proof that its recorded instance is gone |
| Host NetworkManager guard and admin uplink | `go:adapters/hostruntime`: the shared `tests/fixtures/nm-guard-vectors` rule, `nm-guard-formats`, `nm-guard-static` and `nm-guard-state` fixtures, the unread refusal, missing, foreign and unreadable records, the file identity binding, a linked guard read as `unbound`, the `unbound` init-then-reboot remedy, bridge state and route errors reported together, reboot reminder; `go:cli`: `yard start` with open, closed and foreign NetworkManager settings; `go:adapters/reconcileruntime`: the separate `network-guard` stage; `go:releasetransition`: the `nm-device-guard-v1` rollback boundary | `tests/lib-power-network.sh`: the same fixtures and `tests/fixtures/nm-list-selects.txt`, a failure on any NetworkManager reload or restart, the unread first write and stop with a missing or foreign record, the reboot that loads it, bridge names refreshing only the identity, hand restores and retargeted links read as `unbound`, a crash between publish and record, the early stop after an unread or truncated-guard migration and a failed record write, `managed=1` and edited-out repairs recorded unread, NetworkManager starting during the write, failed record and boot ID reads, failed link reads that void migration evidence, failed reads reported with independent refusals, persisted yard-owned bridge names and live pins for the selected yard, the start's read without root, failed inventories, refusals together without changes, failed nmcli reads, inactive NetworkManager, teardown, provable and undecidable migration lists; `tests/install-incus-data-home.sh`: no reload or restart; `tests/init-network-convergence.sh`: planning drift | `dev/e2e/nm-admin-uplink.sh --slot N --lane fresh`: first init stop, `eth9` veth, tap, start refused by a later `managed=1` section, guest restart, managed foreign bridge and guarded pending yard bridge across reboot, teardown | NetworkManager guard, its validators or route-device checks |
| Evidence reuse and gate completeness | `tests/release-acceptance.sh`: command/source/assets/helper/environment binding, tamper, incomplete and inherited-chain refusal | Existing `import`/`transfer`, validated by `load_bound`; execution prints direct/inherited reuse reason | Required fresh/continuous/full gates remain separate | Evidence/runner/dependency changes; T1; an equal executable alone is insufficient |
<!-- END generated coverage-ownership -->

Go packages can contain both unit and local integration checks; the fixture boundary
determines their evidence, rather than the test language or package name.

Local adapter fixtures are T1 checks with local entrypoints; they require their
documented tools and never acquire VM leases.
A local native fixture does not establish systemd/cgroup, physical disk or Incus behavior.
Frozen release smoke and peer fixtures already reuse collector candidate assets when present;
source A/B, tagged owner histories and pinned predecessors retain distinct artifact identities.
Full/release-smoke, reboot observations, nested teardown and shipped-profile VM acceptance
remain separate physical checks, requested explicitly for release collection; local passes do not
claim that physical coverage.

T0 is the smallest named regression (aim for 60 seconds); T1 is the affected owning local
set (aim for about three minutes). T2 is the complete host-free suite, T3 the affected physical
lane, and T4 full P0. These are selection levels, not a sequence required for every edit.
Measure only necessary checks; report cold toolchain/download/build prerequisites separately.
Use existing Go `-run`, Python owning tests and profile `--preflight` modes.
Check the native summary has a nonzero case count and the intended case actually passed.
Unexpected required skips, missing cases and empty selections are incomplete, even with exit zero.

Changes to `config/systemd/subyard-keys-sync.*`, `scripts/install-keys-auto-sync.sh`, their
installer/refresh callers, `_keys-auto-sync`, credential consumer admission, or the shared
`internal/cli` and `internal/adapters/releaseruntime` admission validators **require** the owning
installed-worker mode above. Include transitive validator changes when selecting it. That mode
prints its reason and runs local prerequisites before allocating its disposable pair. It observes
the real worker's SSH/SOPS result. For a different unit, select its existing owning systemd lane
(for example `power-systemd`); the GitHub worker does not establish every core unit contract.
Selection is explicit by changed contract; automatic changed-file inference is not supported.
The ordinary profile/release inventory and mandatory smoke/full gates retain their existing meaning.

## Execution and reporting principles

Assign roles through [Subyard dev-flow agents](../.agents/skills/subyard-dev-flow/SKILL.md#agents).
Preserve required coverage and candidate identity.

- **Native terminal outcome:** the client's own final result object for a command (exit code,
  output, duration), not a summary or log tail.
- **Evidence pointer:** a path to logs, receipts or bundles, given instead of copied content.

- One assigned polling owner reads active progress/logs; the developer and coordinator use
  its events and evidence instead of parallel polling. Interactive root-console work also has
  one owner. Process control, lease heartbeats and cleanup remain with the existing runner.
  While an observer owns the run, other roles do independent work or use the supported agent
  event wait within client limits. Do not add process/status/log polls or request updates merely
  because a wait returned unchanged. Check ownership once when its agreed checkpoint expires.
- Prefer completion events. For capacity shortages, use long adaptive waits and retry guarded
  acquisition when availability may reasonably have changed. Record the next retry time or
  resource-change trigger in the existing task. Before that time or trigger, an unchanged timed
  wakeup does not justify another capacity probe or allocation attempt. Use supported waits within
  client limits, without intermediate clock/status calls solely to recheck the wait.
  Necessary timed waits may still invoke the model.
  Send routine/material progress to one responsible canonical recipient named in the assignment
  (normally the coordinator while the developer phase has ended). Preserve operator updates.
  Do not send duplicate progress to both roles or acknowledge/follow up merely to say still running.
  Send failures, observation errors, blocked/interrupted execution and cleanup problems immediately
  to both the assigned developer and coordinator (canonical targets in the observer assignment).
  Escalate questions and approvals when observed;
  never answer approvals for the operator.
- Save the FULL native terminal tool object before any final artifact/projection read, even for
  empty stdout with a nonzero exit. Then read native summaries/receipts first. Return one final report:
  run/check identity, check and overall candidate statuses where applicable, original exit code, total duration and
  evidence paths. Verify every field; mark unavailable values explicitly. Use native duration
  or launch-to-completion time, never an individual wait's wall time. Preserve full logs;
  identify shortened output and include a bounded safe failure excerpt with its complete log path.
  Keep the original test exit distinct from capture failure/refusal and cleanup status; none of
  these can overwrite or turn that exit into a pass.
- Preserve failed, blocked, interrupted and incomplete outcomes. Missing expected final
  evidence is incomplete; heartbeats, process disappearance or one passing check do not
  prove complete acceptance.
- Reuse applicable evidence; do not duplicate logs/receipts in separate reports or run extra
  acceptance cycles solely to measure efficiency. Rerun reasons belong in the current task.

### Launch and observe long checks

Start the prescribed runner once; retain its process/session handle and evidence paths.
Wait about once a minute with the client's supported background wait, as described in
[Codex mechanics](#codex-mechanics) or [Claude Code mechanics](#claude-code-mechanics). On an
unchanged wait, continue the same wait without rereading plans, receipts or logs or sending an
acknowledgement. Each completed timed wait still returns to the model; this protocol does not
remove inference.

When the process ends, save the client's complete native completion result (exit code, output or
output path, and duration) to a unique unused file under `.build/` before any final artifact or
projection read. That result is authoritative for the process exit; a runner's JSON result cannot
replace it. If saving fails, keep the result in the conversation or task and report the capture
failure separately.

For release CI, a requested interval for GitHub API snapshots or routine progress reports does not
delay handling the existing release CLI process when it finishes. Keep awaiting its native completion
with the supported waits above, without extra API queries; save the terminal result and notify the
coordinator immediately. Resume comparison, review and pending gates on that event. Preserve the
available GitHub timestamp and the CLI's local observation/action timestamps when handing off;
an API update, local observation and the coordinator's next action are separate times.

Copy the prescribed command as an exact code block/argv, with no prose punctuation. Before launch,
verify its arguments, candidate, output directory, expected checks and capture paths. Keep one
observer and one runner owner; never restart a runner to repair observation.

[`dev/project-run-events.py`](../dev/project-run-events.py) reads only new complete JSONL records,
omits heartbeats and returns a bounded batch plus the next cursor. Accept the whole successful
projection before persisting its cursor outside the loop. It binds device/inode, observed size and
a bounded anchor at the processed newline; truncation/replacement or malformed complete records
produce explicit diagnostics, never an automatic offset reset. The journal stays untouched.
An incomplete tail is deferred. Drain `backlog` batches without another long wait so failures and
terminal events beyond the cap are reached. At native completion, an incomplete tail is incomplete
observation evidence. The anchor detects changes near the cursor, not arbitrary historical edits;
the existing journal remains append-only evidence, not a writable observation state.
A single record must fit the byte cap (8 KiB in the template); oversized lines are diagnostics.
If a valid native record needs a larger cap, adjust projection and output budgets explicitly.

For supplied GitHub run IDs, the same wake queries each `OWNER/REPO/RUN_ID` once through the
existing authorized read-only path, `subyard-github run -- gh api repos/OWNER/REPO/actions/runs/RUN_ID`.
Keep the full native query result and decoded response per run. API failure is an observation
error; only the API's `status` and `conclusion` describe the workflow. Completed IDs close
independently, so completion order does not cause serial watches.

A concise handoff retains the candidate's source/bundle identity; each stable source ID, handle,
journal, accepted cursor or cursor file, any pending EOF and native-result path or key; the operator's next wake time; and the
last material result with its sidecar/log/native pointers. For example: `candidate=<source>/<bundle>;
release: session=42, journal=.build/acceptance/events.jsonl, cursor=<accepted JSON>, pending=false;
GitHub: owner/repo/123=queued; next-wake=<operator-selected UTC>; last=selected passed, overall incomplete;
result=.build/acceptance/runs/<invocation>.json; native=.build/native-release.json`. Observation intervals
are assigned per session; these templates do not define a global interval.

For parallel acceptance, read new `check-result` events/current receipt as well as process
completion. Report failed/blocked checks when observed, without waiting for `run-result`;
keep observing the same controller through completion and cleanup unless the assigned developer
directs an owned interruption. Then return the final report and end the bounded assignment.
Make the native final summary/evidence available to both developer and coordinator; they need
not rewrite it. Stopping an observer does not establish that its runner or lease has drained.

#### Codex mechanics

Set wait intervals explicitly, about once a minute within tool limits and applicable rules:
`exec_command` initial `yield_time_ms=30000`, then `write_stdin` with empty `chars` and
`yield_time_ms=55000`; an enclosing `functions.exec` uses `yield_time_ms=60000` to cover
the inner wait and bounded reads. One enclosing call contains only one long process poll;
do not serialize several long polls in it. Resume a yielded script cell before another
process poll: its cell ID is distinct from the process session ID. Short default waits add
model returns; explicit outer timed yields can still cause model returns.

For tool-based observation, initialize `store("observer-sources", ids)` once with stable IDs.
Each `store("observer-source:" + id, state)` contains `session_id`, absolute `journal`, unique
unused `terminal_path` under `.build/`, `cursor: null`, `backlog: false`, `terminal: false` and
`closed: false`. Bind these states to the candidate/command. Native objects use separate
`observer-native:ID` keys; terminal objects use `observer-terminal:ID`. Never share a terminal path
or native key between sources. A launch that already terminated must save its full native object
and artifact first and initialize `terminal: true`; it then drains without polling.

The step below polls independent handles concurrently. Each worker stores its full native object
before waiting for another source or reading its final projection. Ready journals drain one page
per turn through a shared queue. Each active journal's EOF is fixed at its initial metadata read;
a newly terminal journal instead uses its final EOF. Appends cannot extend the current step.
`observer-max-pages` optionally bounds total projection work (default 100 pages); pending cursors
and snapshot EOFs survive the step. Resume pending drain without another native poll. Terminal
sources drain to final EOF; a trailing partial record is an observation diagnostic. Native completion
and journal completion are separate facts. Closed handles are never polled again.

```js
// @exec: {"yield_time_ms": 60000, "max_output_tokens": 24000}
// observer-poll-template
const quote = value => "'" + String(value).replaceAll("'", "'\\''") + "'";
const ids = load("observer-sources");
let pages = 0, draining = false;
const ready = [];
const limit = load("observer-max-pages") ?? 100;
const persist = source => store("observer-source:" + source.id, source.state);
const report = (source, fields) => notify(JSON.stringify({source: source.id, ...fields}));
async function drain() {
  draining = true;
  while (ready.length) {
    const job = ready.shift(), {source, resolve} = job, state = source.state;
    if (pages >= limit) {
      state.backlog = true;
      persist(source);
      report(source, {pending: true, cursor: state.cursor, eof: state.pending_eof});
      resolve();
      continue;
    }
    pages++;
    try {
      const command = "python3 dev/project-run-events.py --compact --max-bytes 8192 " + quote(state.journal)
        + (state.cursor === null ? "" : " --cursor " + quote(JSON.stringify(state.cursor)))
        + (state.pending_eof === undefined ? "" : " --until " + state.pending_eof);
      const native = await tools.exec_command({cmd: command, max_output_tokens: 24000});
      if (native.exit_code !== 0) throw new Error("projection failed: " + native.output.trim());
      const delta = JSON.parse(native.output);
      if (!delta.cursor || !Array.isArray(delta.events) || typeof delta.backlog !== "boolean")
        throw new Error("invalid projection response");
      state.cursor = delta.cursor; // Accept the whole page before advancing its cursor.
      state.backlog = delta.backlog;
      state.pending_eof = delta.eof;
      persist(source);
      if (delta.events.length) report(source, {events: delta.events});
      if (delta.backlog) ready.push(job); // Round-robin among all ready sources.
      else {
        delete state.pending_eof;
        if (state.terminal) {
          state.closed = true;
          if (delta.incomplete_bytes) report(source, {observation_error: "incomplete terminal journal tail",
            incomplete_bytes: delta.incomplete_bytes});
        }
        persist(source);
        resolve();
      }
    } catch (error) {
      state.projection_disabled = true;
      state.backlog = false;
      persist(source);
      report(source, {observation_error: error.message});
      resolve();
    }
  }
  draining = false;
}
function enqueue(source) {
  return new Promise(resolve => {
    ready.push({source, resolve});
    if (!draining) void drain();
  });
}
await Promise.allSettled(ids.map(id => (async () => {
  const source = {id, state: load("observer-source:" + id)}, state = source.state;
  if (state.closed) return;
  // Metadata only: freeze active EOF before polling; no final artifact/projection read yet.
  if (!state.terminal && !state.backlog && !state.projection_disabled) {
    try {
      const snapshot = await tools.exec_command({cmd: "python3 -c "
        + quote("import os,sys; print(os.stat(sys.argv[1]).st_size)") + " " + quote(state.journal), max_output_tokens: 1000});
      if (snapshot.exit_code !== 0 || !/^\d+\s*$/.test(snapshot.output)) throw new Error("journal snapshot unavailable");
      state.pending_eof = Number(snapshot.output.trim());
    } catch (error) {
      report(source, {observation_error: error.message});
      state.projection_disabled = true;
    }
  }
  if (!state.terminal && !state.backlog) {
    const native = await tools.write_stdin({session_id: state.session_id, chars: "", yield_time_ms: 55000});
    store("observer-native:" + id, native); // FULL object FIRST, before waiting for peers.
    if (native.exit_code !== undefined && native.exit_code !== null) {
      state.terminal = true;
      delete state.pending_eof; // Terminal drain captures final EOF after native completion.
      store("observer-terminal:" + id, native);
      persist(source);
      report(source, {terminal: true, native_exit_code: native.exit_code,
        native_terminal: state.terminal_path});
      const body = JSON.stringify(native, null, 2) + "\n";
      try {
        const saved = await tools.apply_patch("*** Begin Patch\n*** Add File: " + state.terminal_path + "\n"
          + body.trimEnd().split("\n").map(line => "+" + line).join("\n") + "\n*** End Patch");
        if (saved?.isError) throw new Error("native artifact save rejected");
      } catch (error) {
        report(source, {capture_error: error.message, native_key: "observer-terminal:" + id});
      }
    }
  }
  persist(source);
  if (!state.projection_disabled) await enqueue(source);
})().catch(error => notify(JSON.stringify({source: id, observation_error: error.message})))));
```

Unchanged steps emit no text/notify. Reports use immediate `notify` delivery because `text` is buffered
until the cell returns. Material native failures are reported as soon as received;
material journal failures are reported as each page is accepted, while other workers may still be
waiting. A rejected source does not discard another source's cursor or full native result. Artifact
save failure retains the terminal object in its own persistent key and reports capture separately.
Projection errors retain the accepted cursor and disable projection until explicitly repaired;
continue native polling through completion and cleanup. The full native `exec_command`/`write_stdin`
object remains authoritative for process exit; a producer JSON result cannot replace it. The template
is an observation step, not a runner, receipt writer or replacement controller. Its host-free checks
are `python3 -B dev/project-run-events-test.py` and `node dev/observer-poll-test.mjs`.

For GitHub runs, initialize `github-sources` with stable `REPOSITORY/RUN_ID` IDs and separate
`github-source:ID` states containing `repository`, `run_id` and `closed: false`. The full native query
and decoded API response have separate per-source keys. This example adds no network behavior to
the projector.

```js
// github-observer-template
const githubIds = load("github-sources");
await Promise.allSettled(githubIds.map(async id => {
  const state = load("github-source:" + id);
  if (state.closed) return;
  try {
    if (!/^[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+$/.test(state.repository) || !/^\d+$/.test(String(state.run_id)))
      throw new Error("invalid GitHub run identity");
    const native = await tools.exec_command({cmd: "subyard-github run -- gh api repos/" + state.repository
      + "/actions/runs/" + state.run_id, max_output_tokens: 24000});
    store("github-native:" + id, native);
    if (native.exit_code !== 0) throw new Error("GitHub status query failed");
    const response = JSON.parse(native.output);
    store("github-response:" + id, response);
    if (response.id !== Number(state.run_id) || typeof response.status !== "string"
        || !(response.conclusion === null || typeof response.conclusion === "string"))
      throw new Error("invalid GitHub run response");
    const changed = state.status !== response.status || state.conclusion !== response.conclusion;
    state.status = response.status;
    state.conclusion = response.conclusion;
    state.closed = response.status === "completed";
    store("github-source:" + id, state);
    if (changed) notify(JSON.stringify({source: id, status: response.status, conclusion: response.conclusion, closed: state.closed}));
  } catch (error) {
    notify(JSON.stringify({source: id, observation_error: error.message}));
  }
}));
```

#### Claude Code mechanics

Launch the prescribed command once with the Bash tool and `run_in_background: true`. The harness
notifies the session when the process exits, with its exit status and output file; that
notification is the native completion result. Do not poll the output file or sleep in the
foreground to detect completion.

Follow journal progress with one Monitor whose command runs the projector loop below. Each stdout
line becomes a notification, so only accepted material events and observation errors reach the
model. The cursor file is written only after a successful projection, before its events are
printed; a projection error keeps the accepted cursor, stops the loop and must be reported.
Monitors expire after at most 30 minutes; re-arm the same loop with the same cursor file.

```sh
journal=.build/acceptance/events.jsonl   # the runner's journal
state=.build/observe/release.cursor      # accepted cursor; absent before the first read
interval=60                              # 0 = final drain: stop when no backlog remains
mkdir -p "$(dirname "$state")"
while :; do
  args=(--compact --max-bytes 8192 "$journal")
  [ -s "$state" ] && args+=(--cursor "$(cat "$state")")
  if ! out=$(python3 dev/project-run-events.py "${args[@]}"); then
    printf 'observation_error %s\n' "$out"; exit 1
  fi
  jq -c .cursor <<<"$out" > "$state.tmp" && mv "$state.tmp" "$state"
  jq -c '.events[]' <<<"$out"
  jq -e .backlog <<<"$out" >/dev/null && continue
  [ "$interval" = 0 ] && { jq -c '{incomplete_bytes}' <<<"$out"; break; }
  sleep "$interval"
done
```

After the completion notification, save it as described above, stop the Monitor, and run the same
loop once in the foreground with `interval=0` to drain to the final EOF. A nonzero
`incomplete_bytes` there is an observation diagnostic. Native completion and journal completion
remain separate facts.

For GitHub runs, use a Monitor that queries each open run about every 60 seconds and prints one
line per status change, including every terminal `conclusion`; it exits when all runs are completed.

### Evidence handoff and cache cleanup

Before an expensive run, identify the smallest useful existing failure artifacts and which
will disappear with fixture/VM cleanup. Preserve their original bytes in the task's existing
private output directory before disposal, with bounded capture and restrictive access; hashes
and paths alone cannot recover deleted content. Keep secrets out of model output and tracked
files; return only safe bounded excerpts. Use the existing runner/fixture capture path rather
than another collector. A missing capture capability belongs to the owning fixture's repair.

On failure, save the native outcome first when available, then the minimal useful failure bytes
and safe excerpt with existing artifact paths, let runner cleanup/release finish, and return one
result. Capture from disposable storage must happen before it is deleted, even when the final
native outcome arrives only after cleanup. Preserve capture failure/refusal separately from the
original test exit; missing evidence stays incomplete and never authorizes a blind rerun.

Logs, receipts, native terminal objects and candidate bundles are temporary task artifacts.
Retain original records, launch bindings and complete logs while the task is active, including
failed, interrupted, blocked and incomplete outcomes and unavailable measurements. Keep sensitive
artifacts private; preserve safe redacted views for handoff. If retention would expire, copy the
needed bytes into the task's existing `.build` output directory and verify their hashes.
Never reconstruct missing artifacts. Copying records does not import a PASS onto another candidate.

After checks, review and runner cleanup, retain only concise key findings in the owning reference
or private overlay: the tested scope, source/candidate and baseline identities, outcomes, remaining
limits and any necessary reproduction steps. Do not commit task logs, receipts or bundles to Git.
Permanent log storage or copies outside the task cache are not required.

Then stop task-owned temporary helpers and remove only explicitly identified, completed task-owned
cache directories without asking for permission again. Confirm that their runners and leases have
finished and that no registered live
worktree or running application uses those paths. Preserve active sibling runs and shared build
outputs; never clear the whole `.build` as a handoff step. Keep original records until their review
and concise findings are complete. Cache cleanup does not require another VM acceptance run.

### Repair after a failure

Start with the observed native outcome and bounded failure excerpt linked to its full log.
Classify the cause as product, fixture or environment, then choose the smallest existing
diagnostic. State the hypothesis, owning files/check, expected difference and stop condition
before expanding reads. Fix the cause and run affected checks; batch independent repairs before
freezing a new candidate when needed. Before an expensive retry, verify the changed prerequisite
with its existing check and consult installed CLI help when invocation/compatibility is uncertain.
Record the concrete rerun reason in the current task, using existing evidence pointers.

During development, before cancelling an active check or repeating a passed one after a change,
identify its affected runtime, fixture or shared inputs; a new fingerprint alone is not a reason to
repeat an unaffected development check. A release candidate runs every release check itself:
[results never move between candidates](reference/release-publication.md#acceptance-collector).
Supporting diagnostics do not replace required fresh, continuous or full end-to-end gates.

### Report deviations from the guide

If execution or reporting differs from this guide, promptly notify the operator before the
final task report: expected vs observed behavior, safe command/check and run identity,
evidence paths, and impact on coverage, result confidence or cleanup.
After reporting and investigating, correct code or outdated docs within the authorized scope
and verify; affected acceptance stays unconfirmed until valid evidence exists. Do not conceal
the discrepancy or weaken gates. A correctly reported failure/capacity refusal is an outcome,
not itself a guide deviation.

## Run the core checks

`make test` runs the basic Go tests and profile host-free checks. Core Go tests use
`-count=1` so repository-inventory checks execute even when their package code is unchanged;
the Go build cache still applies. To run only the core Go tests, use
`TMPDIR=/tmp go test -count=1 ./cmd/... ./internal/...`.

`./tests/run.sh` checks the current source files, including uncommitted edits. No Git history,
clean checkout, base commit or `.git` directory is required. Install the tools listed in
[the test guide](test-vms.md), including Git and ripgrep: tests of Git behavior create their own
temporary repositories. The release packaging test uses a disposable copy of the current public
files because it adds fixtures; that copy needs no Git metadata.

When the checkout is a Git work-tree root, `./tests/run.sh` ends with `checkout-unchanged`.
It fails when the run added or removed a path outside `.build/`, in the checkout or in an
optional `private/` clone. It compares path lists from `git ls-files`, with ignored directories
collapsed, so content edits and Git status changes of existing paths during the run pass. In
`private/` it ignores `tasks/`, `questions/`, `reference/`, `spec/` and top-level `*.md`. It also
fails when the run rewrote an untracked file of the retired `private/` config overlay
(`yards/`, `agents/`, `config.env`), which tests seed as checkout fixtures: a leak left by an
earlier run is otherwise part of the starting state. A run that fails earlier still prints these
changes. Outside a Git work-tree root the check is skipped.
The runner also sets `PYTHONDONTWRITEBYTECODE=1`.

Keep the launching shell alive for ordinary host-free runs. Bare `&` is not a supported
way to detach: the process supervisor identifies its caller when Python starts, so a
shell that exits during startup can either precede or trigger caller-death cancellation.
To let a run outlive that shell, use `nohup` with redirected output, optionally prefixed
with `setsid`. Ignoring SIGHUP through `nohup` opts out of caller-death cancellation;
`setsid` alone changes the session but does not opt out.

`make test`, `./tests/run.sh`, the host-free profile runners and `dev/process-coverage.sh`
point `TMPDIR` into `/tmp`, independently of a workspace-local `TMPDIR`, so
Orca cannot discover their fixtures in the working project. Tests create disposable Git
repositories and worktrees under `$TMPDIR`. When invoking an individual test script or `go test`
directly while `TMPDIR` points into a workspace, use `TMPDIR=/tmp`: `.gitignore` does not prevent
Orca from discovering nested Git roots, including those under `.build`.
Test worktrees must belong to fixture repositories.
Reserve `.build` for artifacts and logs; persistent development worktrees can remain there.
Representative local discovery tests share one Git directory across their checkout paths;
hook-observation tests use synthetic Git metadata. Ordinary Orca projects acceptance uses
small native fixtures; mass Git-root generation belongs only to the
[extended/manual diagnostic](#extendedmanual-diagnostics) on a leased disposable VM.

Use `./tests/run.sh --shell TEST.sh ...` for selected manifest entries. CI passes
`--shuffle SEED` to the core shell and profile runners. Both print the seed for replay.
The core runner shuffles across unit, contract and integration suites after preflight and build.
`./tests/run.sh --shell --part I/N` runs one CI part; it takes no test names.

The runner prints one start/result line per check and a final `SUMMARY` with its
status, check count, elapsed seconds and original exit code. Successful check output
stays in separate logs under a unique `.build/test-runs/run.*/` directory. On the
first failure it stops, prints the full failed Go check output or the last 40 log lines
for other checks, and points to the complete log.
`RESULTS` and `SUMMARY` identify the run's `summary.tsv`, which has these columns:
`kind`, `suite`, `check`, `status`, `exit_code`, `duration_seconds`, `log`.
SIGINT and SIGTERM exit with 130 and 143 respectively; the active check and run are recorded as
failed with that status, rather than passed with partial output.
Log names are relative to that summary's directory. Each completed check has a
`check` row, and the final `run` row reports the whole invocation with suite `all`, `go` or
`shell`. A missing final row means the run did not finish reporting. Absent checks have no
result. Durations use Bash's elapsed seconds and may be zero for short checks. Separate
invocations never overwrite each other's results. Local core logs keep the newest 10 runs
under `.build/test-runs`.
On failure, CI uploads each affected job's verification console output and any core logs
and summaries as `ci-host-free-<go|shell-<part>|profiles>-<attempt>`. Release uploads the same
for each of its parts as `release-host-free-<go|shell-<part>|profiles>-<attempt>`. Both retain
these artifacts for seven days. Read the summary first and open only the relevant log when
a check fails.

The two top-level host-free runners (`tests/run.sh`, `dev/test-profiles.sh`) and their
Makefile entrypoints give each invocation a private root under `/tmp`, with `TMPDIR`
and `GOTMPDIR` (and `SUBYARD_OWNER_LOCK_ROOT`, below) pointing into it. Each dispatched
check gets its own scratch and log directory. Nested runners and their children inherit the
exclusive flock on the run root. The owner removes the unlocked root, or the next run does.
Descendants started with closed descriptors (the Python `subprocess` default, `sudo`, `ssh`)
do not hold the lock, so a root can be removed while such a process still writes into it.
Lane controllers that source `dev/agent-e2e.sh` (P0 and the core and profile `tests/e2e`
controllers) re-execute in place inside the same kind of root through `enter_lane_run_temp`
after argument validation; `dev/agent-e2e.sh` itself does so only for commands that take a
lease, after parsing them. Both release the root on exit. A killed lane controller leaves only
a root that the next lane controller or host-free run removes. Broker reads, `--prepare` and
`--help` keep no scratch and never enter a root or sweep.
In a `subyard-dev` yard a daily timer also removes such roots once they are older than seven
days.
The next invocation removes abandoned sibling roots only after taking their lock and
validating an inode-bound receipt. Cleanup uses pinned directory fds and does not cross
mounts. Unknown directories, symlinks, incomplete or invalid receipts, and live locks
are preserved. Profile runners share the caller's process group, so group signals reach
their children directly. A PID-only INT or TERM stops dispatch without signalling running
profiles or other group members; the dispatcher waits for those profiles and exits with
130 or 143. The shell wrapper forwards these signals only to the dispatcher and waits.

Owner lock and epoch files of temporary data homes follow `SUBYARD_OWNER_LOCK_ROOT` into
the run root instead of accumulating in `/tmp/subyard-owner-locks-<uid>`. A Go test binary
refuses owner coordination without that variable; a package whose tests reach it runs
them through `testkit.RunWithOwnerLockRoot` in its `TestMain`, which provides and removes
a private root when no runner did; the next test binary removes a root whose binary was
killed once no process holds it. Handlers that re-enter `yard` inherit the variable, and a
shell test run directly gets a root below its own temporary root from `setup_test_context`,
or sets one itself when it builds its own data home.
A test that starts a process with a hand-built environment passes the variable on; the cli
fixtures fail a test whose data home still coordinated in the shared directory.

A descendant that closes inherited fds and outlives its runner cannot retain the lock;
it may lose its scratch at the next run. SIGKILL before receipt publication leaves an
unknown directory for manual inspection. Direct individual tests still own their normal
trap or `t.Cleanup` cleanup; crash recovery belongs to the top-level runners.
`SUBYARD_KEEP_FAILED=1` explicitly preserves failed engine-release and source-constructor
fixtures outside the run root for diagnosis. Otherwise only failure logs are retained.

Host-free shell fixtures use a 30-second Incus agent deadline with margin for slow
CI scheduling instead of real VM boot deadlines. Tests of the deadline itself explicitly
select their intended timeout.
Keep fake responses current when shared lifecycle adapters gain new probes; include
captured fixture output and command logs when a fixture fails.

Profile-specific assertions live in `config/profiles/<name>/tests/`. Each shipped profile must own a
host-free `tests/run.sh` and, when it has live scenarios, `tests/e2e/acceptance.sh`. The shared
`dev/test-profiles.sh` runner enumerates every profile directory and checks all required entrypoints
before running any of them. A missing entrypoint is reported as incomplete and exits nonzero; a
profile can declare `tests/run.not-applicable` or `tests/e2e/acceptance.not-applicable` with a reason
only when that runner is mutually exclusive with the declaration. The reserved `default` profile is
the only built-in exception. A requested incomplete live runner keeps release acceptance incomplete.

Run all profile host-free checks with `bash dev/test-profiles.sh`, or invoke one profile's runner
directly. The shared host-free runner, including under `make verify`, runs up to three profiles
at once and reports every result. Each invocation keeps a combined stdout/stderr log per profile
under `.build/profile-test-runs/run.*/` and prints the log on failure. CI retains those logs for
seven days. Set `SUBYARD_PROFILE_TESTS_SERIAL=1` to run one profile at a time and stop at the first
failure. Core tests exercise generic APIs with synthetic fixtures; profile tests check their preset
and runtime through those APIs. Profile test directories are excluded from runtime release bundles.
For profile-owned live checks, use `bash dev/test-profiles.sh --e2e --slot N` or a profile's
`tests/e2e/acceptance.sh` directly, following the VM allocation guide below. The shared runner
forwards arguments. Each profile owns its fixtures, assertions and lease cleanup.

Release acceptance inventories core and all shipped profiles against the same candidate, including
host-free checks and the compatibility matrix. With a schema version 2 catalog, each release lane
runs at its [declared placement tier](reference/release-publication.md#release-levels) or stronger,
and a full release uses VMs for every physical check except the
[`CI_HOSTED_RUNNER` checks](reference/release-publication.md#hosted-release-checks),
which run on the hosted runner. Release smoke runs on three VM images, and
eligible VM checks run through Release VM checks on GitHub-hosted runners. Its nested-VM checks
run on Intel runners only, in copies with retry runs like the Periodic nested job below; see
[hosted release checks](reference/release-publication.md#exact-candidate-hosted-release-checks).
See [Subyard dev-flow](../.agents/skills/subyard-dev-flow/SKILL.md#choose-checks-by-risk) for branch
and release tier selection.

#### Periodic E2E on hosted runners

The Periodic E2E workflow (`.github/workflows/periodic-e2e.yml`) runs the long VM checks of release
acceptance on GitHub-hosted runners, so their failures surface between releases. It checks the latest
`master` commit at 00:23 and 12:23 UTC on `debian-13`, at 06:23 and 18:23 UTC on
`ubuntu-24.04` and at 21:23 UTC on `ubuntu-26.04`. A separate daily run at 05:00 UTC uses Debian 13 VMs for release lanes whose
full-release tier is VM and whose regular schedules use only runners or system containers. Dispatch with
`release_vm=true` to use the daily selection. The triggering cron entry determines the image
even when GitHub starts the run late. Each regular slot checks coverage for its own commit and
image. A completed push or regular scheduled run
counts when its `pool` and `supersede` jobs succeeded and the run finished without cancellation. The workflow reads
the scheduled run title for its image and treats older unlabelled schedules and `ci-probe/**`
pushes as Debian runs. A failed check after pool success can be repeated with Re-run or a manual
dispatch. A scheduled slot on a covered commit still runs `candidate` and `pool` and skips the
check matrix and supersede, so a changed upstream build fails within one slot on a commit that
passed before. Such a pool-only run does not count as coverage. Each check job's summary names the exact Incus packages on the runner and in the
test yard, also kept in `incus-builds.log` once the pool is installed.

On every branch, a new full run replaces the unfinished earlier full run for the same image and,
when it proceeds to testing, stops the Intel retries of full runs for that image. Runs for another
image or branch keep running. Selected checks and daily release VM checks run independently of
full runs, as do their retries.
Main runs and retries show the image in their titles; `ci-probe/**` pushes are Debian runs.
Known limits:

- A re-run keeps its run ID, so re-running an old full run after a newer one was cancelled can lose
  the re-run's Intel retry; re-run the newest full run instead.
- Retry chains of selected checks started on a branch before this replacement scheme reached it
  carry the old titles, so a full run can cancel them; let them finish or cancel them by hand first.

A red check is a finding to fix early. Periodic E2E
is separate from [release acceptance](reference/release-publication.md#acceptance-collector).

`dev/ci/plan-periodic-checks.py` and the release collector share the loader for the
[core and profile check declarations](reference/release-publication.md#acceptance-collector).
Published upgrades
use the TSV's `direct`/`refusal` expectation (`anchor` and `hop` rows are direct) and the catalog's
exact agent selection; uncatalogued direct rows run agent-free and refusal rows run the refusal
scenario as `published:VERSION`. A `published_classes` group in the catalog runs only its oldest
member's lane, plus the previous release's own; its other members run neither lane.
[Pinning a release](reference/release-publication.md#agent-release-workflow) says how to
extend a group. The Periodic matrix lists separate runs for full P0 lanes in
catalog order, skips the local-only `boundary` lane, and uses `p0:` aliases for split
release checks. The `pool` job first installs the candidate's `test-vms` service on a
runner and holds one real lease; each check or batch of checks then runs on its own
fresh runner through `dev/ci/periodic-e2e.sh`, which refuses to run anywhere but a disposable hosted runner. The runner
becomes an ordinary owner with the packaged candidate. A dispatch can select
`image=debian-13`, `image=ubuntu-24.04` or `image=ubuntu-26.04`. Manual dispatches default
to Debian 13, which is also the image used by `ci-probe/**` pushes. The planner passes
`--image` to the hosted wrapper for every lane, and the pool boundary check uses the same image.
The wrapper gives lane controllers a lease image default,
which the shared client sends to the hosted broker. The broker creates leases from the matching
Incus VM base. Intel retries retain the original image. Lane IDs and fixture images inside the
leased VMs are shared across the dispatch choices.
Runners share egress addresses, so anonymous Docker Hub pulls hit its rate limit. The wrapper
therefore names `https://mirror.gcr.io` as the Docker Hub mirror for Periodic lanes and hosted
release acceptance; the guest command forwards it, and
lanes that pull images add it to their test yard's Docker before the first pull
(`dev/e2e/lib-docker-mirror.sh`). Docker still pulls from Docker Hub when the mirror fails.
GitHub also refuses release downloads to some runners with HTTP 403, for minutes at a time. The
`key-tool-archives` action keeps the pinned age and SOPS archives in the Actions cache and puts a
`curl` before the system one on the runner and in leased guests. It always tries the real download
and uses the stored archive only after a 403, 429 or 5xx answer; the installer checks the pinned
SHA-256 either way. Yards that a nested VM sets up, and other GitHub downloads, have no such copy.
The `pool`, `check` and Intel `nested` jobs use the bounded runner/P0 snapshots and failed-log
tails [listed in hosted check diagnostics](reference/release-publication.md#exact-candidate-hosted-release-checks), uploaded on every outcome as `pool-diagnostics-ATTEMPT`,
`diagnostics-JOB_INDEX-ATTEMPT` and `nested-diagnostics-JOB_INDEX-ATTEMPT`. Their `runner/check.log`
contains check output, including native cleanup output (a batch keeps each check's output in
`runner/check-ID.log`, and the lease events after the check started under the `ID-` prefix,
or a note in `ID-events-scope.txt` when the broker sequence before it could not be read), and their broker event records survive
interruption when final steps can run. Their redacted `runner/broker-state.log` adds the test
yard broker's slot failure reasons, image build state, spool and Incus and broker journals.
For nested VM failures, `dev/e2e/cpu-facts.sh` prints `cpu-facts` lines at each level: the
runner's in its `facts` steps, each leased VM's once before its first command, and on a nested VM
readiness or nested-teardown failure the leased VM's again with the failed VM's. They name the CPU
model, microcode, flags and VMX flags, KVM nesting, the Incus packages, QEMU version and OVMF
builds (a 32-digit SHA-256 prefix, which snapshot redaction keeps), the `-cpu` argument QEMU got
for each running VM and, when its agent answers, the CPU it sees. While `incus.service` is
inactive no Incus client call is made, so a dormant daemon stays dormant. Logs are staged under the runner temporary directory rather
than the managed candidate workspace; the upload path therefore matches the capture path. Jobs run
as root on the runner and hold no secrets, so the workflow never runs pull request code.

Published upgrade lanes use only v0.36.0 or newer. Below the anchor the planner has only the
Periodic `published:0.35.0` refusal check; the schema-1 source-upgrade lanes are retired. Host-free
`compatibility` exercises the actual v0.36.0 updater against the packaged candidate,
including read-only inspection and retained settings/data. The `p0:init-settings` check
runs by default in Periodic E2E and covers config apply/status with a guest file hash.
The hop lane, `vm:published-upgrade/0.42.0`, seeds an
explicitly synthetic retained schema-1 Git settings manifest on the supported hop,
checks that candidate update preserves it, then migrates it with `config sync`.

Checks that boot a VM inside the leased VM run only on Intel runners outside Hyper-V. Hosted
runners are VMs under Azure Hyper-V (lscpu `Hypervisor vendor: Microsoft`) or KVM, on Intel or AMD
CPUs, and the runner label cannot choose either. Every AMD runner seen since 2026-11-15 runs under
Hyper-V, and there nested SVM is too slow for these checks: in the 2026-11-06 layer probe the
innermost VM's firmware took 74 s or was not reached in 241 s, and no guest agent started in
300 s, against 9 s and 97 s on Intel under the same hypervisor. AMD under KVM was never seen or
measured, so AMD stays skipped. Intel runners under Hyper-V are skipped too, as a scheduling
decision: nested guests there crashed with corrupted memory (firmware invalid opcodes, guest kernel
faults, a guest heap corruption, a crashed process in the leased VM). Since 2026-12-01 such crashes
hit 4 of 27 nested jobs under Hyper-V and none of 554 under KVM, on several CPU models. They follow
the hypervisor rather than a CPU model, but the cause is not isolated: every Intel runner under KVM
was a Xeon 6975P-C. On an AMD or Hyper-V runner the job explains the
skip, and a `reschedule` job dispatches runs at the branch's latest commit with titles starting
with `Nested VM checks on Intel, attempt N, for run X`. A retry runs each check on three runners
at once and is repeated up to 30 times; checks that never reached Intel fail that last run as not run.
A later copy that reaches Intel after an earlier copy of the same check started on Intel skips the
check, so normally one copy runs it.
Only the `reschedule` job may
start runs, and the `supersede` job cancels replaced ones; neither checks out code.

Each matrix entry carries the tier its catalog declares; periodic-only checks declare their own.
A `vm` or `system-container` check leases from the candidate pool on its runner. The planner copies
`lease.cpu` to the matrix's `cpu` field when present, and the hosted wrapper uses it to size the
pool's VMs. The resolved VM tier and a declared `nested-vm` need select the Intel job and its CPU
exclusions and retries. Periodic schedules
`runner` checks only in the `ubuntu-24.04` plan. A runner check whose `tier_by_image` names `vm`
for `debian-13` and `ubuntu-26.04`, such as `vm:p0-yard-maintenance`, the P0 `release` and
`nested-teardown` lanes, `periodic:disk-tmp-acceptance` and the release runner checks of the
Android, telemetry and test-vms profiles, also runs on the `vm` tier there, with Intel scheduling.
`dev/ci/runner-lease.sh` grants the hosted job itself as the single guest. These jobs skip the pool
and Intel retry scheduling. `periodic:container-pool`
proves a system-container lease on the candidate pool (acquire, SSH, release, empty slot project)
outside the `pool` gate, so a container defect does not skip the VM checks behind it.

Short `system-container` checks share runners in batches. `dev/e2e/check-groups.json` lists them with
their measured median minutes; the workflow plans with `--batch`, and the planner packs the
selected members, longest first, onto as few runners as keep each one within `runner_minutes`,
counting `setup_minutes` for the pool. Full runs and dispatches of several such checks both
batch; one selected check runs alone. A batch job, named `batch:system-container/N`, installs
the candidate pool once and then runs its checks in turn. Each check leases its own fresh
container, has its own result row, log and annotation, and runs under its declared timeout or
the group's `timeout_minutes`. After each check the job waits up to 25 minutes until the broker
reports slot 1 available and its project is empty, which covers the expiry of a lease that a
killed check could not release and a quarantined slot that recovers. Every broker and Incus read
has a hard bound. A failed or timed-out check does not stop the next one; a slot that does not
become available skips the rest of the batch. A check starts only when its bound, the kill grace,
its failure diagnostics and the slot wait all end 10 minutes before the step limit; otherwise it
is recorded as not run. Any failed, skipped or unrun check fails the batch job; re-run it, or
dispatch the failed IDs. The job keeps its verdict in memory and prints it last: it passes only
when the runner and pool setup succeeded and every check succeeded with its result row, the
in-progress marker and the slot wait. The result table, logs and markers only report; a check can write to them, and they
are never read back for the verdict. A killed job records no verdict and fails, and after a
failed write its export may lack that row or log. `runner/running.tsv` names the check in progress, so an interrupted
job shows which check it stopped in. The diagnostics artifact keeps the result table and a tail of
every started check's log before other files. A check whose median alone fills a runner keeps its own job.
`runner` checks keep a runner each, because a runner lease is single-use per job, and `vm`
checks keep theirs. Batches never run in the Intel `nested` job, so Intel retries are unchanged.
Update the medians when a member's duration changes materially or a check joins the group.

When a placement needs an explanation, set `tier_reason` to a code from `TIER_REASONS` in
[`dev/release-acceptance.py`](../dev/release-acceptance.py). Inventory and Periodic planning
reject unknown codes. The Periodic matrix shows the corresponding description.

Periodic-only `vm:incus-apparmor-probe` installs the packaged candidate on one standard VM and
checks failed AppArmor probes, both real Incus AppArmor transitions and nested Docker preservation.
The inner Incus must start with AppArmor enabled; the fixture refuses a disabled baseline and
restores its marked override before teardown. It runs in the ordinary `checks` matrix because it
creates a container, without booting a further VM. See the [focused probe recipe](test-vms.md#test-lanes-and-gates).

The periodic-only `periodic:config-sync` check runs by default and can be selected with `checks`.
It leases a system-container pair for installed configuration sync over SSH/Git, using the ordinary candidate
bundle. Its controller budget is 45 minutes plus 10 minutes for TERM cleanup; a hosted run took
17 minutes. It is outside the release catalog and release acceptance; changes listed in
[coverage ownership](#coverage-ownership) require this lane.

The `periodic:nm-guard/fresh` check uses the selected
lease image and runs by default. It is outside release acceptance. So are
`periodic:yard-network-policy` and `periodic:proxy-address-boot`, which run the same-host network
policy and delayed proxy-address boot acceptance from the [VM guide](test-vms.md), and the guest
temporary storage check `periodic:disk-tmp-acceptance`. It boots a VM inside its lease, so it runs on
the hosted runner on Ubuntu 24.04 and as a nested check on Intel on the other images; its restarts
are yard stops and starts, not host reboots.

A manual dispatch can name the check ids to run in `checks`. The planner refuses the dispatch if
any requested check is unavailable for its image, or if `checks` is not empty but names no check
id. Leave it empty for the default checks. The declared dispatch-only checks below use the normal
candidate bundle. For `periodic:integration-remote`, the controller rebundles the candidate's
source so the fixture can build a runtime with a synthetic profile. Declared controller budgets
include lease setup and fixture execution, followed by up to 10 minutes for TERM cleanup. When no
budget is declared, the controller or workflow supplies it. Intel retries use the same check ID
and image. Rows without fixture notes show the declared entry point and arguments.

<!-- BEGIN generated dispatch-checks -->
| Check ID | Controller budget | Tier | Lease VMs | Fixture |
| --- | --- | --- | --- | --- |
| `p0:dependencies` | Default | system-container | 1 | `bash dev/e2e/p0-acceptance.sh --lane dependencies` |
| `periodic:incus-group-reexec` | 30 min | system-container | 1 | `bash dev/e2e/incus-group-reexec.sh` |
| `p0:real-incus` | 90 min | runner (ubuntu-24.04), vm (debian-13), vm (ubuntu-26.04) | 1 | Real Incus container and nested VM lifecycle |
| `p0:reboot-verify` | 90 min | vm | 1 | Published anchor upgrade, rollback to the anchor and roll-forward, two reboots |
| `periodic:entity-naming-acceptance` | 60 min | vm | 2 | Real SSH, host registration and identity lifecycle |
| `periodic:preview-acceptance` | 90 min | vm | 2 | Local and remote container previews with a synthetic Tailnet route |
| `periodic:preview-acceptance/canonical` | 90 min | vm | 2 | Canonical remote project routing |
| `periodic:preview-acceptance/codex-export` | 90 min | vm | 2 | Codex export over real SSH with a synthetic desktop handler |
| `periodic:status-fast-acceptance` | 45 min | vm | 1 | Real Incus container space/cache and bind-mount accounting |
| `periodic:producer-lifecycle` | 120 min | vm | 1 | Real container and synthetic profile producer lifecycle |
| `periodic:interrupt-walk/removal` | 90 min | vm | 1 | `bash dev/e2e/interrupt-walk.sh --removal` |
| `periodic:yard-adoption` | 60 min | runner (ubuntu-24.04), vm (debian-13), vm (ubuntu-26.04) | 1 | Container and nested VM adoption; a container converted from a 0.41.0 continuation record |
| `periodic:integration-remote` | 60 min | vm | 1 | Real loopback SSH and exact remote plans |
| `periodic:operator-extras-upgrade` | 60 min | vm | 1 | Core KVM device attachment on the published anchor and detach on the candidate |
| `periodic:broker-storage-contract` | 45 min | runner (ubuntu-24.04), vm (debian-13), vm (ubuntu-26.04) | 1 | Real storage adapter and a firmware-only nested VM |
| `profile:amnezia/published` | Default | vm | 2 | `bash config/profiles/amnezia/tests/e2e/acceptance.sh --lane published` |
| `profile:amnezia/published-hop` | Default | vm | 2 | `bash config/profiles/amnezia/tests/e2e/acceptance.sh --lane published-hop` |
| `profile:android/share-vm` | Default | runner (ubuntu-24.04) | 1 (`android-test`) | `bash config/profiles/android/tests/e2e/acceptance.sh --lane share-vm` |
| `profile:android/recovery` | Default | runner (ubuntu-24.04) | 1 (`android-test`) | `bash config/profiles/android/tests/e2e/acceptance.sh --lane recovery` |
| `profile:github/installed-worker` | 120 min | vm | 2 | Installed worker with synthetic credentials and real SSH/SOPS sync |
| `profile:test-vms/service-container` | 120 min | runner (ubuntu-24.04), vm (debian-13), vm (ubuntu-26.04) | 1 (`android-test`) | Service registration with a held nested lease |
<!-- END generated dispatch-checks -->

Checks whose contract does not depend on the
lease image run by default only on some images and are `manual` on the others: the
`published:*` upgrades, `vm:published-upgrade/anchor`, `periodic:incus-stable` and
`periodic:zabbly-download-smoke` only on `debian-13` (the Zabbly repository suite follows the guest OS, so checking an Ubuntu suite
needs a dispatch that names the check), and the profile service lanes other than the test-VM pool and nested ones only
on `debian-13` and `ubuntu-24.04`. The separate Stale runs workflow cancels
runs of any workflow whose latest attempt has been queued or in progress for over a day, because such
a run holds its concurrency group.

Standard VM checks for a pull request run here, not as a required status check. Dispatch the lanes
selected by the risk policy on the pushed branch (ids as printed by `dev/ci/plan-periodic-checks.py`)
and watch the run; its candidate identity is the branch head commit at dispatch. Intel retries
test the branch head at their start, so watch them too: a required check counts only when green on
the current branch head. A parent run that finished before a later push does not cover the new head.

For example, set `checks` to `p0:real-incus periodic:entity-naming-acceptance` in the
**Run workflow** form or use the command below with those IDs in place of `ID ...`.

```sh
subyard-github run -- gh workflow run periodic-e2e.yml --ref BRANCH -f image=ubuntu-24.04 -f checks='ID ...'
subyard-github run -- gh run list --workflow periodic-e2e.yml --branch BRANCH --commit HEAD_SHA \
  --json databaseId,displayTitle,status,conclusion
subyard-github run -- gh run watch RUN_ID --exit-status
```

##### Ledger of red runs

`dev/ci/red-runs.py` records what each red Periodic E2E run on `master` found, so that a month of
runs shows which checks find defects and which only make noise. It decides nothing about the checks.

```sh
python3 dev/ci/red-runs.py LEDGER.tsv --since 2026-01-01 --cache DIR
```

It adds a line for each failed check of the finished scheduled and dispatched runs, then prints per
check the runs, failures and causes, and the lines without a cause. The ledger is a tab-separated
file outside this repository. Edit `class`, `reason` and `fix` by hand; the script never changes an
existing line, and lines that start with `#` are comments. The classes are:

- `product`: a defect in what Subyard ships;
- `test`: a defect in the check, its fixture or the runner setup;
- `service`: an external service, upstream package or GitHub itself failed;
- `unknown`: the log does not prove a cause; `reason` says what is missing;
- `unclassified`: nobody has looked yet.

An Intel retry counts for the run that started it, and a check that failed in several jobs of one
run counts once. A failed check in a batch job has its own line. Cancelled runs are left out. A
check that passed on Re-run stays in the ledger. `--cache` keeps the answers about finished runs,
so a later call reads only the new ones.

Agent compatibility regressions run locally with
`go test ./internal/adapters/statusruntime` and `bash tests/codex-agent-provision.sh`.
They use temporary rules, fake CLI programs and release metadata; they do not start VMs,
contact model APIs or publish Git history. They cover the matcher invocation and failure
handling, installation through a fake official installer only when the developer has no command,
retirement of root-owned installs from earlier releases and a failing installer download or run.
Mocks do not establish compatibility with a real CLI release. Check its native `execpolicy check`
against the shipped rules for that evidence; real client approve/deny needs separate acceptance.

`bash tests/claude-agent-policy.sh` runs the Claude package's hermetic CLI-install and policy checks.
For a native Claude download, installation and repeat-provision smoke test, use
`dev/agent-e2e.sh --slot N --vm-count 1 --vm 1 --purpose claude-install -- bash config/agents/claude/tests/e2e/acceptance.sh --install-only`.
This mode needs no account or model API and does not run the separate SDK permission scenarios.

## Extended/manual diagnostics

The Orca load diagnostic is an explicit manual check, separate from `tests/run.sh`,
profile host-free runners, profile acceptance lanes and release acceptance. Ordinary
missing-record regression uses a small representative fixture. The large workload
of 1,000 or 1,400 Git roots and 100,001 flat files belongs only to the diagnostic's
leased disposable VM; never generate it in a live controller checkout or its `.build`.
Local `.build` directories may retain numeric results and sanitized logs.

Run the [dedicated controller](test-vms.md#extendedmanual-orca-load-diagnostic)
explicitly when measuring Orca catalog behavior. Passing ordinary tests does not prove
load capacity, and a diagnostic timeout or interrupted run is incomplete evidence.

## Choose the VM allocation

Android acceptance runs on one `android-test` VM (8 GiB RAM / 40 GiB disk). Ordinary full P0
uses the standard `subyard-pair` (two 4 GiB / 20 GiB guests) for its two-host scenarios.
Do not request two 16 GiB guests for Android or ordinary full P0.

`--vm 1` only selects where a command runs; it does not turn a pair allocation into a singleton.
Use `--vm-count 1` for one standard VM; `--type android-test` retains the larger Android
singleton. Commands and exact coverage are documented in
[the VM guide](test-vms.md#agent-workflow).

## Evidence tiers

| Tier | Evidence |
| --- | --- |
| T0 | An exact regression test for the defect or failure mode. The engineer or agent defines it from the observed failure. Target: at most 60 seconds. |
| T1 | Affected host-free package, race, shell, CLI or frontend checks. Typical target: at most 3 minutes; broader owning checks may take longer. |
| T2 | The full host-free suite, `./tests/run.sh`. |
| T3 | Existing targeted E2E lanes or real-host checks for affected physical boundaries. |
| T4 | A fresh full P0 of a frozen candidate: `dev/e2e/p0-acceptance.sh --slot N --lane full` with `SUBYARD_E2E_CANDIDATE_BUNDLE` and `SUBYARD_E2E_CANDIDATE_SHA256` from `dev/release-acceptance.py prepare`; release acceptance runs it as `vm:p0-full` with `--split-covered` plus the separate `vm:p0-release`, `vm:p0-nested-teardown` and `vm:p0-power-systemd` checks. |

A fresh standalone full pass also satisfies its contained T3 lanes: smoke, boundary, transport, nested
teardown, real Incus, release, power/systemd (including reboot verification)
and peer. In release acceptance, full P0 is a fresh `vm:p0-full --split-covered`
plus its split lane checks (`vm:p0-release`, `vm:p0-nested-teardown`, `vm:p0-power-systemd`)
of the same frozen candidate. The catalog's `requires` field on `p0-full` declares them: once
`vm:p0-full` is requested or has any recorded result (run, imported or transferred), the aggregate is
not `passed` until each of them passes. Each runs the full pass's final home, cache, capacity and
boundary verification.
Cold dependencies, profile-resource's bind fixture and Orca acceptance are not covered by that matrix.
See the skill for when local, VM and publication checks apply; the tiers describe evidence scope,
not a ladder that every change must climb.

## Continue work across leases

Follow the skill's [lease evidence rules](../.agents/skills/subyard-dev-flow/SKILL.md#test-progress-across-leases)
and the [VM guide](test-vms.md) for disposable targets and lane commands.
