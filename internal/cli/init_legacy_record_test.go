package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/application/teardown"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/testkit"
)

// writeLegacyRecord writes the record as v0.41.0 did, with changed fields.
func writeLegacyRecord(t *testing.T, execution *setup.Execution, changed map[string]any) {
	t.Helper()
	runtime := nativeRuntime(execution.Platform)
	state, err := runtime.Incus.ReconcileState(context.Background(), runtime.Yard.IncusProject, runtime.Yard.YardInstanceName, "", "", "")
	requireDiagnosticNoError(t, err)
	record := map[string]any{
		"schema": 1, "scope": "normal-reconcile", "operatorUid": os.Getuid(), "hostId": execution.HostID, "ownerEpoch": 0,
		"context": domain.AdoptionContext(runtime.Yard), "runtimeRoot": "/runtime", "instanceUuid": state.Instance.Config["volatile.uuid"],
		"resources": []string{"instance//yard", "profile//default", "project//subyard", "volume/default/yard-srv"}, "establishmentProvenance": "sealed",
		"securityPolicyBinding": strings.Repeat("a", 64), "establishmentNativeBinding": strings.Repeat("b", 64),
	}
	for name, value := range changed {
		record[name] = value
	}
	path := teardown.LegacyRecordPath(runtime.Yard)
	requireDiagnosticNoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	testkit.WriteFile(t, path, diagnosticJSON(t, record), 0600)
}

func requireNoLegacyRecord(t *testing.T, execution *setup.Execution) {
	t.Helper()
	if _, err := os.Lstat(teardown.LegacyRecordPath(execution.Loaded.Context)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("legacy record remains", err)
	}
}

func setInterrupted(fake *adoptionIncus) {
	fake.Reconcile.Instance.Config["user.subyard.initialized"] = "false"
	fake.Reconcile.Instance.LocalConfig["user.subyard.initialized"] = "false"
}

func TestPlainInitRegistersTheYardItsLegacyRecordProves(t *testing.T) {
	for _, scenario := range []string{"initialized", "interrupted-init", "failed-registration", "failed-verification"} {
		t.Run(scenario, func(t *testing.T) {
			program, execution, fake := adoptionFixture(t)
			writeLegacyRecord(t, execution, nil)
			if scenario == "interrupted-init" {
				setInterrupted(fake)
			}
			if err := program.setup().PrepareAdoption(context.Background(), execution, setup.Request{}, true); err != nil || !execution.Adopting() {
				t.Fatal("record did not register its yard", err)
			}
			if plan := strings.Join(execution.Consequences(), "\n"); !strings.Contains(plan, "allow a later yard teardown --full to delete this project") || !strings.Contains(plan, "remove any legacy continuation record") {
				t.Fatal("plan hides the consequence of registration:", plan)
			}
			// The printed plan of --yes shows step targets, not the consequences of the prompt.
			if step := execution.OperationSteps()[0]; step.ID != "init.adopt" || !strings.Contains(step.Desired, "yard teardown --full may then delete this project") {
				t.Fatal("printed plan hides the consequence of registration:", step)
			}
			if strings.HasPrefix(scenario, "failed-") {
				uuid := fake.Reconcile.Instance.Config["volatile.uuid"]
				if scenario == "failed-registration" {
					fake.adoptErr = errors.New("injected registration failure")
				} else {
					fake.afterWrite = func() { fake.Reconcile.Instance.Config["volatile.uuid"] = "replacement" }
				}
				if err := execution.Adoption.Apply(context.Background(), program.setup(), execution); err == nil {
					t.Fatal("unverified registration accepted")
				}
				if _, err := os.Lstat(teardown.LegacyRecordPath(execution.Loaded.Context)); err != nil {
					t.Fatal("record lost before verified registration", err)
				}
				fake.adoptErr, fake.afterWrite, execution.Adoption = nil, nil, nil
				fake.Reconcile.Instance.Config["volatile.uuid"] = uuid
				if err := program.setup().PrepareAdoption(context.Background(), execution, setup.Request{}, true); err != nil {
					t.Fatal("plain init cannot resume", err)
				}
			}
			if scenario == "failed-verification" {
				if execution.Adopting() || !execution.LegacyLeftover {
					t.Fatal("registered project is not resumed as registered")
				}
				if _, delta, err := execution.ActionPlan(); err != nil || !delta.Changed || execution.HooksOnly() {
					t.Fatal("leftover record is not a planned change", err)
				}
				requireDiagnosticNoError(t, teardown.RetireLegacyRecord(execution.Loaded.Context))
			} else if err := execution.Adoption.Apply(context.Background(), program.setup(), execution); err != nil {
				t.Fatal(err)
			}
			if fake.writes != 1 || fake.Reconcile.ProjectConfig["user.subyard.installation"] != domain.AdoptedInstallation || len(fake.ConfigUpdates)+len(fake.PowerUpdates) != 0 {
				t.Fatal("registration changed more than the project metadata")
			}
			requireNoLegacyRecord(t, execution)
		})
	}
}

func TestLegacyRecordProvesOnlyItsOwnYard(t *testing.T) {
	field := func(name string, value any) func(*testing.T, *setup.Execution) {
		return func(t *testing.T, e *setup.Execution) { writeLegacyRecord(t, e, map[string]any{name: value}) }
	}
	yard := func(edit func(*domain.Context)) func(*testing.T, *setup.Execution) {
		return func(t *testing.T, e *setup.Execution) {
			stored := domain.AdoptionContext(e.Loaded.Context)
			edit(&stored)
			writeLegacyRecord(t, e, map[string]any{"context": stored})
		}
	}
	for name, change := range map[string]func(*testing.T, *setup.Execution){
		"schema":      field("schema", 2),
		"scope":       field("scope", "other"),
		"operator":    field("operatorUid", os.Getuid()+1),
		"host":        field("hostId", "other"),
		"instance":    field("instanceUuid", "other"),
		"size":        field("resources", strings.Repeat("x", 16384)),
		"project":     yard(func(c *domain.Context) { c.IncusProject = "other" }),
		"native-name": yard(func(c *domain.Context) { c.YardInstanceName = "other" }),
		"config-home": yard(func(c *domain.Context) { c.Paths.ConfigHome = "/other" }),
		"data-home":   yard(func(c *domain.Context) { c.Paths.DataHome = "/other" }),
		"mode": func(t *testing.T, e *setup.Execution) {
			writeLegacyRecord(t, e, nil)
			requireDiagnosticNoError(t, os.Chmod(teardown.LegacyRecordPath(e.Loaded.Context), 0640))
		},
		"malformed": func(t *testing.T, e *setup.Execution) {
			writeLegacyRecord(t, e, nil)
			testkit.WriteFile(t, teardown.LegacyRecordPath(e.Loaded.Context), []byte("PRIVATE"), 0600)
		},
		"linked": func(t *testing.T, e *setup.Execution) {
			writeLegacyRecord(t, e, nil)
			path := teardown.LegacyRecordPath(e.Loaded.Context)
			requireDiagnosticNoError(t, os.Link(path, path+".alias"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			program, execution, fake := adoptionFixture(t)
			change(t, execution)
			err := program.setup().PrepareAdoption(context.Background(), execution, setup.Request{}, true)
			if err == nil || execution.Adopting() || !strings.Contains(err.Error(), "init --adopt") || !strings.Contains(err.Error(), "does not prove an earlier initialization") || strings.Contains(err.Error(), "PRIVATE") {
				t.Fatal("unproven record", err)
			}
			setInterrupted(fake)
			if err := program.setup().PrepareAdoption(context.Background(), execution, setup.Request{Adopt: true}, true); err == nil {
				t.Fatal("unproven record admitted an unfinished initialization")
			}
			fake.Reconcile.Instance.Config["user.subyard.initialized"], fake.Reconcile.Instance.LocalConfig["user.subyard.initialized"] = "true", "true"
			if err := program.setup().PrepareAdoption(context.Background(), execution, setup.Request{Adopt: true}, true); err != nil {
				t.Fatal("unproven record blocks explicit adoption", err)
			}
			requireDiagnosticNoError(t, execution.Adoption.Apply(context.Background(), program.setup(), execution))
			requireNoLegacyRecord(t, execution)
		})
	}
}

func TestLegacyRecordAuthorizesOnlyOrdinaryPlainInit(t *testing.T) {
	program, execution, fake := adoptionFixture(t)
	writeLegacyRecord(t, execution, nil)
	for _, attempt := range []struct {
		request  setup.Request
		ordinary bool
	}{{setup.Request{}, false}, {setup.Request{Mode: setup.Reset}, true}, {setup.Request{Profile: "sample"}, true}} {
		err := program.setup().PrepareAdoption(context.Background(), execution, attempt.request, attempt.ordinary)
		if err == nil || !strings.Contains(err.Error(), "run yard -Y default init first") || execution.Adopting() {
			t.Fatal("wider operation registered the yard", err)
		}
	}
	if fake.writes != 0 {
		t.Fatal("refusal registered the yard")
	}
}

func TestRemovedContinueLegacyOptionNamesInit(t *testing.T) {
	_, err := parseInitArguments([]string{"--continue-legacy"})
	if err == nil || err.Error() != "--continue-legacy was removed; run yard init instead" {
		t.Fatal(err)
	}
}
