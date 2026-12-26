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
	"slices"
	"strings"
	"testing"

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/guestconfig"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/testkit"
)

func configExactProgram(t *testing.T, root string, environment []string, incus *testkit.Incus, applier *recordingConfigApplier) *CLI {
	t.Helper()
	options := configExactOptions(environment, incus, applier)
	options.RepositoryRoot, options.WorkingDir = root, root
	program, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	return program
}

func configExactOptions(environment []string, incus *testkit.Incus, applier *recordingConfigApplier) Options {
	options := Options{Environment: environment, Stdout: io.Discard, Stderr: io.Discard, Config: applier}
	if incus != nil {
		options.Incus = incus
		options.Executor = incus
	}
	return options
}
func configExactPlan(t *testing.T, program *CLI, loaded config.Loaded, arguments []string) *preparedCommand {
	t.Helper()
	definition, ok := program.manifest.Lookup("config")
	if !ok {
		t.Fatal("config metadata missing")
	}
	prepared, err := admitPreparedFixture(program).prepareCommand(context.Background(), prepareCommandRequest{Loaded: loaded, Definition: definition, Arguments: arguments})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = prepared.Close() })
	authorizePreparedFixture(prepared)
	return prepared
}

func TestConfigExactScalarRetainsNativeCASAndRejectsNoOpExpansion(t *testing.T) {
	for _, kind := range []string{"converged", "changed baseline", "no-op expansion"} {
		t.Run(kind, func(t *testing.T) {
			fixture := newFixture(t, withCheckoutConfig())
			root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
			target := filepath.Join(configHome, "config.env")
			baseline := "SSH_PORT='2290'\n"
			if kind == "no-op expansion" {
				baseline = "SSH_PORT='2390'\n"
			}
			writeConfigCommandFile(t, target, baseline)
			loaded := loadConfigCommandContext(t, root, environment, "default")
			prepared := configExactPlan(t, fixture.New(configExactOptions(environment, nil, nil)), loaded, []string{"set", "SSH_PORT", "2390", "--scope", "host"})
			if len(prepared.Plan.Steps) != 1 || prepared.Plan.Steps[0].Desired == "2390" {
				t.Fatal("scalar plan lacks safe native fingerprint")
			}
			if kind == "converged" {
				writeConfigCommandFile(t, target, "SSH_PORT='2390'\n")
			} else {
				writeConfigCommandFile(t, target, "SSH_PORT='2490'\n")
			}
			var output bytes.Buffer
			_, err := prepared.Execute(context.Background(), nil, &output)
			if kind == "converged" {
				if err != nil {
					t.Fatal(err)
				}
			} else if !errors.Is(err, domain.ErrPlanStale) {
				t.Fatalf("native scalar guard did not reject drift: %v", err)
			}
			current, err := os.ReadFile(target)
			if err != nil {
				t.Fatal(err)
			}
			if kind != "converged" && string(current) != "SSH_PORT='2490'\n" {
				t.Fatal("stale scalar plan overwrote concurrent input")
			}
		})
	}
}

func TestConfigExactApplyRechecksOriginalNoOpBeforeAnyWrite(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, environment := fixture.Root, fixture.Environment
	loaded := loadConfigCommandContext(t, root, environment, "default")
	fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{loaded.Context.IncusProject + "/" + loaded.Context.YardInstanceName: {Name: loaded.Context.YardInstanceName, Project: loaded.Context.IncusProject, Status: "Running"}}}
	appendHashSteps(t, fake, loaded)
	appendMismatchedHashSteps(t, fake, loaded, "0")
	applier := &recordingConfigApplier{}
	prepared := configExactPlan(t, fixture.New(configExactOptions(environment, fake, applier)), loaded, []string{"apply"})
	if prepared.Plan.Assessment.Changed {
		t.Fatal("expected original native no-op")
	}
	if _, err := prepared.Execute(context.Background(), nil, io.Discard); !errors.Is(err, domain.ErrPlanStale) {
		t.Fatalf("new materialized work received old no-op authority: %v", err)
	}
	if len(applier.yards) != 0 {
		t.Fatal("original no-op wrote materialized configuration")
	}
}

func TestConfigExactSyncRejectsUnmanagedDriftBeforePublishingIdentity(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	environment = append(environment, "SUBYARD_HOST_ID=owner-a")
	source := filepath.Join(testkit.TempDir(t), "source")
	writeConfigCommandFile(t, filepath.Join(source, "subyard-config.json"), "{\"schemaVersion\":1}\n")
	writeConfigCommandFile(t, filepath.Join(source, "hosts", "owner-a", "config.env"), "SSH_PORT=2390\n")
	runConfigSyncGit(t, source, "init", "-q")
	commitConfigSource(t, source, "candidate")
	loaded := loadConfigCommandContext(t, root, environment, "default")
	prepared := configExactPlan(t, fixture.New(configExactOptions(environment, nil, nil)), loaded, []string{"sync", source, "--adopt"})
	writeConfigCommandFile(t, filepath.Join(configHome, "config.env"), "SSH_PORT=2490\n")
	if _, err := prepared.Execute(context.Background(), nil, io.Discard); !errors.Is(err, domain.ErrPlanStale) {
		t.Fatalf("unmanaged drift did not invalidate publication: %v", err)
	}
	if _, err := os.Stat(configsync.HostIDPath(configHome)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale sync published owner identity: %v", err)
	}
	if _, err := os.Stat(configsync.ManifestPath(configHome)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale sync published manifest: %v", err)
	}
}

func TestConfigExactEligibilityExcludesProtectedDraftsAndSensitiveSettings(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, environment := fixture.Root, fixture.Environment
	loaded := loadConfigCommandContext(t, root, environment, "default")
	for _, arguments := range [][]string{{"import", "AGENT_codex_CONFIG", "secret-input", "--scope", "host"}, {"edit", "AGENT_codex_CONFIG", "--scope", "host"}, {"set", "UNKNOWN_SECRET", "secret-input", "--scope", "host"}, {"sync", "status"}, {"sync", "--check"}} {
		if configExactInvocation(loaded, arguments) {
			t.Fatalf("protected/read-only invocation entered exact mutation boundary: %s", strings.Join(arguments[:1], " "))
		}
	}
	if !configExactInvocation(loaded, []string{"set", "SSH_PORT", "2390", "--scope", "host"}) || !configExactInvocation(loaded, []string{"sync", "source", "--apply"}) {
		t.Fatal("safe native mutation missing exact transport")
	}
}

func TestConfigExactRPCUsesRetainedNativeCaptureAndSafeDiagnostics(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	loaded := loadConfigCommandContext(t, root, environment, "default")
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{Stdout: &stdout, Stderr: &stderr})
	handler := &rpcHandler{cli: program, loaded: loaded}
	defer handler.closePlans()
	value, err := handler.Handle(context.Background(), rpc.Call{Method: "operation.plan", OperationID: "config-native", Params: json.RawMessage(`{"command":"config","arguments":["set","SSH_PORT","2390","DEV_SUDO","yes","--scope","host"],"exact":true,"stepSchema":1}`)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	plan := value.(appoperation.ExactPlan)
	if len(plan.Plan.Steps) != 1 || plan.Plan.Steps[0].Desired == "2390" || len(plan.Digest) != 64 {
		t.Fatal("RPC config plan lacks bounded native capture")
	}
	before, err := os.ReadFile(filepath.Join(configHome, "config.env"))
	if err != nil {
		t.Fatal(err)
	}
	if len(before) != 0 {
		t.Fatal("planning published configuration before consent")
	}
	params, _ := json.Marshal(map[string]any{"confirmed": true, "digest": plan.Digest})
	if _, err := handler.Handle(context.Background(), rpc.Call{Method: "operation.execute", OperationID: "config-native", Params: params}, nil); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(filepath.Join(configHome, "config.env"))
	if err != nil || string(after) != "SSH_PORT='2390'\nDEV_SUDO='yes'\n" {
		t.Fatalf("native config execution did not publish approved assignments: %v", err)
	}
	if stdout.Len() != 0 || !strings.Contains(stderr.String(), "config set: updated") {
		t.Fatal("configuration diagnostics corrupted framed stdout")
	}
	_, err = handler.Handle(context.Background(), rpc.Call{Method: "operation.execute", OperationID: "config-native", Params: params}, nil)
	var fault *rpc.Error
	if !errors.As(err, &fault) || fault.Code != "plan_not_found" {
		t.Fatalf("configuration plan remained reusable: %v", err)
	}
}

// The owner contract is mocked here; its native execution is covered above.
// The controller must send only one framed exact plan/execute session.
func writeConfigExactSSHMock(t *testing.T, directory, logPath string) {
	t.Helper()
	script := filepath.Join(directory, "config-rpc.py")
	writeConfigCommandFile(t, script, `import datetime,json,os,struct,sys
log=os.environ['SUBYARD_TEST_SSH_LOG']
def send(req,result):
 data=json.dumps(dict(version=1,type='response',id=req['id'],operationId=req.get('operationId',''),result=result)).encode()
 sys.stdout.buffer.write(struct.pack('>I',len(data))+data);sys.stdout.buffer.flush()
while True:
 header=sys.stdin.buffer.read(4)
 if not header:break
 req=json.loads(sys.stdin.buffer.read(struct.unpack('>I',header)[0]))
 with open(log,'a') as out:out.write(json.dumps(req)+'\n')
 if req['method']=='rpc.negotiate':send(req,dict(capabilities=['operation-exact-plan-v1','operation-steps-v1']))
 elif req['method']=='operation.plan':
  plan=dict(operationId=req['operationId'],command='config',effect='mutate',target='local-owner',confirmation='never',confirmed=True,steps=[dict(id='config.verify',target='owner native configuration',observed='converged',desired='converged',decision='skip',verify='native configuration recheck')])
  send(req,dict(schema=1,stepSchema=1,digest='a'*64,expiresAt=(datetime.datetime.now(datetime.timezone.utc)+datetime.timedelta(minutes=2)).isoformat(),plan=plan))
 elif req['method']=='operation.execute':send(req,dict(plan=plan,result=dict(schema=1,operationId=req['operationId'],status='ok')))
 else:sys.exit(6)
`, 0o600)
	writeConfigCommandFile(t, filepath.Join(directory, "ssh"), "#!/bin/sh\n"+trustedSSHMock(t)+"\nprintf '%s\\n' \"$@\" >\"$SUBYARD_TEST_SSH_LOG\"\ncase \"$*\" in *rpc*) exec python3 '"+script+"';; esac\n", 0o700)
}

func TestConfigExactSyncApplyCapturesCandidateConsumersBeforePublication(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, home, configHome, environment := fixture.Root, fixture.Home, fixture.ConfigHome, fixture.Environment
	environment = append(environment, "SUBYARD_HOST_ID=owner-a")
	source := filepath.Join(testkit.TempDir(t), "source")
	writeConfigCommandFile(t, filepath.Join(source, "subyard-config.json"), "{\"schemaVersion\":1}\n")
	writeConfigCommandFile(t, filepath.Join(source, "hosts", "owner-a", "yards", "demo", "config.env"), "SSH_PORT=2391\n")
	writeConfigCommandFile(t, filepath.Join(source, "hosts", "owner-a", "overrides", "agents", "codex", "config.toml"), "model = \"approved-candidate\"\n")
	runConfigSyncGit(t, source, "init", "-q")
	commitConfigSource(t, source, "candidate")
	loaded := loadConfigCommandContext(t, root, environment, "default")
	native, err := configsync.BuildPlan(configsync.Options{SourceRoot: source, ConfigHome: configHome, RepositoryRoot: root, OperatorHome: home, Environment: environmentMap(environment), FileSettings: config.SyncableFileMappings(loaded), Adopt: true})
	if err != nil {
		t.Fatal(err)
	}
	contexts, err := native.CandidateConfigs()
	if err != nil {
		t.Fatal(err)
	}
	fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{loaded.Context.IncusProject + "/" + loaded.Context.YardInstanceName: {Name: loaded.Context.YardInstanceName, Project: loaded.Context.IncusProject, Status: "Running"}}}
	appendMismatchedHashSteps(t, fake, contexts[0], "0")
	applier := &recordingConfigApplier{}
	prepared := configExactPlan(t, fixture.New(configExactOptions(environment, fake, applier)), loaded, []string{"sync", source, "--adopt", "--apply"})
	consumer, named := false, false
	for _, step := range prepared.Plan.Steps {
		if step.ID == "config.apply.default" {
			consumer = true
			if step.Decision != domain.StepConditional || len(step.DependsOn) != 1 || step.DependsOn[0] != "config.sync.manifest" {
				t.Fatal("consumer missing bounded conditional source dependency")
			}
		}
		if step.ID == "config.apply.demo" {
			named = true
			if step.Decision != domain.StepSkip {
				t.Fatal("absent named candidate unexpectedly requires materialization")
			}
		}
	}
	if !consumer || !named {
		t.Fatal("candidate consumer target set missing from initial exact plan")
	}
	if _, err := os.Stat(filepath.Join(configHome, config.GitSettingsRelativePath, "yards", "demo", "config.env")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("planning published candidate registration")
	}
	writeConfigCommandFile(t, filepath.Join(source, "hosts", "owner-a", "yards", "another", "config.env"), "SSH_PORT=2392\n")
	commitConfigSource(t, source, "unapproved target")
	if _, err := prepared.Execute(context.Background(), nil, io.Discard); !errors.Is(err, domain.ErrPlanStale) {
		t.Fatalf("candidate target expansion was not stale: %v", err)
	}
	if len(applier.yards) != 0 {
		t.Fatal("unapproved candidate target expansion materialized settings")
	}
	if _, err := os.Stat(configsync.HostIDPath(configHome)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("stale candidate published owner identity")
	}
}

func TestConfigExactScalarRejectsInvalidProspectiveScopeBeforeConsent(t *testing.T) {
	for _, action := range []string{"set", "unset"} {
		t.Run(action, func(t *testing.T) {
			fixture := newFixture(t, withCheckoutConfig())
			root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
			target := filepath.Join(configHome, "config.env")
			initial := "HOST_BASE=/srv/retained\nRESTRICTED_DISK_PATHS=/srv/retained\n"
			writeConfigCommandFile(t, target, initial)
			loaded := loadConfigCommandContext(t, root, environment, "default")
			arguments := []string{action, "HOST_BASE"}
			if action == "set" {
				arguments = append(arguments, "/srv/invalid")
			}
			arguments = append(arguments, "--scope", "host")
			program := fixture.New(configExactOptions(environment, nil, nil))
			definition, _ := program.manifest.Lookup("config")
			prepared, err := admitPreparedFixture(program).prepareCommand(context.Background(), prepareCommandRequest{Loaded: loaded, Definition: definition, Arguments: arguments})
			if prepared != nil {
				_ = prepared.Close()
			}
			var diagnostic settings.ProspectiveError
			if !errors.As(err, &diagnostic) || !strings.Contains(diagnostic.Unwrap().Error(), "HOST_BASE must equal") {
				t.Fatalf("invalid prospective scope accepted: %v", err)
			}
			content, err := os.ReadFile(target)
			if err != nil || string(content) != initial {
				t.Fatalf("invalid draft persisted: %s, %v", content, err)
			}
		})
	}
}

func TestConfigExactScalarRejectsChangedDependencyBeforeWrite(t *testing.T) {
	for _, change := range []string{"bytes", "same bytes inode", "mode", "new registration", "invalid neighbor"} {
		t.Run(change, func(t *testing.T) {
			fixture := newFixture(t, withCheckoutConfig())
			root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
			dependency := filepath.Join(configHome, "overrides/shared/config.env")
			writeConfigCommandFile(t, dependency, "E2E_VM_SLOT_COUNT=2\n")
			loaded := loadConfigCommandContext(t, root, environment, "default")
			prepared := configExactPlan(t, fixture.New(configExactOptions(environment, nil, nil)), loaded, []string{"set", "SSH_PORT", "2390", "--scope", "host"})
			switch change {
			case "bytes":
				writeConfigCommandFile(t, dependency, "E2E_VM_SLOT_COUNT=3\n")
			case "same bytes inode":
				replacement := filepath.Join(configHome, "replacement.env")
				writeConfigCommandFile(t, replacement, "E2E_VM_SLOT_COUNT=2\n")
				if err := os.Rename(replacement, dependency); err != nil {
					t.Fatal(err)
				}
			case "mode":
				if err := os.Chmod(dependency, 0o640); err != nil {
					t.Fatal(err)
				}
			case "new registration":
				writeConfigCommandFile(t, filepath.Join(configHome, "yards/new/config.env"), "SSH_PORT=2391\n")
			case "invalid neighbor":
				writeConfigCommandFile(t, filepath.Join(configHome, "yards/new/config.env"), "YARD_PROFILES=one\nENVIRONMENT_PROFILES=two\n")
			}
			if _, err := prepared.Execute(context.Background(), nil, io.Discard); !errors.Is(err, domain.ErrPlanStale) {
				t.Fatalf("dependency drift accepted: %v", err)
			}
			content, err := os.ReadFile(filepath.Join(configHome, "config.env"))
			if err != nil || len(content) != 0 {
				t.Fatalf("stale plan changed target: %s, %v", content, err)
			}
		})
	}
}

// Several inputs change while the operator decides: the first broken check is
// the one reported, and nothing is written.
func TestConfigAuthoringOrdersRefusalsAfterConfirmation(t *testing.T) {
	const transaction, dependency, target = "transaction", "dependency", "target"
	for _, test := range []struct {
		changes []string
		want    string
	}{
		{[]string{transaction, dependency, target}, "interrupted"},
		{[]string{dependency, target}, "configuration dependencies changed after confirmation"},
		{[]string{target}, "persistent configuration changed after confirmation"},
	} {
		for _, action := range []string{"set", "import"} {
			t.Run(action+" "+strings.Join(test.changes, "+"), func(t *testing.T) {
				fixture := newFixture(t, withCheckoutConfig())
				paths := map[string]string{
					transaction: filepath.Join(fixture.ConfigHome, ".sync/transaction.json"),
					dependency:  filepath.Join(fixture.ConfigHome, "overrides/shared/config.env"),
					target:      filepath.Join(fixture.ConfigHome, "config.env"),
				}
				contents := map[string]string{transaction: "{}\n", dependency: "E2E_VM_SLOT_COUNT=3\n", target: "SSH_PORT=2400\n"}
				arguments := []string{"config", "set", "SSH_PORT", "2390", "--scope", "host"}
				if action == "import" {
					paths[target] = filepath.Join(fixture.ConfigHome, "overrides/host/agents/codex/config.toml")
					contents[target] = "model = \"concurrent\"\n"
					writeConfigCommandFile(t, paths[target], "model = \"before\"\n")
					source := filepath.Join(testkit.TempDir(t), "config.toml")
					writeConfigCommandFile(t, source, "model = \"approved\"\n")
					arguments = []string{"config", "import", "AGENT_codex_CONFIG", source, "--scope", "host"}
				}
				writeConfigCommandFile(t, paths[dependency], "E2E_VM_SLOT_COUNT=2\n")
				before, _ := os.ReadFile(paths[target])
				prompt := &callbackPrompt{callback: func() {
					for _, change := range test.changes {
						writeConfigCommandFile(t, paths[change], contents[change])
					}
				}}
				var stderr strings.Builder
				program := fixture.New(Options{Arguments: arguments, Prompt: prompt, Stdout: io.Discard, Stderr: &stderr})
				if code := program.Run(context.Background()); code != 1 || !strings.Contains(stderr.String(), test.want) || len(prompt.requests) != 1 {
					t.Errorf("code=%d prompts=%d stderr=%s", code, len(prompt.requests), &stderr)
				}
				want := string(before)
				if slices.Contains(test.changes, target) {
					want = contents[target]
				}
				if content, _ := os.ReadFile(paths[target]); string(content) != want {
					t.Errorf("the refused change wrote %q", content)
				}
			})
		}
	}
}

func TestConfigExactSharedScalarValidatesRegisteredNeighbor(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	writeConfigCommandFile(t, filepath.Join(configHome, "yards/neighbor/config.env"), "HOST_BASE=/srv/a\nRESTRICTED_DISK_PATHS=/srv/b\n")
	loaded := loadConfigCommandContext(t, root, environment, "default")
	program := fixture.New(configExactOptions(environment, nil, nil))
	definition, _ := program.manifest.Lookup("config")
	prepared, err := admitPreparedFixture(program).prepareCommand(context.Background(), prepareCommandRequest{Loaded: loaded, Definition: definition, Arguments: []string{"set", "E2E_VM_SLOT_COUNT", "3", "--scope", "shared"}})
	if prepared != nil {
		_ = prepared.Close()
	}
	var diagnostic settings.ProspectiveError
	if !errors.As(err, &diagnostic) || !strings.Contains(diagnostic.Unwrap().Error(), "neighbor") {
		t.Fatalf("invalid registered neighbor accepted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(configHome, "overrides/shared/config.env")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid draft persisted: %v", err)
	}
}

func TestConfigExactUnsetKeepsEmptyRegistration(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	loaded := loadConfigCommandContext(t, root, environment, "default")
	legacy := filepath.Join(filepath.Dir(loaded.Context.Paths.ConfigDir), "private/yards/named.env")
	writeConfigCommandFile(t, legacy, "SSH_PORT=2290\n")
	target := filepath.Join(configHome, "yards/named/config.env")
	writeConfigCommandFile(t, target, "SSH_PORT=2390\n")
	loaded = loadConfigCommandContext(t, root, environment, "named")
	prepared := configExactPlan(t, fixture.New(configExactOptions(environment, nil, nil)), loaded, []string{"unset", "SSH_PORT", "--scope", "yard"})
	if _, err := prepared.Execute(context.Background(), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	if content, err := os.ReadFile(target); err != nil || len(content) != 0 {
		t.Fatalf("unset registration = %q, %v", content, err)
	}
	if actual := loadConfigCommandContext(t, root, environment, "named").Context.SSHPort; actual == 2290 || actual == 2390 {
		t.Fatalf("unset kept the old port or selected the fallback registration: %d", actual)
	}
}

func TestConfigExactHostScalarIgnoresCheckoutOverlay(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, home, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	host := filepath.Join(home, "config.env")
	if err := os.Remove(host); err != nil {
		t.Fatal(err)
	}
	private := filepath.Join(environmentValue(environment, "SUBYARD_CONFIG_DIR"), "..", "private", "config.env")
	const initial = "GIT_USER_EMAIL=$IGNORED_CHECKOUT_SETTING\n"
	writeConfigCommandFile(t, private, initial, 0o640)
	program := fixture.New(configExactOptions(environment, nil, nil))
	loaded := loadConfigCommandContext(t, root, environment, "default")
	prepared := configExactPlan(t, program, loaded, []string{"set", "GIT_USER_NAME", "Jane", "--scope", "host"})
	if _, err := prepared.Execute(context.Background(), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := string(mustReadConfigFixture(t, host)); got != "GIT_USER_NAME='Jane'\n" {
		t.Fatalf("host settings = %q", got)
	}
	loaded = loadConfigCommandContext(t, root, environment, "default")
	prepared = configExactPlan(t, program, loaded, []string{"set", "GIT_USER_NAME", "Jane", "GIT_USER_EMAIL", "next@example.invalid", "--scope", "host"})
	if _, err := prepared.Execute(context.Background(), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	loaded = loadConfigCommandContext(t, root, environment, "default")
	if loaded.Environment["GIT_USER_EMAIL"] != "next@example.invalid" {
		t.Fatal("canonical host settings were not loaded")
	}
	if got := string(mustReadConfigFixture(t, private)); got != initial {
		t.Fatalf("checkout overlay settings changed: %q", got)
	}
}

func TestConfigProspectiveRefusesFlatRegistrationArrivingAfterTargetSelection(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, home, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	writeConfigCommandFile(t, filepath.Join(home, config.GitSettingsRelativePath, "yards/named/config.env"), "")
	loaded := loadConfigCommandContext(t, root, environment, "named")
	path, err := settings.ScalarPath(loaded, config.ScopeYard)
	if err != nil || path != filepath.Join(home, "yards/named/config.env") {
		t.Fatalf("selected target = %s, %v", path, err)
	}
	flat := filepath.Join(home, "yards/named.env")
	writeConfigCommandFile(t, flat, "GIT_USER_EMAIL=flat@example.invalid\n")
	program := fixture.New(configExactOptions(environment, nil, nil))
	plan, err := program.settingsService().PrepareProspective(loaded, settings.Request{Action: "set", Scope: config.ScopeYard}, path,
		config.PersistentFileSnapshot{Exists: true, Content: []byte("GIT_USER_NAME='Jane'\n")})
	if plan != nil {
		plan.Close()
	}
	var conflict *config.SettingsFileConflict
	if !errors.Is(err, domain.ErrPlanStale) || !errors.As(err, &conflict) || conflict.First != path || conflict.Second != flat {
		t.Fatalf("conflicting draft accepted: %v", err)
	}
}

func TestConfigProspectiveCollectsExpansionAndDependencyRefusals(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, home, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	writeConfigCommandFile(t, filepath.Join(home, "yards/alpha/config.env"), "GIT_USER_EMAIL=$GIT_USER_NAME\n")
	writeConfigCommandFile(t, filepath.Join(home, "yards/beta/config.env"), "GIT_USER_NAME=Jane\n", 0o620)
	// Another hard link keeps the writable file from being repaired.
	if err := os.Link(filepath.Join(home, "yards/beta/config.env"), filepath.Join(home, "beta-alias")); err != nil {
		t.Fatal(err)
	}
	loaded := loadConfigCommandContext(t, root, environment, "default")
	program := fixture.New(configExactOptions(environment, nil, nil))
	plan, err := program.settingsService().PrepareProspective(loaded, settings.Request{Action: "set", Scope: config.ScopeHost}, filepath.Join(home, "config.env"),
		config.PersistentFileSnapshot{Exists: true, Content: []byte("GIT_USER_NAME='Jane'\n")})
	if plan != nil {
		plan.Close()
	}
	message := config.Diagnose(home, err).Message("invalid configuration")
	if !strings.Contains(message, "yards/alpha/config.env:1: GIT_USER_EMAIL") ||
		!strings.Contains(message, "yards/beta/config.env") || !strings.Contains(message, "group/world writable") {
		t.Fatalf("expected both configuration refusals: %s", message)
	}
}

func TestConfigExactScalarRewritesLegacyProfileAliasWithoutConflict(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	target := filepath.Join(configHome, "yards/named/config.env")
	writeConfigCommandFile(t, target, "# retained\nYARD_PROFILES=alpha\nSSH_PORT=2290\n", 0o640)
	for _, name := range []string{"alpha", "beta"} {
		if err := os.MkdirAll(filepath.Join(root, "config", "profiles", name), 0o700); err != nil {
			t.Fatal(err)
		}
		writeConfigCommandFile(t, filepath.Join(root, "config", "profiles", name, "profile.conf"), "", 0o644)
	}
	loaded := loadConfigCommandContext(t, root, environment, "named")
	prepared := configExactPlan(t, fixture.New(configExactOptions(environment, nil, nil)), loaded, []string{"set", "ENVIRONMENT_PROFILES", "beta", "--scope", "yard"})
	if _, err := prepared.Execute(context.Background(), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(target)
	if err != nil || string(content) != "# retained\nENVIRONMENT_PROFILES='beta'\nSSH_PORT=2290\n" {
		t.Fatalf("canonical rewrite: %s, %v", content, err)
	}
	if got := loadConfigCommandContext(t, root, environment, "named").Environment["ENVIRONMENT_PROFILES"]; got != "beta" {
		t.Fatalf("loaded profiles = %s", got)
	}
	info, err := os.Stat(target)
	if err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("mode: %v, %v", info, err)
	}
}

func TestConfigExactScalarValidatesProspectiveProfileCompatibility(t *testing.T) {
	fixture := newFixture(t)
	root, environment := fixture.Root, fixture.Environment
	configHome := environmentValue(environment, "SUBYARD_CONFIG_HOME")
	writeConfigCommandFile(t, filepath.Join(root, "config/subyard.env"), "DEV_UID=1000\nFORWARD_SSH_AGENT=0\nDEV_SUDO=no\nSHIFT_MODE=shift\nSTORAGE_PATH=$SUBYARD_HOME/storage\nHOST_BASE=/srv/subyard\nRESTRICTED_DISK_PATHS=/srv/subyard\n")
	writeConfigCommandFile(t, filepath.Join(root, "config/yards/profiles/isolated.env"), "YARD_KIND=vm\nREQUIRED_YARD_KIND=vm\nEXCLUSIVE_ENVIRONMENT_PROFILE=service\nENVIRONMENT_PROFILES=service\nALLOWS_CODING_TOOLS=false\n")
	writeConfigCommandFile(t, filepath.Join(root, "config/profiles/service/profile.conf"), "PROVISION_SCOPE=dedicated\n")
	target := filepath.Join(configHome, "yards/named/config.env")
	writeConfigCommandFile(t, target, "YARD_TEMPLATE=isolated\n")
	loaded := loadConfigCommandContext(t, root, environment, "named")
	program := fixture.New(configExactOptions(environment, nil, nil))
	valid := &preparedCommand{lifecycle: &appoperation.Lifecycle{}, CLI: admitPreparedFixture(program), Loaded: loaded}
	err := valid.prepareConfigScalar(context.Background(), "set", []string{"SSH_PORT", "2390", "--scope", "yard"})
	_ = valid.Close()
	if err != nil {
		t.Fatalf("valid profile-compatible draft rejected: %v", err)
	}
	for _, arguments := range [][]string{{"ENVIRONMENT_PROFILES", "another"}, {"YARD_KIND", "container"}} {
		prepared := &preparedCommand{lifecycle: &appoperation.Lifecycle{}, CLI: admitPreparedFixture(program), Loaded: loaded}
		err := prepared.prepareConfigScalar(context.Background(), "set", append(arguments, "--scope", "yard"))
		_ = prepared.Close()
		if err == nil {
			t.Fatalf("incompatible draft accepted: %v", arguments)
		}
	}
	if content, err := os.ReadFile(target); err != nil || string(content) != "YARD_TEMPLATE=isolated\n" {
		t.Fatalf("invalid draft persisted: %s, %v", content, err)
	}
}

func TestConfigExactScalarCreatesAbsentConfigurationRoot(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	loaded := loadConfigCommandContext(t, root, environment, "default")
	if err := os.Remove(filepath.Join(configHome, "config.env")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(configHome); err != nil {
		t.Fatal(err)
	}
	prepared := configExactPlan(t, fixture.New(configExactOptions(environment, nil, nil)), loaded, []string{"set", "SSH_PORT", "2390", "--scope", "host"})
	if _, err := prepared.Execute(context.Background(), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	if actual := loadConfigCommandContext(t, root, environment, "default").Context.SSHPort; actual != 2390 {
		t.Fatalf("port = %d", actual)
	}
}

func TestConfigProspectiveRejectsFailedDependencySnapshot(t *testing.T) {
	fixture := newFixture(t)
	root, environment := fixture.Root, fixture.Environment
	configHome := environmentValue(environment, "SUBYARD_CONFIG_HOME")
	target := filepath.Join(configHome, "config.env")
	writeConfigCommandFile(t, target, "SSH_PORT=2290\n")
	dependency := filepath.Join(testkit.TempDir(t), "ports.env")
	if err := os.Rename(filepath.Join(root, "config/ports.env"), dependency); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dependency, filepath.Join(root, "config/ports.env")); err != nil {
		t.Fatal(err)
	}
	// The scalar loader can read this source, but the retained dependency
	// snapshot must refuse a symbolic link instead of discarding its error.
	loaded := loadConfigCommandContext(t, root, environment, "default")
	program := fixture.New(configExactOptions(environment, nil, nil))
	plan, err := program.settingsService().PrepareProspective(loaded,
		settings.Request{Scope: config.ScopeHost}, target,
		config.PersistentFileSnapshot{Exists: true, Content: []byte("SSH_PORT=2390\n")})
	if plan != nil {
		plan.Close()
	}
	cause := errors.Unwrap(err)
	if cause == nil || !strings.Contains(cause.Error(), "source is not a regular file") {
		t.Fatalf("failed dependency snapshot accepted: %v (cause: %v)", err, cause)
	}
	if content, err := os.ReadFile(target); err != nil || string(content) != "SSH_PORT=2290\n" {
		t.Fatalf("rejected draft changed target: %v", err)
	}
}

func TestConfigProspectiveExternalReadInputsDoNotRequireWriterPermissions(t *testing.T) {
	for _, change := range []string{"unchanged", "large unchanged", "bytes", "mode", "same bytes inode"} {
		t.Run(change, func(t *testing.T) {
			fixture := newFixture(t, withCheckoutConfig())
			root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
			asset := filepath.Join(testkit.TempDir(t), "codex.toml")
			content := "# external configuration\n"
			if change == "large unchanged" {
				content = "# " + strings.Repeat("x", 9<<20) + "\n"
			}
			writeConfigCommandFile(t, asset, content, 0o666)
			target := filepath.Join(configHome, "config.env")
			initial := "AGENT_codex_CONFIG='" + asset + "'\n"
			writeConfigCommandFile(t, target, initial)
			loaded := loadConfigCommandContext(t, root, environment, "default")
			prepared := configExactPlan(t, fixture.New(configExactOptions(environment, nil, nil)), loaded, []string{"set", "SSH_PORT", "2390", "--scope", "host"})
			switch change {
			case "bytes":
				writeConfigCommandFile(t, asset, "# changed external configuration\n", 0o666)
			case "mode":
				if err := os.Chmod(asset, 0o644); err != nil {
					t.Fatal(err)
				}
			case "same bytes inode":
				replacement := asset + ".replacement"
				writeConfigCommandFile(t, replacement, "# external configuration\n", 0o666)
				if err := os.Rename(replacement, asset); err != nil {
					t.Fatal(err)
				}
			}
			_, err := prepared.Execute(context.Background(), nil, io.Discard)
			if strings.HasSuffix(change, "unchanged") {
				if err != nil || loadConfigCommandContext(t, root, environment, "default").Context.SSHPort != 2390 {
					t.Fatalf("valid external reader input rejected: %v", err)
				}
			} else {
				if !errors.Is(err, domain.ErrPlanStale) {
					t.Fatalf("external dependency drift accepted: %v", err)
				}
				if content, err := os.ReadFile(target); err != nil || string(content) != initial {
					t.Fatalf("stale plan changed target: %v", err)
				}
			}
		})
	}
}

func TestConfigProspectiveDiagnosticsDoNotDiscloseInvalidNeighborValue(t *testing.T) {
	for _, surface := range []string{"text host", "text shared", "RPC host", "RPC shared"} {
		t.Run(surface, func(t *testing.T) {
			fixture := newFixture(t, withCheckoutConfig())
			root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
			const marker = "SECRET_MARKER"
			writeConfigCommandFile(t, filepath.Join(configHome, "yards/neighbor/config.env"), "YARD_TEMPLATE="+marker+"\n")
			loaded := loadConfigCommandContext(t, root, environment, "default")
			arguments := []string{"set", "SSH_PORT", "2390", "--scope", "host", "--yes"}
			if strings.HasSuffix(surface, "shared") {
				arguments = []string{"set", "E2E_VM_SLOT_COUNT", "3", "--scope", "shared", "--yes"}
			}
			var stdout, stderr bytes.Buffer
			program := fixture.New(Options{Arguments: append([]string{"config"}, arguments...), Stdout: &stdout, Stderr: &stderr})
			if strings.HasPrefix(surface, "RPC") {
				handler := &rpcHandler{cli: program, loaded: loaded}
				defer handler.closePlans()
				params, _ := json.Marshal(map[string]any{"command": "config", "arguments": arguments, "exact": true, "stepSchema": 1})
				_, err := handler.Handle(context.Background(), rpc.Call{Method: "operation.plan", OperationID: "safe-config", Params: params}, nil)
				if err == nil {
					t.Fatal("invalid neighbor accepted")
				}
				if !strings.Contains(err.Error(), "prospective configuration:") {
					t.Fatalf("RPC rejection did not validate the prospective scope: %v", err)
				}
				wire, marshalErr := json.Marshal(err)
				if marshalErr != nil || strings.Contains(string(wire), marker) || strings.Contains(err.Error(), marker) {
					t.Fatal("RPC diagnostic disclosed invalid source value")
				}
			} else {
				if code := program.Run(context.Background()); code == 0 {
					t.Fatal("invalid neighbor accepted")
				}
				if !strings.Contains(stderr.String(), "prospective configuration:") {
					t.Fatalf("text rejection did not validate the prospective scope: %s", stderr.String())
				}
			}
			if strings.Contains(stdout.String()+stderr.String(), marker) {
				t.Fatal("text diagnostic disclosed invalid source value")
			}
			if content, err := os.ReadFile(filepath.Join(configHome, "config.env")); err != nil || len(content) != 0 {
				t.Fatalf("invalid draft changed host target: %v", err)
			}
			if _, err := os.Stat(filepath.Join(configHome, "overrides/shared/config.env")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("invalid draft changed shared target: %v", err)
			}
		})
	}
}

func TestConfigProspectiveBindsValidatedPackageInputs(t *testing.T) {
	for _, input := range []string{"comment-only template", "owner service", "runtime handler", "guest handler", "credential stop handler", "resource handler", "integration declaration", "integration provision", "integration lifecycle handler", "integration source"} {
		for _, change := range []string{"bytes", "mode", "same bytes inode"} {
			t.Run(input+"/"+change, func(t *testing.T) {
				fixture := newFixture(t)
				root, environment := fixture.Root, fixture.Environment
				configHome := environmentValue(environment, "SUBYARD_CONFIG_HOME")
				writeConfigCommandFile(t, filepath.Join(root, "config/subyard.env"), "DEV_UID=1000\nFORWARD_SSH_AGENT=0\nDEV_SUDO=no\nSHIFT_MODE=shift\nSTORAGE_PATH=$SUBYARD_HOME/storage\nHOST_BASE=/srv/subyard\nRESTRICTED_DISK_PATHS=/srv/subyard\n")
				target := filepath.Join(configHome, "yards/named/config.env")
				initial := "SSH_PORT=2290\n"
				dependency := filepath.Join(root, "config/profiles/sample/handler.sh")
				content := "#!/bin/sh\n"
				mode := os.FileMode(0o700)
				declaration := `{"schema_version":1}`
				switch input {
				case "comment-only template":
					dependency = filepath.Join(root, "config/yards/profiles/empty.env")
					content, mode = "# no scalar assignments\n", 0o600
					initial += "YARD_TEMPLATE=empty\n"
				case "owner service":
					declaration = `{"schema_version":1,"owner_service":"handler.sh"}`
				case "runtime handler":
					declaration = `{"schema_version":1,"runtime":{"activation_id":"sample-runtime","handler":"handler.sh"}}`
				case "guest handler":
					declaration = `{"schema_version":1,"guest_environment":{"handler":"handler.sh"}}`
				case "credential stop handler":
					declaration = `{"schema_version":1,"consumers":[{"id":"sample","zone":"global","path":"sample/key","format":"file","stop_handler":"handler.sh"}]}`
				case "resource handler":
					initial += "ENVIRONMENT_PROFILES=sample\n"
					writeConfigCommandFile(t, filepath.Join(root, "config/profiles/sample/resources/relay.res"), "COMMAND=relay\nHANDLER=handler.sh\nTITLE='Sample relay'\nACTION='up up public-ingress-change reversible'\nACTION='down down public-ingress-change reversible'\nBRINGUP=up\nSHUTDOWN=down\n")
				case "integration declaration", "integration provision", "integration lifecycle handler", "integration source":
					packageRoot := filepath.Join(root, "config/agents/sample")
					dependency = filepath.Join(packageRoot, "handler.sh")
					integration := `{"schema_version":1}`
					switch input {
					case "integration declaration":
						dependency = filepath.Join(packageRoot, "integration.json")
						content, mode = integration, 0o600
					case "integration provision":
						integration = `{"schema_version":1,"provision":"handler.sh"}`
					case "integration lifecycle handler":
						integration = `{"schema_version":1,"lifecycle":{"handler":"handler.sh"}}`
					case "integration source":
						integration = `{"schema_version":1,"lifecycle":{"handler":"handler.sh","source_files":["source.txt"]}}`
						writeConfigCommandFile(t, dependency, content, mode)
						dependency = filepath.Join(packageRoot, "source.txt")
						content, mode = "source\n", 0o600
					}
					writeConfigCommandFile(t, filepath.Join(packageRoot, "integration.json"), integration)
				}
				writeConfigCommandFile(t, filepath.Join(root, "config/profiles/sample/profile.json"), declaration)
				writeConfigCommandFile(t, dependency, content, mode)
				writeConfigCommandFile(t, target, initial)
				loaded := loadConfigCommandContext(t, root, environment, "named")
				prepared := &preparedCommand{lifecycle: &appoperation.Lifecycle{}, CLI: admitPreparedFixture(fixture.New(configExactOptions(environment, nil, nil))), Loaded: loaded}
				t.Cleanup(func() { _ = prepared.Close() })
				if err := prepared.prepareConfigScalar(context.Background(), "set", []string{"SSH_PORT", "2390", "--scope", "yard"}); err != nil {
					t.Fatal(errors.Unwrap(err))
				}
				if change == "bytes" {
					writeConfigCommandFile(t, dependency, content+"\n", mode)
				} else if change == "mode" {
					if err := os.Chmod(dependency, mode|0o040); err != nil {
						t.Fatal(err)
					}
				} else {
					replacement := dependency + ".replacement"
					writeConfigCommandFile(t, replacement, content, mode)
					if err := os.Rename(replacement, dependency); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := prepared.execute(context.Background(), nil, io.Discard); !errors.Is(err, domain.ErrPlanStale) {
					t.Fatalf("validated package input drift accepted: %v", err)
				}
				if content, err := os.ReadFile(target); err != nil || string(content) != initial {
					t.Fatalf("stale package input changed target: %v", err)
				}
			})
		}
	}
}

func TestConfigProspectiveSelectedProfileThroughConfigAlias(t *testing.T) {
	fixture := newFixture(t)
	root, environment := fixture.Root, fixture.Environment
	configHome := environmentValue(environment, "SUBYARD_CONFIG_HOME")
	writeConfigCommandFile(t, filepath.Join(root, "config/profiles/sample/profile.conf"), "PROFILE_NAME=sample\n")
	target := filepath.Join(configHome, "yards/named/config.env")
	writeConfigCommandFile(t, target, "SSH_PORT=2290\nENVIRONMENT_PROFILES=sample\n")
	alias := filepath.Join(testkit.TempDir(t), "config")
	if err := os.Symlink(filepath.Join(root, "config"), alias); err != nil {
		t.Fatal(err)
	}
	environment = append(environment, "SUBYARD_CONFIG_DIR="+alias)
	loaded := loadConfigCommandContext(t, root, environment, "named")
	if loaded.Environment["ENVIRONMENT_PROFILES"] != "sample" {
		t.Fatal("selected profile lost through alias")
	}
	prepared := &preparedCommand{lifecycle: &appoperation.Lifecycle{}, CLI: admitPreparedFixture(fixture.New(configExactOptions(environment, nil, nil))), Loaded: loaded}
	t.Cleanup(func() { _ = prepared.Close() })
	if err := prepared.prepareConfigScalar(context.Background(), "set", []string{"SSH_PORT", "2390", "--scope", "yard"}); err != nil {
		t.Fatal(err)
	}
	if _, err := prepared.execute(context.Background(), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	fresh := loadConfigCommandContext(t, root, environment, "named")
	if fresh.Environment["ENVIRONMENT_PROFILES"] != "sample" {
		t.Fatal("prospective alias lost selected profile")
	}
	values, err := config.ReadAssignments(target)
	if err != nil || values["SSH_PORT"] != "2390" {
		t.Fatalf("prospective scoped update=%v err=%v", values, err)
	}
}

func TestConfigProspectiveOverridesCannotMaskPersistentProfileConstraints(t *testing.T) {
	fixture := newFixture(t, withWorkingDir(""))
	root, environment := fixture.Root, fixture.Environment
	home := filepath.Join(root, "state")
	for _, directory := range []string{home, filepath.Join(root, "config", "profiles", "fixture")} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeCLIFile(t, filepath.Join(root, "config", "profiles", "fixture", "profile.conf"), "PROVISION_SCOPE=dedicated\n", 0o600)
	path := filepath.Join(home, "config.env")
	before := "ENVIRONMENT_PROFILES='fixture'\nSSH_PORT='2398'\n"
	testkit.WriteFile(t, path, []byte(before), 0o600)
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{Environment: append(environment, "ENVIRONMENT_PROFILES="), Stdout: &stdout, Stderr: &stderr})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatalf("ordinary supplied context should load: %v", err)
	}
	if code := admitPreparedFixture(program).runConfigAuthoring(context.Background(), loaded, "set", []string{"SSH_PORT", "2444", "--scope", "host", "--local"}, true); code == 0 {
		t.Fatal("command override masked invalid persistent profile selection")
	}
	content, err := os.ReadFile(path)
	if err != nil || string(content) != before {
		t.Fatal("invalid persistent draft was written")
	}
	// Profile names are safe refusal metadata; assigned values are not rendered.
	if output := stderr.String(); !strings.Contains(output, `profile "fixture" requires its dedicated named-yard preset`) || strings.Contains(output, "2444") || strings.Contains(output, "2398") {
		t.Fatalf("schema diagnostic lacks the refusal or exposes a value: %s", output)
	}
}

func TestConfigProspectiveContextDefaultsCannotMaskPersistentPaths(t *testing.T) {
	fixture := newFixture(t, withWorkingDir(""))
	root := fixture.Root
	path := filepath.Join(root, "state", "config.env")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	before := "HOST_BASE='/'\nRESTRICTED_DISK_PATHS='/'\nSSH_PORT='2398'\n"
	writeCLIFile(t, path, before, 0o600)
	var stderr bytes.Buffer
	program := fixture.New(Options{Stderr: &stderr})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatalf("ordinary overridden context: %v", err)
	}
	if code := admitPreparedFixture(program).runConfigAuthoring(context.Background(), loaded, "set", []string{"SSH_PORT", "2444", "--scope", "host", "--local"}, true); code == 0 {
		t.Fatal("execution context defaults masked unsafe persistent host paths")
	}
	content, err := os.ReadFile(path)
	if err != nil || string(content) != before {
		t.Fatal("invalid scoped configuration was written")
	}
}

// Ignored profile-only assignments refuse neither config apply of any target,
// including the additional targets of --all-local, nor RPC authoring. RPC
// config unset removes one through ordinary exact authoring.
func TestConfigApplyAndRPCAuthoringIgnoreProfileOnlyAssignments(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome, environment := fixture.Root, fixture.ConfigHome, fixture.Environment
	other := filepath.Join(configHome, "yards", "other", "config.env")
	writeConfigCommandFile(t, other, "YARD_DEVICES=fuse\n")
	loaded := loadConfigCommandContext(t, root, environment, "default")
	program := fixture.New(configExactOptions(environment, nil, &recordingConfigApplier{}))
	targets, err := program.settingsService().LocalTargets(loaded, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) < 2 || !slices.ContainsFunc(targets, func(target settings.Target) bool { return len(target.Loaded.IgnoredAssignments()) == 1 }) {
		t.Fatalf("--all-local fixture lacks the target with an ignored assignment: %d", len(targets))
	}
	if _, err := program.settingsService().PrepareApply(context.Background(), targets, nil); err != nil {
		t.Fatalf("--all-local apply refused an ignored assignment: %v", err)
	}

	var stderr bytes.Buffer
	program = fixture.New(Options{Stdout: io.Discard, Stderr: &stderr})
	host := filepath.Join(configHome, "config.env")
	writeConfigCommandFile(t, host, "YARD_CAPS=nesting\n")
	execute := func(id, call string) {
		t.Helper()
		handler := &rpcHandler{cli: program, loaded: loadConfigCommandContext(t, root, environment, "default")}
		defer handler.closePlans()
		value, err := handler.Handle(context.Background(), rpc.Call{Method: "operation.plan", OperationID: id, Params: json.RawMessage(call)}, nil)
		if err != nil {
			t.Fatalf("RPC plan %s refused: %v", id, err)
		}
		params, _ := json.Marshal(map[string]any{"confirmed": true, "digest": value.(appoperation.ExactPlan).Digest})
		if _, err := handler.Handle(context.Background(), rpc.Call{Method: "operation.execute", OperationID: id, Params: params}, nil); err != nil {
			t.Fatalf("RPC execute %s refused: %v", id, err)
		}
	}
	execute("ignored-set", `{"command":"config","arguments":["set","SSH_PORT","2390","--scope","host"],"exact":true}`)
	if after, err := os.ReadFile(host); err != nil || string(after) != "YARD_CAPS=nesting\nSSH_PORT='2390'\n" {
		t.Fatalf("RPC config set of another key: %q %v", after, err)
	}
	execute("ignored-unset", `{"command":"config","arguments":["unset","YARD_CAPS","--scope","host"],"exact":true}`)
	if after, err := os.ReadFile(host); err != nil || string(after) != "SSH_PORT='2390'\n" {
		t.Fatalf("RPC config unset left %q: %v", after, err)
	}
}

func TestConfigCommandsReportEveryRoleRefusalWithoutValues(t *testing.T) {
	fixture := newFixture(t)
	root, environment := fixture.Root, fixture.Environment
	configHome := environmentValue(environment, "SUBYARD_CONFIG_HOME")
	registry, err := os.ReadFile(filepath.Join(repositoryRoot(t), "config", "commands.registry"))
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := os.ReadFile(filepath.Join(root, "config", "commands.registry"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(registry), "\n") {
		if strings.HasPrefix(line, "config|") {
			manifest = append(manifest, []byte(line+"\n")...)
		}
	}
	writeConfigCommandFile(t, filepath.Join(root, "config", "commands.registry"), string(manifest))
	writeConfigCommandFile(t, filepath.Join(root, "config/yards/profiles/restricted.env"), "REQUIRED_YARD_KIND=vm\nEXCLUSIVE_ENVIRONMENT_PROFILE=service\nALLOWS_HOST_ACCESS=false\nALLOWS_CODING_TOOLS=false\n")
	writeConfigCommandFile(t, filepath.Join(root, "config/profiles/service/profile.conf"), "PROVISION_SCOPE=dedicated\n")
	writeConfigCommandFile(t, filepath.Join(root, "config/profiles/route/profile.conf"), "REQUIRES_HOST_ACCESS=1\n")
	writeConfigCommandFile(t, filepath.Join(configHome, "yards/valid/config.env"), "YARD_TEMPLATE=restricted\nYARD_KIND=vm\nENVIRONMENT_PROFILES=service\n")
	writeConfigCommandFile(t, filepath.Join(configHome, "yards/broken/config.env"), "YARD_TEMPLATE=restricted\nENVIRONMENT_PROFILES='service route'\nHOST_LINKS=.sentinel:/srv/SENTINEL\n")
	permits, route, kind := `selected yard role permits only environment profile "service"`, `profile "route" requires host access`, "selected yard role requires YARD_KIND=vm"
	run := func(extra []string, arguments ...string) (int, string) {
		var stdout, stderr bytes.Buffer
		program := fixture.New(Options{Arguments: arguments, Environment: append(slices.Clone(environment), extra...), Stdout: &stdout, Stderr: &stderr})
		return program.Run(context.Background()), stdout.String() + stderr.String()
	}
	for _, test := range []struct {
		code      int
		arguments []string
		want      []string
		extra     []string
	}{
		{2, []string{"-Y", "broken", "config", "show"}, []string{"yard broken, config inspection: ", permits, route, kind, "selected yard role forbids non-empty HOST_LINKS", "yard: Next: deselect"}, nil},
		{1, []string{"-Y", "broken", "config", "validate"}, []string{"yard broken: prospective configuration: ", permits, route, kind, "\nRetry: deselect"}, nil},
		{1, []string{"-Y", "broken", "config", "validate", "--json"}, []string{`"diagnostic":"prospective configuration: profile \"route\" requires host access`, kind, `"retry":"deselect`}, nil},
		{1, []string{"-Y", "valid", "config", "set", "ENVIRONMENT_PROFILES", "service route", "--scope", "yard", "--yes"}, []string{"prospective configuration: ", permits, route, "yard: Next: deselect"}, nil},
		{2, []string{"-Y", "valid", "config", "set", "YARD_TEMPLATE", "sentinel-canary-value", "--scope", "yard", "--yes"}, []string{"unknown YARD_TEMPLATE", "yard: Next: set YARD_TEMPLATE"}, nil},
		{2, []string{"config", "show"}, []string{"selected yard, config inspection: invalid yard name", "yard: Next: "}, []string{"SUBYARD_YARD=SENTINEL_CANARY"}},
		{2, []string{"config", "show"}, []string{"selected yard, config inspection: invalid yard name"}, []string{"SUBYARD_YARD=bad\x1bname"}},
		{1, []string{"config", "validate", "--json"}, []string{`"diagnostic":"local configuration root is unavailable: SUBYARD_CONFIG_HOME must be absolute"`, `"retry":"set SUBYARD_CONFIG_HOME`}, []string{"SUBYARD_CONFIG_HOME=relative"}},
	} {
		code, output := run(test.extra, test.arguments...)
		if code != test.code || strings.Contains(strings.ToUpper(output), "SENTINEL") || strings.Contains(output, "\x1b") || strings.Contains(output, "invalid or unavailable") {
			t.Fatalf("%v: code=%d output=%s", test.arguments, code, output)
		}
		for _, expected := range test.want {
			if !strings.Contains(output, expected) {
				t.Errorf("%v lacks %q: %s", test.arguments, expected, output)
			}
		}
	}
}

func TestConfigPreparationFailuresKeepTheirOwnDiagnostics(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	environment := fixture.Environment
	var stderr bytes.Buffer
	program := fixture.New(Options{Stdout: io.Discard, Stderr: &stderr})
	definition, _ := program.manifest.Lookup("config")
	command, _ := domain.ConfigCommandName("sample")
	action, _ := domain.ConfigCommandName("stop")
	setting, _ := domain.ConfigSettingName("ENVIRONMENT_PROFILES")
	for _, test := range []struct {
		err  error
		want []string
	}{
		{domain.NewConfigRefusal(domain.ConfigResourceIngressEnabled, command, action, setting), []string{
			"prepare config: run sample stop before changing ENVIRONMENT_PROFILES; its public ingress or runtime is still enabled", "Next: run that resource shutdown"}},
		{domain.ErrPlanStale, []string{"prepare config: operation plan is stale"}},
		{context.Canceled, []string{"prepare config: context canceled"}},
		{settings.Usage(domain.SettingRefusal(domain.ConfigSettingNumeric, "DEV_UID")), []string{"prepare config: DEV_UID must be numeric", "Next: set the named setting"}},
	} {
		stderr.Reset()
		program.reportPreparationError(definition, test.err)
		for _, want := range test.want {
			if !strings.Contains(stderr.String(), want) {
				t.Errorf("%v: output lacks %q: %s", test.err, want, stderr.String())
			}
		}
		if strings.Contains(stderr.String(), "invalid or unavailable") {
			t.Errorf("%v rendered as an invalid input: %s", test.err, stderr.String())
		}
	}
	// Next steps belong to config commands only; other operations keep their own guidance.
	other, _ := program.manifest.Lookup("init")
	stderr.Reset()
	program.reportPreparationError(other, domain.NewConfigRefusal(domain.ConfigBlockStorageRequiresSize))
	if strings.Contains(stderr.String(), "Next:") {
		t.Fatalf("a non-config command printed a config next step: %s", stderr.String())
	}
	stderr.Reset()
	invalid := fixture.New(Options{Arguments: []string{"config", "set", "SSH_PORT", "nope", "--scope", "host", "--yes"}, Stdout: io.Discard, Stderr: &stderr})
	if code := invalid.Run(context.Background()); code == 0 || !strings.Contains(stderr.String(), "SSH_PORT") || !strings.Contains(stderr.String(), "Next: use a supported value for the named setting") || strings.Contains(stderr.String(), "nope") {
		t.Fatalf("invalid scalar lacks a next step: code=%d %s", code, stderr.String())
	}
	for _, test := range []struct {
		arguments, environment []string
		want, refuse           string
	}{
		// A load refusal for another command prints its reason without config next steps.
		{[]string{"status"}, []string{"SUBYARD_CONFIG_HOME=relative"}, "SUBYARD_CONFIG_HOME must be absolute", "Next:"},
		// Each source refusal under a requested setting keeps its next step.
		{[]string{"config", "set", "NO_SUCH_FIELD", "x", "SSH_PORT", "2223", "--scope", "host", "--git"}, nil, "Next: use a supported value for the named setting", ""},
	} {
		stderr.Reset()
		command := fixture.New(Options{Arguments: test.arguments, Environment: append(slices.Clone(environment), test.environment...), Stdout: io.Discard, Stderr: &stderr})
		if code := command.Run(context.Background()); code == 0 || !strings.Contains(stderr.String(), test.want) || test.refuse != "" && strings.Contains(stderr.String(), test.refuse) {
			t.Errorf("%v: code=%d %s", test.arguments, code, stderr.String())
		}
	}
	stderr.Reset()
	retired := fixture.New(Options{Arguments: []string{"config", "set", "CODING_TOOL_INTEGRATIONS", "aiobserver", "--scope", "host", "--yes"}, Stdout: io.Discard, Stderr: &stderr})
	if code := retired.Run(context.Background()); code == 0 || !strings.Contains(stderr.String(), "integration aiobserver is retired and can no longer be selected") ||
		!strings.Contains(stderr.String(), "Next: remove the retired integration") || strings.Contains(stderr.String(), "unknown integration") {
		t.Fatalf("retired integration refusal: code=%d %s", code, stderr.String())
	}
}

func TestInventoryQueriesRenderSiblingLoadRefusalsWithoutValues(t *testing.T) {
	for _, assignment := range []string{"YARD_TEMPLATE=s3cr3tvalue\n", "CODING_TOOL_INTEGRATIONS='s3cr3tvalue bad,name'\n", "export s3cr3tvalue\n", "SSH_PORT='s3cr3tvalue\n", "SSH_PORT=$(s3cr3tvalue)\n"} {
		fixture := newFixture(t, withCheckoutConfig())
		configHome := fixture.ConfigHome
		writeConfigCommandFile(t, filepath.Join(configHome, "yards", "sibling", "config.env"), assignment)
		for _, query := range []string{"status", "yards", "list"} {
			var stdout, stderr bytes.Buffer
			incus := lifecycleIncus()
			program := fixture.New(Options{Arguments: []string{query}, Stdout: &stdout, Stderr: &stderr, Incus: incus, Executor: incus})
			program.Run(context.Background())
			output := stdout.String() + stderr.String()
			// The root cause is reported once, not again by the legacy route listing.
			if strings.Contains(output, "s3cr3tvalue") || strings.Contains(output, configHome) || !strings.Contains(output, `load yard "sibling": `) || strings.Contains(output, "load legacy remote routes") {
				t.Errorf("%s with %q: %s", query, strings.TrimSpace(assignment), output)
			}
		}
	}
}

func TestConfigSetLocalBatchValidatesBeforeWriting(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, configHome := fixture.Root, fixture.ConfigHome
	environment := withPreparedYardTemplate(t, fixture)
	target := filepath.Join(configHome, "yards", "default", "config.env")
	writeConfigCommandFile(t, target, "# keep this comment\nYARD_TEMPLATE=no-tools\n", 0o640)
	run := func(wantCode int, arguments ...string) string {
		t.Helper()
		var stderr bytes.Buffer
		program := fixture.New(Options{Arguments: append([]string{"config", "set"}, arguments...), Environment: environment, Stdout: io.Discard, Stderr: &stderr})
		if code := program.Run(context.Background()); code != wantCode {
			t.Fatalf("exit = %d, want %d: %s", code, wantCode, &stderr)
		}
		return stderr.String()
	}

	run(0, "YARD_TEMPLATE", "", "CODING_TOOL_INTEGRATIONS", "codex", "--scope", "yard", "--yes")
	want := "# keep this comment\nYARD_TEMPLATE=''\nCODING_TOOL_INTEGRATIONS='codex'\n"
	assertFile := func() {
		t.Helper()
		if content, err := os.ReadFile(target); err != nil || string(content) != want {
			t.Fatalf("local settings = %q, want %q: %v", content, want, err)
		}
		if info, err := os.Stat(target); err != nil || info.Mode().Perm() != 0o640 {
			t.Fatalf("local settings permissions: %v, %v", info, err)
		}
	}
	assertFile()

	output := run(1, "YARD_TEMPLATE", "no-tools", "CODING_TOOL_INTEGRATIONS", "codex", "SSH_PORT", "2390", "--scope", "yard", "--local", "--yes")
	if !strings.Contains(output, "yard role forbids non-empty CODING_TOOL_INTEGRATIONS") {
		t.Fatalf("combined configuration refusal: %s", output)
	}
	assertFile()

	output = run(2, "UNKNOWN_SETTING", "1", "SSH_PORT", "2390", "SSH_PORT", "invalid", "--scope", "yard", "--local", "--yes")
	for _, refusal := range []string{"UNKNOWN_SETTING", "SSH_PORT and SSH_PORT assign the same setting", "SSH_PORT (scalar settings): invalid port value"} {
		if !strings.Contains(output, refusal) {
			t.Fatalf("missing %q: %s", refusal, output)
		}
	}
	assertFile()

	run(0, "CODING_TOOL_INTEGRATIONS", "testhelper", "AGENT_testhelper_COMMAND", "testhelper", "--scope", "yard", "--yes")
	if loaded := loadConfigCommandContext(t, root, environment, "default"); !slices.Equal(loaded.Integrations.Effective, []string{"testhelper"}) {
		t.Fatalf("custom integration selection = %v", loaded.Integrations.Effective)
	}

	run(0, "GIT_USER_NAME", "O'Connor", "SSH_PORT", "2390", "--scope", "yard", "--yes")
	if loaded := loadConfigCommandContext(t, root, environment, "default"); loaded.Environment["GIT_USER_NAME"] != "O'Connor" || loaded.Environment["SSH_PORT"] != "2390" {
		t.Fatalf("local batch did not round-trip both values")
	}

	want = `GIT_USER_EMAIL="${GIT_USER_NAME:=original}@example.invalid"` + "\n"
	writeConfigCommandFile(t, target, want, 0o640)
	output = run(2, "GIT_USER_EMAIL", "new@example.invalid", "SSH_PORT", "2390", "--scope", "yard", "--yes")
	if !strings.Contains(output, "config.env:1: GIT_USER_EMAIL") || !strings.Contains(output, "only literal values") {
		t.Fatalf("dynamic record refusal: %s", output)
	}
	assertFile()
}

func withPreparedYardTemplate(t *testing.T, fixture *cliFixture) []string {
	t.Helper()
	// The synthetic template helper replaces this empty directory with its own config tree.
	configDir := filepath.Join(filepath.Dir(fixture.Home), "source", "config")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	environment := append(withoutCommandSetting(fixture.Environment, "SUBYARD_CONFIG_DIR"), "SUBYARD_CONFIG_DIR="+configDir)
	withSyntheticYardTemplate(t, fixture.Root, environment)
	return environment
}

func TestConfigSetLocalBatchRefusals(t *testing.T) {
	const (
		unknownTemplate = "unknown YARD_TEMPLATE"
		duplicate       = `duplicate agent "codex"`
		unknown         = "unknown integration"
		invalidPort     = "SSH_PORT (scalar settings): invalid port value"
		invalidName     = "CODING_TOOL_INTEGRATIONS (scalar settings): invalid name value"
		role            = "yard role forbids non-empty CODING_TOOL_INTEGRATIONS"
		portCollision   = "WEB_PREVIEW_HOST_PORT collides with SSH_PORT"
		storageConflict = "HOST_BASE must equal RESTRICTED_DISK_PATHS"
		manifestSchema  = "unsupported configuration sync manifest schema"
		unknownSetting  = "UNKNOWN_SETTING: configuration (scalar settings): unknown setting"
		hardLinks       = "target has hard links"
		interrupted     = "an interrupted configuration transaction requires recovery"
		retiredSetting  = "setting is retired and can no longer be set"
		unavailable     = "an input is invalid or unavailable"
		invalidDepends  = "AGENT_blocked_DEPENDS (scalar settings): invalid name value"
	)
	const branchMetadata = "AGENT_relay_COMMAND=relay\nAGENT_blocked_COMMAND=blocked\nAGENT_loop_COMMAND=loop\n"
	longName := "AGENT_" + strings.Repeat("a", 120) + "_COMMAND"
	for _, test := range []struct {
		name, yardConfig, scope                  string
		assignments                              []string
		code                                     int
		refusals                                 []string
		manifest, link, pending                  bool
		namedConfig                              string
		hostLink, badSibling, dedicated, retired bool
		hostConfig, otherConfig                  string
		forbidden                                []string
	}{
		{name: "unprintable duplicate", scope: "yard",
			assignments: []string{longName, "foo", longName, "foo"}, code: 2,
			refusals: []string{"multiple arguments assign the same setting"}, forbidden: []string{longName}},
		{name: "retired singleton", scope: "yard", retired: true,
			assignments: []string{"AGENT_old_COMMAND", "foo"}, code: 2, refusals: []string{retiredSetting}},
		{name: "retired batch pair", scope: "yard", retired: true,
			assignments: []string{"AGENT_old_COMMAND", "foo", "SSH_PORT", "2390"}, code: 2, refusals: []string{retiredSetting}},
		{name: "alias ambiguity", scope: "yard",
			assignments: []string{"AGENTS", "codex", "CODING_TOOL_INTEGRATIONS", "claude"}, code: 2,
			refusals: []string{"AGENTS: configuration (scalar settings): unknown setting", "AGENTS and CODING_TOOL_INTEGRATIONS assign the same setting"}},
		{name: "bad pair and dependency refusal", scope: "yard", hostLink: true,
			assignments: []string{"GIT_USER_NAME", "", "UNKNOWN_SETTING", "1"}, code: 2, refusals: []string{unknownSetting, hardLinks}},
		{name: "sibling discovery failure and default collision", scope: "host", namedConfig: "# sibling\n", badSibling: true,
			assignments: []string{"SSH_PORT", "2390", "WEB_PREVIEW_HOST_PORT", "2390"}, code: 1, refusals: []string{portCollision, "yard reset ownership marker is malformed or has unsafe permissions"}},
		{name: "malformed profile and known profile placement", scope: "yard", dedicated: true,
			assignments: []string{"ENVIRONMENT_PROFILES", "fixture bad,name", "SSH_PORT", "2390"}, code: 2,
			refusals: []string{"invalid name value", `profile "fixture" requires its dedicated named-yard preset`}, forbidden: []string{"bad,name"}},
		{name: "unknown integration and known integration dependency", scope: "yard",
			assignments: []string{"CODING_TOOL_INTEGRATIONS", "relay absent", "AGENT_relay_DEPENDS", "relay"}, code: 1,
			refusals: []string{unknown, unavailable}, forbidden: []string{"relay", "absent"}},
		{name: "malformed integration and known integration dependency", scope: "yard",
			assignments: []string{"CODING_TOOL_INTEGRATIONS", "relay bad,name", "AGENT_relay_DEPENDS", "relay"}, code: 2,
			refusals: []string{invalidName, unknown, unavailable}, forbidden: []string{"relay", "bad,name"}},
		{name: "explicit integration cycle beside unavailable dependency", scope: "yard", yardConfig: branchMetadata,
			assignments: []string{"CODING_TOOL_INTEGRATIONS", "relay", "AGENT_relay_DEPENDS", "blocked loop", "AGENT_blocked_DEPENDS", "bad,name", "AGENT_loop_DEPENDS", "relay"},
			code:        2, refusals: []string{invalidDepends, unavailable}, forbidden: []string{"bad,name", "agent dependency cycle"}},
		{name: "inherited integration cycle beside unavailable dependency", scope: "yard", hostConfig: "CODING_TOOL_INTEGRATIONS=relay\n" + branchMetadata,
			assignments: []string{"AGENT_relay_DEPENDS", "blocked loop", "AGENT_blocked_DEPENDS", "bad,name", "AGENT_loop_DEPENDS", "relay"},
			code:        2, refusals: []string{invalidDepends, unavailable}, forbidden: []string{"bad,name", "agent dependency cycle"}},
		{name: "singleton reports invalid affected yards", scope: "host", namedConfig: "SSH_PORT=invalid\n", otherConfig: "DEV_SUDO=invalid\n",
			assignments: []string{"GIT_USER_NAME", "new"}, code: 1,
			refusals: []string{"yards/named/config.env:1: SSH_PORT (local scalar settings): invalid port value", "DEV_SUDO"}},

		{name: "masked integration", yardConfig: "CODING_TOOL_INTEGRATIONS=codex\n", scope: "host",
			assignments: []string{"CODING_TOOL_INTEGRATIONS", "missing-one", "SSH_PORT", "2390"}, code: 1, refusals: []string{unknown}},
		{name: "masked custom metadata is resolved for each yard", yardConfig: "CODING_TOOL_INTEGRATIONS=codex\nAGENT_testhelper_COMMAND=testhelper\n",
			namedConfig: "CODING_TOOL_INTEGRATIONS=codex\n", scope: "host",
			assignments: []string{"CODING_TOOL_INTEGRATIONS", "testhelper", "SSH_PORT", "2390"}, code: 1, refusals: []string{unknown}},
		{name: "role and invalid port", yardConfig: "YARD_TEMPLATE=no-tools\n", scope: "yard",
			assignments: []string{"CODING_TOOL_INTEGRATIONS", "codex", "SSH_PORT", "invalid"}, code: 2, refusals: []string{invalidPort, role}},
		{name: "template and invalid port", yardConfig: "CODING_TOOL_INTEGRATIONS=codex\n", scope: "yard",
			assignments: []string{"YARD_TEMPLATE", "no-tools", "SSH_PORT", "invalid"}, code: 2, refusals: []string{invalidPort, role}},
		{name: "template, unknown integration and invalid port", scope: "yard",
			assignments: []string{"YARD_TEMPLATE", "no-tools", "CODING_TOOL_INTEGRATIONS", "missing-one", "SSH_PORT", "invalid"}, code: 2, refusals: []string{unknown, invalidPort, role}},
		{name: "unknown template and duplicate integration", scope: "yard",
			assignments: []string{"YARD_TEMPLATE", "missing-template", "CODING_TOOL_INTEGRATIONS", "codex codex", "SSH_PORT", "invalid"}, code: 2, refusals: []string{unknownTemplate, duplicate, invalidPort}},
		{name: "unknown template and unknown integration", scope: "yard",
			assignments: []string{"CODING_TOOL_INTEGRATIONS", "missing-one", "YARD_TEMPLATE", "missing-template"}, code: 1, refusals: []string{unknown, unknownTemplate}},
		{name: "unknown template with an existing restrictive role", yardConfig: "YARD_TEMPLATE=no-tools\n", scope: "yard",
			assignments: []string{"YARD_TEMPLATE", "missing-template", "CODING_TOOL_INTEGRATIONS", "codex codex missing-one", "SSH_PORT", "invalid"}, code: 2, refusals: []string{unknownTemplate, duplicate, unknown, invalidPort}},
		{name: "role, duplicate and unknown integration and invalid port", scope: "yard",
			assignments: []string{"YARD_TEMPLATE", "no-tools", "CODING_TOOL_INTEGRATIONS", "codex codex missing-one", "SSH_PORT", "invalid"}, code: 2, refusals: []string{duplicate, unknown, invalidPort, role}},
		{name: "role, duplicate integration and port collision", scope: "yard",
			assignments: []string{"YARD_TEMPLATE", "no-tools", "CODING_TOOL_INTEGRATIONS", "codex codex", "SSH_PORT", "2390", "WEB_PREVIEW_HOST_PORT", "2390"}, code: 1, refusals: []string{duplicate, portCollision, role}},
		{name: "context conflict and port collision", scope: "yard",
			assignments: []string{"HOST_BASE", "/var/lib/subyard-validation-fixture", "SSH_PORT", "2390", "WEB_PREVIEW_HOST_PORT", "2390"}, code: 1, refusals: []string{storageConflict, portCollision}},
		{name: "malformed selection keeps nonempty role input", yardConfig: "YARD_TEMPLATE=no-tools\n", scope: "yard",
			assignments: []string{"CODING_TOOL_INTEGRATIONS", "claude,codex", "SSH_PORT", "2390"}, code: 2, refusals: []string{invalidName, unknown, role}},
		{name: "unsupported manifest with every assignment refused", scope: "host", manifest: true,
			assignments: []string{"SSH_PORT", "invalid", "UNKNOWN_SETTING", "1"}, code: 2, refusals: []string{manifestSchema, invalidPort, unknownSetting}},
		{name: "invalid port makes its old value unavailable", yardConfig: "SSH_PORT=2390\n", scope: "yard",
			assignments: []string{"SSH_PORT", "invalid", "WEB_PREVIEW_HOST_PORT", "2390"}, code: 2, refusals: []string{invalidPort}},
		{name: "unsafe target and unknown setting", scope: "yard", link: true,
			assignments: []string{"SSH_PORT", "2390", "UNKNOWN_SETTING", "1"}, code: 2, refusals: []string{hardLinks, unknownSetting}},
		{name: "both storage and target refused before assignments", scope: "yard", manifest: true, link: true,
			assignments: []string{"SSH_PORT", "invalid", "UNKNOWN_SETTING", "1"}, code: 2, refusals: []string{manifestSchema, hardLinks, invalidPort, unknownSetting}},
		{name: "pending transaction and unsupported manifest", scope: "yard", pending: true, manifest: true,
			assignments: []string{"SSH_PORT", "invalid", "UNKNOWN_SETTING", "1"}, code: 2, refusals: []string{interrupted, manifestSchema, invalidPort, unknownSetting}},
		{name: "operational refusal alone exits one", scope: "host", manifest: true,
			assignments: []string{"SSH_PORT", "2390", "WEB_PREVIEW_HOST_PORT", "2490"}, code: 1, refusals: []string{manifestSchema}},
		{name: "singleton checks manifest first", scope: "host", manifest: true,
			assignments: []string{"SSH_PORT", "invalid"}, code: 1, refusals: []string{manifestSchema}},
		{name: "singleton rejects port with writable storage", scope: "host",
			assignments: []string{"SSH_PORT", "invalid"}, code: 2, refusals: []string{invalidPort}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newFixture(t, withCheckoutConfig())
			home, configHome := fixture.Home, fixture.ConfigHome
			if test.retired {
				fixture.Write("config/retired-components.json",
					`{"schema_version":1,"components":[{"kind":"integration","id":"old","settings":["AGENT_old_COMMAND"]}]}`)
			}
			environment := withPreparedYardTemplate(t, fixture)
			source := filepath.Join(filepath.Dir(home), "source")
			if test.dedicated {
				writeConfigCommandFile(t, filepath.Join(source, "config", "profiles", "fixture", "profile.conf"), "PROVISION_SCOPE=dedicated\n")
			}
			yardPath := filepath.Join(configHome, "yards", "default", "config.env")
			writeConfigCommandFile(t, yardPath, test.yardConfig)
			files := map[string]string{filepath.Join(configHome, "config.env"): "", yardPath: test.yardConfig}
			if test.hostConfig != "" {
				path := filepath.Join(configHome, "config.env")
				writeConfigCommandFile(t, path, test.hostConfig)
				files[path] = test.hostConfig
			}
			if test.namedConfig != "" {
				path := filepath.Join(configHome, "yards", "named", "config.env")
				writeConfigCommandFile(t, path, test.namedConfig)
				files[path] = test.namedConfig
			}
			if test.badSibling {
				path := config.YardResetMarkerPath(configHome, "named")
				writeConfigCommandFile(t, path, "malformed\n")
				files[path] = "malformed\n"
			}
			if test.otherConfig != "" {
				path := filepath.Join(configHome, "yards", "other", "config.env")
				writeConfigCommandFile(t, path, test.otherConfig)
				files[path] = test.otherConfig
			}
			if test.hostLink {
				path := filepath.Join(configHome, "host-link.env")
				if err := os.Link(filepath.Join(configHome, "config.env"), path); err != nil {
					t.Fatal(err)
				}
				files[path] = ""
			}

			if test.manifest {
				path, content := filepath.Join(configHome, ".sync", "manifest.json"), `{"schemaVersion":3}`
				writeConfigCommandFile(t, path, content)
				files[path] = content
			}
			if test.pending {
				path, content := filepath.Join(configHome, ".sync", "transaction.json"), "{}\n"
				writeConfigCommandFile(t, path, content)
				files[path] = content
			}
			if test.link {
				link := filepath.Join(filepath.Dir(yardPath), "hardlink.env")
				if err := os.Link(yardPath, link); err != nil {
					t.Fatal(err)
				}
				files[link] = test.yardConfig
			}
			var stderr bytes.Buffer
			arguments := append([]string{"config", "set"}, test.assignments...)
			arguments = append(arguments, "--scope", test.scope, "--yes")
			program := fixture.New(Options{Arguments: arguments, Environment: environment, Stdout: io.Discard, Stderr: &stderr})
			if code := program.Run(context.Background()); code != test.code {
				t.Errorf("exit = %d, want %d: %s", code, test.code, &stderr)
			}
			output := stderr.String()
			for _, forbidden := range append(test.forbidden, configHome) {
				if strings.Contains(output, forbidden) {
					t.Errorf("unexpected diagnostic detail %q: %s", forbidden, output)
				}
			}
			if strings.Contains(output, "missing-template") || strings.Contains(output, "missing-one") || strings.Contains(output, "claude,codex") {
				t.Errorf("refusal disclosed an input value: %s", output)
			}
			if strings.Contains(output, `YARD_TEMPLATE in "`) {
				t.Errorf("a refused assignment was reported as file content: %s", output)
			}
			remaining := output
			for _, refusal := range test.refusals {
				_, rest, found := strings.Cut(remaining, refusal)
				if !found || strings.Count(output, refusal) != 1 {
					t.Errorf("want one %q in order %v: %s", refusal, test.refusals, output)
				}
				remaining = rest
			}
			for _, refusal := range []string{unknownTemplate, duplicate, unknown, invalidPort, invalidName, role, portCollision, storageConflict, manifestSchema, unknownSetting, hardLinks, interrupted} {
				if !slices.Contains(test.refusals, refusal) && strings.Contains(output, refusal) {
					t.Errorf("unexpected %q: %s", refusal, output)
				}
			}
			for path, want := range files {
				if content, err := os.ReadFile(path); err != nil || string(content) != want {
					t.Errorf("rejected set changed settings at %s: %v", path, err)
				}
			}
		})
	}
}

func TestConfigSetReportsEveryRefusalAndFixedRootDiagnostics(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	configHome, environment := fixture.ConfigHome, fixture.Environment
	writeConfigCommandFile(t, filepath.Join(configHome, "yards", "tv", "config.env"), "YARD_TEMPLATE=test-vms\n")
	run := func(extra []string, arguments ...string) string {
		t.Helper()
		var stderr bytes.Buffer
		program := fixture.New(Options{Arguments: arguments, Environment: append(slices.Clone(environment), extra...), Stdout: io.Discard, Stderr: &stderr})
		if code := program.Run(context.Background()); code == 0 {
			t.Fatalf("%v succeeded: %s", arguments, stderr.String())
		}
		return stderr.String()
	}
	for _, test := range []struct {
		extra, arguments, want []string
	}{
		// A: a retired and an unknown integration in one exact write.
		{nil, []string{"config", "set", "CODING_TOOL_INTEGRATIONS", "aiobserver missing-one", "--scope", "host", "--yes"},
			[]string{"integration aiobserver is retired and can no longer be selected", "unknown integration"}},
		// B: the yard role and an unknown integration together.
		{nil, []string{"-Y", "tv", "config", "set", "CODING_TOOL_INTEGRATIONS", "missing-one", "--scope", "yard", "--yes"},
			[]string{"yard role forbids non-empty CODING_TOOL_INTEGRATIONS", "unknown integration"}},
		// A syntax refusal does not hide the role or retired refusals.
		{nil, []string{"-Y", "tv", "config", "set", "CODING_TOOL_INTEGRATIONS", "claude,codex", "--scope", "yard", "--yes"},
			[]string{"invalid name value", "yard role forbids non-empty CODING_TOOL_INTEGRATIONS"}},
		{nil, []string{"config", "set", "CODING_TOOL_INTEGRATIONS", "aiobserver Bad!", "--scope", "host", "--yes"},
			[]string{"invalid name value", "integration aiobserver is retired and can no longer be selected"}},
		{[]string{"SUBYARD_CONFIG_HOME=relative"}, []string{"config", "set", "SSH_PORT", "2390", "--scope", "host", "--yes"},
			[]string{"SUBYARD_CONFIG_HOME must be absolute", "Next: set SUBYARD_CONFIG_HOME"}},
	} {
		output := run(test.extra, test.arguments...)
		for _, want := range test.want {
			if !strings.Contains(output, want) || strings.Contains(output, "missing-one") || strings.Contains(output, "Bad!") || strings.Count(output, "unknown integration") > 1 {
				t.Errorf("%v lacks %q or names an unknown request: %s", test.arguments, want, output)
			}
		}
	}
	writeConfigCommandFile(t, filepath.Join(configHome, ".sync", "manifest.json"), `{"schemaVersion":3}`)
	if output := run(nil, "config", "set", "SSH_PORT", "2390", "--scope", "host", "--yes"); !strings.Contains(output, "unsupported configuration sync manifest schema") || !strings.Contains(output, "Next: use a Subyard release") {
		t.Fatalf("unsupported manifest diagnostic: %s", output)
	}
}

func TestDeveloperIdentityGateRendersLoadRefusalsWithoutValues(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	configHome := fixture.ConfigHome
	writeConfigCommandFile(t, filepath.Join(configHome, "yards", "idy", "config.env"), "YARD_TEMPLATE=s3cr3tvalue\n")
	digest := strings.Repeat("a", 64)
	marker, err := json.Marshal(config.DeveloperIdentityMarker{Schema: 1, Yard: "idy", Inputs: digest, Identity: digest, Release: digest})
	if err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, config.DeveloperIdentityMarkerPath(configHome, "idy"), marker, 0o600)
	var stderr bytes.Buffer
	program := fixture.New(Options{Arguments: []string{"-Y", "idy", "init"}, Stdout: io.Discard, Stderr: &stderr})
	if code := program.Run(context.Background()); code == 0 || strings.Contains(stderr.String(), "s3cr3tvalue") || strings.Contains(stderr.String(), configHome) ||
		!strings.Contains(stderr.String(), `developer identity: load yard "idy": unknown YARD_TEMPLATE`) {
		t.Fatalf("identity gate load refusal: code=%d %s", code, stderr.String())
	}
}

// syncUnreadableExecutor answers each consumer yard's guest files: drifted
// until the applier refreshed that yard, and hermes with an unreadable first
// raw file.
type syncUnreadableExecutor struct {
	applier *recordingConfigApplier
	yards   map[string]string // instance -> yard
	desired map[string]string // instance/destination -> desired sha256
}

func (executor syncUnreadableExecutor) Exec(_ context.Context, _, instance string, request ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
	applied := slices.Contains(executor.applier.yards, executor.yards[instance])
	if !testkit.IsGuestTokenObservation(request.Command) {
		return ports.InstanceExecResult{Stdout: []byte(fmt.Sprintf(`{"converged":%t,"fingerprint":%q,"raw":"absent"}`, applied, strings.Repeat("0", 64)))}, nil
	}
	files := []map[string]string{}
	for index, destination := range request.Command[6:] {
		token := "sha256:" + strings.Repeat("0", 64)
		if digest, ok := executor.desired[instance+"/"+destination]; ok && applied {
			token = "sha256:" + digest
		}
		if executor.yards[instance] == "hermes" && index == 0 {
			token = guestconfig.TokenUnreadable
		}
		files = append(files, map[string]string{"destination": destination, "token": token})
	}
	payload, _ := json.Marshal(map[string]any{"files": files})
	return ports.InstanceExecResult{Stdout: payload}, nil
}

// One consumer's unreadable file refuses that yard alone: the sync publishes
// its candidate and refreshes the other consumer, then reports the refused
// yard with its file and next step.
func TestConfigSyncApplyRefusesOnlyTheConsumerWithAnUnreadableFile(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	root, home, configHome, environment := fixture.Root, fixture.Home, fixture.ConfigHome, fixture.Environment
	environment = append(environment, "SUBYARD_HOST_ID=owner-a")
	source := filepath.Join(testkit.TempDir(t), "source")
	writeConfigCommandFile(t, filepath.Join(source, "subyard-config.json"), "{\"schemaVersion\":1}\n")
	writeConfigCommandFile(t, filepath.Join(source, "hosts", "owner-a", "yards", "hermes", "config.env"), "SSH_PORT=2391\n")
	writeConfigCommandFile(t, filepath.Join(source, "hosts", "owner-a", "overrides", "agents", "codex", "config.toml"), "model = \"approved-candidate\"\n")
	runConfigSyncGit(t, source, "init", "-q")
	commitConfigSource(t, source, "candidate")
	loaded := loadConfigCommandContext(t, root, environment, "default")
	native, err := configsync.BuildPlan(configsync.Options{SourceRoot: source, ConfigHome: configHome, RepositoryRoot: root, OperatorHome: home, Environment: environmentMap(environment), FileSettings: config.SyncableFileMappings(loaded), Adopt: true})
	if err != nil {
		t.Fatal(err)
	}
	contexts, err := native.CandidateConfigs()
	if err != nil {
		t.Fatal(err)
	}
	fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{}}
	applier := &recordingConfigApplier{}
	executor := syncUnreadableExecutor{applier: applier, yards: map[string]string{}, desired: map[string]string{}}
	for _, candidate := range contexts {
		instance := candidate.Context.YardInstanceName
		fake.Instances[candidate.Context.IncusProject+"/"+instance] = ports.InstanceInfo{Name: instance, Project: candidate.Context.IncusProject, Status: "Running"}
		executor.yards[instance] = candidate.Context.YardName
		materialization, _, _, err := settings.DesiredMaterialization(settings.Target{Name: candidate.Context.YardName, Loaded: candidate}, true, candidate.ProspectiveFiles.ReadAsset)
		if err != nil {
			t.Fatal(err)
		}
		for _, asset := range materialization.Assets {
			executor.desired[instance+"/"+asset.Destination] = asset.DesiredHash
		}
	}
	if !slices.Contains(slices.Collect(maps.Values(executor.yards)), "hermes") {
		t.Fatalf("hermes is not a candidate consumer: %v", executor.yards)
	}
	program := fixture.New(configExactOptions(environment, fake, applier))
	program.options.Executor = executor
	prepared := configExactPlan(t, program, loaded, []string{"sync", source, "--adopt", "--apply"})
	var output bytes.Buffer
	_, err = prepared.Execute(context.Background(), nil, &output)
	if err == nil || !strings.Contains(err.Error(), "yard hermes") || !strings.Contains(err.Error(), "is not a readable regular file") ||
		!strings.Contains(err.Error(), "then run yard -Y hermes config apply") {
		t.Fatalf("hermes refusal: %v\n%s", err, &output)
	}
	if !slices.Equal(applier.yards, []string{"default"}) {
		t.Fatalf("refreshed yards %v, want only default", applier.yards)
	}
	if _, err := os.Stat(configsync.HostIDPath(configHome)); err != nil {
		t.Fatalf("the candidate was not published: %v", err)
	}
}
