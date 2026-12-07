# Host-side encrypted credential ledger

`yard keys` versions selected static staging and QA credentials outside the guest yard and every
repository. It is not a shared directory and does not synchronize coding-agent OAuth/session stores.
The command name is shorthand: ledger payloads are secret values or config files, commonly staging
`.env` variables, messenger bot tokens, and QA pool credentials. Only `identity/` contains actual
cryptographic keys used to encrypt and sign the ledger.

## Storage and trust

Each physical owner host has one store under `$SUBYARD_CONFIG_HOME/keys/`:

- `shared/` is an append-only signed Git ledger containing SOPS/age ciphertext;
- `local/` is a physically separate versioned ledger that is never exported;
- `identity/` contains the host's dedicated age and Ed25519 signing identities with mode `0600`;
- `peers/`, `state/`, and `quarantine/` contain trust, sync telemetry, and rejected ciphertext.
- `pq/` and `retired/` hold [post-quantum recipient statements](#post-quantum-recipient-contract)
  and retired actors kept to verify history.

Yard names are consumer and assignment contexts, not cryptographic identities. Several local yards
share the host ledger while materializing only files authorized for their selected context. The store
is never mounted wholesale into a yard. `yard teardown` preserves it. Back it up together
with `$SUBYARD_CONFIG_HOME`; losing the age identity makes old revisions undecryptable. Treat a copied
identity as credential compromise and rotate every upstream credential it could decrypt.

Credential trust currently resolves a safe-name remote-yard context rather than an OwnerHost
inventory selector. Create that compatibility route with `yard remote add`; the command and project
`sync` remain secret-free. One confirmed `yard keys trust @peer` exchanges both owner hosts' public
age recipients and signing identities, creating reciprocal cryptographic trust without transferring
either private identity. The side with the known local/SSH route is `active` and initiates automatic
ciphertext sync unless `--manual-only` is selected. The reciprocal side is `passive` (`respond-only`)
when it has no reverse route. If that side later enrolls its own route, both sides may be active; an
inbound refresh never erases an existing active route.

## Typical workflow

```bash
yard init
yard remote add srv1 me@srv1
yard -Y srv1 init
yard keys trust @srv1

yard keys import ~/.config/subyard/secrets/legacy/staging/canonical.env --dry-run
yard keys import ~/.config/subyard/secrets/legacy/staging/canonical.env
yard keys materialize canonical
yard keys status
```

Ledger creation, pinned tools, and the automatic timer are all reconciled by ordinary `yard init`;
there is no separate credential-ledger initialization step.

Import accepts only a regular, non-symlink mode-`0600`/`0400` file. Preview reads metadata only. A real
import keeps the legacy source; verify the materialized consumer and its service before separately
removing that duplicate. Secret input otherwise comes from a silent TTY, stdin, or `--file`, never an
argument or environment variable. The OpenClaw profile declares `staging-env`, `qa-secrets` and `qa-pool`, preserving their generated
staging and QA paths. The GitHub profile owns `github-app-key`. That consumer requires zone `global`
and materializes App ID, installation ID and PEM together at
`$SUBYARD_KEYS_CONSUMER_ROOT/github/connection.json` for the owner-side
[GitHub broker](github.md); it never delivers the connection into a yard. Both explicit and automatic
sync transfer the complete connection as encrypted data. Interactive `yard init` collects the App
identifiers and PEM path in one confirmed setup; trusted peers restore them without reentering the
identifiers. Ordinary init also migrates a protected legacy local JSON and key-only entry while
preserving local-only scope. Broad `.codex`, `.claude` and OAuth credential paths are rejected.
The OpenClaw profile also excludes mutable staging-runner credentials through its shipped
`credential_import_exclusions`: a canonical source containing both `/srv/staging/` and `/creds/`
is rejected before any contents are read.

## Merge and recovery rules

The record DAG uses immutable signed revisions. Independent credentials and ancestor/descendant
updates merge automatically. Concurrent revisions with the same decrypted value and compatible
metadata receive an automatic merge revision. Revoke or tombstone wins over a concurrent active update.
Concurrent different values remain multiple heads: materialization leaves the last verified file
unchanged until `yard keys resolve <id> --choose <revision>` or `--rotate` creates an explicit successor.

Use `history` to inspect revision IDs, `rollback <id> <revision>` to publish an old encrypted value as a
new successor, `rotate` to replace a value, `revoke` to disable it, and `delete` to publish a tombstone and
remove its current consumer copy. History remains encrypted and append-only. Removing a peer publishes
new heads without that recipient, but cannot erase data already received; stop consumers and rotate or
revoke the real upstream credential.

`untrust @peer` removes the actor from the whole network: this host re-encrypts the shared heads it can
decrypt, keeps the actor's public keys and signed revisions as a [retired actor](#post-quantum-recipient-contract),
asks the removed host and every other reachable active peer to retire it too, and synchronizes with
those peers. Only this host re-encrypts; if that fails after the peer is removed, the next sync
retries. A later successor on any host drops a retired recipient. A peer that was unreachable, that
has no route from this host, or that runs an older release keeps trusting the actor until it is
untrusted there; a sync between it and a host that retired the actor is refused with a hint until it
is untrusted there or trusted again on the other side.

A passive side verifies history pushed into it before it fast-forwards, so it must trust every host
whose commits that history carries. While three or more hosts enroll, the `trust` command whose
sync reaches such a host fails, keeps the enrollment and names the trusts still missing there; until
that host trusts all of them, its own local writes fail too.

To recover an actor untrusted by an older release, which kept no record of it, trust and then
untrust it again while that host is reachable. Otherwise `yard keys repair-retired <actor-id>`
rebuilds it from the local ledger after confirmation, using the actor's own stored post-quantum
statement, whose signing key must derive the actor ID and must have signed every listed revision.

## Automatic synchronization

The user timer runs at least every six hours with boot catch-up and jitter. `yard keys status` is
read-only and reports each peer as `role=active` or `role=passive`, together with policy, last
attempt/success, errors, staleness, and unresolved heads. Only active peers initiate sync; passive
peers accept the active side's exchange. A reachable automatic peer should not remain unsynchronized
for 24 hours. Use `auto-sync pause|resume` for an active route's explicit policy change and
`yard keys sync --now` for an immediate explicit attempt. Opening VS Code or a shell never starts
credential synchronization.

Exclusive credentials have an authority host and a `host-id/yard-context` assignment epoch.
`move <id> @peer` first invokes the old consumer's shipped profile stop hook and verifies it stopped, publishes the new assignment,
then syncs/materializes the target. Missing handlers, unreachable owners and failed stop verification
abort before publishing a new assignment.
Supported `yard staging start` fails closed without a fresh authority grant. This is cooperative control-
plane fencing; a manually kept-alive process on a compromised or partitioned host requires an external
epoch-checking proxy or distinct pool identity.

## Post-quantum recipient contract

This release reads post-quantum (PQ) age records and exchanges PQ recipient statements; it never
generates a PQ key, writes its own statement, or starts a PQ history. The formats below are fixed:
a later release may add new names, but does not change these.

- **Recipient type.** An `age1pq1…` recipient (ML-KEM-768 + X25519) is post-quantum; any other
  `age1…` recipient is classic. A PQ recipient is lowercase bech32 with a valid checksum and exactly
  1959 characters (1216 data bytes); a test checks this against the pinned `age-keygen -pq` where it is installed.
- **Own PQ identity.** `identity/age-pq.txt`, mode `0600`, one `age-keygen -pq` identity. Readiness
  derives its recipient with `age-keygen -y` and compares it with the own statement; an own statement
  without the key, or with a different key, is blocked. `yard init` refuses an `age-pq.txt` left in an
  uninitialized store, as it refuses an orphan `age.txt`. Losing `age-pq.txt` loses access to PQ
  records like losing `age.txt` loses classic ones.
- **Statement.** `pq/<actor>/statement.json` binds an actor's set-once PQ recipient to its unchanged
  classic recipient and signing key. Its only accepted bytes are one compact JSON line in this field
  order, without HTML escaping, ending in a newline:
  `{"schemaVersion":1,"kind":"age-pq-recipient","actorId":"…","ageRecipient":"age1…","signingPublic":"ssh-ed25519 …","pqRecipient":"age1pq1…"}`.
  `ageRecipient` is classic and `signingPublic` is byte-equal to the actor's `identity.json` value.
  There is no time field. `statement.json.sig` is `ssh-keygen -Y sign -n subyard-keys-pq-recipient-v1`
  over those bytes by the actor's signing key. Directories are `0700`, files `0600`; statements are
  not part of the Git ledger.
- **Store.** A statement is accepted only for a known actor (this host, an enrolled peer, or a
  retired actor), with matching `ageRecipient` and `signingPublic` and a verifying signature. The
  store writes `.sig` first, then creates `statement.json` exclusively. A byte-identical statement
  is a no-op without signature verification. A different valid statement for the same actor is a
  conflict: the stored one is kept, one evidence copy per actor goes to `quarantine/pq/<actor>/`,
  and `yard keys status` shows `pq-conflict` while the evidence differs from the stored statement.
  Resolve it by removing `pq/<actor>/` (both files) on the hosts that hold the losing statement;
  the next import there stores the winning statement and clears evidence that equals it or has no
  stored statement left. On hosts that keep the winning statement, then remove
  `quarantine/pq/<actor>/`. Untrust keeps statements.
- **Exchange.** `_keys-exchange pq-statements` prints
  `{"schemaVersion":1,"statements":[{"statement":"<base64>","signature":"<base64>"}]}` with padded
  standard base64, at most 256 entries sorted by actor and 1 MiB in total;
  `_keys-exchange pq-statements-import` stores such a bundle from stdin.
  Reciprocal trust sends `_keys-exchange trust-import-pq <name>` with
  `{"identity":{…identity.json…},"statements":<bundle>}`; the receiver verifies the initiator's own
  statement against that identity before it applies the trust refusal below and rekeys, and stores
  it after enrollment. A receiver without that action gets the plain `trust-import` identity. A sync pulls the peer's
  bundle before it verifies fetched history; a peer that answers
  `unknown keys exchange action "pq-statements"` has none. Only envelope violations (size, count,
  JSON shape, unknown envelope fields) fail an import. Each invalid entry is skipped with a named
  diagnostic; an entry of an unknown `schemaVersion` or `kind` is counted and skipped.
- **Records.** A record's ciphertext recipients equal either the classic recipients of its
  `recipientActors` or, when every actor has one, their PQ recipients; a mixed or unknown set is
  rejected. Decryption uses `age-pq.txt` when the record names this host's stated PQ recipient. A
  successor is PQ only when every parent is PQ and every recipient has a PQ recipient; a root stays
  classic, and a successor of PQ parents is refused rather than downgraded, as is trust of a host
  without a PQ recipient while a shared head is PQ. Record envelopes are unchanged.
- **Retired actors.** `retired/<actor>.json`, mode `0600`, unsigned and local:
  `{"schemaVersion":1,"actorId":"…","ageRecipient":"age1…","signingPublic":"ssh-ed25519 …","revisions":{"<revisionId>":"<digest>"}}`,
  where each digest is the lowercase hex SHA-256 of the exact `records/<credentialId>/<revisionId>.json`
  bytes (without `.sig`). The file is at most 16 MiB (about 130,000 revisions).
  It is consulted after this host and enrolled peers, only to verify history: a retired actor's
  signature is accepted only for a listed revision whose record bytes match the listed digest, and
  it is never a recipient of new revisions. Every host that untrusts an actor saves its public keys
  and the digests of its existing shared revisions before removing live trust. A host's commits keep
  verifying with its retired signing key, listed in `retired_signers`; its records verify only when
  listed.
- **Late revisions.** `retired/late/<actor>.json`, mode `0600`,
  `{"schemaVersion":1,"revisions":{"<revisionId>":"<digest>"}}`, holds revisions a peer listed after
  this host had retired the actor. They verify like listed ones, but a credential whose head reaches
  one without passing a revision this host signed is unresolved: it is not materialized, merged or
  re-encrypted automatically, status and sync name it, and `resolve`, `rotate` or `rollback` settles
  it.
- **Retired exchange.** `_keys-exchange retired` prints
  `{"schemaVersion":1,"statement":"<base64>","signature":"<base64>"}`, at most 32 MiB, where the statement is
  `{"schemaVersion":1,"kind":"retired-actors","signerActorId":"…","actors":[{"actorId":"…","revisions":{…},"statement":<entry>}…]}`
  with the retired actors of the serving host that are neither that host nor a peer, sorted by unique
  actor. `statement` is the actor's own post-quantum statement entry, when stored. The signature is
  `ssh-keygen -Y sign -n subyard-keys-retired-v1` by the serving host. `_keys-exchange retired-import`
  takes such a bundle on stdin. A sync pulls the peer's bundle and sends its own before it fetches
  history; a peer that answers `unknown keys exchange action "retired"` (or `"retired-import"`) has
  none. A bundle is accepted only from a trusted peer whose signature verifies. An actor retired here
  gains the new revisions as late ones. An unknown actor is stored with the keys of its own statement,
  whose signing key must derive the actor ID; without a statement it is skipped with a warning. An
  actor that is this host or a trusted peer, a bad statement, or another digest for a listed revision
  is refused. Every refusal is reported, and nothing is stored while any remains.
