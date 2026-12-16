# Historical owner receipt fixtures

`migration-owner-receipt.json` and `migration-owner-previous-receipt.json` are canonical,
synthetic receipts captured from `migrationOwnerFixtureWithPrevious` on source
`7d19ce117c9e2955e274dd979cbe2a1ba18bec38`, stopping after receipt publication.
They retain the historical registry and typed evidence bindings while using synthetic
release identities. They are not published installation records. Reader tests seed these
bytes and their bound evidence directly, independently of the retired replacement writer.

`v0.30.0-release-transition.json` is the exact published registry (SHA-256
`3ee060450263c840853ecb639200a6e4a02b52c7a70e7e8c5d35eade99091de2`). The production
reader embeds these frozen bytes to bound its additional retirement language independently
of future live registries. `v0.30.0-readable-retirements.txt` enumerates its complete accepted
set: each row lists owner-registration, power-metadata and settings floors, whether the
definition-free project-state prefix is declared, and the accepting rule. The 25 rows cover
5 strictly readable and 20 additional dependency-closed retirements out of 71 candidates.

`published-rollback-baseline.json` pins profile runtime declarations, the registry-reader flags
and a SHA-256 inventory of tracked integration asset sources from the latest published release
in `dev/e2e/published-upgrade-baselines.tsv`, and each profile's `yard.env` preset, `profile.json`
settings and runtime declaration from every supported direct baseline: each anchor, hop and direct
row from the last anchor of `config/release-update-path.json`. Its version and bundle checksum must match that
source of truth. `python3 dev/update-rollback-baseline.py` regenerates it and the exact registry
fixture from the local published tag. The agent inventory hashes sorted relative paths,
the Git executable flag (owner execute, independent of group/other permissions) and file
SHA-256 values. The updater and gate share `internal/testkit/integrationassets`: the existing
integration package/materialization inventory plus shipped defaults, the usage provisioner and
project dispatcher. All declared artifact variants are included, even below `tests/`; unrelated
files are excluded. The gate reads tracked filesystem contents, including uncommitted edits,
and ignores untracked scratch files. Profile runtimes come from `profile.Load` on the same tracked mirror, including package
validation and native discovery rules. The baseline also pins the target predecessor declaration
needed for directional registry admission.

`historical-prefix-{current,retained,replaced}.json`, `retained-resource-history.json` and
`v0.{30,32,34}.0-retained-install.json` are configuration trees, serialized as relative path to
file content, that the engine at `e2e9c16410a7ef23a2b219036584563146d843eb` wrote while running
retired migrations of their registries. `golden-histories.patch` regenerates them on that commit:

```sh
git worktree add --detach DIR e2e9c16410a7ef23a2b219036584563146d843eb
git -C DIR apply "$PWD/internal/releasetransition/testdata/golden-histories.patch"
(cd DIR && mkdir -p ../golden && GOLDEN_OUT="$PWD/../golden" go test -count=1 ./internal/releasetransition/ -run \
  'TestRetiredRegistryAdmitsRetainedPreRetirementInstall|TestSourceMetadataAcceptsAuthenticatedHistoricalDomainPrefix|TestSourceMetadataAcceptsRetainedCompletedResourceCheckpoints')
```

The output is byte-identical except `retained-resource-history.json`, whose owner recovery
record carries a random token. A `#first-journal` entry keeps the first transaction's
journal for assertions; it is not a file of the tree. The current engine has no handlers for
these kinds, so reader, retention and registry-retirement tests seed these bytes instead of
producing the history.
