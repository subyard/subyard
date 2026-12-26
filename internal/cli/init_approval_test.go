package cli

import (
	"context"
	"io"
	"reflect"
	"testing"

	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/application/teardown"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/uninstall"
)

// The root request builds the platform anew; every approved value has to
// survive that.
func TestInitApprovalSurvivesTheRootRequest(t *testing.T) {
	program := newFixture(t).New(Options{})
	persist := "persist"
	snapshot := &uninstall.TeardownSnapshot{
		Resources: []ports.TeardownResource{{Kind: "instance", Name: "yard"}},
		Artifacts: []ports.TeardownArtifact{{Path: "/artifact"}},
		Services:  []uninstall.RecoveryService{{Scope: "user"}},
	}
	removal := &teardown.Execution{}
	program.teardown().SelectYard(removal, config.Loaded{})
	removal.Yards[0].Snapshot = snapshot
	baseline := &teardown.ResetBaseline{Execution: removal}
	execution := &setup.Execution{
		Loaded: config.Loaded{Context: domain.Context{YardName: "default"}}, Mode: setup.Reset,
		RuntimePlan: &reconcileruntime.ProfileRuntimePlan{}, HookPlan: &reconcileruntime.ProjectHookPlan{},
		ApprovedPersist: &persist, IntegrationAdoption: setup.IntegrationAdoption{Fingerprint: "adoption"},
		RequestedProfile: "selected", ProvisionProfile: "provisioned",
		ResourceCommand: "resource", ResourceArguments: []string{"up"}, ResetBaseline: baseline,
	}
	approval := reflect.ValueOf(execution.Approval())
	for index := range approval.NumField() {
		if approval.Field(index).IsZero() {
			t.Errorf("init approves no %s", approval.Type().Field(index).Name)
		}
	}
	if err := execution.AuthorizeRoot(context.Background(), program.setup(), io.Discard, "init"); err != nil {
		t.Fatal(err)
	}
	runtime := nativeRuntime(execution.Platform)
	want := reconcileruntime.Runtime{}.WithInitApproval(execution.Approval())
	for _, name := range []string{"RuntimePlan", "HookPlan", "ApprovedPersist", "AdoptLegacyIntegrations", "LegacyIntegrationFingerprint",
		"InitProfile", "ProvisionProfile", "ResourceCommand", "ResourceArguments", "TeardownResources", "TeardownArtifacts", "TeardownServices"} {
		got, approved := reflect.ValueOf(runtime).FieldByName(name), reflect.ValueOf(want).FieldByName(name)
		if approved.IsZero() || !reflect.DeepEqual(got.Interface(), approved.Interface()) {
			t.Errorf("%s = %v after the root request, approved %v", name, got, approved)
		}
	}
}
