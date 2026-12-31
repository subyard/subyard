# Release preparation, acceptance and publication

A stable version is reserved only once the owner approved the publication. Preparation or acceptance
failures create no `vMAJOR.MINOR.PATCH` ref, so a corrected commit can use the same version.

Every candidate check runs in GitHub Actions on clean runners, and acceptance and publication are
decided there from those results. The operator's checkout only starts the workflows and watches
them; its configuration, test-VM broker and caches never affect a release.

## Operator commands and retained state

Run from a development checkout with Python 3 and an authenticated GitHub CLI. The dispatch
workflows must exist on the default branch; the source commit must contain the release tooling. A
[compatible workflow ref](#workflow-ref-selection) must have the candidate as its head and run its
own release workflows. For a candidate behind the default branch, push a release branch at that
commit before preparation.

```sh
dev/release.sh prepare --version X.Y.Z --commit FULL_SHA --workflow-ref release/X.Y.Z-SHORT12
dev/release.sh accept --candidate rRUN_ID-aATTEMPT
dev/release.sh retry-hosted --candidate rRUN_ID-aATTEMPT   # after a hosted job failed
dev/release.sh publish --candidate rRUN_ID-aATTEMPT [--level full --level-reason TEXT]
```

| Command | Effect |
| --- | --- |
| `prepare` | Dispatches `release.yml` on the pinned commit, downloads its artifact, then dispatches `release-vm.yml` for every hosted check. Prints `CANDIDATE ID DIRECTORY`. |
| `accept` | Waits up to six hours for the hosted checks (`--ci-wait-seconds`, `0` for a snapshot, at most 86400), then counts their results and prints `ACCEPTANCE open=CHECK status=STATUS` for each check that blocks acceptance. Exits 0 when every required check passed. Runs no check. |
| `retry-hosted` | Reruns the failed, cancelled and timed-out jobs of the hosted run once it finished. |
| `publish` | Dispatches `release-publish.yml`, whose `accept` job decides acceptance from CI results, whose `sign` job signs and tags after the owner's approval and whose `publish` job publishes. Waits for the run and verifies the published release. |

### Preparation

`prepare` pins a full lowercase 40-character commit SHA and stable version. Release preparation runs
native ARM64 and the host-free parts (Go, three shell parts, profiles) in parallel after input
validation. The parts together run every `make verify` check once, and `host-free-verify` succeeds
only when every part succeeded. Host-free verification runs core and profile checks, CLI freshness,
the profile inventory and every declared profile preflight (`release-acceptance.py run-preflights`).
Final preparation waits for these same-attempt jobs before running local adapters and the complete
released-caller compatibility matrix.
It builds final-version assets once and uploads their source archive, exact inventory and SHA-256
identity manifest for 90 days. While waiting under `subyard-github run`, the CLI refreshes an expired
broker token after HTTP 401 and retries the failed API call or download once.

The candidate's acceptance output imports the `package` result from the downloaded assets and records
`shellcheck`, `verify` and every `profile-preflight:NAME` as passed by `host-free-verify` and
`local-adapters` and `compatibility` as passed by `prepare` (`execution: ci-preparation`). It counts
them only when the candidate's own code declares `CI_PREPARED_CHECKS` and its `release.yml` blob is
listed in `CI_COUNTED_POLICIES`, which every reviewed `release.yml` change must update. Profile
preflights count only under a blob in `CI_PREFLIGHT_POLICIES`. Publication rechecks the run's policy
and prints counted results as `ci_counted`. Publication never rebuilds these assets.

Recovery checks the exact same-attempt job inventory against the executed workflow file at the
native run's immutable `head_sha`. Only explicitly recorded workflow Git-blob identities are accepted.
Unknown policies fail closed. Workflow edits must register the new reviewed blob identity and retain
historical policies needed for recovery; the owning workflow contract checks this binding. Job count
alone never selects a legacy policy.

### Hosted release checks

After downloading the preparation artifact, `prepare` dispatches `release-vm.yml` asynchronously for
the exact IDs in `CI_HOSTED_CHECKS`, which with the CI-prepared checks cover every release check.
Its published-upgrade lanes follow the pins in `dev/e2e/published-upgrade-baselines.tsv` and the
catalog's `published_classes`; a required lane that the VM catalog lacks refuses preparation.
The request needs a branch whose head is the candidate commit and a candidate `release-vm.yml` blob in
`CI_HOSTED_NESTED_POLICIES`; otherwise `prepare` prints `CI-HOSTED-SKIP all: REASON` and dispatches
nothing. Repeating preparation discovers the durable request in `ci-hosted.json` instead of
dispatching another, and refuses a retained request whose check inventory changed. The workflow
downloads the exact preparation run/attempt artifact, uses the shared hosted pool setup, and runs one
fresh collector selection per job (up to 16 jobs at once, each bounded to 350 minutes; one failed job
never cancels the others). With up to 4 nested jobs a release can use the whole account-wide pool of 20,
and ordinary CI waits.

Hosted jobs lease a VM for every check except those in `CI_HOSTED_RUNNER`: the Android `share`,
`gradle` and `memory-lease` lanes, the telemetry `local` and `resources` lanes,
`profile:test-vms/memory-boundary`, `profile:test-vms/broker-cold-upgrade`, `vm:p0-yard-maintenance`,
`vm:staging-reliability` and the P0 `vm:p0-release` and `vm:p0-nested-teardown`
checks. Each such job runs
`periodic-e2e.sh acceptance` with `SUBYARD_E2E_TIER=runner` and leases the ubuntu-24.04 runner
itself at the check's declared runner tier, as Periodic E2E does. This holds at the full release
level too. Their KVM guests then run one nesting level deep on any hosted CPU, so these jobs need
no Intel runner; the share lane also needs that level for a responsive emulator UI. Release
acceptance proves them on ubuntu-24.04 only; their `tier_by_image` keeps the `vm` tier for
`debian-13` and `ubuntu-26.04` in Periodic E2E, whose scheduled runs on master prove `debian-13`
and whose dispatches on that image prove `ubuntu-26.04`. Every other
physical check requires a VM at the full level. Hosted jobs with a pool set its vCPU count from
the candidate check's `lease.cpu` when declared.

Hosted checks that declare `needs: ["nested-vm"]` and resolve to the VM tier at the full release
level, and the release smoke on all three images, need a supported Intel runner and go in the
`nested` input. `vm:p0-full --split-covered` needs no nested VM. Like the [Periodic E2E nested job](../testing.md#periodic-e2e-on-hosted-runners), each
runs as job `CHECK #1` in the first run and as `CHECK #1` to `CHECK #3` in each retry; a copy on AMD or
on an Intel runner under Hyper-V skips the check and leaves no evidence. The `reschedule` job of a
run's first attempt dispatches the checks whose copies all skipped as `Subyard REQUEST nested attempt N`
on the same ref, up to 45 runs, after it verified that the ref's head is still the candidate commit. A
rerun attempt (`retry-hosted` or Re-run) never reschedules. Acceptance finds that chain by run title.
The chain is alive while a run is incomplete or the last run dispatched the next attempt less than
ten minutes ago; `accept` waits until it is not. Copies count only once their whole run attempt
completed: a check counts the lowest passing copy of the newest attempt that ran it on Intel, once; a
copy that ran there and failed fails that attempt, and publication refuses a copy whose sibling failed
so or has not finished. An exhausted, cancelled or branch-moved chain, a lost dispatch, two runs
claiming one attempt (that attempt is refused) or an Intel failure leave the check open.

Do not cancel the hosted run when one job fails. Once it finishes, `retry-hosted` reruns every
failed, cancelled and timed-out job whose check is still open and prints
`CI-HOSTED-RETRY run=RUN attempt=N checks=...`. GitHub keeps the only state: while the run is in
progress the command prints `CI-HOSTED attempt=N running`, so repeating it after a lost response is
safe. It refuses when the run passed or when no failed job's check is still open. A failed nested
check copy reruns with the rest on any runner CPU and the message says so: a rerun never
reschedules, so its result counts only from Intel once the new attempt completed. Evidence artifacts
are named `ci-hosted-JOB_INDEX-ATTEMPT`, and `ci-hosted-copyCOPY-JOB_INDEX-ATTEMPT` for nested copies;
a job GitHub carries into a rerun keeps the evidence of the attempt that ran it. To rerun a check
that cannot pass on this candidate, prepare a new candidate.

Hosted evidence is `execution: ci-hosted`, with the original runner environment, manifest, complete
PASS attempt and recorded cleanup. Candidate ID, commit, source fingerprint, version, runtime and
all release assets must match exactly. Independently generated transport gzip checksums may differ;
the original checksum remains in its manifest. Collection imports bounded evidence files, never source
or release assets, and prints `CI-HOSTED CHECK run=RUN job=JOB` or `CI-HOSTED-SKIP CHECK: REASON`.
Publication validates that evidence again and rechecks the GitHub run/attempt, job success, exact head
SHA and reviewed workflow blob, and prints `PUBLICATION ci_hosted=...`. Periodic E2E results remain
background evidence and cannot count through this path.

Failed, timed-out or cancelled hosted checks have a separate seven-day
`hosted-diagnostics-JOB_INDEX-ATTEMPT` artifact on the Release VM run page, with bounded sanitized
check logs, events, receipt/attempt/invocation records, cleanup output and environment summary.
The job log also prints a bounded sanitized failure tail. These snapshots never become `ci-hosted`
evidence; only a fully validated PASS with recorded cleanup produces that artifact.
See [hosted check diagnostics](#exact-candidate-hosted-release-checks) for limits,
Periodic E2E artifact names and interruption caveats.

### Retained state

The default `.build/release-publication/rRUN_ID-aATTEMPT/` directory holds `prepared/`, a copied
`identity.json`, the status view `acceptance/`, the hosted request `ci-hosted.json` and the
publication request `publication.json`. Preparation requests persist under
`.build/release-publication/requests/`. Global `--state-dir DIR` selects another root;
`--repository OWNER/REPO` selects a fork or fixture. None of it is release evidence: another checkout
can continue the same candidate after `prepare` printed it, as long as it keeps `ci-hosted.json` and
`publication.json`, which name the dispatched requests.

### Release levels

| Level | When | Checks |
| --- | --- | --- |
| Continuous | Pull requests, pushes to `release/**`, manual dispatches and scheduled lanes | `verify` and the GitHub-hosted matrix and lanes |
| Ordinary release or hotfix | No product migration or update-contract change since the previous release | CI preparation, released-caller compatibility, every core and shipped-profile release check at its declared tier or stronger, and release smoke on all three VM images |
| Full release | Product migration or update-contract changes, or an operator request | The same inventory, with every physical check required on a VM except the `CI_HOSTED_RUNNER` checks, which keep their declared runner tier on ubuntu-24.04; Periodic E2E proves them on the VM tier on the other images |

A physical check's minimum tier is `system-container`, `runner` or `vm`, in ascending order. Each
lane-owned grant records the granted type, base fingerprint, guest count, OS image and guest
architecture. The collector checks those facts against its lane log. Publication checks every
physical result against the attested level. An explicitly authorized deferral keeps the original
never-run profile result and requires no grant evidence for that check. The three mandatory smoke
results cover Debian 13, Ubuntu 24.04 and Ubuntu 26.04 on the final candidate bytes.

`publish --level ordinary|full [--level-reason TEXT]` passes the level to the acceptance job, which
records the level, its reason, the baseline tag and the changed migration paths as `release_level`
and prints `RELEASE_LEVEL LEVEL reason=REASON`. The baseline is the highest `vX.Y.Z` tag below the
candidate version on any branch, as for the upgrade pin, read from the acceptance job's full clone.
Migration or update-contract paths name a migration or transition (`migrat` or `transition`) or belong
to the update contract: `scripts/install-runtime-release.sh`, `dev/bootstrap-runtime.sh`,
`dev/release-assets.sh`, `internal/cli/update*.go`, `internal/cli/release_*.go` and
`internal/adapters/releaseruntime/`. Markdown, `tests/`, `testkit/`, `testdata/`, `e2e/`,
`*_test.go` and `*-test.py`/`.sh` files never count. Ordinary is refused while such paths exist; full
requires a reason unless migration changes supply it. Before a full release, fix a red continuous run
before freezing the candidate. Optional unsupported-source VM checks listed in
[Periodic E2E](../testing.md#periodic-e2e-on-hosted-runners) are excluded from this requirement and
never gate a release or PR.

A catalog check's `requires` (the split lanes of `vm:p0-full`) must also pass once that check is
recorded; acceptance stays incomplete and publication refuses otherwise, including under profile
deferral.

### Workflow ref selection

The dispatched workflow ref supplies the workflow definitions, preparation source and publication
fetch tooling. `prepare` and `publish` accept only the default branch or a `release/**` branch, the
deployment branches of the `release` environment, whose head is the exact candidate commit.
The default branch is preferred when its head equals the candidate; otherwise candidate-headed
`release/**` branches are tried in name order. Other candidate-headed branches are listed as not
allowed. Identical workflow files on a different commit do not qualify:
candidate code must run in its own branch's cache scope. Preparation checks out the workflow SHA
and verifies that both `github.sha` and checkout HEAD equal `inputs.commit` before executing source
code; Go caching remains disabled. A ref is compatible only when its
`.github/workflows/release.yml`, `.github/workflows/release-publish.yml`
and `dev/release-assets.sh` blobs equal the candidate's and the candidate's `release.yml` blob is a
registered preparation policy. An explicit `--workflow-ref BRANCH` must name an allowed branch and gets
the same check. Drive an older-line release from a checkout of its own release branch: a newer controller
rejects its check catalog or leaves the lanes it does not pin pending, and acceptance then refuses.
`prepare` also refuses a new request when tag `vX.Y.Z` already exists, naming the owning candidate
when the tag belongs to this commit. Refusals list every examined ref and happen before dispatch.

When no candidate-headed ref exists, including a release of a non-head commit whose workflow files
still match the default branch, push a release branch first. The refusal names the exact release
branch and the commands that create it at the candidate and publish it. The tool never creates or
pushes a branch itself. Then repeat the
same `prepare` or `publish` command (with `--workflow-ref` of the new branch if a ref was given):

```sh
git branch release/X.Y.Z-SHORT12 FULL_SHA
git push origin release/X.Y.Z-SHORT12
dev/release.sh prepare --version X.Y.Z --commit FULL_SHA
```

Before its first dispatch, a retained request rechecks its recorded ref. If that branch moved, push
the suggested release branch and repeat with `--workflow-ref BRANCH`. The new candidate-headed ref
is validated and recorded under the same request identity; no request file needs to be deleted.
This also recovers publication requests retained after attestation encoding fails before dispatch.
Once dispatch intent has been recorded, the request stays pinned: repeating the same command
discovers or reruns the original workflow attempt at its original SHA even after branches move.
A different explicit `--workflow-ref` is then refused with the recorded ref's name and dispatches nothing.

Under `subyard-github run`, the broker's token belongs to the App installation of the repository it
selected, which may come from the working directory's `origin`. Before any GitHub call, local
`prepare`, `accept`, `retry-hosted` and `publish` refuse unless the broker selected the release
repository, and name the exact `subyard-github run --repo OWNER/REPO -- dev/release.sh ...` rerun.

Dispatch state records UTC `observed_at` at the first terminal observation for an attempt,
`github_updated_at` from the API, and nullable `completed_at` only when the API supplies an actual
completion field. An update timestamp is not an exact completion time. `next_action_at` records
the first actual local step after successful dispatch: candidate download/validation or publication
verification. These are CLI boundaries, not coordinator action times. A new attempt clears prior
completion/action fields; resuming the same attempt preserves its first observation and handoff.
The CLI polls every 20 seconds while active. Sparse agent status reports do not delay its native
completion handling, but scheduling, network and unavailable completion metadata limit precision.

Source, asset or tooling changes require a new candidate. Never amend a frozen tree, its policy
or its assets; the pinned candidate determines available tooling and validation rules.

## External checks

The frozen profile-owned `tests/e2e/external-obligations.json` manifests determine external gates.
Boolean `required` defaults to `true` when absent. The shipped GitHub App live API and Hermes
provider checks declare `required: false`: they stay `not-run`, need no deferral, and acceptance and publication report them as `external_optional_not_run`. Synthetic
checks do not prove live API or provider behavior. A required external check that has not run needs an explicitly authorized deferral,
passed as `publish --defer PROFILE:ID` with a reason and authorization reference (see
[exceptions](#explicit-publication-exceptions)); failed, unknown or malformed external results block
publication. A deferral cannot waive CI or VM gates.

## CI acceptance

The `accept` job of `release-publish.yml` runs on a clean runner from the candidate's own checkout
(full history, so release tags decide the level), with `actions: read` and no write permission:

1. writes the commit and its comparison with `master` to the job summary, then downloads and verifies
   the successful preparation run/attempt and its artifact, and refuses unless that run built the
   candidate commit and the checkout is that commit;
2. builds the acceptance output from the prepared assets and counts the CI-prepared checks;
3. counts the hosted results of the dispatched `hosted_request` and its nested retry chain, without
   waiting;
4. decides the release level, checks the previous-release upgrade pin and applies the dispatched
   deferrals, refusing a deferral of a check whose hosted job failed;
5. refuses, in one message, every invalid input, level, pin and deferral refusal and every check that
   is not passed, then builds the
   attestation and refuses any PASS that is not `ci-preparation` or `ci-hosted` (`package` comes from
   preparation);
6. uploads `release-acceptance-ATTEMPT` with `attestation.json`, `acceptance/receipt.json` and the
   job log for 90 days, and writes the result lines to the job summary.

The `sign` job runs after `accept` succeeded, in the `release` environment: this is where the run
waits for the owner. The `publish` job runs after it, without the environment or its secrets. It
downloads the acceptance artifact, the [signature](#release-signature) and the preparation, checks out the candidate commit and runs its own `publish-ci`, which
validates the attestation again, applies the same CI-only rule, rechecks the preparation policy and
every hosted job on GitHub, and only then mutates anything. Repeating `publish` after a failed run
reruns the whole workflow with the same inputs, so `accept` reads the hosted results again; a hosted
check that finished after the failed run then counts.

The attestation (schema v5, or v6 when the candidate's publisher supports shared manifest sources)
contains candidate and receipt identities, check statuses, evidence hashes, public VM identities, the
deferrals and the original completed-attempt record of each hosted check. `manifests` is keyed by
SHA-256 of each canonical v1 manifest's exact bytes; v6 stores each distinct `source_entries` once in
`manifest_sources`, keyed by SHA-256 of the canonical inventory, and each `manifests` entry has exactly
`schema_version`, `candidate`, `environment` and `source_entries_sha256`. The validator rebuilds each
v1 manifest, rechecks its table hash and bounds the rebuilt manifests to 128 MiB. All table entries
must be referenced, all references must resolve, and every hash and exact-key object must validate.
The canonical attestation is bounded to 4 MiB.

## Explicit publication exceptions

For an explicitly authorized check that has never run, pass a deferral at publication:

```sh
dev/release.sh publish --candidate rRUN_ID-aATTEMPT \
  --defer profile:NAME --defer PROFILE:OBLIGATION \
  --deferral-reason 'Known profile issue; postpone this check for this release' \
  --deferral-authorization-reference 'Public reference to operator authorization'
```

Repeat `--defer` for exact IDs; lane profiles require `profile:NAME/LANE` and external obligations
`PROFILE:ID`. The reason and authorization are public one-line strings; `publish` refuses every
malformed input together before any GitHub call. The acceptance job binds each profile deferral to the
exact candidate, command and its receipt; only checks without a hosted PASS, a failed hosted job, logs
or attempt events qualify. Publication reports `not-run` with `operator-deferred` or
`external_deferred`. Other gates, including CI, packaging, release smoke and other profiles, retain
their requirements.

A retained publication request keeps its decisions while its run is unfinished, passed or has
published. When the run finished without success and neither the `vX.Y.Z` tag nor its release
exists, `publish` with changed `--level`, `--level-reason` or deferrals prints
`PUBLICATION-RESTART previous=REQUEST` and dispatches a new request: the acceptance job that refused
mutated nothing. The local `accept` prints `LEVEL-HINT` from local tags and every open check, so the
decisions can be chosen before the first `publish`.

## Publication and recovery

After the `accept` job validated the evidence and the owner approved, the `sign` job
[signs the release](#release-signature) and creates [the annotated stable tag](#release-tag), bound to
the candidate ID, identity manifest hash and source commit. The `publish` job validates the evidence
again. It creates an owned draft, uploads missing assets, verifies
the complete remote inventory and downloaded bytes, publishes, then verifies the immutable release,
ref and assets again. Installer/updater discovery sees only the completed published release.

Repeat the same command after interruption or a lost response. Active workflows are watched;
failed or cancelled ones rerun with their original inputs and workflow SHA unless the decisions
changed, as described in [exceptions](#explicit-publication-exceptions). A matching owned ref
or draft resumes publication. Uploaded bytes must match. A zero-byte `starter` asset from an HTTP 502
upload failure may be deleted and retried only on that owned unpublished draft. Foreign state,
unexpected assets and conflicting bytes are never overwritten. A matching published immutable
release is verified and returned as success.

If dispatch/run discovery was lost, the persisted request UUID locates the original run. Discovery
timeout leaves outcome unknown without a second dispatch; repeat the same command once the run
becomes visible. Unknown outcome is never PASS. There is no retirement command: only after the
Actions inventory shows no run titled `Subyard REQUEST_UUID`, and no tag or release exists for the
version, may the operator or the agent running the release remove that exact request file
(`requests/X.Y.Z-FULL_SHA.json` or the candidate's `publication.json`) and repeat the command.

Once a stable ref exists, its version belongs to that candidate even after failure: retry that
candidate. The tooling never moves/deletes stable refs or replaces foreign/published releases.
The ref exists from the approval on, so a release given up later costs its version number. Its tag also
counts as the previous release and blocks the next preparation until the owner deletes it; when no release
was ever published with it, the number is free again after that.
Occupied legacy tags need a separate operator decision; otherwise use a free version.

Immutable releases must already be enabled. A mutable published release or expired preparation
artifact blocks success; preserve state for investigation. Never roll back a published release,
rebuild accepted bytes or substitute another preparation run.

The `sign` job runs in the `release` GitHub environment, whose deployment branches are
`master` and `release/**`. [Workflow ref selection](#workflow-ref-selection) refuses other branches
before dispatch, because the environment would fail such a run before its first step.

### Release approval

When the `release` environment has the repository owner as required reviewer, `sign` waits after
`accept` for one approval per attempt. The command then prints
`APPROVAL-REQUIRED RUN_URL compare=COMPARE_URL` and keeps waiting; the agent passes both links to the
owner. The owner opens the run and takes the commit from the header that GitHub itself shows above the
jobs, then compares it with `master`: `https://github.com/subyard/subyard/compare/master...COMMIT`.
The links in the summary are a convenience only: a branch with a changed workflow can write anything
there, and its job would get the key after the approval. A release from `master` shows no commits, a
hotfix only its reviewed fixes. Refuse when a commit is unknown, above all one that changes `.github/`
or `dev/`. Otherwise select **Review deployments**, `release` and **Approve and deploy**. A refusal
ends the attempt as failed without publishing; settle its reason before repeating the command, which
asks again. Repeat a failed publication with the command, not with GitHub's "Re-run failed jobs",
which does not find the signature of the earlier attempt.

Without an answer GitHub fails the job after 30 days and nothing is published. Meanwhile the waiting
run holds the publication queue for every version. Repeating the command reruns the run and asks
again, but GitHub reruns a run only within 30 days of its start; later, prepare a new candidate.

A candidate whose workflows differ from the default branch may hit GitHub's `Workflows:write`
restriction. `GITHUB_TOKEN` cannot grant it. Resolve the permission failure through separately
authorized credentials/workflow policy while retaining the pinned SHA and unfinished state;
never substitute current branch HEAD.

### Release signature

The `sign` job makes two files that the release carries besides the prepared ones:

- `subyard-VERSION.release.json`: kind, repository, version, commit, candidate and the SHA-256 of
  every release file;
- `subyard-VERSION.release.json.sig`: its detached Ed25519 signature.

`yard update` accepts a release from an `https://` source only with this signature, for exactly the
requested version, and with matching files. The accepted public keys are in
[`release-keys.pem`](../../internal/adapters/releaseruntime/release-keys.pem), built into the engine.
The first one is the working key, and publication accepts no other signer; hosts accept every listed
key. The private working key is the secret `RELEASE_SIGNING_KEY` of the `release` environment (the
whole PEM file), so a job gets it only after the owner's approval. The spare private key stays
offline, outside GitHub and every yard.

Any code in the job that holds the key could take it. Therefore `sign` runs only
`dev/release-signing.py` from the workflow's commit, with the standard library, `gh` and `openssl`, and
only pinned GitHub actions beside it; `git` and `ssh` push the tag. The script takes nothing from the
other jobs. It checks the preparation run and its workflow, refuses unless that run was built from the commit of the publication
run, downloads the candidate and computes the file hashes itself, and verifies its signature with the
working public key. Only then it creates [the tag](#release-tag). `publish` checks the signature against
the candidate before it creates the release. A missing or wrong secret refuses before the tag exists;
correct it and repeat the command. Repeating gives the same two files.

No signature is needed for `--rollback`, `--offline` and a `file://` `YARD_RELEASE_BASE_URL`, which
use files already on the host. `--version` up to 0.46.0, the last release without a signature, prints
a warning instead. The latest release and the steps of an update path always need one.

To change keys, the owner creates the new pair on their own machine:

```sh
(umask 077; openssl genpkey -algorithm ed25519 -out release-key.pem)
openssl pkey -in release-key.pem -pubout
```

| Case | Next release |
| --- | --- |
| Planned rotation, or working key lost | Put the spare key first, remove the old working key and add a new spare; the secret becomes the old spare key. |
| Working key stolen | The same, at once. A host accepts the stolen key until it has this release. |
| Both keys lost | Acceptance refuses a new working key, so the owner must first review a change of that check. No host can update: run the installer of the new release on each; it keeps the existing data. |

Acceptance refuses a working key that the previous release does not list, because its hosts could not
update. It checks only that release: a host from before the spare key was added refuses the release that
uses it, and first needs `yard update --version` of the one that added it. A candidate prepared with
the old list cannot be published with the new secret: prepare it again.
The repository name is signed too. After a rename, older hosts refuse releases signed with the new name.

The installer cannot prove its own origin, so a first installation is checked by hand. Read the key
from the repository, not from the release:

```sh
curl -fsSLO https://raw.githubusercontent.com/Subyard/Subyard/master/internal/adapters/releaseruntime/release-keys.pem
for file in subyard-install.sh subyard-X.Y.Z.release.json subyard-X.Y.Z.release.json.sig; do
  curl -fsSLO "https://github.com/Subyard/Subyard/releases/download/vX.Y.Z/$file"
done
openssl pkeyutl -verify -pubin -inkey release-keys.pem -rawin \
  -in subyard-X.Y.Z.release.json -sigfile subyard-X.Y.Z.release.json.sig
sha256sum subyard-install.sh
grep -E '"(subyard-install.sh|version|repository)"' subyard-X.Y.Z.release.json
```

`openssl` must print `Signature Verified Successfully`, and the hash, version and repository must
match. It reads the first key of the file; a release from before a key change needs the list of its
own tag. This needs OpenSSL 3. The installer that passed then downloads the archive, whose hash is in
the same description, but it compares the archive only with the checksum beside it.

### Release tag

`sign` pushes the tag over SSH with a deploy key, the secret `RELEASE_TAG_KEY` of the `release`
environment, and checks GitHub's host key against the one in `dev/release-signing.py`. A tag ruleset for
`v*` that only deploy keys bypass then keeps every other account and token from creating such a tag.
Without the secret, publication refuses after the approval and changes nothing. The owner sets this up
once, in this order:

1. On a trusted machine outside every yard, run `ssh-keygen -t ed25519 -N '' -C release-tag -f release-tag`.
2. **Settings > Deploy keys**: add `release-tag.pub` with **Allow write access**. The bypass covers all
   deploy keys, so no other one may have write access.
3. **Settings > Environments > release**: add the content of `release-tag` as the secret
   `RELEASE_TAG_KEY`, then delete both files.
4. List what the rules cannot protect, and settle each entry: `v*` tags without a published release, then
   releases that are not immutable. Both commands only read:

   ```sh
   comm -23 <(gh api --paginate repos/Subyard/Subyard/git/matching-refs/tags/v --jq '.[].ref | sub("refs/tags/"; "")' | sort) \
     <(gh api --paginate repos/Subyard/Subyard/releases --jq '.[] | select(.draft | not) | .tag_name' | sort)
   gh api --paginate repos/Subyard/Subyard/releases --jq '.[] | select(.immutable | not) | .tag_name'
   ```
5. **Settings > Rules > Rulesets > New tag ruleset**: status **Active**, target `v*`, only **Restrict
   creations**, and **Deploy keys** as the only bypass. The existing `v*` ruleset, which forbids updates and
   deletions without any bypass, stays as it is. A release branch from before this process cannot publish
   from then on.

GitHub does not document all of this, so first try it in a throwaway repository with both rulesets, the
deploy key and immutable releases enabled:

- a job pushes an annotated `v*` tag with the deploy key: works;
- the agents' App and `GITHUB_TOKEN` create a `v*` tag, through the API and by publishing a draft with a new
  tag name: all refused;
- the deploy key moves or deletes the tag: refused;
- `GITHUB_TOKEN` publishes a release on the existing tag: works.

To rotate the key, or at once when it may be stolen, delete the old deploy key and repeat steps 1 to 3;
the rule stays. If GitHub changes its host key, publication refuses until `GITHUB_HOST_KEY` has the
[published one](https://docs.github.com/en/authentication/keeping-your-account-and-data-secure/githubs-ssh-key-fingerprints).
To delete the tag of a release that was given up, the owner briefly disables the
existing ruleset against updates and deletions, not the one for creations.

The rules limit tags, not releases: anyone with write access to contents can publish a release for a `v*`
tag that has none, and change the files of a release that is not immutable. For a new tag that is the time
between `sign` and the end of `publish`; delete the tag of a release that is given up.

### Build provenance

After verification and freezing, preparation signs a SLSA build provenance attestation for every
file in `.build/release/`, bound to the `release.yml` run. Published assets keep these bytes, so
the attestation covers them. Provenance exists only from the first release prepared with this
workflow; 0.33.0 and older releases have none. The installer does not verify attestations; verify
a downloaded asset with the GitHub CLI. Both commands need the Sigstore servers, so run them on the owner
host or in a yard with `GITHUB_ACCESS_MODE=token`; [proxy mode](../github.md#proxy-mode-app-tokens-stay-on-the-owner)
does not reach those servers:

```sh
gh attestation verify FILE --repo subyard/subyard \
  --cert-identity-regex '^https://github\.com/subyard/subyard/\.github/workflows/release\.yml@refs/heads/(master|release/.+)$'
gh release verify-asset vX.Y.Z FILE --repo subyard/subyard
```

The first command checks that `release.yml` built the file from `master` or a `release/**`
branch; a signer workflow without a ref would accept any branch. Only the second command ties the
file to the published immutable release, so run both.

### Installer contract for clients

A client that installs Subyard runs the release's own `subyard-install.sh` as the operator's
account. Its arguments and environment are fixed, the same for the check and the installation:

```sh
YARD_RELEASE_BASE_URL=file:///PRIVATE_DIRECTORY bash subyard-install.sh --version VERSION --check --json
YARD_RELEASE_BASE_URL=file:///PRIVATE_DIRECTORY bash subyard-install.sh --version VERSION --yes
```

`--check` prints one JSON object and writes nothing outside a temporary directory:

| Field | Content |
| --- | --- |
| `schemaVersion` | `1` |
| `version` | the selected version; `null` when it cannot be resolved |
| `platform` | `os` and `arch` |
| `paths` | `runtime`, `data`, `config`, `cache`, `bin` and `shellFiles`, the startup files that may change |
| `changes` | what the installation will do, as text |
| `existingRuntime` | `release` and `version` of the active release, or `null` |
| `missingTools` | every required command that is absent |
| `root` | `ready`, `password` (`sudo` asks for one) or `unavailable` (no `sudo`) |
| `refusals` | every reason, with `code` and `text`, for which the installation would refuse |

The installation itself needs no root; `root` describes the later `yard init`. The check cannot see
what needs the archive: its checksum and manifest, and the data of another installation. With
missing tools it can also leave out refusals that need them. It derives no further refusals from
the content of a data directory or runtime root that it refuses, nor from the active release while
the entrypoints belong to another runtime; solve the reported ones and check again. One cause can
appear as several refusals. An installation repeats every check. Bytes of a path that are not UTF-8
are shown as U+FFFD.

The `file://` directory tells the installer that the client delivers the release: it uses no network
and does not ask for `curl`. The check does not read the directory, so it can run before the
delivery. Without `YARD_RELEASE_BASE_URL` the installer downloads the release itself and needs
`curl`. The client downloads and verifies the assets, with the
attestation commands above or their equivalent, and copies these files into a private directory:

- `subyard-VERSION-linux-ARCH.tar.gz` and the same name with `.sha256`, `.manifest.json` and
  `.provenance.json`;
- `subyard-install-runtime-release.sh` and `subyard-install-runtime-release.sh.sha256`.

The installer compares checksums but verifies no attestation, so the client also verifies
`subyard-install.sh` itself before running it. `yard update` does not ask for the
[release signature](#release-signature) of a `file://` directory either: the client verifies it, with
its own copy of the public keys, for an installation and for an update.

| Exit code | Meaning |
| --- | --- |
| `0` | done; for `--check` the report is complete, also when it names refusals or missing tools |
| `1` | refused or failed |
| `2` | wrong arguments or missing prerequisites |
| `75` | another installation is running or must be finished first; try again |
| `130`, `143` | interrupted by SIGINT or SIGTERM |

Any other code is a failure. After an interruption, run the same command again.

## Agent release workflow

Agents preparing a release apply the [dev-flow](https://github.com/Dmitry-Borodin/dev-flow) process and the Subyard parameters in
[Subyard dev-flow](../../.agents/skills/subyard-dev-flow/SKILL.md) together with these rules.

- Every release check runs in CI on the exact candidate: preparation, the hosted release checks and
  the acceptance job. The agent only starts and watches them: `prepare`, then `accept` (a long
  blocking wait, best given to an observer), `retry-hosted` for failed hosted jobs and finally
  `publish`. It runs no release check on the yard and never counts a local or earlier candidate's
  result; every candidate runs every check. External checks follow [external checks](#external-checks).
- Release acceptance has priority on CI. While a Release VM checks run is active, agents start no
  long hosted dispatches such as Periodic E2E.
- Release notes carry only new information: new limits, briefly. They do not restate default
  behavior such as working rollback.
- Release repairs land as reviewed PRs to the release base; each repair needs a new candidate, which
  runs every check again. Diagnose a failed hosted check from its `hosted-diagnostics-*` artifact.
- Every release is prepared from a release branch at the candidate, also at the default branch
  head: the hosted nested retries run on the dispatch ref and stop once it moves. The agent creates
  and pushes it (`git branch release/X.Y.Z-SHORT12 FULL_SHA`, then
  `git push origin release/X.Y.Z-SHORT12`; the tool never does) and runs
  `prepare --workflow-ref release/X.Y.Z-SHORT12`; `accept` and `retry-hosted` keep that ref. A hotfix
  gets a release branch that the agent creates and pushes from the hotfix base; release-task PRs
  target it, and the candidate branch is pushed at its final commit. Only the default branch and
  `release/**` branches whose head is the candidate are allowed, as described in
  [workflow ref selection](#workflow-ref-selection). As soon as the release branch has the fixes,
  the agent opens a PR returning them to the default branch and asks for the operator's OK once
  its CI checks pass; the release is complete only after it merges. The agent deletes the
  candidate's release branch after the post-release pin PR below merges.

- After publication, open a PR to the default branch pinning the new release's verified installer (`subyard-install.sh`)
  and archive SHA-256 values as a `direct` row in
  `dev/e2e/published-upgrade-baselines.tsv`. Add its all-agent published-upgrade check to
  `dev/e2e/release-vm-checks.json`, so the next release accepts a direct upgrade from the previous
  published release. Never delete the published assets of a release that an
  [update chain or recovery route names](legacy-migration-support.md#published-assets-that-must-stay-available),
  today v0.28.1, v0.32.0 and v0.42.0. These two files are the only lists of upgrade lanes: hosted checks, tests and
  lane goldens derive from the pins and refuse a pin without its catalog check.
  `published_classes` in the same catalog groups consecutive `direct` releases that are equal in the
  listed contracts (`TestPublishedClassContracts` owns the list), so the oldest member's lane covers
  the group; the newest pin always keeps its own lane. The new row needs a group edit only when the
  release that was newest until now already sits in a group: it is covered from then on, so delete
  its lane, or take it out of the group. To let that release join the group just before it, append
  its version there and delete its lane. Leave a release that differs in a listed contract outside
  the group with its lane. The catalog check refuses a skipped release, a different installer, a
  rollback or update boundary inside the group and a wrong lane set. When a member stops being
  `direct`, remove it and give the oldest remaining member a lane. The acceptance
  job refuses a candidate that does not pin the highest earlier published release, read from its
  full clone's tags; `prepare` reports the same check from local tags as an early hint.
  In the same PR, fetch the release tag (`git fetch origin tag vX.Y.Z`), run
  `python3 dev/update-rollback-baseline.py`, which refreshes the rollback snapshot and the release's
  frozen transition registry in `internal/releasetransition/testdata/`, then
  `python3 dev/rpc-contract-revision.py freeze --version X.Y.Z` and commit everything it changes. It records
  the release on its [Yard RPC contract revision](../development.md#yard-rpc-contract-revisions)
  line and updates `api/yard-rpc/revisions/released/` when a new revision is released.
  An older-line patch release only updates its manifest line. If the default branch changed
  the contract after the tag, the freeze opens the next revision and updates its `since`
  and `deprecated` values and generated Go vocabulary. Open contract PRs then conflict on
  `api/yard-rpc/revisions/revisions.json` and must rerun `python3 dev/rpc-contract-revision.py pin`.
  The agent merges this pin PR without asking for the operator's OK once its CI checks pass.

### Acceptance collector

`dev/release-acceptance.py` freezes a candidate and records check results in its receipt. Each hosted
release job runs one collector selection on the exact prepared candidate, and the acceptance job uses
it to count CI results. A developer can also run it on leased VMs to test a worktree; such results
never count for a release. The same profile inventory is used by the collector and the branch CI
inventory step (`dev/test-profiles.sh --e2e --list`). Outside CI, check prerequisites before
packaging or acquiring a VM, then freeze the candidate:

```sh
python3 dev/release-acceptance.py preflight
python3 dev/release-acceptance.py prepare --version X.Y.Z --output .build/release-acceptance
python3 dev/release-acceptance.py run --output .build/release-acceptance
```

Tiered candidates select all release lanes by default. For older candidates,
`--with-vms` requests the optional VM lanes. Use `run --only p0-release-smoke --slots slot-1` for one check. Local VM execution uses slots 1–4
by default. Select an exact set with `--slots slot-2,slot-4` or the first N slots with
`--slot-count N` (1–4).
Core VM checks are the release-selected lanes in `dev/e2e/release-vm-checks.json`
(full P0 and its split lanes, uninstall, published-baseline upgrades and other release lanes), recorded as `vm:<id>`
and run by `dev/e2e/release-vm-check.sh ID --slot N` with the frozen candidate; `--only vm:published-upgrade`
selects one family. A catalog entry's optional `requires` lists sibling checks that must also pass
whenever that check is requested or recorded; preparation records them in the receipt and the
candidate's catalog must still match. Selecting a check also runs its required checks that have not
passed for the candidate, so `run --only vm:p0-full --slot-count 3` runs the full P0 outside a release:
`vm:p0-full --split-covered` plus its split checks; `--exclude` keeps a required check not run and the
result incomplete. A candidate whose pinned source has no catalog has no `vm:` checks. Each selected slot
runs at most one check at a time. Before assigning each check or capacity retry, the collector queries
the broker and uses a slot it reports as available. One collector owns a candidate's receipt at a time.
Run every check through it to record the result. Once explicitly requested, a pending VM check
remains required on continuation.

Preflight reads the worktree or `--output` frozen candidate. It never authenticates or allocates;
`--broker-status FILE` accepts an already-collected public status, and `--external-readiness FILE`
accepts obligation IDs mapped to `available`, `unavailable` or `unknown`. Readiness declarations
are planning inputs. `--slots`, `--slot-count` and `--types` identify the contemplated requests;
they do not reserve capacity or change controller dispatch. A compact `CAPACITY` line on stderr
summarizes these selections, numeric headroom, observation time/age and prerequisites; stdout remains
the JSON report. Missing observation time stays unknown, independent of file read time or mtime.
Missing telemetry and legacy reservations leave headroom unknown. Observed unavailable selected
slots or exhausted headroom report planning `insufficient` and exit 1 before packaging or local checks.
Positive headroom does not prove the selected types fit: compare it with their actual resource contract
and preserve the reported reserves. Run this worktree preflight before `prepare` and the local gates
to avoid an obviously unsuitable attempt. The supplied snapshot is advisory; current native broker
admission remains authoritative. Use `run --first CHECK` to prioritize the original
regression after required local gates. Remaining live checks run longest-first using successful
durations recorded in the candidate's own receipt.
Unknown durations and ties retain declaration order. Explicit `--exclude CHECK` leaves the required gate incomplete.

Select available slots using `dev/agent-e2e.sh --status`; each slot runs one controller at a time.
Source fingerprints use Git executable-bit semantics; snapshots normalize public file modes explicitly,
so the checkout umask cannot change the candidate. One plain source copy is retained for local
checks and controllers, with the runtime assets under its `.subyard-acceptance/release/` directory.
The output also retains the transport archive, logs and `receipt.json`; the intermediate source
archive is removed after extraction. Neither the source copy nor the VM payload needs a Git
repository or index. Every controller receives the same checksum-verified transport archive; profile fixtures
execute the packaged engine and runtime assets. The core smoke installs those assets through the
public updater, including reboot, rollback and roll-forward. Local verification, ShellCheck, real local adapters and updater compatibility precede physical checks. A CI-prepared candidate counts these four from its successful preparation jobs; see [release publication](release-publication.md).
Process coverage (`dev/process-coverage.sh`) is optional; ordinary process contracts remain in
`make verify`. Frozen receipts retain their recorded coverage requirement and command binding.
Run the aggregator from the managed workspace checkout: it supplies that workspace for lease
attribution while executing controllers and guest payloads from the frozen candidate.

A repeated `run` executes only checks without a passing result. Use `--only profile:NAME` or
`--only p0-release-smoke` for a remaining independent check; `--rerun` also repeats passed checks.
After capacity changes, inspect a new supplied snapshot with `preflight --output DIR`, then continue
the same frozen candidate with `run --output DIR --slots slot-N --only CHECK`. Passing local checks remain
bound to that identity and are retained; capacity alone does not require another `prepare`.
This is a separate continuation run: retry the blocked check after conditions change, retaining
its original attempt logs/events and applicable PASS results from the same candidate.
Planning insufficiency is distinct from an actual typed broker refusal recorded as `blocked` with
`capacity_memory`, `capacity_disk` or `capacity_slot`. These leave required physical acceptance incomplete.
Core and profile owners use the same schema version 3 and ordered `checks` list.
Profile declarations live alongside their entry points in `tests/e2e/acceptance-lanes.json`.
Each entry declares its full `id`, `command`, `tier`, physical `needs`, `lease`,
`timeout_seconds`, default `images`, `release` selection, and `schedule`.
Commands name the owner entry point. The launcher supplies the slot, image and any outer timeout.
A `lease` declares its `type`, VM count (`vms`), CPU count (`cpu`), and `driver`.
A `controller` entry point acquires its own lease. A `guest` command runs through the launcher
inside a lease. A null lease type or CPU count leaves the existing default in effect.
A null timeout leaves the existing controller or workflow budget in effect.
An optional `tier_by_image` maps an image to another tier for Periodic E2E, such as `vm` on the
images a `runner` check cannot reach.
`needs: ["nested-vm"]` selects the Intel-gated Periodic job at the VM tier; at the runner tier,
`needs: ["nested-kvm"]` does so for a check that runs KVM inside a VM on the runner, such as an
emulator in a VM yard.
Release acceptance selects `release: true`. Periodic runs checks with `schedule: "periodic"`
on their default images. A dispatch can explicitly name checks with `schedule: "dispatch"`
or select a check on an image outside its defaults, subject to runner-tier image availability.
For core P0, `p0_full_order` lists the full run's member IDs in order. A split release check's
`periodic_id` supplies its alias for the standalone Periodic run. A null `periodic_id` excludes
the entry from Periodic E2E, for example the full release gate and lanes run only by hand.
The collector still reads the older catalog formats when binding historical candidates.
A host-free `preflight` array starts with an executable runner, run from the source root. An interpreter
such as `bash` is followed by its script path.
Full collector runs execute declared preflights after successful local gates and collect results in profile-name order
before live dispatch. Recorded failed, blocked, interrupted, incomplete, or unfinished `running`
preflights prevent live dispatch, including targeted continuation. Untouched pending preflights
remain exempt for fresh targeted jobs, whose explicit selections remain unchanged. Tiered catalogs select every runnable release lane by default. `--only profile:NAME/ID` requests one release lane and refuses a
periodic-only lane as an unknown check. The collector starts work on the selected slots concurrently
and assigns queued checks as slots finish. Controllers use their own `SUBYARD_E2E_CAPACITY_WAIT`
(default `120m`). After an unclean result, the collector polls broker status and reuses that slot
once the broker reports it available. When all slots are idle and unavailable, the collector waits
up to the same configured duration for a slot to return, then leaves undispatched checks pending.

A typed `blocked/capacity_memory`, `blocked/capacity_disk` or `blocked/capacity_slot` result permits
one relaunch once first-pass work has drained. Queued retries use slots as they become available. Both attempts
retain their logs and immutable records. A second capacity block leaves the candidate incomplete.
A physical retry always allocates fresh VMs. It never resumes a fixture across leases. Source or
artifact changes reject reuse; prepare a new candidate in a new directory. Logs are retained per
attempt and include the controllers' source and environment evidence. The run checks its platform
and Go toolchain against preparation; receipts retain measured execution and available VM base identities.

`receipt.json` records terminal results, including `blocked` capacity refusal and `interrupted`
execution. Before dispatch, the collector durably replaces the selected check with `running`,
removing its former PASS reference. A crash cannot restore that historical PASS. After terminal
execution, log fsync and environment capture, the collector creates an immutable completed-attempt
record before replacing the aggregate entry. An interrupted or failed attempt remains evidence,
while a record orphaned by a failed aggregate commit is never discovered or indexed automatically.

New direct checks (except package preparation) have `original_attempt: {id, sha256}` references.
`attempts/ID.json` and shared `manifests/SHA256.json` use exact-key schema version 1 and canonical
JSON bytes (sorted keys, compact separators, no trailing newline). Creation is exclusive with exact
mode 0600, followed by file and directory fsync. Their hashes bind the exact saved bytes; immutability
is a protocol, not a claim that local files cannot be edited. Validation rejects changed records/logs,
foreign candidates and differences from the current authoritative receipt result. Historical receipts
without these references remain readable. Package retains its final bundle or CI preparation binding.

A manifest contains exactly `schema_version`, `candidate`, `source_entries` and `environment`.
`candidate` is the full `candidate_binding(receipt)` identity; `source_entries` maps every public
source path to `[regular|executable, SHA256|link:TARGET]`. Validation rebuilds the source fingerprint
and verifies runtime membership in the complete release asset map. `environment` is the measured
preparation system/machine/Go identity. An attempt contains exactly `schema_version`, `id`,
`manifest_sha256`, `check`, normalized `command` and `result`. The result has exactly `status`,
`exit_code`, `termination`, `signal`, `duration_seconds`, `log_sha256`, `execution_environment`,
`environments`, `environment_evidence`, `slot`, `cleanup`, `cleanup_status`, `capture_status`,
`last_completed_phase`, `phase_budgets`, `failure_class` and `reason`. Absent measurements are null
(`environments` is an empty list); capture, timing or environment evidence is never reconstructed.
An incomplete capture cannot certify PASS. `events.jsonl` retains starts, results, minute heartbeats and bounded controller phases;
phase durations use the controller clock. An unfinished phase has no successful end marker.
Each validated `run` also prints a unique invocation ID and `runs/ID.json` pointer. This versioned
sidecar records that selection's attempted, reused and not-started checks with reasons, outcome/log
pointers and the final receipt digest. `selected_status=passed` means every selected check passed
(or its existing inventory permits N/A); `overall_status=incomplete` still prevents publication and
retains the legacy nonzero aggregate exit. Exclusions leave required acceptance incomplete. A rerun
uses its new attempts; undispatched checks cannot inherit an earlier PASS. `running`, `interrupted`
or `error` sidecars cannot certify selection PASS. Capture failure is separate from the native workload
exit and known cleanup evidence; absent native facts remain unknown. Sidecars never alter the receipt
format or digest. `run-start` and `run-result` carry the same ID; read the terminal sidecar after its
final saved receipt, rather than treating an early `check-result` as the final summary.
Fixtures may emit `E2E_PHASE phase=fixture/NAME state=start|end duration_seconds=N exit_code=N`
with a lowercase name of up to 60 letters, digits or hyphens. Start markers use zero duration and
exit code; end markers retain the measured duration and original exit code (0–255). The collector
projects only this bounded grammar into phase events, without copying fixture output. A successful
cleanup phase does not change a preceding failure into a pass.
Terminal results retain the native exit, classified termination (`exit`, `signal`, `timeout` or
`unknown`), last successful operation phase and separate cleanup phase exits/durations.
Exit 124 is a timeout; known signal exits retain the signal number. A `blocked` capacity result
(see the [lane lease rule](#lane-lease-rule)) is an environment failure; otherwise cause stays unknown unless the fixture emits the bounded
`E2E_FAILURE class=product|fixture|environment|timeout|unknown` marker. Do not infer a product
cause from an unexplained nonzero result. Guest worktree deletion has a 120-second transport
budget, lease release 180 seconds, each with a five-second TERM-to-KILL allowance. The GitHub
connection fixture limits ordinary phases to 1800 seconds and each cleanup to 180 seconds,
with 60 seconds for guest termination. Its fixture cleanup, guest cleanup and lease release are
separate evidence. A cleanup error changes a successful invocation to failure but preserves an
already nonzero workload/signal/timeout exit. Capture failure and original work remain distinct.
Bounded `E2E_BUDGET` records populate `phase_budgets`; `E2E_RELEASE` start/end records preserve
the lease release budget, elapsed time and native status separately from aggregate cleanup.
Use `supersede --output DIR` to retire an idle candidate while preserving its original evidence.
Only one mutating collector may use an output directory at a time.

#### Lane lease rule

The collector gives each slot lane a random 32-hex ID: the log's first line is `E2E_LANE id=ID`,
and the lane process gets `SUBYARD_E2E_LANE=ID`, which guests never receive. The lane's own client
and runner then print `E2E_LEASE lane=ID run=RUN slot=slot-NNN event=EVENT` with `request`,
`grant type=TYPE vms=N base=FINGERPRINT image=IMAGE arch=ARCH`, `refused resource=memory|disk` or
`refused resource=slot state=provisioning|held|draining|recovering`, `work vm=N` (a run
directory was staged), `cleaned vm=N exit_code=N` and `release exit_code=N`. Records go to stderr as
single complete lines; a controller must not discard or redirect its stderr away from the lane log.
One rule (`lane_status`) decides PASS and capacity blocks for collection, reuse of a recorded PASS
of the same candidate and hosted collection. It reads the
header, then only records with the lane's ID, and the native exit; other phase output does not
change the verdict, and environments come only from typed grants. A slot lane passes with exit 0 when:

- every record names the lane slot, is well formed and ends its line;
- each run's request ends in a grant or a typed refusal, and each grant in a release with exit 0;
- every staged VM has a `cleaned` record with exit 0 before its lease's release, and is not staged
  again before then (`--ssh` and raw guest commands stage nothing);
- at least one lease completed and the final record is not a refusal.

Exit 4 with a final typed refusal and no other issue is `blocked/capacity_memory|disk|slot`; otherwise
the result is `failed` with the rule's reason. A log without the `E2E_LANE` header, or whose
header differs from a declared launcher ID, never counts:
a recorded PASS from an earlier collector reads as `failed` and runs again (its immutable attempt
record is kept).

A repeated run prints `REUSE` for each applicable PASS of the same candidate. A new or changed input
requires a new candidate; failure/incomplete results remain recorded and cannot be promoted by a
passing subset. Results never move between candidates: the collector refuses an inherited result.

#### External checks and publication

The [external-check contract](release-publication.md#external-checks) defines profile-owned
requirements, optional `not-run` results, actual PASS evidence and explicit required-check deferrals.
These do not replace required CI or VM gates.

Keep receipts/logs local and follow the [cleanup policy](../testing.md#evidence-handoff-and-cache-cleanup) before
removing them. Releases use the [release flow](release-publication.md), which counts only CI results.

The required `verify` job aggregates three core CI jobs.
`verify-go` runs lint, Go checks and CLI reference freshness. `verify-shell` runs
warning-level ShellCheck, core shell checks and `bash tests/real-host/adapter-contracts.sh`,
split over parallel parts that must all succeed.
`verify-profiles` checks the shipped profile inventory, permissions and host-free suites.
Release preparation and publication use explicit workflow dispatches on a branch whose head
is the candidate commit, with no tag-triggered publication. A non-head release
needs a release branch pushed at that commit first, even when its workflow files match the default
branch. Preparation checks out the workflow SHA and requires it and HEAD to equal the input commit
before source execution. Basic native ARM64 engine build,
execution and Go tests run on GitHub's ARM runner in CI and gate Release publication. ARM requires
no local agent access or workflow authorization.
The separate nightly/manual Deep CI adds only what that gate cannot find: it builds the runtime,
runs every Go package twice with the race detector in shuffled order to expose order-dependent
and intermittent tests, and fuzzes each fuzz target for one minute.
CI and Deep CI use standard Ubuntu runners with read-only repository permissions. CI uploads
failed-job diagnostics and retains profile test logs for seven days. Deep CI uploads no artifacts.
Live P0 acceptance remains a separate check.

#### Exact-candidate hosted release checks

`release-vm.yml` runs the explicit `CI_HOSTED_CHECKS` inventory against a downloaded preparation
artifact, one fresh collector per job. It shares the Periodic E2E pool setup. Job success requires
a terminal recorded PASS for that exact selection and recorded cleanup; the collector's aggregate
receipt stays incomplete while other checks are unrequested. Acceptance counts verified successful jobs
of every attempt as `ci-hosted`. Wrong SHA, failed jobs, unknown workflow policies, foreign candidates,
stale attempts and missing cleanup refuse import and leave the check open. Publication rechecks GitHub execution facts.
Nested-VM checks run in the Intel-gated `nested` job and its retry chain described in
[hosted release checks](#hosted-release-checks). The matrix lanes of `vm:p0-full` (release, nested
teardown and power-systemd) are the hosted `vm:p0-release`,
`vm:p0-nested-teardown` and `vm:p0-power-systemd` checks, which its
`--split-covered` run does not repeat. A check that
exceeds the 350-minute job limit must be split; it cannot leave `CI_HOSTED_CHECKS` and still gate a release.
See [release publication](release-publication.md) for identity and policy rules. The local
contracts are `tests/release-acceptance.sh`, `tests/release-publication.sh` and
`tests/workflow-real-adapter-gate.sh`; they do not establish native hosted VM acceptance.

Every Release VM job attempts to upload `hosted-diagnostics-JOB_INDEX-ATTEMPT` from its
`always()` steps, including after failure, check timeout or cancellation. Find artifacts on the
workflow run page. Contents differ by workflow:

| Artifact | Contents, when produced by the check |
| --- | --- |
| Release VM `hosted-diagnostics-JOB_INDEX-ATTEMPT` | Sanitized `acceptance/<check>-*.log`, other collector logs, `acceptance/receipt.json`, `acceptance/events.jsonl`, `acceptance/attempts/*.json` and `acceptance/runs/*.json`; `runner/` probe logs/results, broker events and `broker-state.log`; `p0/` failure snapshots; `cleanup.log` and `summary.json` |
| Periodic `pool-diagnostics-ATTEMPT`, `diagnostics-JOB_INDEX-ATTEMPT`, `nested-diagnostics-JOB_INDEX-ATTEMPT` | Sanitized `runner/check.log`, probe logs, `runner/results.tsv`, service/yard broker events and `runner/broker-state.log`; available `p0/` failure snapshots; `cleanup.log` and `summary.json`. These jobs have no collector output under `$RUNNER_TEMP/acceptance`, so no `acceptance/`, receipt, original attempt or invocation records |
| Release VM `ci-hosted-JOB_INDEX`, `ci-hosted-copyCOPY-JOB_INDEX-ATTEMPT` | Strict validated native PASS evidence: `ci-execution.json`, receipt, events, logs, original attempts/manifests and invocation records. This is separate from diagnostic snapshots |

`p0/` preserves the route-relative paths of `p0-*.failure.log` (keeper, redacted broker status,
capacity, reachability and OOM snapshots). `cleanup.log` contains captured cleanup/release lines;
absent cleanup stays unconfirmed. `summary.json` records execution IDs, check/job outcome,
environment facts, truncation and omitted-file counts. Early setup failure can leave only a subset
of files. Intel-skipped nested jobs do not upload a snapshot; Release VM nested copies that ran
upload `hosted-diagnostics-copyCOPY-JOB_INDEX-ATTEMPT`.

Diagnostic redaction is a convenience for disposable test values, not a security boundary.
The workflows refuse repository `secrets` references and restrict `github.token` to the artifact
download and control steps; the workflow contract checks those sites. Capture applies exactly four
rules, in one line-oriented pass shared by all files and the printed tail:

1. Mask exact values of at least eight characters from environment variables whose names contain
   a whole word `TOKEN`, `SECRET`, `PASSWORD`, `PASSWD`, `PASSPHRASE`, `CREDENTIAL`, `CREDENTIALS`,
   `COOKIE`, `API_KEY`, `PRIVATE_KEY`, `ACCESS_KEY` or `SIGNING_KEY` (case-insensitive; underscores
   separate words). Names ending in `_FILE`, `_PATH`, `_DIR` or `_SOCK` are excluded. Values are
   never learned from log text or JSON fields.
2. Replace paired `-----BEGIN … PRIVATE KEY-----` through the matching END with `[redacted PEM]`.
   If no matching END exists, suppress the BEGIN line and at most 128 following lines, retaining
   later diagnostic text. Certificates and orphaned base64 bodies have no masking rule.
3. Mask `gh[pousr]_[A-Za-z0-9]{36,}`, `github_pat_[A-Za-z0-9_]{20,}` and JWTs matching
   `eyJ[A-Za-z0-9_-]+\.eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+`.
4. Replace hex runs of at least 64 characters, including runs glued to identifiers, with
   `[hexN:TAG]`, where TAG is the first eight hex characters of SHA-256 of the matched bytes.
   Equal values have equal tags; different values remain distinguishable. Shorter hex runs,
   including 40-character git SHAs and 32-character IDs, remain unchanged.

There are no label, flag, URL, entropy or control-normalization rules. Unknown passwords,
Authorization/Cookie values, URL userinfo, `sk-`/base62/base64url strings, SSH public keys and
fingerprints remain visible unless they match one of the four rules. Prose, instance/test names,
paths and file locations are preserved outside those matches. Native `ci-hosted` evidence retains
its original bytes, and Periodic check output is also present in the job log.

Capture streams the check log first (`acceptance/<check>-*.log` or `runner/check.log`; otherwise
failed probes selected from `runner/results.tsv`), writes it and prints its tail before opening
other records. Remaining order is runs, receipt, attempts, events, P0 failure logs, broker events
and other logs. Each file is independent; `summary.json` is written in `finally` and records skip
reasons. There is no whole-input byte budget. A private temporary disk spool preserves PEM state
across arbitrarily long keys; only the last 2 MiB of sanitized output per file is retained in memory
for the artifact. Capture retains at most 128 files and 16 MiB of file content, plus summary/cleanup
metadata. Snapshots contain no source tree or release assets and expire after seven days.
Failed jobs print at most 80 lines / 16 KiB. Diagnostic steps are best effort: their failure cannot
change a passing job into a failure or prevent counting otherwise valid hosted evidence.
The lightweight redaction/capture tests can run independently with
`python3 -B tests/helpers/hosted-diagnostics-test.py`; the publication owner also runs them.

Check steps have a 340-minute limit within the 350-minute job budget (110/120 for the Periodic E2E
pool), reserving time for diagnostic collection/upload. Runner loss or a forced termination that
prevents final steps can still prevent upload. Diagnostic snapshots never count as evidence. The
separate `ci-hosted-JOB_INDEX` artifact is uploaded only after strict validation of the complete
selected PASS and cleanup; its retention remains 90 days.

## Development verification

`TMPDIR=/tmp bash tests/release-acceptance.sh` and
`TMPDIR=/tmp bash tests/release-publication.sh` check candidate/evidence binding, optional external
results, explicit decisions, CI acceptance and publication recovery with synthetic fixtures.
They do not dispatch workflows, publish releases or establish physical/external acceptance.

GitHub references: [concurrency](https://docs.github.com/en/actions/concepts/workflows-and-actions/concurrency),
[release API](https://docs.github.com/en/rest/releases/releases),
[asset upload/recovery](https://docs.github.com/en/rest/releases/assets#upload-a-release-asset),
and [immutable release preparation](https://docs.github.com/en/repositories/releasing-projects-on-github/managing-releases-in-a-repository).
