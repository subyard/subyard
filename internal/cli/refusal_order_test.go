package cli

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/adapters/hostruntime"
	"github.com/Subyard/Subyard/internal/application/resources"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/shellquote"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

// These tests fix which refusal an operator sees when several inputs change
// between the shown plan and its execution.

func TestServiceRefusalOrderAfterThePlan(t *testing.T) {
	for _, test := range []struct{ drift, want string }{
		{"owner registration runtime", "operation plan is stale: service owner identity changed"},
		{"registration runtime", "operation plan is stale: infrastructure service registration changed"},
		{"ownership runtime", "service runtime ownership is unproven"},
		{"runtime", "operation plan is stale: infrastructure service runtime changed"},
	} {
		t.Run(test.drift, func(t *testing.T) {
			fixture := newFixture(t, withWorkingDir(""))
			incus := lifecycleIncus()
			instance := incus.Instances["subyard/yard"]
			instance.Status = "Running"
			instance.Config["user.subyard.desired_power"] = "running"
			incus.Instances["subyard/yard"] = instance
			runner := &testkit.ScriptedAdapter{}
			program := fixture.New(Options{Incus: incus, AdapterRunner: runner, NetworkPolicy: allowTestNetworkPolicy()})
			selection := infrastructureFixture(t, program, incus, "fixture-service")
			loaded, err := program.loadContext("default")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(loaded.Context.Paths.ConfigHome, 0o700); err != nil {
				t.Fatal(err)
			}
			definition := command.Definition{Name: "service", Family: command.FamilyService, Remote: command.RemoteForward, Effect: command.EffectMutate, Confirmation: command.ConfirmationDynamic, Visibility: command.VisibilityPublic}
			prepared, err := admitPreparedFixture(program).prepareCommand(context.Background(), prepareCommandRequest{Loaded: loaded, Definition: definition, Arguments: []string{"stop", "fixture-service"}})
			if err != nil {
				t.Fatal(err)
			}
			defer prepared.Close()
			orchestrator := program.operationOrchestrator(prepared.Plan.OperationID, prepared.Loaded, nil, &definition)
			if _, err := prepared.Confirm(context.Background(), orchestrator, true); err != nil {
				t.Fatal(err)
			}
			for _, drift := range strings.Fields(test.drift) {
				switch drift {
				case "owner":
					testkit.WriteFile(t, filepath.Join(loaded.Context.Paths.ConfigHome, "host-id"), []byte("renamed-owner\n"), 0o600)
				case "registration":
					replacement := selection.record
					replacement.Generation = strings.Repeat("b", 64)
					payload, _ := json.Marshal(replacement)
					testkit.WriteFile(t, filepath.Join(selection.registry.Root, "fixture-service/default.json"), payload, 0o600)
				case "runtime":
					incus.Reconcile.Instance.Config["volatile.uuid"] = "replacement-uuid"
				case "ownership":
					incus.Reconcile.ProjectConfig["user.subyard.operator_uid"] = "-1"
				}
			}
			_, err = prepared.Execute(context.Background(), orchestrator, io.Discard)
			if err == nil || err.Error() != test.want || len(runner.Requests) != 0 {
				t.Errorf("error=%v requests=%d", err, len(runner.Requests))
			}
		})
	}
}

func TestIntegrationRefusalOrderAfterThePlan(t *testing.T) {
	for _, test := range []struct{ drift, want string }{
		{"stopped settings runtime", `yard: integration: yard "default" is Stopped; integration changes require a running yard (start it explicitly)`},
		{"settings runtime", "yard: integration: temporary integration selection differs from persistent settings; remove the command override before changing integrations"},
		{"runtime", "yard: integration: operation plan is stale: integration scope or runtime changed"},
	} {
		t.Run(test.drift, func(t *testing.T) {
			_, cli, incus, runtime, path, output := newIntegrationFixture(t, "CODING_TOOL_INTEGRATIONS=\n")
			prepared, err := prepareIntegrationTest(t, cli, "enable", "codex")
			if err != nil {
				t.Fatal(err)
			}
			defer prepared.Close()
			for _, drift := range strings.Fields(test.drift) {
				switch drift {
				case "stopped":
					instance := incus.Instances["subyard/yard"]
					instance.Status = "Stopped"
					incus.Instances["subyard/yard"] = instance
				case "settings":
					writeCLIFile(t, path, "CODING_TOOL_INTEGRATIONS=relay\n", 0o600)
				case "runtime":
					runtime.plan.Fingerprint = "changed"
				}
			}
			code := cli.runPreparedCommand(context.Background(), prepared, true)
			lines := strings.Split(strings.TrimSpace(output.String()), "\n")
			if code != 1 || lines[len(lines)-1] != test.want || runtime.applied != 0 {
				t.Errorf("code=%d refusal=%q applied=%d", code, lines[len(lines)-1], runtime.applied)
			}
		})
	}
}

func TestProvisionRefusalOrderAfterThePlan(t *testing.T) {
	for _, test := range []struct{ drift, want string }{
		{"settings ingress address", "plan_stale: operation plan is stale: owner configuration inputs changed"},
		{"ingress address", "plan_stale: operation plan is stale"},
		{"ingress", "stop resource relay before configuring its owner endpoint"},
		{"stopped", "plan_stale: operation plan is stale: operation step \"provision.power\" requires new work"},
	} {
		t.Run(test.drift, func(t *testing.T) {
			program, loaded, path, runner := provisionEndpointFixture(t)
			program.options.InitPlatform = convergedProvisionInit(t, program.options.RepositoryRoot)
			for range 4 {
				runner.Steps = append(runner.Steps, testkit.AdapterStep{Result: domain.AdapterResult{Schema: 1, OperationID: "endpoint", Status: "ok"}, Stderr: "converged\n"})
			}
			addresses, _ := program.provisionEndpointAddresses()
			program.provisionEndpointAddresses = func() ([]hostruntime.OwnerIPv4, error) { return addresses, nil }
			handler := &rpcHandler{cli: program, loaded: loaded, plans: make(map[string]*preparedCommand)}
			emit := func(string, any) (uint64, error) { return 1, nil }
			if _, err := handler.Handle(context.Background(), rpc.Call{ID: "plan", OperationID: "endpoint", Method: "operation.plan", Params: json.RawMessage(`{"command":"provision","arguments":["sample"]}`)}, emit); err != nil {
				t.Fatal(err)
			}
			incus := program.options.Incus.(*testkit.Incus)
			key := loaded.Context.IncusProject + "/" + loaded.Context.YardInstanceName
			instance := incus.Instances[key]
			for _, drift := range strings.Fields(test.drift) {
				switch drift {
				case "settings":
					content, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					writeCLIFile(t, path, string(content)+"RESOURCE_RELAY_INTERFACE=eth1\n", 0o600)
				case "ingress":
					instance.Config["user.subyard.resource.sample-relay"] = "foreign"
				case "address":
					addresses = nil
				case "stopped":
					instance.Status = "Stopped"
					incus.Instances[key] = instance
				}
			}
			_, err := handler.Handle(context.Background(), rpc.Call{ID: "execute", OperationID: "endpoint", Method: "operation.execute", Params: json.RawMessage(`{"confirmed":true}`)}, emit)
			if err == nil || err.Error() != test.want {
				t.Errorf("error=%v", err)
			}
		})
	}
}

// The rollback of a published route runs its handler inside the owner barrier
// of the command that failed.
func TestIngressRollbackHandlerInheritsTheOwnerBarrier(t *testing.T) {
	program, loaded, _ := orphanIngressFixture(t, true)
	definition := program.resources.Definitions()[0]
	calls := filepath.Join(program.options.RepositoryRoot, "handler-calls")
	writeCLIFile(t, definition.HandlerPath(), "#!/bin/sh\nprintf '%s %s\\n' \"$1\" \"${SUBYARD_OWNER_LOCK_FD:-none}\" >> "+shellquote.Word(calls)+"\n", 0o700)
	nativeInstallationFixture(t, program.options.Environment)
	admission, err := program.originalOwnerWrite(loaded)
	if err != nil {
		t.Fatal(err)
	}
	release, err := program.acquireOwnerMutation(context.Background(), admission, false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	yard := networkYard(loaded.Context)
	host := &rollbackIngressHost{snapshot: yardnetwork.Snapshot{Yards: []yardnetwork.ObservedYard{{Yard: yard, InstanceFound: true, InstanceInfo: ports.InstanceInfo{Type: domain.YardVM}}}}}
	contracts := func(yardnetwork.Yard) ([]resource.ProxyContract, error) {
		return []resource.ProxyContract{*definition.Proxy}, nil
	}
	ingress := &resources.Ingress{Network: &yardnetwork.Service{Host: host, ContractSource: contracts}, Yards: []yardnetwork.Yard{yard}, Contract: *definition.Proxy, Up: true,
		Preview: yardnetwork.IngressPreview{Target: yard}}
	runner := &resourceApplyRunner{cli: program, loaded: loaded, definition: definition, localAction: definition.BringUp, effect: domain.ActionMutation}
	if err := ingress.Rollback(program.resourceService(), runner.action(), "rollback-test"); err != nil {
		t.Fatal(err)
	}
	if observed, err := os.ReadFile(calls); err != nil || string(observed) != "rollback-ingress 3\n" {
		t.Fatalf("handler calls=%q err=%v", observed, err)
	}
}
