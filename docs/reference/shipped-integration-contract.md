# Shipped integration contract

Shipped coding integrations extend the existing package loader, operation-local
configuration catalog and `IntegrationPlan` / `ApplyIntegrations`. They do not
introduce another selection resolver, planner, registry of operator executable
code or desired-state store. Environment profiles retain their own selection and
`profile.Load` remains profile-only.

An optional `config/agents/<id>/integration.json` uses schema version `1`, or
version `2` for declared artifacts. Version 1 cannot declare artifacts. The
common shipped loader rejects unsupported versions, unknown fields, duplicate
names, unsafe or symbolic-link source paths and setting collisions. Integration
IDs retain the directory name and existing `AGENT_<id>_*` metadata contracts.
Package declarations own immutable typed inputs, scalar settings, existing agent
metadata, lifecycle sources and dashboard metadata. Immutable input values cannot
be replaced by persistent settings, command overrides or ambient environment.
Their bytes and values bind package identity and operation scope.

Schema 2 `artifacts` declare config and instruction delivery. The same resolver
serves CLI config assets, runtime, prepared execution and release activation.
Config sources retain file-setting import/edit and `AGENT_<id>_CONFIG[_DEST]`
overrides; instructions reference an optional integration-owned `absolute-path`
scalar. Existing host-file path settings may serve as compatibility references
without being redeclared. Config-status scope excludes instructions. Raw JSONC
stays raw at its default `.jsonc` destination even when an imported source has a
different filename. The `destination` format policy retains legacy JSON/TOML
ownership when CONFIG_DEST changes. See the
[artifact decision and safety contract](integration-artifacts.md) for schema,
precedence, capture, permissions, preview, adoption and rollback rules. Remaining
recommendation, credential and persistence boundaries are documented in
[consumer compatibility](integration-consumer-compatibility.md).

An optional `native` array reuses the shipped profile package/path declaration
for package-owned Go executables. Development uses `.build/agents/<id>/`;
runtime bundles contain them in their owning integration directory. Actual
executable bytes enter the source binding. Plain source copies need no Git
metadata; missing helpers never cause an implicit build or source-hash fallback.

Settings reuse the shipped profile setting contract. A port may declare
`default_from` with a source port setting and integer offset. References must
exist, have port type and be acyclic. For bounds `minimum..maximum`, the default
is `minimum + (source + offset - minimum) % (maximum - minimum + 1)` with a
nonnegative remainder. Explicit values win. Selected integration listeners
participate in the existing owner collision and stopped-peer reservation rules.

Historical lifecycle metadata remains decodable for configuration compatibility. Current
packages use their ordinary provisioning and check hooks; no integration lifecycle handler
is executed. Profile runtime handlers retain their own observation and diagnostic contracts.

Dashboard metadata supplies scheme, path, configured owner port, guest port and
optional container route receipt/device names. Core renders direct owner routes
and local/remote SSH tunnels from that metadata. Existing route receipt versions,
pending recovery, foreign-device guards and persisted state remain compatible.
Concrete package tests and physical acceptance belong to the integration;
compatibility entrypoints preserve the existing release coverage aggregation.

## Retired package compatibility

Supported installations may retain removed integration IDs, settings, disabled profile
selections and native keys. The data declaration `config/retired-components.json` owns removed IDs, discarded settings,
historical adoption keys, credential consumers and route policies. Core reads these generic contracts; it does not
embed concrete package identities. The configuration catalog retains inert retired input metadata;
`retired_settings` are discarded without evaluating assignments against live values or
rewriting authored files. New selections still refuse retired IDs. Historical disabled
profile selections remain authored but never become effective.

Removed packages have no executable lifecycle, retirement proof publication, temporary boot
requirement or reminder. A retired route either guards an owned listener or marks it for removal.
The `defer` route of 0.30.0–0.39.1 declarations is read only so that a retained older release root
still loads; it grants nothing, and the shipped declaration never uses it. Every retired receipt
is inert and grants no publication authority. Subyard no longer manages a
removed component, so the `retired-leftovers` update owner cleans up its namespace:
the local route entries of a removable route (device, receipt, deferred receipt) under the instance
ETag, never an inherited entry, and through the declared `guest_cleanup` program what the
component left inside a running guest. The program decides per component. The one for `openlit`
removes everything. The one for `openclaw` only stops the staging and QA containers, because they
hold operator data and bot credentials; it names them, their data and a rootless Docker service as
`left KIND NAME`, and the update prints the commands that delete them, together with the ignored
profile selection and credential files on the host. For `openlit`, shared images go only while no other container uses them, and
agent settings change only where the component recorded a setting that still holds its value or an
exporter points to the removed collector, restoring a recorded original; a changed recorded setting
stays with a warning. Each removal group is a plan line. Only the host route entries decide
convergence; guest groups are planned steps from one assessment per yard, taken before the plan is
captured and only when the release changes, so inspections never exec into guests. Apply removes only
the approved groups, recorded for a resumed update; anything found later waits for the next release
update. A guest found clean is recorded by instance UUID and not assessed again, so these notices
appear once. A component with `last_shipped` is assessed again when an update leaves that release or
an older one, because a rollback to it can start the component again. A guest that failed,
could not be checked or was stopped is recorded against the release, warns, and is retried by the
next release update while the yard runs. A stopped yard is never booted. Yard adoption
accepts the local route entries as found. Only historical keys already accepted by the
baseline otherwise remain eligible for yard adoption. Confirmations,
foreign-device guards and the release migration epoch floor are unchanged.
Retired `consumers` keep the stored credentials of a removed profile manageable: they map to a file
only to delete it with a revoked or deleted credential, and new credentials cannot name them. Existing retirement
proof keys remain accepted as inert historical metadata. Removed profile status reports unavailable
runtime without probing or claiming cleanup; disable can remove its authored selection, including
through release selection repair, without invoking a removed owner.
