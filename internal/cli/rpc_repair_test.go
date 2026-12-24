package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/adapters/shelladapter"
	"github.com/Subyard/Subyard/internal/adapters/sshagentruntime"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardstate"
)

func rpcCall(handler *rpcHandler, method, operation string, params any) (any, *rpc.Error) {
	payload, err := json.Marshal(params)
	if err != nil {
		panic(err)
	}
	result, err := handler.Handle(context.Background(), rpc.Call{ID: operation, OperationID: operation, Method: method, Params: payload},
		func(string, any) (uint64, error) { return 1, nil })
	if err != nil {
		return nil, rpc.FaultOf(context.Background(), err)
	}
	return result, nil
}

func planRepair(handler *rpcHandler, operation string, repair *rpc.Repair) (any, *rpc.Error) {
	return rpcCall(handler, rpc.MethodOperationPlan, operation,
		map[string]any{"command": repair.Command, "arguments": repair.Arguments, "exact": true, "stepSchema": 1})
}

// shippedCommandSession is a session on the default yard with the shipped commands.
func shippedCommandSession(t *testing.T, options ...fixtureOption) (*cliFixture, *rpcHandler) {
	t.Helper()
	fixture := newFixture(t, append(options, withCheckoutConfig(), withoutEnv("SSH_PORT"))...)
	program := fixture.New(Options{Incus: &testkit.Incus{}, Stdout: io.Discard, Stderr: io.Discard})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	handler := &rpcHandler{cli: program, loaded: loaded}
	t.Cleanup(handler.closePlans)
	return fixture, handler
}

func TestRepairIsOnlyAChangeTheSessionPlans(t *testing.T) {
	fixture, handler := shippedCommandSession(t, withYards("next", "away", "broken"))
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards/next/config.env"), "SSH_PORT=2301\n", 0o600)
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards/away/config.env"), "ACCESS_KIND=remote\nOWNER_ENDPOINT=other.example\nOWNER_YARD_NAME=default\n", 0o600)
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards/broken/config.env"), "SSH_PORT=broken\n", 0o600)
	for words, yard := range map[string]string{
		"init": "default", "start": "default", "stop --force": "default", "config apply": "default", "ssh-agent lock": "default",
		"migrate": "", "update": "", "update --version 1.2.3": "",
	} {
		repair := handler.repair("", strings.Fields(words))
		if repair == nil || repair.Yard != yard || strings.Join(append([]string{repair.Command}, repair.Arguments...), " ") != words {
			t.Errorf("%s: repair=%+v", words, repair)
			continue
		}
		// Whatever a plan needs besides, its form is not what operation.plan refuses.
		if _, fault := planRepair(handler, "accepted-"+strings.ReplaceAll(words, " ", "-"), repair); fault != nil && slices.Contains([]rpc.ErrorCode{
			rpc.CodeInvalidParams, rpc.CodeCommandNotFound, rpc.CodeCommandNotMutating, rpc.CodeInteractiveOrPayloadCommand,
			rpc.CodeRemoteOwnerRequired, rpc.CodeOwnerConfigurationInvalid, rpc.CodeOperationStepsUnsupported,
		}, fault.Code) {
			t.Errorf("%s: operation.plan refuses the offered form: %v", words, fault)
		}
	}
	for _, words := range []string{
		"", "frobnicate", "security", "status", "init --help", "update --check", "migrate --check", "config status", "config validate",
		"config apply --check", "integration status", "ssh-agent", "ssh-agent status", "ssh-agent unlock --key /k --ttl 2h", "shell",
		"_migrate apply",
	} {
		if repair := handler.repair("", strings.Fields(words)); repair != nil {
			t.Errorf("%q became a repair: %+v", words, repair)
		}
	}
	start := []string{"start"}
	if repair := handler.repair("next", start); repair == nil || repair.Yard != "next" {
		t.Errorf("another local yard: %+v", repair)
	}
	for _, yard := range []string{"away", "broken"} {
		if repair := handler.repair(yard, start); repair != nil {
			t.Errorf("yard %s: %+v", yard, repair)
		}
	}
	if repair := (&rpcHandler{cli: handler.cli, loaded: handler.loaded, ownerServicesOnly: true}).repair("", start); repair != nil {
		t.Errorf("owner-services session: %+v", repair)
	}
	remote, err := handler.cli.loadInventoryLoaded("away", handler.loaded)
	if err != nil || remote.Context.AccessKind != domain.AccessRemote {
		t.Fatal(remote.Context.AccessKind, err)
	}
	if repair := (&rpcHandler{cli: handler.cli, loaded: remote}).repair("", start); repair != nil {
		t.Errorf("remote yard session: %+v", repair)
	}
}

func TestGateRefusalOffersItsRecoveryAsRepair(t *testing.T) {
	handler := operationSession(t, blockedGateAdmissionFixture(t))
	_, fault := rpcCall(handler, rpc.MethodOperationPlan, "blocked", map[string]any{"command": "start", "arguments": []string{}, "exact": true})
	data, ok := rpc.DecodeErrorData(fault)
	if !ok || data.Gate == nil || len(data.Refusals) != 1 || data.Refusals[0].Action == nil {
		t.Fatalf("fault=%v data=%+v", fault, data)
	}
	if repair := data.Refusals[0].Repair; repair == nil || repair.Command != "migrate" || len(repair.Arguments) != 0 || repair.Yard != "" {
		t.Fatalf("repair=%+v", repair)
	}
}

// A recovery on another local yard is planned in a session on that yard.
func TestRefusalRepairNamesTheYardOfItsRecovery(t *testing.T) {
	fixture, handler := shippedCommandSession(t, withYards("next"))
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards/next/config.env"), "SSH_PORT=2301\n", 0o600)
	fault := handler.offerRepairs(rpc.RefusalError(rpc.CodeOperationFailed, "refused", rpc.ErrorData{Refusals: []rpc.Refusal{
		{Source: rpc.RefusalSourceHost, Code: "test", Text: "Refused.", Action: &rpc.RefusalAction{Verb: "init", Command: "yard -Y next init"}},
	}}))
	data, _ := rpc.DecodeErrorData(fault)
	if len(data.Refusals) != 1 || data.Refusals[0].Repair == nil || data.Refusals[0].Repair.Command != "init" || data.Refusals[0].Repair.Yard != "next" {
		t.Fatalf("data=%+v", data)
	}
}

func TestYardReadinessOffersPlannableRepairs(t *testing.T) {
	fixture, _ := newResourceExactFixture(t)
	id := writeTestYardID(t, fixture.ConfigHome, "default")
	if err := os.MkdirAll(fixture.DataHome, 0o700); err != nil {
		t.Fatal(err)
	}
	incus := lifecycleIncus()
	instance := incus.Instances["subyard/yard"]
	instance.Status, instance.Config["volatile.uuid"] = "Running", "uuid-1"
	incus.Instances["subyard/yard"] = instance
	program := fixture.New(Options{Incus: incus, Stdout: io.Discard, Stderr: io.Discard})
	refreshes := 0
	program.yardStateRefresh = func(string) bool { refreshes++; return true }
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	handler := &rpcHandler{cli: program, loaded: loaded}
	t.Cleanup(handler.closePlans)
	query := func(freshness string, running bool, wantRefreshes int) yardReadiness {
		t.Helper()
		refreshes = 0
		value, fault := rpcCall(handler, rpc.MethodYardReadiness, "readiness", struct{}{})
		if fault != nil {
			t.Fatal(fault)
		}
		result := value.(yardReadiness)
		if result.Freshness != freshness || result.Running != running || refreshes != wantRefreshes {
			t.Fatalf("want %s: refreshes=%d result=%+v", freshness, refreshes, result)
		}
		return result
	}
	if result := query("absent", true, 1); len(result.Records) != 0 || result.ObservedAt != nil || result.SSHAgent == nil || result.SSHAgent.State != "locked" {
		t.Fatalf("result=%+v", result)
	}
	store := yardstate.Store{Root: filepath.Join(fixture.DataHome, yardstate.Directory)}
	write := func(age time.Duration) {
		t.Helper()
		if err := store.Write(id, yardstate.Snapshot{Schema: yardstate.Schema, ObservedAt: time.Now().Add(-age),
			Inputs: yardstate.Inputs{Engine: Version, Boot: yardstate.BootID(), Instance: "uuid-1", Running: true, Change: store.Change(id)},
			Records: []yardstate.Record{
				{Source: yardstate.SourceSecurity, State: yardstate.StateDrift, Findings: []yardstate.Finding{{ID: "check", Reason: "key identity must not be a symlink: /home/owner/keys/age.txt", Repair: "init"}}},
				{Source: "resource/fixture.demo", State: yardstate.StateDrift, Findings: []yardstate.Finding{
					{ID: "stopped", Reason: "The service is stopped", Repair: "demo run"},
					{ID: "core", Reason: "Core is missing", Repair: "init"},
					{ID: "misleading", Reason: "Run rm now", Repair: "demo status"},
					{ID: "session", Reason: "Needs a session", Repair: "demo view"},
					{ID: "unknown", Reason: "Unknown command", Repair: "ghost up"},
					{ID: "foreign", Reason: "Purge the yard", Repair: "teardown purge"},
				}},
				{Source: "resource/fixture.slow", State: yardstate.StateUnknown, Diagnostic: "profile check reason=native-failure native_exit=1"},
				{Source: "resource/fixture.well", State: yardstate.StateDrift, Findings: []yardstate.Finding{{ID: "other", Reason: "Another resource", Repair: "demo run"}}},
			}}); err != nil {
			t.Fatal(err)
		}
	}
	write(time.Minute)
	result := query("current", true, 0)
	// A security message can name owner paths, and only a resource's own record names its verbs.
	if len(result.Records) != 4 || result.Records[0].Kind != "security" ||
		result.Records[0].Findings[0] != (readinessFinding{ID: "check", Reason: securityReason}) || result.Records[3].Findings[0].Repair != nil {
		t.Fatalf("records=%+v", result.Records)
	}
	demo := result.Records[1]
	if demo.Kind != "resource" || demo.Profile != "fixture" || demo.Name != "demo" || demo.State != "drift" || len(demo.Findings) != 6 {
		t.Fatalf("demo=%+v", demo)
	}
	for index, offered := range []bool{true, true, false, false, false, false} {
		if finding := demo.Findings[index]; (finding.Repair != nil) != offered || offered && finding.Repair.Yard != "default" {
			t.Errorf("finding %s: repair=%+v", finding.ID, finding.Repair)
		}
	}
	if diagnostic := result.Records[2].Diagnostic; diagnostic == nil || diagnostic.Code != "native-failure" || diagnostic.Text == "" {
		t.Fatalf("unknown=%+v", result.Records[2])
	}
	planned, fault := planRepair(handler, "readiness-repair", demo.Findings[0].Repair)
	if fault != nil || len(planned.(appoperation.ExactPlan).Plan.Steps) == 0 {
		t.Fatalf("the offered repair does not plan: %v %+v", fault, planned)
	}
	// Old records stay visible with their freshness; a changed yard outdates them.
	write(24 * time.Hour)
	if result := query("stale", true, 1); len(result.Records) != 4 {
		t.Fatalf("stale=%+v", result)
	}
	instance.Status = "Stopped"
	incus.Instances["subyard/yard"] = instance
	if result := query("outdated", false, 1); len(result.Records) != 4 {
		t.Fatalf("outdated=%+v", result)
	}
	// A yard without an instance answers; an unreadable Incus does not look like one.
	delete(incus.Instances, "subyard/yard")
	query("absent", false, 0)
	broken := fixture.New(Options{Incus: unreadableIncus{incus}, Stdout: io.Discard, Stderr: io.Discard})
	if _, fault := rpcCall(&rpcHandler{cli: broken, loaded: loaded}, rpc.MethodYardReadiness, "unreadable", struct{}{}); fault == nil || fault.Code != rpc.CodeIncusDisconnected {
		t.Fatalf("fault=%v", fault)
	}
}

type unreadableIncus struct{ *testkit.Incus }

func (unreadableIncus) Instance(context.Context, string, string) (ports.InstanceInfo, error) {
	return ports.InstanceInfo{}, errors.New("socket closed")
}

// holdKeyGrant answers for the SSH agent worker of yard with a grant that ends
// after ttl, until it is told to lock.
func holdKeyGrant(t *testing.T, yard domain.Context, ttl time.Duration) {
	t.Helper()
	directory := sshagentruntime.Directory(yard.Paths.DataHome, yard.YardName)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	socket := filepath.Join(directory, "control.sock")
	if err := os.Remove(socket); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	expires := time.Now().Add(ttl).UTC()
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			var request struct{ Action string }
			_ = json.NewDecoder(connection).Decode(&request)
			if request.Action == "lock" {
				_ = listener.Close()
			} else {
				_ = json.NewEncoder(connection).Encode(map[string]any{"status": domain.SSHAgentStatus{State: "unlocked", ExpiresAt: expires, RemainingSeconds: 60}})
			}
			_ = connection.Close()
		}
	}()
}

// lifecycleGuardRunner runs the guard script without the yard context it is not told to accept.
type lifecycleGuardRunner struct{ shelladapter.Runner }

func (runner lifecycleGuardRunner) Run(ctx context.Context, request domain.AdapterRequest, secret io.Reader) (domain.AdapterResult, string, error) {
	request.Context = nil
	return runner.Runner.Run(ctx, request, secret)
}

func TestStopWithAnOpenSSHConnectionOffersTheKeyLock(t *testing.T) {
	fixture := newFixture(t)
	fixture.Write("config/commands.registry", string(mustReadConfigFixture(t, filepath.Join(repositoryRoot(t), "config", "commands.registry"))), 0o600)
	incus := lifecycleIncus()
	instance := incus.Instances["subyard/yard"]
	instance.Status = "Running"
	incus.Instances["subyard/yard"] = instance
	// The guard ends with its status for this refusal; its own test covers when.
	fixture.Write("scripts/lifecycle-guard.sh", "#!/bin/sh\nexit 79\n", 0o700)
	runner := lifecycleGuardRunner{shelladapter.Runner{RepositoryRoot: fixture.Root, Actions: lifecycleShellActions(fixture.Root)}}
	program := fixture.New(Options{InitPlatform: newInitPlatformFixture(), Stdout: io.Discard, Stderr: io.Discard, AdapterRunner: runner, Incus: incus})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	handler := &rpcHandler{cli: program, loaded: loaded}
	t.Cleanup(handler.closePlans)
	execute := func(operation string, planned any) *rpc.Error {
		t.Helper()
		_, fault := rpcCall(handler, rpc.MethodOperationExecute, operation,
			map[string]any{"confirmed": true, "digest": planned.(appoperation.ExactPlan).Digest})
		return fault
	}
	stop := func(operation string) *rpc.Repair {
		t.Helper()
		planned, fault := planRepair(handler, operation, &rpc.Repair{Command: "stop", Arguments: []string{}})
		if fault != nil {
			t.Fatal(fault)
		}
		fault = execute(operation, planned)
		data, ok := rpc.DecodeErrorData(fault)
		if !ok || fault.Code != rpc.CodeOperationFailed || len(data.Refusals) != 1 || data.Refusals[0].Source != rpc.RefusalSourceHost ||
			data.Refusals[0].Code != "yard-ssh-active" {
			t.Fatalf("fault=%v data=%+v", fault, data)
		}
		return data.Refusals[0].Repair
	}
	if repair := stop("stop-without-grant"); repair != nil {
		t.Fatalf("a connection without a key grant got %+v", repair)
	}
	holdKeyGrant(t, loaded.Context, time.Hour)
	repair := stop("stop-with-grant")
	if repair == nil {
		t.Fatal("an active key grant got no repair")
	}
	state := func() string { return program.sshAgentStatus(context.Background(), loaded.Context).State }
	planned, fault := planRepair(handler, "lock-replaced", repair)
	if fault != nil {
		t.Fatal(fault)
	}
	// A plan revokes only the grant it showed.
	holdKeyGrant(t, loaded.Context, 2*time.Hour)
	if fault := execute("lock-replaced", planned); fault == nil || fault.Code != rpc.CodePlanStale || state() != "unlocked" {
		t.Fatalf("a replaced grant: fault=%v state=%s", fault, state())
	}
	planned, fault = planRepair(handler, "lock", repair)
	if fault != nil {
		t.Fatal(fault)
	}
	if fault := execute("lock", planned); fault != nil || state() != "locked" {
		t.Fatalf("lock: fault=%v state=%s", fault, state())
	}
}

// Revoking a key stays plannable while the release gate refuses other changes.
func TestSSHAgentLockPlansDuringReleaseRecovery(t *testing.T) {
	handler := operationSession(t, blockedGateAdmissionFixture(t))
	if _, fault := planRepair(handler, "lock", &rpc.Repair{Command: "ssh-agent", Arguments: []string{"lock"}}); fault != nil {
		t.Fatal(fault)
	}
}
