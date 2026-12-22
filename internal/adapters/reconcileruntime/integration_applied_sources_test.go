package reconcileruntime

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/testkit"
)

// An update captures shipped sources under the candidate's inherited root
// handle, which is gone once that process exits; retained releases are later
// pruned. Passive inspection must still read the reading release's shipped file.
func TestAppliedShippedSourcesFollowReadingRelease(t *testing.T) {
	const releases = "/home/operator/.subyard/runtime/releases"
	// @root is the reading release root; only its own shipped copy may replace a capture.
	const current = "@root/config/agents/claude/provision.sh"
	const handle = "/proc/69188/fd/7/config/agents/claude/provision.sh"
	const pruned = releases + "/0.21.3-0e4eaa271b72/config/agents/claude/provision.sh"
	for _, scenario := range []struct {
		name, applied, current, want string
		// shipped places the reading release's copy of claude/provision.sh.
		shipped bool
	}{
		{"inherited-root", handle, current, current, false},
		{"pruned-release", pruned, current, current, false},
		{"operator-file", "/home/operator/provision.sh", current, "/home/operator/provision.sh", true},
		{"other-shipped-file", "/proc/69188/fd/7/config/agents/claude/legacy.sh", current, "/proc/69188/fd/7/config/agents/claude/legacy.sh", true},
		{"outside-config", "/proc/69188/fd/7/bin/provision.sh", "@root/bin/provision.sh", "/proc/69188/fd/7/bin/provision.sh", true},
		{"operator-current-unshipped", handle, "/home/operator/provision.sh", handle, false},
		// Operator intent awaiting init stays desired; the installed handle follows the release copy.
		{"operator-current", handle, "/home/operator/provision.sh", current, true},
		{"operator-release-shaped", handle, "/home/operator/releases/v3/config/agents/claude/provision.sh", current, true},
		{"unset-current", handle, "", current, true},
		{"unset-current-unshipped", handle, "", handle, false},
		{"pruned-release-operator-current", pruned, "/home/operator/provision.sh", pruned, true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			root := testkit.TempDir(t)
			scenario.current = strings.ReplaceAll(scenario.current, "@root", root)
			scenario.want = strings.ReplaceAll(scenario.want, "@root", root)
			if scenario.shipped {
				source := filepath.Join(root, "config/agents/claude/provision.sh")
				if err := os.MkdirAll(filepath.Dir(source), 0o700); err != nil {
					t.Fatal(err)
				}
				testkit.WriteFile(t, source, []byte("#!/bin/sh\n"), 0o755)
			}
			state := filepath.Join(root, "inventory")
			if err := os.Mkdir(state, 0o700); err != nil {
				t.Fatal(err)
			}
			settings := map[string]string{"DEV_USER": "dev", "DEV_UID": "1001", "AGENT_claude_PROVISION": scenario.applied, "AGENT_claude_COMMAND": "claude"}
			inventory := map[string]any{"schema": 1, "entries": []integrationArtifact{{ID: "claude", Kind: "package", Digest: strings.Repeat("b", 64)}}, "applied_settings": settings}
			payload, _ := json.Marshal(inventory)
			testkit.WriteFile(t, filepath.Join(state, "inventory.json"), payload, 0o600)
			environment := []string{"AGENT_claude_COMMAND=other"}
			if scenario.current != "" {
				environment = append(environment, "AGENT_claude_PROVISION="+scenario.current)
			}
			runtime := Runtime{RepositoryRoot: root, Executor: &appliedOwnerInventoryExecutor{state: state}, Integrations: []profile.IntegrationDefinition{},
				Environment: environment, Yard: domain.Context{DevUser: "dev", DevUID: 1001}}
			applied, err := runtime.AppliedIntegrationConfiguration(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if got := applied.Settings["AGENT_claude_PROVISION"]; got != scenario.want {
				t.Fatalf("applied provision = %q, want %q", got, scenario.want)
			}
			if applied.Settings["AGENT_claude_COMMAND"] != "claude" || applied.Settings["DEV_USER"] != "dev" {
				t.Fatalf("non-source applied settings changed: %#v", applied.Settings)
			}
			if settings["AGENT_claude_PROVISION"] != scenario.applied {
				t.Fatal("relocation mutated the observed snapshot")
			}
		})
	}
}

// movedCommandExecutor models a guest whose refreshed hook takes the command out
// of root's search path and publishes the package checks instead.
type movedCommandExecutor struct {
	*appliedSettingsExecutor
	provisioned string
}

func (fixture *movedCommandExecutor) Exec(ctx context.Context, project, instance string, request ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
	_, err := os.Stat(fixture.provisioned)
	moved := err == nil
	command := request.Command
	missing := len(command) == 5 && strings.HasPrefix(command[2], "command -v") && command[4] == "sample" && moved ||
		len(command) == 1 && (command[0] == "sample-check" || command[0] == "operator-check") && !moved ||
		len(command) == 1 && command[0] == "earlier-check" && moved
	if missing {
		return ports.InstanceExecResult{ExitCode: 1}, &ports.GuestExitError{Code: 1}
	}
	if len(command) >= 5 && command[4] == "observe-applied" {
		// The shared fixture answers one observation mode.
		request.Command = slices.Clone(command)
		request.Command[4] = "observe"
	}
	return fixture.appliedSettingsExecutor.Exec(ctx, project, instance, request)
}

// A yard that was stopped during the update is repaired later from its installed
// record. The repair runs this release's hook, so it must verify what that hook
// publishes, not the command an earlier release declared.
func TestInstalledRepairVerifiesTheCommandItsHookPublishes(t *testing.T) {
	const pruned = "/home/operator/.subyard/runtime/releases/0.28.0-d4d3cc991923"
	type names struct{ command, check string }
	for _, scenario := range []struct {
		name, recordedRoot     string
		customHook             bool
		applied, desired, want names
	}{
		{"earlier-release-names", pruned, false, names{"sample", "earlier-check"}, names{"", "sample-check"}, names{"", "sample-check"}},
		{"operator-names", pruned, false, names{"operator-sample", "operator-check"}, names{"operator-sample", "operator-check"}, names{"operator-sample", "operator-check"}},
		{"other-names-pending", pruned, false, names{"sample", "earlier-check"}, names{"operator-sample", "operator-check"}, names{"", "sample-check"}},
		// The operator's names belong to the pending hook, not to the shipped one the repair runs.
		{"custom-hook-pending", "/proc/69188/fd/7", true, names{"sample", "sample-check"}, names{"sample", "sample-check"}, names{"", "sample-check"}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			root := testkit.TempDir(t)
			write := func(path, content string) string {
				t.Helper()
				path = filepath.Join(root, path)
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				testkit.WriteFile(t, path, []byte(content), 0o755)
				return path
			}
			provisioned := filepath.Join(root, "provisioned")
			write("config/projects-changed.sh", "#!/bin/sh\nexit 0\n")
			write("scripts/reconcile-integrations.sh", "#!/bin/sh\n: > '"+provisioned+"'\n")
			hook := write("config/agents/sample/provision.sh", "#!/bin/sh\n")
			if scenario.customHook {
				hook = write("operator/hook.sh", "#!/bin/sh\n")
			}
			write("config/agents/sample/integration.json", `{"schema_version":2,"provision":"provision.sh","check":"sample-check"}`)
			catalog, err := config.LoadCatalog(root)
			if err != nil {
				t.Fatal(err)
			}
			executor := &movedCommandExecutor{provisioned: provisioned, appliedSettingsExecutor: &appliedSettingsExecutor{
				retryableIntegrationExecutor: &retryableIntegrationExecutor{},
				settings: map[string]string{"DEV_USER": "dev", "DEV_UID": "1001", "AGENT_sample_COMMAND": scenario.applied.command, "AGENT_sample_CHECK": scenario.applied.check,
					"AGENT_sample_PROVISION": scenario.recordedRoot + "/config/agents/sample/provision.sh"}}}
			desired := Runtime{RepositoryRoot: root, Executor: executor, Integrations: catalog.Integrations(), Profiles: []profile.Definition{},
				Incus: &testkit.Incus{Reconcile: ports.ReconcileState{InstanceFound: true, Instance: ports.InstanceInfo{Status: "Running"}}},
				Yard:  domain.Context{YardName: "sample", IncusProject: "p", YardInstanceName: "i", DevUser: "dev", DevUID: 1001},
				Environment: []string{"CODING_TOOL_INTEGRATIONS=sample", "AGENT_sample_CHECK=" + scenario.desired.check, "AGENT_sample_PROVISION=" + hook,
					"AGENT_sample_COMMAND=" + scenario.desired.command}}
			ctx := context.Background()
			applied, err := desired.AppliedIntegrationConfiguration(ctx)
			if err != nil {
				t.Fatal(err)
			}
			repair, err := desired.withAppliedIntegrationSettings(applied.Settings, applied.Identity)
			if err != nil {
				t.Fatal(err)
			}
			repair = repair.WithInstalledConfiguration()
			plan, err := repair.IntegrationPlan(ctx)
			if err != nil || !plan.Changed {
				t.Fatalf("installed yard needs no repair: %#v %v", plan, err)
			}
			if err := repair.ApplyIntegrations(ctx, plan); err != nil {
				t.Fatalf("installed repair: %v", err)
			}
			if got := (names{executor.settings["AGENT_sample_COMMAND"], executor.settings["AGENT_sample_CHECK"]}); executor.captures != 1 || got != scenario.want {
				t.Fatalf("recorded names = %+v after %d captures, want %+v", got, executor.captures, scenario.want)
			}
			if plan, err := repair.IntegrationPlan(ctx); err != nil || plan.Changed {
				t.Fatalf("repaired yard did not converge: %#v %v", plan, err)
			}
		})
	}
}
