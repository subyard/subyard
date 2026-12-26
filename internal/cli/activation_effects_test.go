package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/testkit"
)

// guestActivation is a guest whose integration inventory needs one repair and
// whose materialized config differs. It records every effect in order.
type guestActivation struct {
	activationIntegrationExecutor
	configs    installedConfigRepairExecutor
	effects    []string
	integrated bool
	configErr  error
}

func (guest *guestActivation) Exec(ctx context.Context, project, instance string, request ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
	command := request.Command
	if len(command) != 5 || command[0] != "python3" || command[3] != reconcileruntime.IntegrationInventoryReader() {
		return guest.activationIntegrationExecutor.Exec(ctx, project, instance, request)
	}
	if mode := command[4]; !slices.Contains([]string{"observe", "observe-applied", "selection", "settings"}, mode) {
		guest.effects = append(guest.effects, "integrations "+mode)
		guest.integrated = guest.integrated || mode == "commit"
	}
	digest := strings.Repeat("a", 64)
	if guest.integrated {
		digest = strings.Repeat("b", 64)
	}
	return ports.InstanceExecResult{Stdout: fmt.Appendf(nil, `{"fingerprint":%q,"changed":%t}`, digest, !guest.integrated)}, nil
}

func (guest *guestActivation) ApplyConfig(_ context.Context, yard string, _ *ports.ConfigConsent) error {
	guest.effects = append(guest.effects, "config "+yard)
	guest.configs.ready = guest.configErr == nil
	return guest.configErr
}

// Release activation repairs a yard's integrations before its config. A run that
// stops between the two leaves a journal that the next process completes without
// repeating the committed repair.
func TestMaterializedActivationResumesBetweenIntegrationsAndConfig(t *testing.T) {
	cliFixture := newFixture(t, withWorkingDir(""))
	root, home := cliFixture.Root, cliFixture.ConfigHome
	rules := filepath.Join(root, "repo.rules")
	writeCLIFile(t, rules, "allow_rule()\n", 0o600)
	writeCLIFile(t, filepath.Join(root, "config/agents.env"), "CODING_TOOL_INTEGRATIONS=codex\nAGENT_codex_RULES="+rules+"\nAGENT_codex_RULES_DEST=.codex/rules/repo.rules\n", 0o600)
	writeConfigCommandFile(t, filepath.Join(root, "scripts/reconcile-integrations.sh"), "#!/bin/sh\n", 0o700)
	writeConfigCommandFile(t, filepath.Join(root, "config/projects-changed.sh"), "#!/bin/sh\n", 0o700)
	writeConfigCommandFile(t, filepath.Join(home, "host-id"), "host-a\n") // An installation without it is never read.
	loaded := loadConfigCommandContext(t, root, cliFixture.Environment, "default")
	assets, err := settings.EffectiveAssets(loaded)
	if err != nil || len(assets) != 1 {
		t.Fatalf("assets=%v err=%v", assets, err)
	}
	hash, err := hashRegularFile(assets[0].Source)
	if err != nil {
		t.Fatal(err)
	}
	guest := &guestActivation{configs: installedConfigRepairExecutor{destination: assets[0].Destination, hash: hash}, configErr: errors.New("interrupted")}
	instance := ports.InstanceInfo{Project: loaded.Context.IncusProject, Name: loaded.Context.YardInstanceName, Type: domain.YardContainer, Status: "Running"}
	incus := &testkit.Incus{Reconcile: ports.ReconcileState{InstanceFound: true, Instance: instance}, Instances: map[string]ports.InstanceInfo{instance.Project + "/" + instance.Name: instance}}
	run := func() (*releasetransition.Outcome, error) {
		t.Helper()
		program := cliFixture.New(Options{RepositoryRoot: root, Environment: cliFixture.Environment, Stdout: io.Discard, Stderr: io.Discard,
			Incus: incus, Executor: &guest.configs, Config: guest,
			InitPlatform: reconcileruntime.Runtime{RepositoryRoot: root, Incus: incus, Executor: guest, Integrations: []profile.IntegrationDefinition{}, Environment: []string{}, Yard: loaded.Context, Stderr: io.Discard}})
		transition, err := releasetransition.NewV2Transition(releasetransition.V2Options{ConfigHome: home,
			Releases: releasetransition.ReleasePair{From: "release-a", Target: "release-a"},
			ObserveLinks: func(context.Context) (releasetransition.ReleaseLinks, error) {
				return releasetransition.ReleaseLinks{Active: "release-a"}, nil
			},
			RegistryPayload: []byte(`{"schemaVersion":2,"minimumEpochs":{"settings":1},"currentEpochs":{"settings":1},"migrations":[]}`),
			ArtifactDigest:  releasetransition.Fingerprint(strings.Repeat("a", 64)),
			Reconcilers: []releasetransition.V2ActivationReconciler{&materializedConfigActivationReconciler{cli: program, yard: "default",
				configHome: home, allLocal: true, scopeResolved: true}},
			VerifyAuthorization: func(releasetransition.PlanToken, releasetransition.Authorization) bool { return true },
		})
		if err != nil {
			t.Fatal(err)
		}
		inspection, err := transition.Inspect(context.Background(), releasetransition.Goal{Target: "release-a", Direction: releasetransition.DirectionActivateTarget})
		if err != nil || len(inspection.Blockers) != 0 {
			t.Fatalf("inspection=%+v err=%v", inspection, err)
		}
		guest.effects = nil
		outcome, err := transition.Converge(context.Background(), releasetransition.Execution{Plan: inspection.Plan})
		return &outcome, err
	}
	stopped, err := run()
	if err != nil || stopped.Status != releasetransition.StatusRecovering || stopped.Transaction == nil {
		t.Fatalf("stopped=%+v err=%v", stopped, err)
	}
	if want := []string{"integrations apply", "integrations configs-prepare", "integrations configs-commit",
		"integrations commit", "integrations capture-settings", "config default"}; !slices.Equal(guest.effects, want) {
		t.Fatalf("effects %q, want %q", guest.effects, want)
	}
	guest.configErr = nil
	resumed, err := run()
	if err != nil || resumed.Status != releasetransition.StatusReady || resumed.Transaction == nil || *resumed.Transaction != *stopped.Transaction {
		t.Fatalf("resumed=%+v err=%v, want transaction %v", resumed, err, *stopped.Transaction)
	}
	if want := []string{"integrations capture-settings", "config default"}; !slices.Equal(guest.effects, want) {
		t.Fatalf("resumed effects %q, want %q", guest.effects, want)
	}
}
