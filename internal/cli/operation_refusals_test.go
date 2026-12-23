package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/clientprojects"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/ownerservice"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/shellquote"
	"github.com/Subyard/Subyard/internal/state"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/uninstall"
	"github.com/Subyard/Subyard/internal/yardrename"
)

// These tables pin the complete diagnostic of project, owner, host and yard
// identity refusals as the operator or an RPC client reads it. They build a
// CLI only through its options and run it, so they hold wherever the refusal
// is decided.

// refusal is one invocation and the diagnostic it ends with. A usage row exits
// 2; other rows exit 1 unless code names another one.
type refusal struct {
	name  string
	args  string
	want  string
	usage bool
	code  int
	// prepare changes the options or the fixture before the invocation.
	prepare func(*Options)
}

// expect runs the row and compares its diagnostic, without the program
// prefix and with the fixture's directories named.
func (row refusal) expect(t *testing.T, fixture *cliFixture, options Options) {
	t.Helper()
	if row.prepare != nil {
		row.prepare(&options)
	}
	if options.Prompt == nil {
		options.Prompt = &testkit.Prompt{}
	}
	run := fixture.Run(options, strings.Fields(row.args)...)
	got := strings.NewReplacer(fixture.ConfigHome, "$CONFIG", fixture.DataHome, "$DATA", fixture.Home, "$HOME", fixture.Root, "$ROOT").Replace(run.Stderr)
	if got = strings.TrimSuffix(strings.TrimPrefix(got, "yard: "), "\n"); got != row.want {
		t.Errorf("diagnostic:\n got %s\nwant %s", got, row.want)
	}
	want := max(row.code, 1)
	if row.usage {
		want = 2
	}
	if run.Code != want {
		t.Errorf("exit = %d, want %d", run.Code, want)
	}
}

func expectRefusals(t *testing.T, fixture *cliFixture, options Options, rows []refusal) {
	t.Helper()
	for _, row := range rows {
		t.Run(strings.TrimSpace(row.name+" "+row.args), func(t *testing.T) { row.expect(t, fixture, options) })
	}
}

func refusalRecord(id, source string, mode domain.ProjectMode) domain.ProjectRecord {
	return domain.ProjectRecord{Schema: 1, IdentityVersion: 2, ProjectID: id, Name: id, HostPath: source, SourceKey: state.SourceKey(source),
		YardPath: state.YardPath(id), Mode: mode, SSHHost: "yard", Target: "yard"}
}

// registerProjects writes records to the state directory of a yard.
func registerProjects(t *testing.T, fixture *cliFixture, yard string, records ...domain.ProjectRecord) *state.FileStore {
	t.Helper()
	directory := filepath.Join(fixture.ConfigHome, "projects")
	if yard != "default" {
		directory = filepath.Join(fixture.ConfigHome, "yards", yard, "projects")
	}
	store, err := state.NewFileStore(directory)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if err := store.Put(context.Background(), record); err != nil {
			t.Fatal(err)
		}
	}
	return store
}

// projectRefusalFixture has the yards default and named. "once" is registered
// in default; "twice" has two copies there; "spread" is in both yards.
func projectRefusalFixture(t *testing.T) *cliFixture {
	t.Helper()
	fixture := newFixture(t, withCheckoutConfig(), withYards("named"), withEnv("SUBYARD_HOST_ID=local-owner"))
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards", "named", "config.env"), "SSH_PORT=2223\n")
	for _, name := range []string{"once", "twice", "spread", "fresh", "later"} {
		fixture.Write(filepath.Join("src", name, "README"), name+"\n")
	}
	source := func(name string) string { return filepath.Join(fixture.Root, "src", name) }
	registerProjects(t, fixture, "default", refusalRecord("once", source("once"), domain.ProjectSync),
		refusalRecord("twice", source("twice"), domain.ProjectSync), refusalRecord("twice-2", source("twice"), domain.ProjectSync),
		refusalRecord("spread", source("spread"), domain.ProjectSync), refusalRecord("bound", source("fresh"), domain.ProjectBind),
		refusalRecord("gone", source("gone"), domain.ProjectSync))
	registerProjects(t, fixture, "named", refusalRecord("spread", source("spread"), domain.ProjectSync))
	return fixture
}

func TestProjectStateRefusals(t *testing.T) {
	fixture := projectRefusalFixture(t)
	expectRefusals(t, fixture, Options{Incus: lifecycleIncus()}, []refusal{
		{args: "_state bogus", want: `project state bogus: unknown action "bogus"`, usage: true},
		{args: "_state validate extra", want: "project state validate: validate takes no arguments", usage: true},
		{args: "_state ids extra", want: "project state ids: ids takes no arguments", usage: true},
		{args: "_state validate-file one", want: "project state validate-file: validate-file needs path and expected ID", usage: true},
		{args: "_state project-id", want: "project state project-id: project-id needs a path", usage: true},
		{args: "_state project-id src/fresh/README", want: `project state project-id: project path "src/fresh/README" is not registered`},
		{args: "_state project-id src/twice", want: `project state project-id: project selector is ambiguous: project path "src/twice" has 2 records`},
		{args: "_state yard-path ../x", want: "project state yard-path: yard-path needs a valid project ID", usage: true},
		{args: "_state device", want: "project state device: device needs a valid project ID", usage: true},
		{args: "_state device ghost", want: "project state device: project state not found: ghost"},
		{args: "_state resolve-local", want: "project state resolve-local: resolve-local needs a selector", usage: true},
		{args: "_state resolve-local ghost", want: `project state resolve-local: project "ghost" was not found`},
		{args: "_state resolve-local ./src/missing", want: "project state resolve-local: lstat $ROOT/src/missing: no such file or directory"},
		{args: "_state resolve-local ./src", want: `project state resolve-local: project path "./src" is not in yard default`},
		{args: "_state resolve-local ./src/twice", want: `project state resolve-local: project selector is ambiguous: project path "./src/twice" has 2 records in yard default`},
		{args: "_state resolve-global", want: "project state resolve-global: resolve-global needs a selector", usage: true},
		{args: "_state resolve-global ./src", want: `project state resolve-global: project path "./src" is not in any yard`},
		{args: "_state resolve-global ./src/spread", want: `project state resolve-global: project selector is ambiguous: project path "./src/spread" is registered in multiple yards`},
		{args: "_state resolve-global spread", want: `project state resolve-global: project selector is ambiguous: "spread" has 2 matches`},
		{args: "_state route-sync one", want: "project state route-sync: route-sync needs a canonical source and target yard", usage: true},
		{name: "route-sync", args: "_state route-sync " + filepath.Join(fixture.Root, "src", "spread") + " ghost", want: `project state route-sync: unknown yard "ghost"`},
		{args: "_state get once", want: "project state get: get needs ID and field", usage: true},
		{args: "_state get once bogus", want: `project state get: unknown project state field "bogus"`, code: 1},
		{args: "_state remove", want: "project state remove: remove needs ID", usage: true},
		{args: "_state write once", want: "project state write: write needs ID, name, host path, yard path, mode and SSH host", usage: true},
		{args: "_state set once", want: "project state set: set needs ID, field and value", usage: true},
		{args: "_state upsert-yard once", want: "project state upsert-yard: upsert-yard needs ID, name, mode, target and SSH host", usage: true},
		{args: "_project-state check-role extra", want: "internal: _project-state check-role takes no arguments", usage: true},
		{args: "_project-state bogus", want: "internal: _project-state expects preview, reserve, finalize, abort, upsert, remove or unregister", usage: true},
		{args: "_project-state preview", want: "internal: _project-state preview needs <source> <mode> <name> <explicit>", usage: true},
		{args: "_project-state preview /src/x bogus x 0", want: `preview owner project identity: invalid project mode "bogus"`, code: 1},
		{args: "_project-state reserve", want: "internal: _project-state reserve needs <operation> <source> <mode> <name> <explicit>", usage: true},
		{args: "_project-state reserve op /src/x bogus x 0", want: `reserve owner project identity: invalid project mode "bogus"`, code: 1},
		{args: "_project-state finalize", want: "internal: _project-state finalize needs <operation> <id> <name> <mode> <target> <source> <imported-at> <identity-version>", usage: true},
		{args: "_project-state finalize op id name sync yard /src/x now two", want: "internal: invalid project identity version", usage: true},
		{args: "_project-state finalize op id id sync yard /src/x 2026-01-02T03:04:05Z 2", want: "finalize owner project identity: open $CONFIG/projects/.reservations/op.json: no such file or directory"},
		{args: "_project-state abort", want: "internal: _project-state abort needs <operation>", usage: true},
		{args: "_project-state upsert", want: "internal: _project-state upsert needs <id> <name> <mode> <target> [<source> <imported-at> <identity-version>]", usage: true},
		{args: "_project-state upsert id id sync yard /src/x now two", want: "internal: invalid project identity version", usage: true},
		{args: "_project-state upsert id id bogus yard", want: `converge owner project state: invalid project mode "bogus"`, code: 1},
		{args: "_project-state remove", want: "internal: _project-state remove needs <id> <source-key>", usage: true},
		{args: "_project-state remove once other-key", want: "remove owner project state: valid project source key is required"},
		{args: "_project-state unregister", want: "internal: _project-state unregister needs <id>", usage: true},
		{args: "_project-state unregister ../id", want: `converge owner project state: invalid project ID "../id"`, code: 1},
	})
}

func TestProjectCommandRefusals(t *testing.T) {
	fixture := projectRefusalFixture(t)
	expectRefusals(t, fixture, Options{Incus: lifecycleIncus()}, []refusal{
		{args: "sync --target", want: "prepare sync: --target needs yard or a profile", usage: true},
		{args: "sync --name", want: "prepare sync: --name needs a project name", usage: true},
		{args: "sync --name= src/fresh", want: "prepare sync: --name needs a project name", usage: true},
		{args: "sync --bogus", want: `prepare sync: unknown option "--bogus"`, usage: true},
		{args: "sync src/fresh src/once", want: "prepare sync: only one project path may be selected", usage: true},
		{args: "sync src/fresh/README", want: "prepare sync: not a directory: src/fresh/README", code: 1},
		{args: "sync src/fresh --name ..", want: `prepare sync: invalid project name ".."; choose a safe name with --name`, usage: true},
		{args: "sync src/fresh @ghost", want: `prepare sync: unknown yard "ghost"`, code: 1},
		{args: "-Y default sync src/fresh @named", want: "prepare sync: conflicting yard: context is -Y default but @named was given", code: 1},
		{args: "sync src/spread", want: "prepare sync: this path is already in multiple yards (default named) — pick one with @<yard> or -Y <yard>"},
		{args: "sync src/fresh --target ../x", want: `prepare sync: invalid project target "../x"`, code: 1},
		{args: "sync src/fresh --target ghost", want: `prepare sync: project target "ghost" is not active on yard "default"`, code: 1},
		{args: "clone --target", want: "prepare clone: --target needs yard or a profile", usage: true},
		{args: "clone --name", want: "prepare clone: --name needs a project name", usage: true},
		{args: "clone --bogus", want: `prepare clone: unknown option "--bogus"`, usage: true},
		{args: "clone https://example.invalid/a.git one two", want: "prepare clone: too many clone arguments", usage: true},
		{args: "clone https://example.invalid/a.git ..", want: `prepare clone: invalid project name ".."; choose a safe name with --name`, usage: true},
		{args: "clone https://example.invalid/a.git --target ghost", want: `prepare clone: project target "ghost" is not active on yard "default"`, code: 1},
		{args: "export --bogus", want: `prepare export: unknown option "--bogus"`, usage: true},
		{args: "export once spread", want: "prepare export: only one project may be selected", usage: true},
		{args: "export spread", want: "prepare export: project selector is ambiguous: use one of: spread/local-owner, spread/named/local-owner"},
		{args: "export a/b/c/d", want: `prepare export: invalid project selector "a/b/c/d"; use <project>/<yard>/<HostID>`, code: 1},
		{args: "-Y default export ./src/twice", want: `prepare export: project selector is ambiguous: project path "./src/twice" has 2 records in yard default`},
		{args: "-Y default export ./src/fresh/README", want: `prepare export: project path "./src/fresh/README" is not in yard default`},
		{args: "export bound", want: "prepare export action: bind projects cannot be exported"},
		{args: "export gone", want: "prepare export: prepare project archive: archive source is not a directory: $ROOT/src/gone"},
		{args: "-Y ghost export once", want: "yard ghost, config inspection: unknown yard", usage: true},
		{args: "-Y a/b/c list", want: `list projects: invalid yard selector "a/b/c"; use <HostID>/<yard>`, code: 1},
		{args: "-Y ghost-owner/default list", want: `list projects: yard "ghost-owner/default" was not found in owner inventory`, code: 1},
		{args: "list --bogus", want: `unknown option "--bogus"`, usage: true},
	})
}

func TestProjectRoleAndProfileRefusals(t *testing.T) {
	fixture := projectRefusalFixture(t)
	fixture.Write("config/yards/profiles/no-projects.env", "ALLOWS_PROJECTS=false\n")
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards", "named", "config.env"), "SSH_PORT=2223\nYARD_TEMPLATE=no-projects\n")
	fixture.Write(filepath.Join(fixture.ConfigHome, "config.env"), "ENVIRONMENT_PROFILES=android\n")
	secret := filepath.Join(fixture.ConfigHome, "secrets", "profiles", "android", "profile.env")
	if err := os.MkdirAll(secret, 0o700); err != nil {
		t.Fatal(err)
	}
	for id, target := range map[string]string{"linked": "android", "retired": "hermes"} {
		record := refusalRecord(id, "/src/"+id, domain.ProjectSync)
		record.Target, record.Profile = target, target
		registerProjects(t, fixture, "default", record)
	}
	expectRefusals(t, fixture, Options{Incus: lifecycleIncus()}, []refusal{
		{args: "sync src/fresh @named", want: "prepare sync: selected yard role does not accept work projects"},
		{args: "-Y named sync src/fresh", want: "prepare sync: selected yard role does not accept work projects"},
		{args: "code named/spread", want: "prepare code: selected yard role does not accept work projects"},
		{args: "-Y named _project-state preview /src/x sync x 0", want: "project state: selected yard role does not accept work projects"},
		{args: "-Y named _project-state check-role", want: "project state: selected yard role does not accept work projects"},
		{args: "-Y named _state write x", want: "project state: selected yard role does not accept work projects"},
		{args: "-Y named provision --yes", want: "prepare provision: selected yard role does not accept work projects; remove existing projects before init or provision"},
		{args: "up linked", want: "prepare up: profile.env must be a regular non-symlink file"},
		{args: "up retired", want: `prepare up: project target "hermes" is not active on yard "default"`},
	})
}

// changedAfterConsent confirms the prompt after changing what the plan was
// prepared from.
func changedAfterConsent(change func()) func(*Options) {
	return func(options *Options) { options.Prompt = changingPrompt{change: change} }
}

func TestProjectStateChangedAfterConsentRefusals(t *testing.T) {
	fixture := projectRefusalFixture(t)
	incus := lifecycleIncus()
	instance := incus.Instances["subyard/yard"]
	instance.Status = "Running"
	incus.Instances["subyard/yard"] = instance
	store := registerProjects(t, fixture, "default")
	later := filepath.Join(fixture.Root, "src", "later")
	expectRefusals(t, fixture, Options{Incus: incus, ProjectData: &projectRemovalProbe{}, AdapterRunner: &testkit.ScriptedAdapter{}}, []refusal{
		{name: "record", args: "remove once", want: "remove: operation plan is stale: prepared project record changed", prepare: changedAfterConsent(func() {
			record := refusalRecord("once", "/src/elsewhere", domain.ProjectSync)
			registerProjects(t, fixture, "default", record)
		})},
		{name: "registration", args: "remove gone", want: "remove: operation plan is stale: prepared project registration cannot be read: project state not found: gone", prepare: changedAfterConsent(func() {
			if err := store.Delete(context.Background(), "gone"); err != nil {
				t.Fatal(err)
			}
		})},
		{name: "name", args: "-Y default bind src/once --name taken", want: `bind: reserve project identity: project name "taken" conflicts with project "taken"; choose another explicit name such as "taken-2"`, prepare: changedAfterConsent(func() {
			registerProjects(t, fixture, "default", refusalRecord("taken", "/src/taken", domain.ProjectSync))
		})},
		{name: "source", args: "-Y default bind src/later", want: "bind: operation plan is stale: prepared bind source identity changed", prepare: changedAfterConsent(func() {
			if err := os.Rename(later, later+"-old"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(later, 0o700); err != nil {
				t.Fatal(err)
			}
		})},
	})
}

func TestHostRefusals(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig(), withCommands("ssh"))
	fixture.Write(configsync.HostIDPath(fixture.ConfigHome), "local-owner\n", 0o600)
	inventory := inventoryResult("owner-a", "default", "").Inventory
	bin, trust := hostAddSSHFixture(t, inventory)
	store := ownerinventory.Connections{Root: filepath.Join(fixture.DataHome, "owner-inventory")}
	for _, connection := range []ownerinventory.Connection{{HostID: "owner-a", Destination: "owner-alias", Trust: &trust}, {HostID: "owner-z", Destination: "other-alias", Trust: &trust}} {
		snapshot := inventory
		snapshot.HostID = connection.HostID
		if err := store.Register(connection, ownerinventory.Snapshot{FetchedAt: time.Now(), Inventory: snapshot}); err != nil {
			t.Fatal(err)
		}
	}
	response := filepath.Join(bin, "response")
	serve := func(hostID, project string) func(*Options) {
		return func(*Options) {
			writeHostRPCFixture(t, response, inventoryResult(hostID, "default", project).Inventory)
		}
	}
	silent := func(*Options) { testkit.WriteFile(t, response, nil, 0o600) }
	route := domain.RemoteRecord{Spec: domain.RemoteSpec{LegacyAlias: "old-yard", OwnerEndpoint: "owner-alias"}}
	expectRefusals(t, fixture, Options{}, []refusal{
		{args: "host bogus owner-a", want: `prepare host: invalid host invocation: unknown host subcommand "bogus"`, usage: true},
		{args: "host add -oProxyCommand=x", want: `prepare host: invalid host invocation: invalid owner endpoint "-oProxyCommand=x"`, usage: true},
		{args: "host remove ghost", want: `prepare host: OwnerHost "ghost" is not registered`},
		{args: "host repair ghost", want: `prepare host: OwnerHost "ghost" is not registered`},
		{args: "host rename local-owner", want: "prepare host: prepare owner HostID rename: new owner HostID matches the current HostID"},
		{args: "host rename owner-a", want: `prepare host: owner HostID "owner-a" is already registered for a remote owner`},
		{args: "host rename owner-b --source-host-id owner-c", want: "prepare host: prepare owner HostID rename: source HostID recovery requires a registered configuration source"},
		{name: "renamed", args: "host remove owner-a", want: `prepare host: OwnerHost identity changed "owner-a" -> "owner-b" during removal preflight; repair the registration before removal`, prepare: serve("owner-b", "")},
		{name: "project", args: "host remove owner-a", want: `prepare host: prepare OwnerHost "owner-a" removal: OwnerHost "owner-a" still owns 1 project reference(s) in yard "default"`, prepare: serve("owner-a", "Demo")},
		{name: "silent", args: "host remove owner-a", want: `prepare host: refresh OwnerHost "owner-a" before removal: owner returned no RPC response`, prepare: silent},
		{name: "legacy route", args: "host remove owner-a", want: "prepare host: OwnerHost \"owner-a\" still has legacy route \"old-yard\"; remove it with `yard remote remove old-yard` before host removal", prepare: func(options *Options) {
			options.RemoteControl = &remoteControlStub{records: []domain.RemoteRecord{route}}
		}},
		{name: "legacy listing", args: "host remove owner-a", want: `prepare host: list OwnerHost "owner-a" legacy routes: synthetic listing failure`, prepare: func(options *Options) { options.RemoteControl = &failingRemoteControl{} }},
		{name: "silent", args: "host add owner-alias", want: "prepare host: read authoritative owner inventory: owner returned no RPC response", prepare: silent},
		{name: "registered", args: "host add owner-alias", want: `prepare host: prepare OwnerHost registration: destination "owner-alias" is already registered as HostID "owner-a"`, prepare: serve("owner-b", "")},
		{name: "taken", args: "host repair owner-a", want: `prepare host: prepare OwnerHost "owner-a" repair: HostID "owner-z" is already registered`, prepare: serve("owner-z", "")},
		{name: "renamed after consent", args: "host remove owner-a", want: "host: owner identity changed after confirmation; repair and re-run host removal", prepare: func(options *Options) {
			serve("owner-a", "")(options)
			changedAfterConsent(func() { serve("owner-b", "")(nil) })(options)
		}},
		{name: "route after consent", args: "host remove owner-a", want: "host: OwnerHost \"owner-a\" still has legacy route \"old-yard\"; remove it with `yard remote remove old-yard` before host removal", prepare: func(options *Options) {
			serve("owner-a", "")(options)
			control := &remoteControlStub{}
			options.RemoteControl = control
			changedAfterConsent(func() { control.records = []domain.RemoteRecord{route} })(options)
		}},
		{name: "unreachable", args: "host add owner-alias", want: "prepare host: assess OwnerHost SSH key: SSH host-key assessment failed: transport failed: offline", prepare: func(*Options) {
			testkit.WriteFile(t, filepath.Join(bin, "ssh"), []byte("#!/bin/sh\necho offline >&2\nexit 255\n"), 0o700)
		}},
	})
	if connections, err := store.ListReadOnly(); err != nil || len(connections) != 2 {
		t.Fatalf("refusals changed the registrations: %#v, %v", connections, err)
	}
}

// failingRemoteControl cannot read the compatibility registrations.
type failingRemoteControl struct{ remoteControlStub }

func (*failingRemoteControl) List(context.Context) ([]domain.RemoteRecord, error) {
	return nil, errors.New("synthetic listing failure")
}

// The recovery of an interrupted source rename admits only its own target.
func TestRegisteredHostRenameRefusals(t *testing.T) {
	program, _, home, _, environment := pendingSourceRenameFixture(t, false)
	fixture := &cliFixture{t: t, Root: program.options.RepositoryRoot, ConfigHome: home, WorkingDir: program.options.RepositoryRoot,
		Home: environmentValue(environment, "HOME"), DataHome: environmentValue(environment, "SUBYARD_HOME"), Environment: environment}
	expectRefusals(t, fixture, Options{}, []refusal{
		{args: "-Y named host rename owner-b", want: "host rename must run on the local owner without a yard selector", usage: true},
		{args: "host rename owner-c", want: "host rename recovery targets a different identity; resume the original rename first"},
	})
	if recovered := fixture.Run(Options{}, "host", "rename", "owner-b"); recovered.Code != 0 {
		t.Fatalf("recovery = %+v", recovered)
	}
	expectRefusals(t, fixture, Options{}, []refusal{
		{args: "host rename owner-b", want: "host rename: new owner HostID matches the current HostID"},
		{name: "declined", args: "host rename owner-c", want: "host rename: operation declined", prepare: func(options *Options) { options.Prompt = &testkit.Prompt{Answers: []bool{false}} }},
		{name: "authority", args: "host rename owner-c", want: "host rename: release source admission: sealed original assets are unavailable or inconsistent; restore the exact original release without changing protected history", prepare: changedAfterConsent(func() {
			writeConfigCommandFile(t, filepath.Join(home, "release-transition/v2/journal.json"), "{invalid\n")
		})},
	})
}

// An owner-metadata cause prints as its local diagnostic after the prefix of
// the phase it stopped.
func TestRegisteredHostRenameKeepsThePhaseOfMetadataRefusals(t *testing.T) {
	program, _, home, _, environment := pendingSourceRenameFixture(t, false)
	fixture := &cliFixture{t: t, Root: program.options.RepositoryRoot, ConfigHome: home, WorkingDir: program.options.RepositoryRoot,
		Home: environmentValue(environment, "HOME"), DataHome: environmentValue(environment, "SUBYARD_HOME"), Environment: environment}
	journal := configsync.HostIDRenameTransactionPath(home)
	broken := func(path, content string) func(*Options) {
		return func(*Options) { writeConfigCommandFile(t, path, content) }
	}
	refusal{name: "journal", args: "host rename owner-b", want: `host rename recovery: protected configuration metadata: invalid JSON metadata; source="$CONFIG/.sync/host-id-rename.json"`, prepare: broken(journal, "{invalid\n")}.expect(t, fixture, Options{})
	if err := os.Remove(journal); err != nil {
		t.Fatal(err)
	}
	refusal{name: "host ID", args: "host rename owner-b", want: `host rename: owner host ID: invalid owner host ID (expected a safe native identifier); source="$CONFIG/host-id"`, prepare: broken(configsync.HostIDPath(home), "not valid\n")}.expect(t, fixture, Options{})
	writeConfigCommandFile(t, configsync.HostIDPath(home), "owner-a\n")
	refusal{name: "epoch", args: "host rename owner-b", want: fmt.Sprintf("host rename: owner coordination epoch: invalid owner coordination epoch (expected canonical unsigned integer and newline); source=%q", uninstall.OwnerEpochPath(fixture.DataHome)), prepare: broken(uninstall.OwnerEpochPath(fixture.DataHome), "not a number\n")}.expect(t, fixture, Options{})
}

// markerFailure cannot relabel the yard's Incus markers.
type markerFailure struct{ *renameIncus }

func (markerFailure) RenameYardMarkers(context.Context, string, string, string, string) error {
	return errors.New("synthetic marker failure")
}

func TestYardRenameRefusals(t *testing.T) {
	fixture, incus, _ := yardRenameFixture(t)
	options := Options{Incus: incus, Executor: incus}
	expectRefusals(t, fixture, options, []refusal{
		{args: "-Y vpn rename --bogus", want: `rename: unexpected rename argument "--bogus"`, usage: true},
		{args: "-Y vpn rename work play", want: `rename: unexpected rename argument "play"`, usage: true},
		{args: "-Y vpn rename start", want: "rename: yard name start is a yard command name"},
		{args: "-Y vpn rename vpn", want: "rename: yard vpn already has this name"},
		{args: "-Y ghost rename work", want: `rename: unknown yard "ghost"`, code: 1},
		{name: "declined", args: "-Y vpn rename work", want: "rename: operation declined", prepare: func(options *Options) { options.Prompt = &testkit.Prompt{Answers: []bool{false}} }},
		{name: "no markers", args: "-Y vpn rename work", want: "rename: read the network policy of yard vpn: the host network policy is unavailable; yard rename requires the Incus yard marker runtime", prepare: func(options *Options) { options.Incus = lifecycleIncus() }},
	})

	// Every owner that must settle first is reported together, in a stable order.
	digest := strings.Repeat("a", 64)
	if err := os.MkdirAll(fixture.DataHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := (ownerservice.Registry{Root: filepath.Join(fixture.DataHome, "services")}).Save(ownerservice.Registration{Ownership: digest, Public: ownerservice.Public{
		SchemaVersion: ownerservice.SchemaVersion, Owner: "owner-a", Service: "test-vms", Pool: "default", Yard: "vpn",
		Project: "subyard-vpn", Instance: "yard-vpn", UUID: "fixture-uuid", Generation: digest}}); err != nil {
		t.Fatal(err)
	}
	pending := []string{filepath.Join(fixture.DataHome, "cleanup", "one", "journal.json"), filepath.Join(fixture.DataHome, "owner-inventory", "registration.json")}
	for _, path := range pending {
		fixture.Write(path, "{}\n")
	}
	journal := configsync.HostIDRenameTransactionPath(fixture.ConfigHome)
	fixture.Write(journal, fmt.Sprintf(`{"schemaVersion":1,"oldHostId":"owner-a","newHostId":"owner-b","hostIdDigest":%q,"manifestWasPresent":false}`, digest))
	refusal{args: "-Y vpn rename start", want: "rename: finish the pending owner HostID rename first; finish the pending owner inventory operation first (registration.json); " +
		"finish the pending yard cleanup --hard first; yard name start is a yard command name; " +
		"yard vpn runs infrastructure service test-vms; service yards cannot be renamed"}.expect(t, fixture, options)
	for _, path := range append(pending, journal, filepath.Join(fixture.DataHome, "services", "test-vms", "default.json")) {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}

	// A rename that failed after its commit point stays pending and gates.
	failing := markerFailure{incus}
	expectRefusals(t, fixture, Options{Incus: failing, Executor: failing}, []refusal{
		{name: "apply", args: "-Y vpn rename work --yes", want: "rename: relabel Incus markers: synthetic marker failure; run yard -Y vpn rename work again to finish or roll back"},
		{name: "recover", args: "-Y vpn rename work --yes", want: "rename recovery: relabel Incus markers: synthetic marker failure"},
		{args: "-Y work rename play", want: "rename: yard rename vpn -> work is pending; run yard -Y vpn rename work to finish it first"},
		{args: "stop --yes", want: "yard rename vpn -> work is pending; run yard -Y vpn rename work to finish it"},
	})
	fixture.Write(yardrename.JournalPath(fixture.ConfigHome), "{}\n")
	expectRefusals(t, fixture, options, []refusal{
		{name: "invalid journal", args: "-Y work rename play", want: "rename: yard rename journal belongs to another configuration root"},
		{name: "invalid journal", args: "stop --yes", want: "yard rename journal: yard rename journal belongs to another configuration root"},
	})
}

// ownerReplies scripts the ssh of a controller whose owner remote-owner
// serves the yard build: the replies to _project-state calls by action, and
// the bytes of an RPC session.
type ownerReplies struct{ role, preview, session string }

func (replies ownerReplies) prepare(t *testing.T, path string) func(*Options) {
	return func(*Options) {
		body := func(reply string) string {
			if reply == "fail" {
				return "exit 1"
			}
			return "printf '%s' " + shellquote.Word(reply)
		}
		testkit.WriteFile(t, path, []byte("case \"$*\" in\n*check-role*) "+body(replies.role)+" ;;\n*preview*) "+body(replies.preview)+" ;;\n*rpc*--stdio*) "+
			"cat "+shellquote.Word(path+".session")+"; exec >&-; cat >/dev/null ;;\n*) exit 1 ;;\nesac\n"), 0o600)
		testkit.WriteFile(t, path+".session", []byte(replies.session), 0o600)
	}
}

func rpcFrames(t *testing.T, responses ...rpc.Response) string {
	t.Helper()
	var framed bytes.Buffer
	for _, response := range responses {
		response.Version, response.Type = rpc.ProtocolVersion, "response"
		if err := rpc.NewCodec(bytes.NewReader(nil), &framed).Write(response); err != nil {
			t.Fatal(err)
		}
	}
	return framed.String()
}

func TestRemoteProjectRefusals(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig(), withCommands("ssh"), withEnv("SUBYARD_HOST_ID=controller", "SUBYARD_OPERATION_ID=op-remote"))
	fixture.Write("src/Demo/README", "demo\n")
	root := filepath.Join(fixture.DataHome, "owner-inventory")
	trust, err := ownerinventory.NewSSHHostTrust("remote.example ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	if err != nil {
		t.Fatal(err)
	}
	if err := (ownerinventory.Connections{Root: root}).Write(ownerinventory.Connection{HostID: "remote-owner", Destination: "dev@remote.example", Trust: &trust,
		Yards: map[string]ownerinventory.YardRoute{"build": {SSHHost: "yard-remote"}}}); err != nil {
		t.Fatal(err)
	}
	inventory := inventoryResult("remote-owner", "build", "Demo").Inventory
	source := filepath.Join(fixture.Root, "src", "Demo")
	inventory.Yards[0].Projects[0].SourceKey = state.SourceKey(source)
	inventory.Yards = append(inventory.Yards, domain.OwnerYard{Name: "routeless", Kind: "container", Instance: "subyard-routeless", State: "RUNNING", SSHPort: 2223, DevUser: "dev",
		Projects: []domain.OwnerProject{{ProjectID: "far", Name: "far", Mode: "sync", Target: "yard"}}})
	now := time.Unix(1_000, 0).UTC()
	if err := (ownerinventory.Cache{Root: root}).Write(ownerinventory.Snapshot{FetchedAt: now, Inventory: inventory}); err != nil {
		t.Fatal(err)
	}
	replies := filepath.Join(fixture.Bin, "replies")
	fixture.Exec().On(testkit.Match{Tool: "ssh"}, testkit.Reply{Script: trustedSSHMock(t) + ". " + shellquote.Word(replies) + "\n"})
	preview := `{"projectId":"Demo","name":"Demo"}`
	record := refusalRecord("demo-id", "/src/Demo", domain.ProjectSync)
	bound, owned := record, record
	bound.Mode = domain.ProjectBind
	owned.IdentityVersion, owned.Name, owned.HostPath = 0, "Demo", source
	owned.SourceKey = state.SourceKey(owned.HostPath)
	existing, err := json.Marshal(map[string]any{"projectId": "demo-id", "name": "demo-id", "existing": record})
	if err != nil {
		t.Fatal(err)
	}
	capabilities := func(names ...string) rpc.Response {
		return rpc.Response{ID: rpc.MethodRpcNegotiate, Result: map[string]any{"capabilities": names}}
	}
	steps := capabilities(rpc.CapabilityOperationExactPlanV1, rpc.CapabilityOperationStepsV1)
	projects := func(records ...domain.ProjectRecord) rpc.Response {
		return rpc.Response{ID: rpc.MethodProjectList, OperationID: "op-remote", Result: map[string]any{"projects": records}}
	}
	plan := func(command string, confirmation domain.ConfirmationPolicy, targets ...string) rpc.Response {
		planned := domain.OperationPlan{OperationID: "op-remote", Command: command, Effect: domain.CommandMutate, Target: domain.TargetLocalOwner, Confirmation: confirmation}
		for index, target := range targets {
			planned.Steps = append(planned.Steps, domain.OperationStep{ID: fmt.Sprintf("step-%d", index), Target: target, Observed: "missing", Desired: "copied", Decision: domain.StepApply, Verify: "content"})
		}
		return rpc.Response{ID: rpc.MethodOperationPlan, OperationID: "op-remote", Result: map[string]any{"schema": 1, "stepSchema": 1, "digest": strings.Repeat("a", 64), "expiresAt": now, "plan": planned}}
	}
	executed := func(operation, status string, output map[string]any) rpc.Response {
		return rpc.Response{ID: rpc.MethodOperationExecute, OperationID: "op-remote", Result: map[string]any{
			"plan": domain.OperationPlan{OperationID: "op-remote"}, "result": domain.AdapterResult{Schema: 1, OperationID: operation, Status: status, Output: output}}}
	}
	copyPlan := plan("sync", domain.ConfirmationNever, "owner")
	drafts := testkit.TempDir(t)
	t.Setenv("TMPDIR", drafts)
	tampered := func(change func(draft string)) func(*Options) {
		return func(options *Options) {
			ownerReplies{preview: preview, session: rpcFrames(t, steps, plan("sync", domain.ConfirmationPromptDefaultYes, "owner"))}.prepare(t, replies)(options)
			changedAfterConsent(func() {
				found, err := filepath.Glob(filepath.Join(drafts, "subyard-project-plan-*", "source.tar"))
				if err != nil || len(found) != 1 {
					t.Fatalf("retained archives %v, %v", found, err)
				}
				change(found[0])
			})(options)
		}
	}
	sync, export := "-Y remote-owner/build sync src/Demo", "export Demo"
	row := func(name, args string, code int, want string, owner ownerReplies) refusal {
		return refusal{name: name, args: args, code: code, want: want, prepare: owner.prepare(t, replies)}
	}
	expectRefusals(t, fixture, Options{Clock: testkit.NewManualClock(now), Incus: lifecycleIncus()}, []refusal{
		row("preview failed", sync, 1, "prepare sync: preview project identity on owner: exit status 1", ownerReplies{preview: "fail"}),
		row("preview malformed", sync, 1, "prepare sync: decode owner project preview: unexpected end of JSON input", ownerReplies{preview: "{"}),
		row("preview identity", sync, 1, "prepare sync: owner returned an invalid canonical project preview", ownerReplies{preview: `{"projectId":"Demo","name":"other"}`}),
		row("old owner", sync, 1, "prepare sync: owner does not support independent project copies; update the owner runtime", ownerReplies{preview: string(existing)}),
		row("role", sync, 1, "prepare sync: recheck project yard role on owner: exit status 1", ownerReplies{preview: preview, role: "fail"}),
		row("session ended", sync, 1, "prepare sync: owner RPC disconnected: EOF", ownerReplies{preview: preview}),
		row("no exact plans", sync, 1, "prepare sync: owner does not support exact operation plans; update Subyard on the owner host", ownerReplies{preview: preview, session: rpcFrames(t, capabilities())}),
		row("no steps", sync, 1, "prepare sync: owner does not support complete operation steps; update Subyard on the owner host", ownerReplies{preview: preview, session: rpcFrames(t, capabilities(rpc.CapabilityOperationExactPlanV1))}),
		row("foreign response", sync, 1, "prepare sync: owner RPC response identity mismatch", ownerReplies{preview: preview, session: rpcFrames(t, steps, rpc.Response{ID: "other", OperationID: "op-remote"})}),
		row("foreign operation", sync, 1, "prepare sync: owner RPC response identity mismatch", ownerReplies{preview: preview, session: rpcFrames(t, steps, rpc.Response{ID: rpc.MethodOperationPlan, OperationID: "op-other"})}),
		row("owner refusal", sync, 1, "prepare sync: refused: owner said no", ownerReplies{preview: preview, session: rpcFrames(t, steps, rpc.Response{ID: rpc.MethodOperationPlan, OperationID: "op-remote", Error: &rpc.Error{Code: "refused", Message: "owner said no"}})}),
		row("invalid plan", sync, 1, "prepare sync: owner returned an invalid exact operation plan", ownerReplies{preview: preview, session: rpcFrames(t, steps, rpc.Response{ID: rpc.MethodOperationPlan, OperationID: "op-remote", Result: map[string]any{}})}),
		row("execution identity", sync, 1, "sync: owner execution response identity mismatch", ownerReplies{preview: preview, session: rpcFrames(t, steps, copyPlan, executed("op-other", "ok", nil))}),
		row("not admitted", sync, 1, "sync: owner project admission response mismatch", ownerReplies{preview: preview, session: rpcFrames(t, steps, copyPlan, executed("op-remote", "failed", nil))}),
		row("other scope", sync, 1, "sync: owner admitted a different project copy scope", ownerReplies{preview: preview, session: rpcFrames(t, steps, copyPlan, executed("op-remote", "ok", map[string]any{"project": record}))}),
		{name: "archive content", args: sync, want: "sync: operation plan is stale: prepared project archive changed", prepare: tampered(func(draft string) { testkit.WriteFile(t, draft, []byte("other"), 0o600) })},
		{name: "archive mode", args: sync, want: "sync: operation plan is stale: prepared project archive permissions or identity changed", prepare: tampered(func(draft string) {
			if err := os.Chmod(draft, 0o640); err != nil {
				t.Fatal(err)
			}
		})},
		{name: "archive root", args: sync, want: "sync: operation plan is stale: prepared archive private root changed", prepare: tampered(func(draft string) {
			if err := os.Chmod(filepath.Dir(draft), 0o750); err != nil {
				t.Fatal(err)
			}
		})},
		row("", "-Y remote-owner/build bind src/Demo", 1, "prepare bind: bind is host-local - use sync or clone", ownerReplies{}),
		row("", "export far", 1, "prepare export: yard remote-owner/routeless is known through owner inventory but has no data-plane route; register it with yard remote add before a project mutation", ownerReplies{}),
		row("role", "code Demo", 1, "prepare code: recheck project yard role on owner: exit status 1", ownerReplies{role: "fail"}),
		row("gone", export, 1, "prepare export: operation plan is stale: owner export project no longer exists", ownerReplies{session: rpcFrames(t, steps, projects())}),
		row("ambiguous", export, 1, "prepare export: owner export project identity is ambiguous", ownerReplies{session: rpcFrames(t, steps, projects(record, record))}),
		row("other project", export, 1, "prepare export: operation plan is stale: authoritative export project differs from selected owner scope", ownerReplies{session: rpcFrames(t, steps, projects(bound))}),
		row("plan shape", export, 1, "prepare export: owner returned an invalid exact export plan", ownerReplies{session: rpcFrames(t, steps, projects(owned), plan("export", domain.ConfirmationNever, "owner"))}),
		row("destination", export, 1, "prepare export: owner export destination scope mismatch", ownerReplies{session: rpcFrames(t, steps, projects(owned), plan("export", domain.ConfirmationNever, "owner", "owner", "controller:/elsewhere"))}),
	})
}

func TestClientProjectRefusals(t *testing.T) {
	fixture := clientProjectsFixture(t, withCommands("ssh"))
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards", "named", "config.env"), "SSH_PORT=2223\n")
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards", "remote", "config.env"), "ACCESS_KIND=remote\nOWNER_ENDPOINT=owner-alias\nOWNER_YARD_NAME=default\nSSH_HOST=yard-remote\n")
	incus := lifecycleIncus()
	instance := incus.Instances["subyard/yard"]
	instance.Status = "RUNNING"
	incus.Instances["subyard/yard"] = instance
	incus.Instances["subyard-named/yard-named"] = ports.InstanceInfo{Status: "STOPPED"}
	plan := func(plan clientprojects.Plan, err error) func(*Options) {
		return func(options *Options) {
			options.ClientYardProbe = func(context.Context, domain.Context, domain.OwnerYard) error { return nil }
			options.ClientProjects = func(context.Context, string, clientprojects.Export, string) (clientprojects.Plan, error) {
				return plan, err
			}
		}
	}
	apply := func(context.Context) error { return nil }
	expectRefusals(t, fixture, Options{Incus: incus}, []refusal{
		{args: "desktop --check", want: "prepare desktop: choose an action: export or open", usage: true},
		{args: "desktop export open", want: "prepare desktop: choose exactly one action: export or open", usage: true},
		{args: "desktop export --config relative", want: "prepare desktop: --config requires one absolute GUI configuration path", usage: true},
		{args: "desktop export --config /a --config /b", want: "prepare desktop: --config requires one absolute GUI configuration path", usage: true},
		{args: "desktop export extra", want: `prepare desktop: unexpected argument "extra"; use export|open [--check] [--config PATH]`, usage: true},
		{args: "-Y a/b/c desktop export", want: `prepare desktop: invalid yard selector "a/b/c"; use <HostID>/<yard>`, code: 1},
		{args: "-Y ghost-owner/default desktop export", want: `prepare desktop: read selected yard "ghost-owner/default": OwnerHost "ghost-owner" has no registered connection`},
		{args: "-Y local-owner/ghost desktop export", want: `prepare desktop: read selected yard "local-owner/ghost": unknown yard "ghost"`},
		{args: "-Y local-owner/remote desktop export", want: `prepare desktop: read selected yard "local-owner/remote": canonical local yard resolves to a remote registration`},
		{args: "-Y remote desktop export", want: `prepare desktop: read selected yard "remote": remote yard has no registered trusted owner; prepare its connection separately`},
		{args: "-Y named desktop export", want: "prepare desktop: yard local-owner/named is STOPPED; start it separately before exporting"},
		{name: "adapter", args: "desktop export", want: "prepare desktop: synthetic client failure", prepare: plan(clientprojects.Plan{}, errors.New("synthetic client failure"))},
		{name: "no apply", args: "desktop export", want: "prepare desktop: desktop client returned an incomplete export plan", prepare: plan(clientprojects.Plan{}, nil)},
		{name: "no open", args: "desktop open", want: "prepare desktop: desktop client returned an incomplete export plan", prepare: plan(clientprojects.Plan{Apply: apply}, nil)},
		{name: "apply", args: "desktop export", want: "desktop: synthetic write failure", prepare: plan(clientprojects.Plan{Changed: true, Apply: func(context.Context) error { return errors.New("synthetic write failure") }}, nil)},
	})
	// The existing SSH alias has to reach the selected yard as its developer.
	for _, probe := range []struct{ name, configuration, reply, want string }{
		{"alias", "hostname yard\nuser dev\nport 22\n", "", "prepare desktop: SSH alias yard does not resolve to the selected yard's existing L1 connection; prepare it separately"},
		{"unreachable", "hostname yard-host\nuser dev\nport 2222\n", "exit 255", "prepare desktop: existing L1 SSH connection yard is unavailable: transport failed: exit status 255"},
		{"other yard", "hostname yard-host\nuser dev\nport 2222\n", "printf 'other\\ndev\\nsubyard-workspaces\\n'", "prepare desktop: SSH alias yard does not reach the selected L1 yard yard as dev"},
	} {
		fixture := clientProjectsFixture(t, withCommands("ssh"))
		known := fixture.Write("known_hosts", "[yard-host]:2222 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA fixture\n")
		fixture.Exec().On(testkit.Match{Tool: "ssh", Prefix: []string{"-G"}}, testkit.Reply{Stdout: probe.configuration + "userknownhostsfile " + known + "\n"})
		fixture.Exec().On(testkit.Match{Tool: "ssh"}, testkit.Reply{Script: probe.reply})
		t.Run(probe.name, func(t *testing.T) {
			refusal{name: probe.name, args: "desktop export", want: probe.want}.expect(t, fixture, Options{Incus: incus})
		})
	}
}

// An RPC client plans project copies and exports from descriptors of input it
// retains; the owner refuses one that does not match its own state.
func TestProjectDescriptorPlanRefusals(t *testing.T) {
	fixture := projectRefusalFixture(t)
	digest := strings.Repeat("a", 64)
	source := func(change map[string]any) map[string]any {
		return descriptorWith(map[string]any{"schema": 1, "source": "/src/new", "archiveDigest": digest, "archiveSize": 1, "treeDigest": digest,
			"requestedName": "new", "explicitName": false, "targetProfile": "yard"}, change)
	}
	export := func(change map[string]any) map[string]any {
		return descriptorWith(map[string]any{"schema": 1, "projectId": "once", "sourceKey": digest, "archiveDigest": digest, "archiveSize": 1, "sourceTree": digest,
			"destination": "/tmp/once.patch", "destinationBinding": digest}, change)
	}
	for _, row := range []struct {
		name, command, field string
		descriptor           map[string]any
		want                 string
	}{
		{"copy schema", "sync", "source", source(map[string]any{"schema": 2}), `plan_failed: invalid retained project source descriptor`},
		{"copy path", "sync", "source", source(map[string]any{"source": "relative"}), `plan_failed: invalid retained project source descriptor`},
		{"copy target", "sync", "source", source(map[string]any{"targetProfile": "ghost"}), `plan_failed: project target "ghost" is not active on yard "default"`},
		{"export digest", "export", "export", export(map[string]any{"sourceTree": "short"}), `plan_failed: invalid retained project export descriptor`},
		{"export destination", "export", "export", export(map[string]any{"destination": "/tmp/../once.patch"}), `plan_failed: invalid retained project export descriptor`},
		{"export project", "export", "export", export(map[string]any{"projectId": "ghost"}), `plan_failed: project state not found: ghost`},
		{"export source", "export", "export", export(nil), `plan_failed: export descriptor does not match the authoritative synced project`},
		{"export mode", "export", "export", export(map[string]any{"projectId": "bound"}), `plan_failed: export descriptor does not match the authoritative synced project`},
	} {
		t.Run(row.name, func(t *testing.T) {
			params, err := json.Marshal(map[string]any{"command": row.command, "exact": true, "stepSchema": 1, row.field: row.descriptor})
			if err != nil {
				t.Fatal(err)
			}
			var input, output bytes.Buffer
			codec := rpc.NewCodec(bytes.NewReader(nil), &input)
			for _, request := range []rpc.Request{{ID: "negotiate", Method: rpc.MethodRpcNegotiate}, {ID: "plan", OperationID: "op-plan", Method: rpc.MethodOperationPlan, Params: params}} {
				request.Version, request.Type = rpc.ProtocolVersion, "request"
				if err := codec.Write(request); err != nil {
					t.Fatal(err)
				}
			}
			fixture.Run(Options{Stdin: &input, Stdout: &output, Incus: lifecycleIncus()}, "rpc", "--stdio")
			replies := rpc.NewCodec(&output, io.Discard)
			for {
				response, err := replies.ReadResponse()
				if err != nil {
					t.Fatalf("no plan response: %v", err)
				}
				if response.ID != "plan" {
					continue
				}
				if got := strings.ReplaceAll(fmt.Sprint(response.Error), fixture.ConfigHome, "$CONFIG"); got != row.want {
					t.Errorf("plan refusal:\n got %s\nwant %s", got, row.want)
				}
				return
			}
		})
	}
}

func descriptorWith(descriptor, change map[string]any) map[string]any {
	maps.Copy(descriptor, change)
	return descriptor
}
