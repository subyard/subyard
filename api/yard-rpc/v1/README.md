# Yard RPC v1

This directory publishes the language-neutral contract of `yard rpc --stdio`.
JSON Schemas describe JSON payloads; they do not create a shared runtime or a
second domain implementation. Go remains the authority for validation, routing,
assessment, confirmation, execution and verification.

## Transport and negotiation

A frame is a four-byte unsigned big-endian length followed by exactly that many
bytes of UTF-8 JSON. The JSON payload must be at most 1,048,576 bytes. Reject an
oversized length before allocating or reading its body. Partial reads/writes are
normal. Stdout contains frames only; stderr is not a machine result channel.

[`frame.schema.json`](frame.schema.json) describes request, cancel, response and
event envelopes. Request IDs and operation IDs are printable ASCII, 1–128 bytes.
Protocol `version` is `1`. An absent operation ID defaults to the request ID.
Responses may arrive out of request order: correlate by ID. A typed error has
`code` and `message`; clients must not derive state by parsing that message.
[`vocabulary.json`](vocabulary.json) owns the protocol version, methods, capabilities,
error codes, event names and refusal codes. Errors in its `release-gate` group require owner repair.

## Error refusals

An error may carry `data` (`frame.schema.json#/$defs/errorData`): every
independent typed refusal the owner determined, in the owner's stable order. No
capability announces it; a client detects support by the presence of `data`.
Each refusal has a `source` (`config`, `release-gate` or `host`), a `code` of lowercase
letters, digits, `-` and `_`, a non-empty value-free `text`, and optionally the
refused `resource`, a `next` step and a typed `action` (a `verb` in the same
charset and the rendered `command`, which starts with `yard `). Configuration
refusals name only validated profile, setting, integration or yard-kind names,
never a setting value, secret or path; `names` lists those names, at most 16, in the
order of the text. `source-invalid` (source `config`) is a wrong value, an unknown name or
another error in a configuration source: `names` holds its setting when the
owner knows it, an unknown name is not repeated, and
the owner's diagnostics give the file and line. [`vocabulary.json`](vocabulary.json) lists the
codes of the sources `config` and `host` under `refusalCodes`; those of `release-gate` are the
error codes of that group. A client handles an unknown code by its text. At most 32 refusals are sent; `omitted`
counts the rest. Texts are at most 512 bytes and contain no control or format
characters. The owner leaves out a refusal outside these rules and marks the
data `incomplete`, which also means the error had causes that are not typed
refusals; the owner's own diagnostics (`config validate`, `yard migrate --check`)
report them. A release-gate refusal adds `gate`, the public gate outcome
(status, code, active and target releases, transaction, message and action)
within the same text bounds. Its error `message` stays self-contained for
clients and relays that do not read `data`: one plain-text line of at most 2048
bytes with the outcome message and release state, the next step and every cause
with its resource and retry.
A refusal with source `host` means that a step needs root on the owner host and did
not get it: `root-authorization-unavailable` (this session cannot ask),
`root-authorization-failed` (asked and not granted: a wrong password, a cancelled dialog,
a host that asks for more than a password or an account without the right, which `sudo`
does not tell apart),
`root-authorization-timed-out` (nobody answered the dialog) or
`root-authorization-not-session-wide` (granted, but not for the commands that use it, as
with the policy `timestamp_timeout=0`).
Steps completed before it stay done; plan the same command again to continue.
The refusal `incus-access-new-login` (source `host`) means that this account is a
member of the Incus group but its login is older than the membership. A client of a
remote owner opens a new connection; on the owner itself the user logs in again.
Other errors carry no `data`. A client skips a refusal whose `source` it does
not know and treats the data as `incomplete`. `data` is optional: older clients
ignore it, and older owners omit it, in which case clients keep their fixed text
for the error `code`. A relay built before error data existed drops `data` from
the errors it forwards, so a client behind it also falls back to that fixed text.

An `operation.execute` that fails without a more specific code answers `operation_failed`;
engines before contract revision 7 answer `internal` with the same message.
The owner keeps each failed request's full local error text with its request
ID, operation ID, method and code; `yard logs --rpc` on the owner shows them.
Clients may keep their own log of the failures they show generically; it must
hold no request or result values.

Call `rpc.negotiate` before other methods, with `{}` params. The result follows
[`negotiate.schema.json`](negotiate.schema.json): `version`, `protocolMin`,
`protocolMax`, `engineVersion`, `contractRevision` and `capabilities`.
`contractRevision` is the [contract revision](#vocabulary-evolution) the engine
implements; engines before 0.34.0 omit it and are older than any supported
contract revision. A client
may refuse an engine below its minimum revision, and compares revisions to tell
whether the engine or the client is outdated, so its message names the side to
update. Features stay capability-gated; there is no upper bound, and a newer
engine is admitted by protocol range and capabilities. `engineVersion` is for
display only. A client requiring a capability must reject its absence; it must
not infer support from a version or attempt a human CLI fallback. Unsupported profile descriptors fail through the
existing catalog loader, rather than being translated into another profile schema.

Requests may include an RFC 3339 `deadline`. Cancellation sends a `type:"cancel"`
frame with the active operation ID; it carries no deadline. Explicit cancellation
and deadline expiry produce distinct typed errors. Disconnect cancels active work
and releases unused plans and retained operation-owned drafts. The server has a
bounded writer queue. Responses are never dropped; they wait for queue room. When
events outrun the client, the server drops the events that do not fit except
the newest one, which it still delivers; the client observes a sequence gap
instead of a disconnect, and the session and its operations stay alive. At most
128 requests are active or awaiting delivery of their response at once; further
requests fail with `operation_capacity`, while cancel frames are still accepted.
If the client accepts no output bytes for the write stall timeout (30 seconds),
the server cancels the session's operations and delivers no further frames. Over
a blocking stdio pipe one more request may still be read and run with a
cancelled context, and the process ends only when the peer closes the stream.

## Ordered events and snapshots

Events have `sequence` and `revision`, both monotonically increasing in one
session-wide stream. They are not per-operation or per-adapter counters. A native
adapter revision, when present inside `data`, cannot replace the outer revision.
`system.snapshot` and `system.resync` emit `snapshot.ready` and return that event's
revision with the complete core snapshot. Replies themselves need not carry
sequence/revision. Detect gaps or reordering, mark affected observations stale,
and obtain a fresh snapshot. A new session starts its own ordered stream.
During a sustained event storm a resync snapshot can itself be followed by a
gap, so observations may stay stale until the storm ends. An event's `revision`
need not equal its `sequence`.

## Forward-compatible values

Enumerated values are open: a schema lists known values in `examples`, and a
client treats any other value as unknown (shown generically, never an error)
rather than rejecting the response. A client must not reject a response by
validating it strictly against a schema, its own or a published one: later
revisions add members, which clients ignore. These values are closed, and a
new value needs a new method or request selector:

- frame `type` and `version`; in protocol 1 the server sends only `response`
  and `event` frames;
- exact-plan `effect`, `confirmation`, `confirmationRequest.default` and
  `steps[].decision`, and the plan's `schema` and `stepSchema`;
- each result's `schemaVersion`, which never changes for a method;
- every value a schema fixes with `const`, such as `protocolMin`, `protocolMax`,
  `descriptorVersion`, a `schema` member, the VS Code `address` and
  `remoteAuthentication`, and the `true` flags.

An incompatible result is a new method or a new request selector (such as
`stepSchema`), not only a new capability name on the same method.

## Current methods

[`methods.schema.json`](methods.schema.json) describes method-specific params.
[`core-results.schema.json`](core-results.schema.json) holds core result
definitions. The exact mutation schemas intentionally describe the complete
step contract required by new clients; older non-exact execution remains an
engine compatibility surface, not a client fallback.

| Method | Params | Result schema or definition |
| --- | --- | --- |
| `rpc.negotiate` | `{}` | `negotiate.schema.json` |
| `command.list` | `{}` | `core-results.schema.json#/$defs/commands` |
| `context.get` | `{}` | `context.schema.json` |
| `operation.route` | `command` | `core-results.schema.json#/$defs/route` |
| `operation.plan` | `command`, `arguments`, `exact:true`, `stepSchema:1` | `operation-exact.schema.json` |
| `operation.execute` | `confirmed:true`, exact `digest` | `core-results.schema.json#/$defs/execute` |
| `operation.discard` | `{}` | `core-results.schema.json#/$defs/discard` |
| `project.copy.finalize` | exact `digest` | `core-results.schema.json#/$defs/execute` |
| `project.copy.abort` | `{}` | `core-results.schema.json#/$defs/discard` |
| `keys.prepare` | `arguments` | `core-results.schema.json#/$defs/plan` |
| `integration.status` | `id`, optional `ownerOnly` | `core-results.schema.json#/$defs/integration` |
| `project.list` | optional `live` | `core-results.schema.json#/$defs/projects` |
| `owner.inventory` | `{}` | `owner-inventory.schema.json` |
| `release.readiness` | `{}` | `release-readiness.schema.json`, capability `release-readiness-v1` |
| `yard.status.profile-dashboards` | `{}` | `core-results.schema.json#/$defs/status`, capability `yard-status-profile-dashboards-v1` |
| `yard.status` | `{}` | `core-results.schema.json#/$defs/status` |
| `yard.readiness` | `{}` | `yard-readiness.schema.json`, capability `yard-readiness-detail-v1` |
| `credential.list` | `{}` | `core-results.schema.json#/$defs/credentials` |
| `credential.status` | `{}` | `core-results.schema.json#/$defs/credentialStatus` |
| `incus.events` | optional `types` (at most 8) | typed event stream (`incus.lifecycle` data: `incus-lifecycle.schema.json`), then `eventsClosed` |
| `system.snapshot`, `system.resync` | `{}` | `core-results.schema.json#/$defs/snapshot` |
| `system.ping` | `{}` | `core-results.schema.json#/$defs/ping` |
| `profile.list` | `{}` | `profile-list.schema.json`, capability `profile-list-v1` |
| `settings.list` | optional `yard` (capability `settings-list-yard-v1`) | `settings-list.schema.json`, capability `settings-list-v1` |
| `settings.validate` | `{}` | `settings-validate.schema.json`, capability `settings-review-v1` |
| `settings.applied` | `{}` | `settings-applied.schema.json`, capability `settings-applied-v1` |
| `host.list` | `{}` | `host-list.schema.json`, capability `host-list-v1` |
| `access.list` | `{}` | `access-list.schema.json`, capability `yard-access-v1` |
| `host.check` | `{}` | `host-check.schema.json`, capability `host-check-v1` |
| `network.status` | `{}` | `network-status.schema.json`, capability `network-status-v1` |
| `host.sync.status` | `{}` | `host-sync-status.schema.json`, capability `host-sync-status-v1` |
| `resource.list` | `{}` | `resource-list.schema.json`, capability `resource-list-v1` |
| `host.sync.history` | `range`, optional `offset`, `limit`, `refresh` | `host-sync-history.schema.json`, capability `host-sync-history-v1` |
| `session.prepare` | `kind`, optional `scope`, optional `projectId` | `session-prepare.schema.json`, capability `session-prepare-v1`; kind `ssh`: `session-prepare-ssh.schema.json`, capability `session-prepare-ssh-v1` |

`release.readiness` may include `warnings`: at most 33 strings, each bounded to
512 characters. Larger combined lists retain 32 diagnostics plus an overflow
summary. The full warnings remain in
`yard migrate --check`. This optional response member preserves the core readiness
fields for older Go clients, which ignore unknown members and omit the new details.
Clients validating an older closed schema need the updated contract.

With capability `yard-identity-v1`, each `owner.inventory` yard may carry its
stable `id` (a lowercase UUID). The ID survives `yard rename`; key a yard by
`(hostId, id)` and read its current `name` from the inventory. Yards without an
identity record omit it; older clients ignore it.

With capability `yard-readiness-v1`, each `owner.inventory` yard of an owner
that checks it may carry `readiness`: the owner's `freshness` of its last
check (`absent`, `outdated`, `stale` or `current`), its `observedAt`, the
`findings` and `unknown` counts, `securityFail`, and a `digest` that changes
when the findings do. Reasons stay in the yard's detailed status. An owner
asked for its inventory starts a refresh of a check that is not current.

With capability `credential-trust-v1`, `credential.status` identifies the hosts
that share credentials. `self` is this host and is absent until its ledger exists.
`self` and each peer carry the `actorId`, the `signingFingerprint` and
`ageFingerprint` of the public keys, and the post-quantum state `pq`: `yes` when a
valid post-quantum recipient is on record, `conflict` when another statement
contradicts it, and otherwise `pending` for `self` and `no` for a peer. A peer may
also carry `hostId`, the connected host its SSH route leads to, and `errorClass`
of its last failed sync. A peer without `hostId` is still valid: it is passive,
local, or its destination is not a connected host. Before trusting a host,
compare the fingerprints in the `keys trust` plan with `self` on that host. The raw
sync error stays on the owner. `snapshot.credentialStatus` has the same shape;
`host.sync.status` is unchanged.

In `yard.status`, a `facts.shared` row may carry `endpoint`: the published owner
IPv4 ingress as `IPV4:PORT/PROTOCOL`, while the resource is up. Engines emit it
since 0.39.0, but the closed schemas up to revision 6 do not declare it. A client
that validates against such a schema must drop unknown members first.

`profile.list` includes unselected profiles. Its `eligibility` reason can be
`allowed`, `dedicated-role-required`, `exclusive-role`, `lifecycle-only` or
`policy-disabled`; clients retain the owner's `eligible` decision and reason.

Core context/status/project DTOs predate the narrow GUI projections and contain
owner-native paths. A native client must project their safe facts before frontend
IPC. Terminal sessions, passphrases and interactive editors keep their dedicated
transports; a credential value uses [protected input](#protected-input). Parameters reject secret-bearing fields
recursively. Incus event metadata is allowlisted by the engine.

## Exact operations

Require both `operation-exact-plan-v1` and `operation-steps-v1`. Send planning and
execution in the same owner session, using one operation ID. The owner returns
`schema:1`, `stepSchema:1`, its public plan, a lowercase SHA-256 `digest`, and
`expiresAt`. The digest binds the context, arguments, public plan and hidden
assessment inputs. The plan expires after five minutes; a request deadline does
not extend its lifetime. Ordered native steps must be nonempty and valid.

Show the owner's assessment, confirmation policy, consequences and exact steps.
A step's `decision` says whether it changes something: `skip` means that it does not,
whatever its other fields show.
Plans with `confirmation:"never"`, including no-ops, carry `confirmed:true`; this
records the owner's confirmation policy and does not execute the plan.
Execution requires `confirmed:true` and the returned digest. The owner consumes a
confirmed attempt once, including failed attempts; replay, changed binding and
expired plans fail closed. `confirmed:false` does not consume the plan.
`operation.discard` releases an unused plan. Plans and retained transfers share a
64-operation session bound. Preconditions and postconditions remain native checks
at the existing write boundary. Clients never synthesize broader desired state or
translate a failed exact plan into another mutation pathway.

With capability `root-authorization-v1`, a plan of `init`, `provision` or a resource
bring-up carries `privilege`: whether it uses root on the owner host, judged by the
state seen while planning.

- `root` is `none`, `required`, or `conditional` when an earlier step may still make
  the root work unnecessary.
- `steps` lists the ids of the plan steps that may use root.
- `authorization` says how this owner session would get root: `ready` (nothing to
  ask), `prompt` or `unavailable`, with the `reason` `no-helper` (nobody to ask in this
  session), `unsafe-helper` (the named askpass program is refused) or `no-sudo`. It is
  absent when `root` is `none`.

`none` is not a promise. A step that unexpectedly needs root asks right before it, and
without an authorization the operation fails there with a `host` refusal. A plan without
`privilege` says nothing about root.

### Root password dialog

A client that runs on the owner's own computer can let the user type the `sudo` password
into its dialog. An SSH session (`SSH_CONNECTION` is set) never opens one: its client sends the
password with [one operation](#root-password-of-a-remote-owner). The client
starts `yard rpc --stdio` with the variable of `sudo` itself: `SUDO_ASKPASS=/absolute/path`,
a program that shows the dialog and prints the password.
The program must be an executable regular file, or a link to one, that belongs to this
account or root and that group and others cannot write. Choose one below directories that
no other account can change: Subyard does not check them. Without the variable the session
never asks.

- The password goes from the program to `sudo`. Subyard does not read it: it is in no frame,
  argument, variable or log. The program gets the session's environment with `LC_ALL=C`.
- The program runs only during `operation.execute` of a confirmed plan, normally once per
  operation; `sudo` runs it up to three times for a wrong password. After a refusal the
  operation does not ask again. Use a native dialog.
- An unanswered dialog is closed after two minutes, at the request's deadline or when the
  operation is cancelled: the program and its children get SIGKILL.
- The authorization is valid only inside this session and is withdrawn when the operation
  ends, also after a failure. Root that needs no prompt when the operation starts is neither
  extended nor withdrawn. With a host policy that keeps one authorization for the whole
  account (`timestamp_type=global`), every process of the account can use it while the
  operation runs; one that the user gets elsewhere meanwhile can end with the operation, and
  one that lapses during the operation and is renewed by its migration process can stay until
  the policy's timeout.
  Operations that overlap in one session share it until the last of them ends; every
  session asks for itself.
- Closing the streams is still a half-close: an accepted operation goes on, and so does its
  dialog. Cancel the operation or send the process SIGTERM to stop it. If only the inner
  engine process is killed, a dialog stays open until it is answered; its authorization is
  then unusable.

`yard-bootstrap-v1` additionally permits `operation.plan` to specify `targetYard`
only for exact `init` with `--profile` and a safe non-default yard name. Send it
through an existing owner session. The native preset loader and init preparation
retain the target context and bootstrap; planning and discard create no yard
registration. Confirmation, digest, expiry, single-use execution and native
input guards remain the same. Queries keep the original session context.

A successful `operation.execute` may carry `result.output.followUps`: what the host
or the session still needs, each with an open `code` and a `text`.
`host-reboot-required` and `new-login-required` describe the host and can repeat after
any operation until they are done. `reconnect-required` means that another release is
active, usually after `update`: the session still runs the previous engine. From then
on it refuses `operation.plan` and `operation.execute` with `owner_context_changed`,
also when another client or a terminal switched the release or the update itself ended
with an error. Queries keep working. Start a new session through the installed `yard`
to continue.

`update --check` and `migrate --check` are read-only and have no plan: every form
is refused with `command_not_mutating`. Query `release.readiness` for the installed
release; the plan of `update` names the release it would install.

Settings edits use existing `config set`/`unset` arguments through this exact
contract. Profile selection is the existing `ENVIRONMENT_PROFILES` setting;
deselection preserves installed state. Explicit `provision`/`init` is a separate
operation. Host sync actions retain the existing configuration and credential
operation families. The query projections add no mutation methods.

With `--git`, a settings edit is refused while the owner's checkout is behind its
upstream. With capability `config-set-pull-v1`, add the argument `--pull` to
`config set` or `config unset` to receive those commits and save the change in one
operation; an older engine refuses the argument. Send it only when the user agreed to
receive changes. When the checkout is behind, the plan has a `config.sync.receive.*`
step for each received commit (one step counts those beyond 20) and a
`config.sync.received-setting.*` step for each setting that they change on this host,
from `observed`, its present value here, to `desired`. Its consequence says when the
setting takes effect, or that your value replaces the received one; then `target` also
names the received value, and the step is `skip` when yours is already the present one. Values follow the rules of
`host.sync.history`; a value that is not shown is described in words. A checkout that
is up to date gives the ordinary plan. If the upstream moves after the plan,
`operation.execute` returns `plan_stale` and changes nothing: plan again. If only the
push fails, the change is saved in the owner's checkout; `config sync push` publishes it.

## Protected input

`keys add`, `keys rotate` and `keys resolve --rotate` need a value. When it is a file
on the owner host (`keys import PATH`, or `--file PATH`), plan them like any exact
operation. Otherwise the value never enters a session: with capability
`operation-input-v1`, start `yard rpc --protected-input` beside it, locally or over the
owner's pinned SSH connection, without a terminal. One process carries one operation
on one stream, in this order and without negotiation:

1. The client sends the `operation.plan` request with `command`, `arguments`,
   `exact:true` and `stepSchema:1`. The response is the exact plan with
   `input.maxBytes`. Its consequences name the classification and every host that can
   read the value.
2. After the user confirms, the client sends `operation.execute` with
   `confirmed:true`, the `digest` and `inputBytes`, the length of the value.
3. The owner checks both and sends the event `input.ready`.
4. The client sends exactly `inputBytes` raw bytes, not a frame, and keeps its input
   open until the final response, the ordinary result of `operation.execute`.

Frames have the format of a session; the operation ID of the plan names the whole
exchange. The owner bounds every wait: the plan expires after five minutes, and a
received value waits at most 30 seconds for another change of that host. The client
sends no deadline. Closing the input cancels the operation.

`plan_binding_invalid`, `invalid_params`, `invalid_request`, `confirmation_required`,
`cancelled` and `deadline_exceeded` mean that nothing was stored. After the bytes were
sent, `plan_stale`, any other error or a lost connection means unknown: show the current
credentials and ask again; never report success and never resend by itself. A new
stream is a new operation: `keys add` with the same label stores a second credential, so
the client reads the current state first.

With capability `profile-setup-input-v1` the stream also connects a profile whose
`profile.list` entry has `setup`: `profile setup ID`, with one `--field NAME=VALUE` for
every entry of `setup.fields`, and the profile's credential as the value. `title`, `instructions`
and each field's `label` and `kind` (`numeric-string` or `positive-integer`) are for the
client's form. `invalid_params` after the bytes means that the credential was refused and
nothing was stored. When the result is unknown, plan `profile setup ID` without fields in an
ordinary session: a plan without changes means connected. A connection that exists already is
refused with its command, usually `keys rotate`, which keeps the fields. Setup does not
select the profile; `profile enable ID` is an ordinary plan.

With capability `operation-output-v1` the stream also returns a link: plan the `client.verb`
of a `pairing-link` client from `resource.list`, with its `command`. The response has
`output.maxBytes` instead of `input.maxBytes`, `operation.execute` has no `inputBytes`, and after
the operation succeeded the owner sends the event `output.ready` with `outputBytes`, exactly that
many raw bytes, and the final response. The link gives access: use it only after a successful final
response, hand it to the application once and never store or log it. Planning is refused when the
endpoint is not a `tailscale` one or is not assigned; the refusal names the setting. Closing
the input cancels the operation at any time. After `operation.execute`, `plan_binding_invalid`,
`invalid_params`, `invalid_request` and `confirmation_required` mean that nothing was changed; any
other error or a lost connection means unknown: the app may have restarted and no link counts as
delivered. Read `resource.list`, then plan again for a new link.

The stream admits no other form, and a session refuses these with
`interactive_or_payload_command`. An error never repeats the value
or a request that the owner could not decode; it may quote the command and its arguments.
Arguments are not protected: the label is stored unencrypted and synchronized, so the value must
never be an argument.

### Root password of a remote owner

With capability `root-password-input-v1` a client sends the password for the root steps of one
operation: start `yard rpc --root-password` beside the session, over the owner's pinned SSH
connection or locally, without a terminal. The order, frames, waits and errors are those of the
stream above. It plans what an ordinary session on that yard plans, and no form that reads a value
or returns a link.

- The plan has `input` with `kind: "root-password"` and `maxBytes` when this account needs a
  password for root now. Whether the operation uses root is in `privilege`: with `root: "none"` do
  not ask the user; a plan without `privilege` says nothing, so the password is the user's choice.
  Without `input` nothing is asked and `inputBytes` is refused. Ask only after the plan and send
  the bytes of the password without a line end.
- `inputBytes` is optional. Without it the operation runs, and a step that needs root ends with
  `root-authorization-unavailable`. A password that was sent can turn out to have been
  unnecessary, as with `root: "conditional"`.
- After `input.ready` the owner uses the password for one authorization before the operation
  starts, clears it and stores it nowhere. The authorization ends with the operation, as after a
  dialog. `invalid_params` and the `root-authorization-*` refusals at this point mean that nothing
  was changed.
- The password answers only the password prompt of `sudo`, once. A host that also asks for a
  one-time code or another question refuses with `root-authorization-failed`; run the operation in
  a terminal there. The owner cannot tell this from a wrong password. Where a PAM rule itself asks
  with the text `Password:`, or the host's `sudo` policy sets `passprompt_override`, which gives
  every question the text of the password prompt, the password answers the first question, also
  one for a one-time code.
- For another try plan again. A host that counts failures (`pam_faillock`) can count one wrong
  password twice and lock the account sooner than the user expects: never repeat by itself.
- Closing the input cancels the operation at any time, unlike in a session. After
  `operation.execute` a lost connection means unknown: steps that completed stay done. Read the
  current state and plan again.

## Repairs

A refusal in error data and a finding of `yard.readiness` may carry a `repair`
(`frame.schema.json#/$defs/repair`): the `command` and `arguments` of an exact
`operation.plan` request, and the `yard` whose session plans it, absent for a
host-wide command. No capability announces it; without one the client shows the
refusal or finding as text. A repair grants nothing: plan it, show the plan and
confirm it like any other operation.

The engine offers a repair only for a command form that `operation.plan` accepts in
a session on that yard, decided by the same code, and never for a command that only
reads. The plan itself can still be refused, for example by the release gate or
because the yard is stopped, and that refusal has its own data. A repair belongs to
the host whose engine built it. A session for a remote yard therefore offers none
and removes the repairs of errors it relays; an older controller may relay them, so
use a repair only from a session that offers `yard-readiness-detail-v1`.
`settings.validate` offers none: its corrections are settings to edit.

An ordinary `stop` with an open SSH connection fails with the refusal
`yard-ssh-active` (source `host`). It carries the repair `ssh-agent lock` when a
temporary SSH key grant is active; otherwise an application on some computer holds
the connection. `ssh-agent lock` is the only plannable form of `ssh-agent`. Its plan
binds the grant it saw, so it never revokes a later one. Like every planned change it
waits for a change of the yard that is still running.

`config sync pull`, `config sync push` and a settings edit with `--git` refuse a
checkout with uncommitted or untracked files as `config-checkout-dirty` and one that
diverged from its upstream as `config-checkout-diverged` (source `host`). Both carry
the repair `config sync pull --set-aside`; send that argument only from an offered
repair. Its plan has the step `config.sync.set-aside`, which names what is kept and the
local name that keeps it, before the ordinary steps of a pull. Nothing is deleted or
sent. A changed file list or a moved upstream gives `plan_stale`. After the operation, plan
the original request again.

Since revision 7, a plan of `config sync pull`, with and without `--apply`, says what the
pull means for the whole host. These steps are in addition to the ordinary ones:

- `config.sync.receive.*` and `config.sync.received-setting.*`: the received commits and
  settings, as described for `config set --pull`. Settings that cannot be listed are counted.
- `config.yard.NAME`: one statement for each local yard that exists after the pull, in
  `observed`. It begins with `running;`, `stopped;`, `absent;` or `unknown;`, or with
  `renamed to` when the shared settings gave the yard a new name. It says whether the agent
  config files are refreshed, which profiles are newly selected but not installed, or
  `nothing changes here`. Yards on other hosts have no line.
- `config.init.NAME`: the yard needs `yard init`, and why. The pull never runs it. An
  absent yard has no such step: its `config.yard.NAME` says that `yard init` creates it.

The steps for received commits and settings are `apply`; the yard steps are always `skip`.
If the yards do not fit into the plan, `config.yards.more` counts the missing statements;
a plan without any room left has neither. Show the text; do not parse more than the
first word. An owner below revision 7 sends no such lines: there, no line means
"unknown", not "nothing changes".

Since revision 7, plans for `config sync pull`, `config sync push`, `config sync connect`
and changes with `--git` (settings, profiles) report recognized Git server failures as host
refusals, each with a `next` hint: `config-git-network`, `config-git-auth`,
`config-git-key-locked` and `config-git-host-key`. They mean the same as the `fetchFailure`
values of `host.sync.history`, so `config-git-auth` can also mean a locked key. Planning
over RPC contacts Git without prompts. Unrecognized failures remain plain errors.

## Narrow owner queries

The catalog, sync and session queries require a local owner-bound session. Calling them in a
controller context for a remote yard returns `remote_owner_required`. `host.list`
answers in every session, from the registry of the engine that runs it. Each result
has `schemaVersion:1`. Strings are bounded to 8,192 bytes, arrays to 1,024 entries,
and the encoded result reserves 4,096 bytes for its envelope within the frame
limit; excess produces `query_too_large`.

Profile and setting queries resolve persisted configuration on each call, so an
edit followed by a query in the same session observes the saved value. They never
change the session environment or switch owner identity. A changed routing or
instance identity returns `owner_context_changed` and requires reconnecting.

`profile.list` includes current shipped profile directories, optional v1
descriptors, legacy provision hooks and resource-only profiles. Selection comes
from the owner's existing effective configuration and descriptor defaults;
provenance preserves scope/role/status without source paths.
A profile's optional `provenance` lists the settings levels that decide about it,
in rising precedence: `default`, `list` (named by the full list), `excluded` (absent
from it), `add` or `remove`. The last entry decides, the earlier ones are overridden;
`default` has no scope or role. `reason` is `excluded-by-removal` when a level's
`ENVIRONMENT_PROFILES_REMOVE` drops the profile. For settings with `merge:union`,
`settings.list` reports as `value` the names that all effective levels contribute.
`hasYardPreset` reports a protected regular non-symlink shipped `yard.env`;
it exposes no preset content or path. `setup` is present when a client can
[connect the profile](#protected-input). The native loader validates the selected
preset when planning a named yard. Dedicated and
exclusive roles control eligibility. Convergence uses only the existing
`profile-check` contract for selected eligible hooks in an already running yard.
`current` means the native check returned converged; `changes-required` means
drift. Stopped, missing, failed or invalid checks remain `unknown` with a safe
diagnostic code. A profile without a provision hook is `not-applicable`. Queries
do not start yards, provision tools or invoke resource lifecycle handlers.

`settings.list` projects the operation-local typed catalog and effective dynamic
settings. Sensitive settings are omitted. File settings and scalar executable,
absolute-path and regular-file values/defaults are unavailable; contents and
package/source paths are not returned. Safe scalar values, defaults, validation
bounds, allowed scopes, application mode and layer provenance support native
authoring. `summary` is one English line that says what the setting does; it is
absent when the owner has none. `editable` reports whether persistent scalar authoring is declared;
the exact plan still validates scope, role, current state and action guards.
Values, defaults and provenance values preserve native typed scalar syntax:
multiline values may contain LF, and list values may use whitespace separators.
Clients must retain those representations; native authoring validates their types.
With capability `settings-list-yard-v1`, `yard` names another local yard of the same
host; without it the answer is for the session's yard, and `yardName` says which one
it is. One call answers for one yard. A yard that this host does not know is
`invalid_params`, a yard whose configuration does not load
`owner_configuration_invalid`, and a remote yard `remote_owner_required`. Take the
names from `owner.inventory` or `settings.validate`.

`settings.validate` reads the configuration sources of every local yard and checks
them as `yard config validate --all-local` does. It also answers in an
`owner-services` session, where the workspace configuration does not load.
`refusals` have the shape and bounds of configuration refusals in error data.
`incomplete:true` means that some causes have no typed refusal; `next` then names
the command that prints the full reason on the owner. With one exact repair, `next`
names it in either case. `notes`
list assignments that load but are `dead`, `deprecated` or `ignored`, with their
setting, scope and source; `notesOmitted` counts the others. `inventoryValid:false`
means that the local yards could not all be listed. Results carry no assigned
values and no paths.

`settings.applied` compares, for every local yard, the settings as they are
configured now with those installed in the yard, as `yard config status --all-local`
does. It also answers in an `owner-services` session. `tracked` names every setting
that the comparison can cover on this host: integration, developer identity and
profile settings, and the configuration files of the agents. For a tracked setting
and a yard, read the row in this order:

1. `differences` has the setting: the yard still has the old state.
2. `unknown` has it: it was not compared in this yard.
3. Neither: the yard has the configured state.

About a setting outside `tracked` the answer says nothing; its `application` in
`settings.list` says when a change takes effect. `INTEGRATION_HOST_LINKS` in `tracked`
is no setting to edit: it is the result of `HOST_LINKS` and the selected integrations.
The answer does not cover drift of profile runtimes.

`state` is `compared`, `stopped`, `missing` (no instance) or `unreadable`. Every yard
that was not compared has all of `tracked` in `unknown`. `reason` says why settings
are unknown: `configuration-invalid` (see `settings.validate`), `foreign-instance` (the
instance belongs to another yard), `incus-unavailable`, `read-failed`, `timed-out`, or
`no-baseline`: the yard has no complete record of its installed settings, which the
next `yard init` writes. A `compared` yard may carry `read-failed` or `no-baseline`
for a part of its settings. It can also have unknown settings without a reason, such
as a setting of an integration that the yard does not select.

A difference has `installed` and `desired` under the rules of `settings.list`; an absent
side is not set. With `valueAvailable:false` the setting differs, but its values are
sensitive, a path, file content or longer than 8,192 bytes, and are not returned.

The query is expensive: it runs several commands inside each running yard, usually
taking seconds. It starts and changes nothing. It reads up to eight yards at a time,
each for at most 20 seconds, and one query at a time per session. A yard whose earlier
read still hangs is `timed-out` at once and is not read again until that read ends.
Ask after a change or when the user opens the view; do not poll.

`yard.readiness` returns the recorded readiness of the session's yard without
probing it: whether the yard is `running`, and one record for the `security` check
and for each checked `resource` with its state `ready`, `drift`, `unknown` or, when the resource
is not installed in the yard or does not run in this kind of yard, `absent`. Drift
has up to 16 `findings` with an `id`, a `reason` and an optional `repair`; an unknown
state has a `diagnostic`. `freshness` says how far to trust the records: `current`,
`stale` (old), `outdated` (the yard, its host or the engine changed since) or
`absent` (nothing recorded). Unless it is `current`, the query starts a background
refresh; ask again later. Records and repairs of an outdated or stale result can be
wrong, and the repair's plan checks the present state. A security finding has a fixed
`reason`: the check's message can name paths of the owner, and `security` prints it
there. Reasons and diagnostics are printable ASCII of at most 240 bytes. They come from profile checks
that also read the yard, so treat them as unverified text. `sshAgent` is the
temporary SSH key grant as `ssh-agent status --json` prints it, absent when it cannot
be read.

`resource.list` returns every resource of the shipped profiles, also those that are not
`selected` in this yard. `unsupported` lists all reasons why one cannot run here, as a `code`
(`yard-kind`, `exclusive-role`, `dedicated-role-required`, `lifecycle-only` or
`policy-disabled`) and a `text`. `state` is `up`, `down`, `absent` (not installed) or
`unknown`, and only a selected resource that can run here has one. The query runs its
silent `is-up` probe in a running yard and starts nothing; a stopped yard answers
`unknown`. `absent` comes from the last readiness check of this same instance.
`bringUp` and `shutdown` name two of its verbs. `plannable` lists the verbs whose form
`operation.plan` accepts in this session, as `command` with the verb as its only argument;
the plan can still be refused. An unselected resource offers at most the bring-up that selects
its profile itself, and an unsupported one nothing.

`client` is data for an application on another computer, without commands. Skip a `kind`
you do not know. `ssh-machine` is an SSH machine: `name` is the machine name Subyard
suggests, `<hostId>-<yardName>` in lowercase, absent when the application would not
accept it. Prepare its connection with `session.prepare` kind `ssh`, and add the machine
only while `state` is `up`. A client must not assume that a machine is missing because its
name is absent: the user can have added it under another name. `pairing-link` means that the
application connects with a link from the resource's own pairing. `resource.list` returns
only the endpoint; `verb`, when present, issues the link over [protected input](#protected-input)
and is never in `plannable`. `endpoint` is the assigned `host`, a name or an IPv4
address, and `port`. `route` says who reaches it: `loopback` only the owner host,
`tailscale` the owner's tailnet. The owner reads both from its settings and does not
resolve a name; the resource's bring-up refuses a `tailscale` host that is not the
owner's active Tailscale address, so a setting changed since then is unchecked. The
pairing link carries the endpoint that the application uses: `endpoint` only tells whether
the server can be reached and never replaces the link.

`host.list` returns `hostId`, the host whose registry this is, and its connected
hosts: the SSH `endpoint`, whether the SSH host `key` is `pinned` with its
`fingerprint`, and the time and yard count of the cached inventory. Without a
usable cache `cachedAt` is absent. The query contacts no host and refreshes no
cache.

`access.list` returns the computers that `access add` let into the session's yard:
key `type`, `fingerprint`, `label`, and the `source` address the yard accepts the
key from. The capability `yard-access-v1` also announces the plannable commands
`access add --key KEY --label LABEL` and `access revoke FINGERPRINT`. KEY is one
bare public key without options; LABEL has 1-64 letters, digits, `.`, `_`, `-` or
`@`. `status` is `active`, `stale` (the owner's bridge address changed, so the key
does not work until `init` runs) or `changed` (someone edited the line in the yard).
`otherKeys` counts authorized keys that are not managed here, without the owner's
own; `omitted` counts managed lines beyond the listed 1024. With the capability
`yard-access-from-yard-v1`, `yards` lists the yards of the same host that
`access add --from-yard YARD` let in, which also is plannable then, as is
`access revoke --from-yard YARD`. YARD names a yard of the owner host. Here `stale`
means that the yard is gone, or its address or network pair changed. The guest can edit the
file, so treat labels as untrusted text. The query fails with
`incus_disconnected` when Incus cannot be read, `session_yard_unavailable` when the
yard is missing, stopped or has no bridge address, `session_ssh_unavailable` when
the owner's own key is missing or damaged, and `operation_failed` when the file in
the yard cannot be read. The message names every reason. With several reasons, the
code is the first that applies: Incus, the yard, the file, the owner's key.

`host.check` is the host preflight of `yard check --host` as data. It changes nothing
and also answers before any yard exists and in an `owner-services` session. Each
finding has a stable `key` and a `level`: `ok`, `pending` (missing now, `init`
resolves it), `warn` or `fail`. The key is the contract; a client may word the finding
itself. `tools.packages` appears only when the host lacks packages that `init`
installs besides Incus. The yard storage is reported for the session's yard, without its path; the
yard's SSH port is not checked. `root` says whether this session can run root steps:
`ready`, `prompt` or `unavailable` with a reason, as `authorization` of
[a plan's `privilege`](#exact-operations).

`network.status` is the network policy of the host as `yard network status` reads it. It
covers all local yards and changes nothing. `isolation` has the `desired` mode
and the `applied` one. `convergence` is `converged`, `drifted` or `unknown`. `drifted` means that a
difference was found. `unknown` means that none was found, but some yards could not be read
or the host could not be compared with the policy: do not suggest a reconcile then. `unread` names the
yards that could not be read with the `reason`; a yard with two reasons appears twice.

`links` connect two yards in both directions. `ports` let yard `from` reach one port of yard `to`.
`services` are the exceptions from isolation: yard `from` may also reach this port of the host's bridge address
(`destination` `gateway`) or of a network beyond the host (`lan`); the answer does not name the address,
so two entries can look alike. An entry with a `profile` is declared by that environment profile and
follows it. These lists have no effect while isolation is off, and may name an unread yard by its
stable ID. `diagnostic` explains to people a drift, a comparison that failed, or a finding that
needs no repair.

Each list has at most 1024 entries
and each text 8192 bytes; a larger answer is refused with `query_too_large`. When
Incus does not answer, the error is `incus_disconnected`; another failed read of the policy
or of the list of yards is `operation_failed`.

`host.sync.status` is always offline and never fetches, repairs permissions or
creates missing configuration roots. It projects native source registration,
cached Git relation/dirty counts, sanitized remote, applied commit, generation
and recovery state. A broken registration or unavailable checkout remains typed
state. Credential summaries contain only record/conflict counts and safe peer
trust/success/failure status; private payloads and raw errors never enter results.
Cached Git state does not establish the current remote HEAD. `git.paths` names at
most 64 changed files, conflicted ones first, each with its `state`: `conflicted`,
`staged`, `unstaged` or `untracked`; a file that is staged and changed again is
`staged`. `pathsOmitted` counts the others, also those whose name has control
characters, is not UTF-8 or is longer than 1,024 bytes.

`host.sync.history` lists commits of the registered checkout, newest first. `range`
is `outgoing` (what a push would send), `incoming` (what a pull would bring) or
`history` (the first-parent log). `offset` is 0 to 10,000, `limit` 1 to 100, by
default 50. A page can hold fewer commits than `limit`: while `more` is true,
continue at `offset` plus the number of commits received, and start again when `head`
or `upstream` changed between pages. `truncated:true` means that a read limit ended
the page early; if the page has one commit, its lists can be incomplete. Settings files
are read before other files, so a long list of other files does not hide a setting.

`head` and `upstream` are commit IDs; `upstream` is empty without an upstream, and
then only `history` has commits. By default the answer is offline, from cached refs.
`refresh:true` fetches the registered remote into a private temporary copy and leaves
the checkout unchanged. To read the following pages of that answer, send `refresh:true`
with each of them: every such page fetches again, and a page without it reads the older
cached refs. `fetch` is `offline-cached`, `fresh`, `failed` or `unavailable` (no usable
registered remote). After a failure the answer uses cached refs, and `fetchFailure` is
`network`, `auth`, `key-locked`, `host-key` or `other`. `network` includes a fetch that
ran out of time for any reason. The fetch never asks for a passphrase or a password, so
`auth` can also mean a locked key: OpenSSH reports a key that needs a passphrase and is
in no agent as a plain refusal. `key-locked` means that the agent refused to use the key.

Each commit is compared with its first parent. `paths` lists at most 64 files of the
managed layout with their scope, owner host and yard; `selected` says whether this
host reads the file. `pathsOmitted` counts the others, and files outside that layout
are never named. `settings` lists at most 64 settings that the commit adds, modifies
or deletes, by their current names; `settingsOmitted` counts the others and each
settings file that cannot be read, and is at least 1 if a read limit left some out. `before` and `after` are present only when
`valueAvailable` is true, cut to 512 bytes with `valueTruncated:true`. File settings,
settings that this release does not know, and values that are sensitive, a path or
invalid for the setting have no value. `time` is the commit time. The Git author is
never returned. `writerHostId` is the HostID that a commit written by Subyard states
in its `Subyard-Host` trailer. It is a statement of the commit, not proof of who wrote
it: anyone who can push can write any name. It is absent without one valid trailer.

`session.prepare` is read-only session preparation, with `kind` equal to `shell`,
`resources` or `vscode`. Scope defaults to `yard`; explicit `host` is required for
an owner-host shell or `htop`. Host sessions carry no project, and VS Code requires
a project in yard scope. Native project lookup uses only the selected owner's
read-only project store and existing role validation. A stopped yard is refused,
rather than started. The immutable RPC yard context cannot be switched by params.

Shell/resource results contain fixed `ownerArguments`: a host login shell,
host `htop`, or the existing `yard -Y <yard> shell [project] [-- htop]` invocation.
Host resources require an available owner `htop`; absence returns the static
`session_tool_unavailable` diagnostic before launch.
They contain no project source paths. VS Code results instead contain
`localArguments` for the owner's existing local `yard code` launch and a native
`vscode` descriptor: the guest folder, ordinary yard alias, developer, loopback relay
address/port and protected owner-pinned public Ed25519 host
key with its SHA-256 fingerprint. The existing native VS Code readiness check is
shared with CLI code; preparation neither writes a workspace/SSH config nor reads
a private identity or runs guest actions.

For a remote owner, the native desktop may forward the loopback relay through its
already pinned owner connection and create an app-private SSH alias pinned to the
returned guest public key. Its desktop agent key must already be authorized in
the guest. The `remoteAuthentication` field states that requirement explicitly;
preparation does not authorize a key, transfer owner-private credentials or launch
VS Code on the remote host. Guest authorization remains a separate explicit
owner action. Native `folderPath` and launch details stay out of frontend IPC.

With capability `session-prepare-ssh-v1`, kind `ssh` returns the yard's SSH endpoint
without a project: `ssh` has the ordinary yard alias, developer, loopback relay
address and port on the owner host, and the pinned guest host key with its fingerprint. It
refuses host scope and a `projectId`, and has the readiness checks and errors of
kind `vscode`. It authorizes no key: the client's own key must already have access
to the yard. `access.list` shows the keys that have it, and `operation.plan` of
`access add --key KEY --label LABEL` lets one in (capability `yard-access-v1`).

## Golden fixtures

`fixtures/*.json` are human-readable illustrative request, response and event
frames; matching `.frame` files contain their production-encoded frames. The
`request-plan-*` fixtures are the `operation.plan` invocation forms clients send
(lifecycle, init with and without a bootstrap profile, provision, `config set`
with and without `--pull`, `config unset`, `config sync`, also with `--set-aside`, `keys sync`, `ssh-agent lock`, `access add` and
`revoke`, both also with `--from-yard`, and `host add`, `remove`, `repair` and `rename`; `clone`, `remove`, `update`, `migrate`, `cleanup`, `teardown` and
`integration enable` and `disable`; and a resource verb, on a synthetic resource
`demo`). Host-free tests require the current
fixtures and those from the latest released revision to reach operation
preparation, exercising the commands, subcommands and flags that clients use. Frames use
compact JSON with sorted object keys, without a trailing newline. The illustrative
exact digest is not a usable owner plan capability. Go's focused
`TestYardRPCGoldenFrames` checks byte equality against the production codec.
Client tests, such as Veranda's, consume these same published files. Schemas
describe what the engine emits; some are closed (`additionalProperties: false`)
for the owner's own checks. A client must not reject a response by validating it
strictly against a schema, its own or a published one: later revisions add
members, which clients ignore. Fixtures use
only synthetic identities and paths. Schema/profile changes require an explicit
compatible contract change or typed incompatibility; clients must not migrate
unknown schemas themselves.

## Vocabulary evolution

The manifest's `revision` identifies a contract snapshot, which `rpc.negotiate`
reports as `contractRevision`; features stay gated by negotiated capabilities.
Revision 3, first shipped by Subyard 0.34.0, is the oldest supported contract:
0.34.0 is the minimum engine for external clients, and an engine without
`contractRevision` is older than supported. In the Subyard repository,
[`api/yard-rpc/revisions/revisions.json`](https://github.com/Subyard/Subyard/blob/master/api/yard-rpc/revisions/revisions.json)
records each revision's digest and releases. `api/yard-rpc/revisions/released/`
holds the latest released snapshot. See the
[development guide](https://github.com/Subyard/Subyard/blob/master/docs/development.md#yard-rpc-contract-revisions)
for pinning, freezing and verification.

Changes are additive: retain existing wire names, meanings and identifiers.
Vocabulary names are never removed, renamed or reused, and their entries are not
rewritten; a breaking change gets a new name such as `profile-list-v2`. `since` is
the first manifest revision that records an entry; revision 3, the first
supported contract, records every entry it shipped with. Capabilities declare `stability`, supported `sessions`
(`workspace` or `owner-services`), and `deprecated`: `null`, or the revision that
deprecated the capability, set once and never changed. Deprecation does not
remove support. Explicit `ident` values resolve generated identifier collisions
and remain stable. An entry of `refusalCodes` lists codes of one source; codes added after
its release get a new entry, such as `config-8`, with their own `since`. New manifest sections are allowed; DTOs and their schemas
remain handwritten. A parameter added to a released method needs a capability
added after that release, like a new method. A new capability prevents clients
from calling the new method or using the new parameter on an older engine.

A new error code that requires new client behavior requires a new capability.
Clients handle unknown codes generically, ignore unknown capabilities and fields,
and handle unknown events without decoding them as a known event payload.
`rpc-v1` names the base handshake support. Negotiation is always admitted;
after it, the server gates each known method on its advertised capability and
returns `capability_missing` before dispatch when absent. Negotiation and the gate
run in input order, so a pipelined negotiate+call uses the same capability set.
Feature capabilities can additionally constrain method parameters (for example,
exact plans and complete operation steps); method gates do not replace those guards.

Each release publishes this directory as
`subyard-VERSION-yard-rpc-v1.tar.gz` (top-level `yard-rpc-v1/`) with a `.sha256`.
Clients regenerate their own vocabulary from that asset.
