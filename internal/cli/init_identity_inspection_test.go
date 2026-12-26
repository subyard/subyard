package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/teardown"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

func TestAppliedIdentityHintPublishesVerifiedIdentityAfterRecreation(t *testing.T) {
	fixture := newFixture(t, withWorkingDir(""))
	for _, name := range []string{"transition.py", "subids.py", "accounts.py"} {
		body, err := os.ReadFile(filepath.Join("../../config/identity", name))
		if err != nil {
			t.Fatal(err)
		}
		fixture.Write(filepath.Join("config/identity", name), string(body))
	}
	native := &testkit.Incus{Instances: map[string]ports.InstanceInfo{}}
	cli := fixture.New(Options{Incus: native, Executor: native})
	loaded, err := cli.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	old := config.AppliedIdentityHint{Schema: 1, Yard: loaded.Context.YardName, UUID: "11111111-1111-1111-1111-111111111111", Source: strings.Repeat("a", 64), Release: strings.Repeat("b", 64), User: "previous", UID: 1001}
	if err := os.MkdirAll(loaded.Context.Paths.ConfigHome, 0700); err != nil {
		t.Fatal(err)
	}
	if err := config.PublishAppliedIdentityHint(loaded.Context.Paths.ConfigHome, old, config.PersistentFileSnapshot{}); err != nil {
		t.Fatal(err)
	}
	prepared := &preparedCommand{CLI: admitPreparedFixture(cli), Loaded: loaded}
	if handled, err := identityInspection(prepared)(context.Background(), nil); err != nil || handled {
		t.Fatal("missing native instance incorrectly blocked guarded recreation", handled, err)
	}
	key := loaded.Context.IncusProject + "/" + loaded.Context.YardInstanceName
	uuid := "22222222-2222-2222-2222-222222222222"
	native.Instances[key] = ports.InstanceInfo{Name: loaded.Context.YardInstanceName, Status: "Running", Config: map[string]string{"volatile.uuid": uuid}}
	observed := []byte(`{"installed":true,"applied_settings":{"DEV_USER":"verified-user","DEV_UID":"1001"},"selected":[]}`)
	native.ExecSteps = []testkit.IncusExecStep{{Result: ports.InstanceExecResult{Stdout: observed}}, {Result: ports.InstanceExecResult{Stdout: observed}}, {Result: ports.InstanceExecResult{Stdout: []byte(`{}`)}}}
	if err := cli.setup().PublishIdentityHint(context.Background(), loaded); err != nil {
		t.Fatal(err)
	}
	hint, _, err := config.ReadAppliedIdentityHint(loaded.Context.Paths.ConfigHome, loaded.Context.YardName)
	if err != nil || hint == nil || hint.UUID != uuid || hint.User != "verified-user" || hint.UID != 1001 || hint.User == loaded.Context.DevUser {
		t.Fatal("hint did not publish verified applied identity on recreated instance", hint, err)
	}
	if len(native.ExecCalls) != 3 {
		t.Fatal("missing native applied identity verification", len(native.ExecCalls))
	}
	probe := native.ExecCalls[2].Request
	var request map[string]any
	if json.Unmarshal(probe.Stdin, &request) != nil || request["user"] != "verified-user" || probe.Command[len(probe.Command)-1] != "applied" {
		t.Fatal("hint trusted desired settings without native verification")
	}
	if markers, err := config.PendingDeveloperIdentities(loaded.Context.Paths.ConfigHome); err != nil || len(markers) != 0 {
		t.Fatal("non-authorizing hint fenced ordinary mutations", markers, err)
	}
}

// Fresh hosts run init before Incus exists: identity inspection must leave installation to
// ordinary init, while a pending rename still refuses without its native proof.
func TestIdentityInspectionLeavesUnreachableIncusToOrdinaryInit(t *testing.T) {
	fixture := newFixture(t, withWorkingDir(""))
	unreachable := errors.New(`connect to Incus: dial unix /var/lib/incus/unix.socket: connect: no such file or directory`)
	native := &testkit.Incus{Err: unreachable}
	cli := fixture.New(Options{Incus: native, Executor: native})
	loaded, err := cli.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	prepared := &preparedCommand{CLI: admitPreparedFixture(cli), Loaded: loaded}
	check := func(name string, prepare func(context.Context, *initBootstrap) (bool, error), refuses bool) {
		t.Helper()
		handled, err := prepare(context.Background(), nil)
		if handled || refuses != (err != nil) {
			t.Fatalf("%s: handled=%v err=%v, want refusal=%v", name, handled, err, refuses)
		}
	}
	for _, configHome := range []bool{false, true} {
		if configHome {
			if err := os.MkdirAll(loaded.Context.Paths.ConfigHome, 0700); err != nil {
				t.Fatal(err)
			}
		}
		check("stopped inspection", identityInspection(prepared), false)
		check("identity init", identityRename(prepared), false)
	}
	marker := config.DeveloperIdentityMarkerPath(loaded.Context.Paths.ConfigHome, loaded.Context.YardName)
	if err := os.MkdirAll(filepath.Dir(marker), 0700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, marker, []byte(`{}`), 0600)
	check("pending stopped inspection", identityInspection(prepared), true)
	check("pending identity init", identityRename(prepared), true)
}

func TestStoppedIdentityInspectionCapturesPrivateApprovalScope(t *testing.T) {
	for _, scenario := range []string{"missing", "match", "mismatch", "recreated", "unstarted", "source", "desired", "uuid", "hint"} {
		t.Run(scenario, func(t *testing.T) {
			fixture := newFixture(t, withWorkingDir(""))
			root := fixture.Root
			dispatcher, err := os.ReadFile("../../config/projects-changed.sh")
			if err != nil {
				t.Fatal(err)
			}
			testkit.WriteFile(t, root+"/config/projects-changed.sh", dispatcher, 0755)
			native := &testkit.Incus{Instances: map[string]ports.InstanceInfo{}}
			cli := fixture.New(Options{Incus: native, Executor: native})
			loaded, err := cli.loadContext("default")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(loaded.Context.Paths.ConfigHome, 0700); err != nil {
				t.Fatal(err)
			}
			key := loaded.Context.IncusProject + "/" + loaded.Context.YardInstanceName
			uuid := "11111111-1111-1111-1111-111111111111"
			native.Instances[key] = ports.InstanceInfo{Name: loaded.Context.YardInstanceName, Status: "Stopped", Config: map[string]string{"volatile.uuid": uuid}}
			if scenario == "unstarted" || scenario == "mismatch" { // an init interrupted before the first start
				maps.Copy(native.Instances[key].Config, map[string]string{"user.subyard.managed": "true", "user.subyard.initialized": "false"})
			}
			if scenario == "mismatch" { // a copied yard has no power state either, but its init had finished
				native.Instances[key].Config["user.subyard.ever_initialized"] = "true"
			}
			runtime := cli.initPlatform(loaded, nil).(reconcileruntime.Runtime)
			source, _, err := runtime.DeveloperIdentityObservationBinding(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			release, err := identityReleaseBinding(loaded.Context.Paths.ConfigHome)
			if err != nil {
				t.Fatal(err)
			}
			hint := config.AppliedIdentityHint{Schema: 1, Yard: loaded.Context.YardName, UUID: uuid, Source: source, Release: release, User: loaded.Context.DevUser, UID: loaded.Context.DevUID}
			if scenario != "missing" {
				if scenario != "match" && scenario != "recreated" {
					hint.User = "old-developer"
				}
				if scenario == "recreated" { // a hint of the instance that teardown deleted
					hint.UUID = "22222222-2222-2222-2222-222222222222"
				}
				if err := config.PublishAppliedIdentityHint(loaded.Context.Paths.ConfigHome, hint, config.PersistentFileSnapshot{}); err != nil {
					t.Fatal(err)
				}
			}
			prepared := &preparedCommand{CLI: admitPreparedFixture(cli), Loaded: loaded}
			handled, err := identityInspection(prepared)(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "match" || scenario == "unstarted" {
				if handled {
					t.Fatal("inspection booted a yard without accounts to inspect")
				}
				return
			}
			if !handled {
				t.Fatal("stopped account inspection omitted")
			}
			if err := domain.ValidateOperationSteps(prepared.steps()); err != nil {
				t.Fatal(err)
			}
			if len(native.ExecCalls) != 0 || len(native.ConfigUpdates) != 0 || len(native.PowerUpdates) != 0 {
				t.Fatal("assessment wrote or booted guest")
			}
			switch scenario {
			case "source":
				testkit.WriteFile(t, root+"/config/projects-changed.sh", []byte("changed"), 0600)
			case "desired":
				cli.baseEnv["DEV_USER"] = "foreign"
			case "uuid":
				state := native.Instances[key]
				state.Config = map[string]string{"volatile.uuid": "22222222-2222-2222-2222-222222222222"}
				native.Instances[key] = state
			case "hint":
				_, snapshot, err := config.ReadAppliedIdentityHint(loaded.Context.Paths.ConfigHome, loaded.Context.YardName)
				if err != nil {
					t.Fatal(err)
				}
				hint.Source = strings.Repeat("e", 64)
				if err := config.PublishAppliedIdentityHint(loaded.Context.Paths.ConfigHome, hint, snapshot); err != nil {
					t.Fatal(err)
				}
			}
			_, _, err = prepared.refresh(context.Background())
			if scenario == "missing" || scenario == "mismatch" || scenario == "recreated" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil {
				t.Fatal("changed inspection scope accepted")
			}
			if len(native.ConfigUpdates) != 0 || len(native.PowerUpdates) != 0 {
				t.Fatal("stale/declined plan changed power")
			}
		})
	}
}

// The approved identity plan must already hold what its continuation does with a
// legacy record, or the continuation refuses the extra step after a guest start.
func TestIdentityPrerequisitePlansTheLegacyRecord(t *testing.T) {
	program, execution, fake := adoptionFixture(t)
	runtime := nativeRuntime(execution.platform)
	program.options.InitPlatform = nil
	uuid := "11111111-1111-1111-1111-111111111111"
	fake.Reconcile.Instance.Config["volatile.uuid"], fake.Reconcile.Instance.LocalConfig["volatile.uuid"] = uuid, uuid
	fake.Reconcile.Instance.Status = "Stopped"
	fake.Instances = map[string]ports.InstanceInfo{runtime.Yard.IncusProject + "/" + runtime.Yard.YardInstanceName: fake.Reconcile.Instance}
	prepared := &preparedCommand{CLI: program, Loaded: execution.loaded}
	if _, err := identityInspection(prepared)(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "init --adopt") {
		t.Fatal("unproven project admitted to a temporary start", err)
	}
	writeLegacyRecord(t, execution, nil)
	deferred := func() *initExecution {
		planned, _, err := program.setup().deferredInitExecution(context.Background(), execution.loaded, initArguments{}, nativeSetup(runtime), []domain.Context{runtime.Yard}, nil, true)
		requireDiagnosticNoError(t, err)
		return planned
	}
	requireDiagnosticNoError(t, program.setup().prepareYardAdoption(context.Background(), execution, initArguments{}, true))
	requireDiagnosticNoError(t, identityContinuationScope(deferred().operationSteps(), execution.operationSteps()[:1]))
	if execution.operationSteps()[0].ID != "init.adopt" || fake.writes != 0 {
		t.Fatal("registration not planned read-only")
	}
	requireDiagnosticNoError(t, fake.AdoptProject(context.Background(), "", execution.adoption.projectBefore, execution.adoption.metadata))
	if !slices.Contains(deferred().consequences(), "remove the unused legacy continuation record of this registered yard") {
		t.Fatal("plan hides the leftover record")
	}
}

type identityPreparation = func(context.Context, *initBootstrap) (bool, error)

func identityInspection(prepared *preparedCommand) identityPreparation {
	return func(ctx context.Context, bootstrap *initBootstrap) (bool, error) {
		return prepared.prepareIdentityInit(ctx, bootstrap, (*setupService).prepareIdentityInspection)
	}
}

func identityRename(prepared *preparedCommand) identityPreparation {
	return func(ctx context.Context, bootstrap *initBootstrap) (bool, error) {
		return prepared.prepareIdentityInit(ctx, bootstrap, (*setupService).prepareIdentityRename)
	}
}

// identityRenameExecutor answers the guest reads that plan a developer rename.
type identityRenameExecutor struct{ user, uid string }

func (guest identityRenameExecutor) Exec(ctx context.Context, project, instance string, request ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
	answer := func(value any) (ports.InstanceExecResult, error) {
		payload, err := json.Marshal(value)
		return ports.InstanceExecResult{Stdout: payload}, err
	}
	switch mode := request.Command[len(request.Command)-1]; {
	case request.Command[0] == "python3" && (mode == "settings" || mode == "selection"):
		return answer(map[string]any{"installed": true, "applied_settings": map[string]string{"DEV_USER": guest.user, "DEV_UID": guest.uid}})
	case mode == "pending":
		return answer(map[string]any{})
	case mode == "recover-observe":
		var asked struct{ Plan json.RawMessage }
		if err := json.Unmarshal(request.Stdin, &asked); err != nil {
			return ports.InstanceExecResult{}, err
		}
		return answer(map[string]any{"pending": true, "phase": "host-prepared", "plan": asked.Plan})
	case mode == "observe" && request.Command[0] == "python3":
		var asked struct {
			Source, Old_user, New_user string
			UID                        int
			Yard                       map[string]string
			Packages                   json.RawMessage
		}
		if err := json.Unmarshal(request.Stdin, &asked); err != nil {
			return ports.InstanceExecResult{}, err
		}
		account := func(user string) map[string]any {
			return map[string]any{"user": user, "uid": asked.UID, "gid": asked.UID, "home": "/home/" + user}
		}
		return answer(map[string]any{"fingerprint": "observed", "plan": map[string]any{"schema": 1, "yard": asked.Yard, "source": asked.Source, "old": account(asked.Old_user), "new": account(asked.New_user), "packages": asked.Packages}})
	}
	return adoptionHookExecutor{}.Exec(ctx, project, instance, request)
}

// Both identity plans bind the registration they announce: drift after planning
// refuses before the marker write or the temporary start.
func TestIdentityPlansBindTheRegistration(t *testing.T) {
	for _, plan := range []string{"stopped", "rename"} {
		t.Run(plan, func(t *testing.T) {
			program, execution, fake := adoptionFixture(t)
			yard := execution.loaded.Context
			uuid := "11111111-1111-1111-1111-111111111111"
			fake.Reconcile.Instance.Config["volatile.uuid"], fake.Reconcile.Instance.LocalConfig["volatile.uuid"] = uuid, uuid
			if plan == "stopped" {
				fake.Reconcile.Instance.Status = "Stopped"
			}
			fake.Instances = map[string]ports.InstanceInfo{yard.IncusProject + "/" + yard.YardInstanceName: fake.Reconcile.Instance}
			writeLegacyRecord(t, execution, nil)
			program.options.InitPlatform = nil
			policy, err := yardnetwork.Decode(nil)
			requireDiagnosticNoError(t, err)
			program.options.NetworkPolicy = &yardnetwork.Service{Host: &networkCLIHost{policy: policy, ready: true, instances: map[string]ports.InstanceInfo{yard.YardName: fake.Reconcile.Instance}}, Lock: testNetworkPolicyLock{}}
			program.options.Executor = identityRenameExecutor{"old-developer", strconv.Itoa(yard.DevUID)}
			prepare := func() *preparedCommand {
				prepared := &preparedCommand{CLI: admitPreparedFixture(program), Loaded: execution.loaded}
				run := identityInspection(prepared)
				if plan == "rename" {
					run = identityRename(prepared)
				}
				handled, err := run(context.Background(), nil)
				if err != nil || !handled {
					t.Fatal("identity plan omitted", handled, err)
				}
				return prepared
			}
			planned := prepare()
			if _, _, err := planned.refresh(context.Background()); err != nil {
				t.Fatal("unchanged plan refused", err)
			}
			registered := maps.Clone(fake.Reconcile.ProjectConfig)
			fake.Reconcile.ProjectConfig["user.foreign"] = "changed"
			if prepare().exactState == planned.exactState {
				t.Fatal("plan digest omits the registration")
			}
			if _, _, err := planned.refresh(context.Background()); !errors.Is(err, domain.ErrPlanStale) {
				t.Fatal("refresh accepted registration drift", err)
			}
			if _, err := planned.execute(context.Background(), nil, io.Discard); !errors.Is(err, domain.ErrPlanStale) {
				t.Fatal("execution accepted registration drift", err)
			}
			if _, err := os.Lstat(config.DeveloperIdentityMarkerPath(yard.Paths.ConfigHome, yard.YardName)); !errors.Is(err, os.ErrNotExist) || fake.writes != 0 || len(fake.PowerUpdates) != 0 || len(fake.ConfigUpdates) != 0 {
				t.Fatal("stale plan changed the yard", err)
			}
			// The same yard, now registered, still has its record to remove.
			fake.Reconcile.ProjectConfig = registered
			requireDiagnosticNoError(t, program.setup().prepareYardAdoption(context.Background(), execution, initArguments{}, true))
			requireDiagnosticNoError(t, fake.AdoptProject(context.Background(), "", execution.adoption.projectBefore, execution.adoption.metadata))
			leftover := prepare().exactState
			requireDiagnosticNoError(t, teardown.RetireLegacyRecord(yard))
			if prepare().exactState == leftover {
				t.Fatal("plan digest omits the leftover record")
			}
		})
	}
}

func TestStoppedIdentityInspectionImportsPowerBeforePhysicalStart(t *testing.T) {
	for _, desired := range []string{"running", "stopped", "legacy"} {
		t.Run(desired, func(t *testing.T) {
			yard := domain.Context{YardName: "default", IncusProject: "project", YardInstanceName: "yard", IncusBridge: "incusbr0"}
			values := map[string]string{"volatile.uuid": "11111111-1111-1111-1111-111111111111", "foreign.retained": "exact"}
			wanted := desired
			if desired == "legacy" {
				wanted = "stopped"
			} else {
				for key, value := range map[string]string{"user.subyard.managed": "true", "user.subyard.name": "default", "user.subyard.bridge": "incusbr0", "user.subyard.initialized": "true", "user.subyard.desired_power": desired, "boot.autostart": "false"} {
					values[key] = value
				}
			}
			before := ports.InstanceInfo{Name: "yard", Status: "Stopped", Config: values}
			native := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"project/yard": before}}
			power := application.PowerService{Instances: native, Config: native}
			called := false
			expected, err := startIdentityInspectionPower(context.Background(), power, yard, before, func() error {
				called = true
				current := native.Instances["project/yard"]
				if current.Config["user.subyard.desired_power"] != wanted || current.Config["foreign.retained"] != "exact" {
					t.Fatal("boot imported post-start intent or changed foreign data")
				}
				current.Status = "Running"
				native.Instances["project/yard"] = current
				return nil
			})
			if err != nil || !called {
				t.Fatal(err)
			}
			actual := native.Instances["project/yard"]
			if identityInspectionInstanceBinding(actual) != identityInspectionInstanceBinding(expected) {
				t.Fatal("power import escaped expected native envelope")
			}
			actual.Config["foreign.retained"] = "changed"
			if identityInspectionInstanceBinding(actual) == identityInspectionInstanceBinding(expected) {
				t.Fatal("foreign native change accepted after boot")
			}
		})
	}
}

// The inspection runtime is built while planning, before sudo is prepared at execution.
// Its guarded start must still receive the preparation result, or a passwordless sudo
// user falls back to an interactive sudo prompt inside the lifecycle guard.
func TestStoppedIdentityInspectionStartReceivesSudoPreauthorization(t *testing.T) {
	fixture := newFixture(t, withWorkingDir(""), withCommands("systemctl", "sudo", "scripts/lifecycle-guard.sh"))
	root := fixture.Root
	dispatcher, err := os.ReadFile("../../config/projects-changed.sh")
	if err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, root+"/config/projects-changed.sh", dispatcher, 0755)
	record := filepath.Join(root, "guard.env")
	// The guard records its arguments and the sudo preparation it received, then fails.
	fixture.Exec().
		On(testkit.Match{Tool: "systemctl", Args: []string{"is-active", "NetworkManager"}}, testkit.Reply{Stdout: "active\n"}).
		On(testkit.Match{Tool: "sudo", Args: []string{"-n", "true"}}, testkit.Reply{}).
		On(testkit.Match{Tool: "scripts/lifecycle-guard.sh"}, testkit.Reply{Script: "printf '%s\\n' \"$*\" \"${SUBYARD_SUDO_PREAUTHORIZED:-unset}\" > \"$GUARD_RECORD\"\nreturn 1"})
	environment := append(fixture.Environment, "GUARD_RECORD="+record)
	native := &testkit.Incus{Instances: map[string]ports.InstanceInfo{}}
	cli := fixture.New(Options{Environment: environment, Incus: native, Executor: native, NetworkPolicy: allowTestNetworkPolicy()})
	cli.effectiveUID = func() int { return 1000 }
	loaded, err := cli.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(loaded.Context.Paths.ConfigHome, 0700); err != nil {
		t.Fatal(err)
	}
	key := loaded.Context.IncusProject + "/" + loaded.Context.YardInstanceName
	native.Instances[key] = ports.InstanceInfo{Name: loaded.Context.YardInstanceName, Status: "Stopped", Config: map[string]string{"volatile.uuid": "11111111-1111-1111-1111-111111111111"}}
	prepared := &preparedCommand{CLI: admitPreparedFixture(cli), Loaded: loaded}
	handled, err := identityInspection(prepared)(context.Background(), nil)
	if err != nil || !handled {
		t.Fatal("stopped account inspection omitted", handled, err)
	}
	if cli.env["SUBYARD_SUDO_PREAUTHORIZED"] == "1" {
		t.Fatal("planning prepared sudo before execution")
	}
	if _, err := prepared.execute(context.Background(), nil, io.Discard); err == nil {
		t.Fatal("failed guarded start was accepted")
	}
	payload, err := os.ReadFile(record)
	if err != nil {
		t.Fatal("guarded start did not run", err)
	}
	if string(payload) != "start --reconcile\n1\n" {
		t.Fatalf("guarded start lost passwordless sudo preparation: %q", payload)
	}
}
