package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/application/teardown"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/testkit"
)

// writeLegacyRecord writes the record as v0.41.0 did, with changed fields.
func writeLegacyRecord(t *testing.T, execution *initExecution, changed map[string]any) {
	t.Helper()
	runtime := execution.platform.(reconcileruntime.Runtime)
	state, err := runtime.Incus.ReconcileState(context.Background(), runtime.Yard.IncusProject, runtime.Yard.YardInstanceName, "", "", "")
	requireDiagnosticNoError(t, err)
	record := map[string]any{
		"schema": 1, "scope": "normal-reconcile", "operatorUid": os.Getuid(), "hostId": execution.hostID, "ownerEpoch": 0,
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

func requireNoLegacyRecord(t *testing.T, execution *initExecution) {
	t.Helper()
	if _, err := os.Lstat(teardown.LegacyRecordPath(execution.loaded.Context)); !errors.Is(err, os.ErrNotExist) {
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
			if err := program.prepareYardAdoption(context.Background(), execution, initArguments{}, true); err != nil || !execution.adopting() {
				t.Fatal("record did not register its yard", err)
			}
			if plan := strings.Join(execution.consequences(), "\n"); !strings.Contains(plan, "allow a later yard teardown --full to delete this project") || !strings.Contains(plan, "remove any legacy continuation record") {
				t.Fatal("plan hides the consequence of registration:", plan)
			}
			// The printed plan of --yes shows step targets, not the consequences of the prompt.
			if step := execution.operationSteps()[0]; step.ID != "init.adopt" || !strings.Contains(step.Desired, "yard teardown --full may then delete this project") {
				t.Fatal("printed plan hides the consequence of registration:", step)
			}
			if strings.HasPrefix(scenario, "failed-") {
				uuid := fake.Reconcile.Instance.Config["volatile.uuid"]
				if scenario == "failed-registration" {
					fake.adoptErr = errors.New("injected registration failure")
				} else {
					fake.afterWrite = func() { fake.Reconcile.Instance.Config["volatile.uuid"] = "replacement" }
				}
				if err := execution.adoption.apply(context.Background(), program, execution); err == nil {
					t.Fatal("unverified registration accepted")
				}
				if _, err := os.Lstat(teardown.LegacyRecordPath(execution.loaded.Context)); err != nil {
					t.Fatal("record lost before verified registration", err)
				}
				fake.adoptErr, fake.afterWrite, execution.adoption = nil, nil, nil
				fake.Reconcile.Instance.Config["volatile.uuid"] = uuid
				if err := program.prepareYardAdoption(context.Background(), execution, initArguments{}, true); err != nil {
					t.Fatal("plain init cannot resume", err)
				}
			}
			if scenario == "failed-verification" {
				if execution.adopting() || !execution.legacyLeftover {
					t.Fatal("registered project is not resumed as registered")
				}
				if _, delta, err := execution.actionPlan(); err != nil || !delta.Changed || execution.hooksOnly() {
					t.Fatal("leftover record is not a planned change", err)
				}
				requireDiagnosticNoError(t, teardown.RetireLegacyRecord(execution.loaded.Context))
			} else if err := execution.adoption.apply(context.Background(), program, execution); err != nil {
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
	field := func(name string, value any) func(*testing.T, *initExecution) {
		return func(t *testing.T, e *initExecution) { writeLegacyRecord(t, e, map[string]any{name: value}) }
	}
	yard := func(edit func(*domain.Context)) func(*testing.T, *initExecution) {
		return func(t *testing.T, e *initExecution) {
			stored := domain.AdoptionContext(e.loaded.Context)
			edit(&stored)
			writeLegacyRecord(t, e, map[string]any{"context": stored})
		}
	}
	for name, change := range map[string]func(*testing.T, *initExecution){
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
		"mode": func(t *testing.T, e *initExecution) {
			writeLegacyRecord(t, e, nil)
			requireDiagnosticNoError(t, os.Chmod(teardown.LegacyRecordPath(e.loaded.Context), 0640))
		},
		"malformed": func(t *testing.T, e *initExecution) {
			writeLegacyRecord(t, e, nil)
			testkit.WriteFile(t, teardown.LegacyRecordPath(e.loaded.Context), []byte("PRIVATE"), 0600)
		},
		"linked": func(t *testing.T, e *initExecution) {
			writeLegacyRecord(t, e, nil)
			path := teardown.LegacyRecordPath(e.loaded.Context)
			requireDiagnosticNoError(t, os.Link(path, path+".alias"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			program, execution, fake := adoptionFixture(t)
			change(t, execution)
			err := program.prepareYardAdoption(context.Background(), execution, initArguments{}, true)
			if err == nil || execution.adopting() || !strings.Contains(err.Error(), "init --adopt") || !strings.Contains(err.Error(), "does not prove an earlier initialization") || strings.Contains(err.Error(), "PRIVATE") {
				t.Fatal("unproven record", err)
			}
			setInterrupted(fake)
			if err := program.prepareYardAdoption(context.Background(), execution, initArguments{adopt: true}, true); err == nil {
				t.Fatal("unproven record admitted an unfinished initialization")
			}
			fake.Reconcile.Instance.Config["user.subyard.initialized"], fake.Reconcile.Instance.LocalConfig["user.subyard.initialized"] = "true", "true"
			if err := program.prepareYardAdoption(context.Background(), execution, initArguments{adopt: true}, true); err != nil {
				t.Fatal("unproven record blocks explicit adoption", err)
			}
			requireDiagnosticNoError(t, execution.adoption.apply(context.Background(), program, execution))
			requireNoLegacyRecord(t, execution)
		})
	}
}

func TestLegacyRecordAuthorizesOnlyOrdinaryPlainInit(t *testing.T) {
	program, execution, fake := adoptionFixture(t)
	writeLegacyRecord(t, execution, nil)
	for _, attempt := range []struct {
		request  initArguments
		ordinary bool
	}{{initArguments{}, false}, {initArguments{mode: initReset}, true}, {initArguments{profile: "sample"}, true}} {
		err := program.prepareYardAdoption(context.Background(), execution, attempt.request, attempt.ordinary)
		if err == nil || !strings.Contains(err.Error(), "run yard -Y default init first") || execution.adopting() {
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
