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

Connect the other host with `yard host add`, then trust it by its HostID from `yard host list`:
`yard keys trust @<HostID>`. Every call to that peer goes to the registered destination and accepts
only its pinned SSH server key; `known_hosts` and the SSH configuration cannot add another key. The
plan names the host, its SSH key and the peer's key fingerprints. Trust is refused before any change
when the host is not connected or not pinned, does not answer, has another key or now reports another
HostID, when another connected host has the same key, or when a yard of the same name leads elsewhere.
After a confirmed `yard host repair` the peer follows the new key; after `yard host remove` its sync
refuses until the host is added again. The peer name is the HostID in lowercase, with characters other
than `a-z`, `0-9`, `_` and `-` replaced by `-`; use it in the other `keys` commands.

The pin is recorded under `routes/` in the keys root. Releases up to 0.42.1 ignore that record: after a
rollback the same peer is reached through the ordinary SSH configuration and `known_hosts`. A peer on
such a release can be trusted by HostID like any other.

A safe-name remote-yard context made with the older `yard remote add` keeps working as `@peer`, with
the keys in `known_hosts`. When such a yard and a connected host at the same destination share a name,
`trust` takes the route of the yard and drops an existing pin; the plan says so. That command and
project `sync` remain secret-free.

One confirmed `yard keys trust @peer` exchanges both owner hosts' public age recipients and signing identities, creating reciprocal cryptographic trust without transferring
either private identity. The side with the known local/SSH route is `active` and initiates automatic
ciphertext sync unless `--manual-only` is selected. The reciprocal side is `passive` (`respond-only`)
when it has no reverse route. If that side later enrolls its own route, both sides may be active; an
inbound refresh never erases an existing active route. A passive side verifies the history peers push
into its ledger before it moves to it; a refusal keeps the new enrollment and names the hosts the
passive side still has to trust.

`yard keys untrust @peer` acts on this host and the removed peer only, so run it on every host that
trusts that peer; its plan names the other peers where it may still have to run and how many shared
credentials it re-encrypts. It publishes successors without
that recipient, keeps the peer's public keys and the shared ledger commit at its retirement, and asks
the peer to drop its trust in this host, which keeps this host's keys and commit the same way. The
peer's revisions in that commit keep counting. A revision not yet in this host's ledger when it ran
untrust, written before or after, is ignored until a host that trusts its writer builds on it, for
example when that host's own untrust re-encrypts it without the peer: until then it never becomes a
head, is never materialized or merged, and `rollback` and `resolve --choose` refuse it. Untrust does
not revoke secrets the peer already read: rotate them at their source. Hosts that untrusted a peer
before this behavior existed recover with `yard keys trust @peer` followed by
`yard keys untrust @peer`.

## Typical workflow

```bash
yard init
yard host add me@srv1        # srv1 already runs its own yard init
yard keys trust @srv1        # the HostID shown by yard host list

yard keys import ~/.config/subyard/secrets/legacy/staging.env --dry-run
yard keys import ~/.config/subyard/secrets/legacy/staging.env
yard keys materialize --all
yard keys status
```

Ledger creation, pinned tools, and the automatic timer are all reconciled by ordinary `yard init`;
there is no separate credential-ledger initialization step.

Import accepts only a regular, non-symlink mode-`0600`/`0400` file. Preview reads metadata only. A real
import keeps the legacy source; verify the materialized consumer and its service before separately
removing that duplicate. Secret input otherwise comes from a silent TTY, stdin, or `--file`, never an
argument or environment variable. The plan of `add`, `import`, `rotate` and `resolve --rotate` names
the classification and every host that can read the new value. A desktop client gives a typed value to
the same plans over the [protected-input stream](../api/yard-rpc/v1/README.md#protected-input). The GitHub profile owns `github-app-key`. That consumer requires zone `global`
and materializes App ID, installation ID and PEM together at
`$SUBYARD_KEYS_CONSUMER_ROOT/github/connection.json` for the owner-side
[GitHub broker](github.md); it never delivers the connection into a yard. Both explicit and automatic
sync transfer the complete connection as encrypted data. Interactive `yard init` collects the App
identifiers and PEM path in one confirmed setup; trusted peers restore them without reentering the
identifiers. Ordinary init also migrates a protected legacy local JSON and key-only entry while
preserving local-only scope. Broad `.codex`, `.claude` and OAuth credential paths are rejected.

A credential whose consumer belonged to a removed profile, such as `staging-env`, `qa-secrets` and
`qa-pool` of the removed `openclaw`, stays encrypted in the ledger. It still syncs, rotates and is
listed, but no command writes its file any more, and new credentials cannot use the consumer. A file
written earlier stays until `yard keys delete` or `yard keys revoke` removes it with the credential;
the file also goes when an exclusive credential is assigned to another yard, or when another credential
that used the same file is deleted. To keep using the value, copy the file or take the value from its
source.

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

A revision counts once it is committed to the ledger. A write interrupted before its commit leaves
nothing current: the next write to the same ledger on this host removes what it left, as does a
peer sync for the shared ledger, so rerun the interrupted command.

## Automatic synchronization

The user timer runs at least every six hours with boot catch-up and jitter. `yard keys status` is
read-only and reports each peer as `role=active` or `role=passive`, together with policy, last
attempt/success, errors, staleness, and unresolved heads. Only active peers initiate sync; passive
peers accept the active side's exchange. A reachable automatic peer should not remain unsynchronized
for 24 hours. Two active peers may sync each other at once: an exchange action a peer calls waits up
to 10 seconds for this host's ledger, then the caller reports the peer as busy. That sync is
recorded as `error=delivery pending` rather than a success and is retried after the first
failure backoff; the retry delivers the statements and the refresh. Sync, `trust` and `untrust` lock this host's ledger only for their local steps, so a peer that
hangs blocks only that command. Use `auto-sync pause|resume` for an active route's explicit policy change and
`yard keys sync --now` for an immediate explicit attempt. Opening VS Code or a shell never starts
credential synchronization.

Exclusive credentials have an authority host and a `host-id/yard-context` assignment epoch.
The yard that runs `keys add --exclusive` holds the credential, and its host is the authority.

Yards of one host share the default consumer root. `keys materialize` or a sync in one yard leaves the file
of an exclusive credential alone while the credential is assigned to another yard of this host with the same
root. If the settings on this host do not tell which yard uses the file, it stays and the command names it.
After a rotation on another host or in another yard, run `yard -Y HOLDER keys materialize --all` for the yard
that holds the credential, because the timer runs in the default yard. When two active credentials use the
file and a sync brings the deletion of one, nothing reports that the file may still hold its value.
Ordinary `yard teardown` keeps the file, as it keeps the yard's settings; delete the credential to remove it.
After `yard teardown --reset-config`, the next `keys materialize --all` or sync in another yard with that root
removes the file.

Before you change `SUBYARD_KEYS_CONSUMER_ROOT` of a yard, delete the credentials that have a file there: later
commands look only in the new root and leave the old file, with its value, on disk.

To give the credential to another yard, delete it and add it there:

1. Have the value ready, because no command prints a stored one. Better, replace it at its source: the
   old host has already read it.
2. Stop what uses the credential in the old yard, then run `yard -Y OLD keys delete ID`. It also removes
   the credential's file.
3. If the new yard is on another host, run `yard keys sync --now` on the side that is `role=active`.
4. In the new yard, run `yard -Y NEW keys add LABEL --exclusive` with the same `--kind`, `--zone` and
   `--consumer`, then `yard -Y NEW keys materialize --all` to write the consumer's file. While the old
   credential is active, `add` refuses the same consumer and zone, except with `--consumer none`; there
   the start guard fails in both yards until the old credential is deleted.

If the old host is lost for good, delete the credential on another host that has it and always replace the
value at its source: the lost host still has the old value and still passes its own start guard.

A move that an older release published with its former `keys move` but did not finish is already in the
ledger; `yard keys sync --now` delivers it. The shipped consumers that could move, `staging-env`,
`qa-secrets` and `qa-pool`, belong to a removed profile. So the old yard loses the file and the new yard
gets none. The value stays encrypted in the ledger, and no command prints it: copy the old file before the
sync or take the value from its source, and give it to your service yourself. A leftover record under
`moves/` in the keys root is not used and holds no secret.

A resource that uses an exclusive credential checks its authority grant before it starts and fails
closed without a fresh one. This is cooperative control-
plane fencing; a manually kept-alive process on a compromised or partitioned host requires an external
epoch-checking proxy or distinct pool identity.

## Post-quantum encryption

New values are encrypted to hybrid post-quantum (PQ) age recipients (ML-KEM-768 + X25519) once
every host that shares them can read them:

- A new installation is PQ only: its `identity/age.txt` holds an `age-keygen -pq` identity and its
  `ageRecipient` is `age1pq1…`. It writes no statement.
- An existing host keeps its classic identity, recipient and actor. Its first credential write
  (a new value) or `yard keys sync` after the update, or `yard init`, adds `identity/age-pq.txt` and
  the host's signed statement. Updating to another release does not touch it. When `yard update` or
  `yard migrate` repairs the active release and then runs `yard init` for a running yard with
  [pending init-owned settings](configuration.md#applying-changes), that init adds it. Peers learn it
  on the next sync or trust, with no re-enrollment. Until then readiness shows it as drift and `yard keys status`
  as `pq=pending`. If a write or sync cannot create it, it warns, the value is written classic, and
  the next write or sync retries; `yard init` refuses with the problem.
- A new value (`add`, `import`, `rotate`, `rollback`, `resolve`, a setup change) is PQ when every
  recipient and every trusted peer has a PQ recipient, this host's own PQ identity is usable and no
  statement conflict involves them; otherwise it stays classic, and a statement conflict says so
  when the value is written. Local-only values depend on this host alone. A value taken from a PQ
  revision (a successor of PQ heads, a rollback target, a `resolve --choose` revision, a merged PQ
  head) stays PQ: it is refused, not written classic, while a recipient has no PQ recipient or this
  host's own PQ identity is blocked, and a sync leaves such a merge to `yard keys resolve`. A
  blocked identity does not stop `untrust`, which only drops recipients of an unchanged value.
  Without its key this host cannot re-encrypt a PQ value, so `untrust` warns and lists every value
  that still names the removed peer; restore the key and repeat, or rotate them on another host. Rekeying
  and revocation keep the class of an unchanged value.
- Existing revisions are never re-encrypted: re-encrypting an unchanged value does not protect it
  from ciphertext recorded earlier. `yard keys status` shows `pq=yes|no` per peer. Once the local
  host and every trusted credential peer support PQ and have no active PQ statement conflicts,
  both `yard keys status` and `yard status` show a `pq-classic credentials=N` hint if any active
  shared credentials still use classic encryption. Rotate those values at their source and store
  them with the suggested `yard -Y NAME keys rotate` command.
  The `yard status --all` summary checks each distinct local ledger once.
- A peer without a PQ recipient (an older release) keeps shared values classic and is shown as
  `pq=no`. Trusting such a host while a shared head is PQ is refused in both directions, naming
  the PQ credentials; that host needs the update and then `yard keys sync` or `yard init`.
- Losing `age-pq.txt` loses access to PQ records as losing `age.txt` loses classic ones. Back up
  `identity/` and `pq/` together. A restored `pq/` statement without its key stays blocked and new
  values stay classic until the key is restored; if a peer holds a different statement for this host
  (a key created again after a loss), readiness is blocked too. Without the original key, enroll
  the host again with a new identity.

## Post-quantum recipient contract

The formats below are fixed: a later release may add new names, but does not change these.

- **Recipient type.** An `age1pq1…` recipient (ML-KEM-768 + X25519) is post-quantum; any other
  `age1…` recipient is classic. A PQ recipient is lowercase bech32 with a valid checksum and exactly
  1959 characters (1216 data bytes); a test checks this against the pinned `age-keygen -pq` where it is installed.
- **Own PQ identity.** `identity/age-pq.txt`, mode `0600`, one `age-keygen -pq` identity. Readiness
  derives its recipient with `age-keygen -y` and compares it with the own statement; an own statement
  without the key, or with a different key, is blocked, as is a different statement for this host
  that a peer sent. `yard init` creates the key with `age-keygen -pq` when absent, derives the
  statement from it when it has none, and never replaces a stored statement; it refuses a key that
  is a symlink or special file or is accessible by group or others. It refuses an
  `age-pq.txt` left in an uninitialized store, as it refuses an orphan `age.txt`.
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
  bundle before it verifies fetched history and pushes its own with `pq-statements-import` before it
  pushes history, so a passive peer can verify PQ records; a peer that answers
  `unknown keys exchange action "pq-statements"` (or `"pq-statements-import"`) has none. Only envelope violations (size, count,
  JSON shape, unknown envelope fields) fail an import. Each invalid entry is skipped with a named
  diagnostic; an entry of an unknown `schemaVersion` or `kind` is counted and skipped.
- **Records.** A record's ciphertext recipients equal either the classic recipients of its
  `recipientActors` or, when every actor has one, their PQ recipients; a mixed or unknown set is
  rejected. Decryption uses `age-pq.txt` when the record names this host's stated PQ recipient. The
  class of a new revision follows [post-quantum encryption](#post-quantum-encryption); a successor
  of PQ parents is refused rather than downgraded, as is trust of a host without a PQ recipient
  while a shared head is PQ. Record envelopes are unchanged.
- **Retired actors.** `retired/<actor>.json`, mode `0600`, unsigned and local, at most 64 KiB:
  `{"schemaVersion":2,"actorId":"…","ageRecipient":"age1…","signingPublic":"ssh-ed25519 …","retiredAt":"<commit>"}`,
  where `retiredAt` is the shared ledger commit at retirement: the actor's revisions in its tree count.
  Schema 2 replaces schema 1, which listed revision digests instead; no release wrote schema 1, and a
  schema 1 file is refused.
  It is consulted after this host and enrolled peers, only to verify history: a retired actor's
  key verifies its records and commits, and the actor is never a recipient of new revisions.
  `untrust` and the peer side of it write the file from the local peer entry and ledger. `yard keys trust @peer`
  imports the peer's retired actors that are unknown here, with the peer's `retiredAt`, and never
  exchanges them again on sync, so a host that enrolls later verifies their history; until that commit
  arrives with the first sync, none of the actor's revisions count unless a trusted host built on them. An actor still trusted here keeps its live keys, and
  the trust plan warns about it. An entry whose actor ID does not derive from its signing key, a
  repeated entry, trailing data, or keys that differ from a local retired file are refused.
