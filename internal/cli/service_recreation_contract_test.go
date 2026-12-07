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

	"github.com/Subyard/Subyard/internal/adapters/hostruntime"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/migration"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/testkit"
)

// releaseRuntimeFixture is a runtime root whose active release is previous-release.
func releaseRuntimeFixture(t *testing.T) string {
	t.Helper()
	root := testkit.TempDir(t)
	if err := os.MkdirAll(filepath.Join(root, "releases/previous-release"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("releases/previous-release", filepath.Join(root, "current")); err != nil {
		t.Fatal(err)
	}
	return root
}

// The release transition entry point binds recreation onto the native broker owner.
func TestReleaseTransitionReconcilersBindServiceRecreation(t *testing.T) {
	program, _, _, _, _ := serviceRecreationFixtureFor(t, "test-vm-broker")
	home := environmentValue(program.options.Environment, "SUBYARD_CONFIG_HOME")
	runtimeRoot := releaseRuntimeFixture(t)
	for _, test := range []struct {
		target    releasetransition.ReleaseID
		direction releasetransition.Direction
		bound     bool
	}{
		{"next-release", releasetransition.DirectionActivateTarget, true},
		{"previous-release", releasetransition.DirectionActivateTarget, true},
		{"next-release", releasetransition.DirectionActivatePrevious, false},
	} {
		request := releasetransition.ProcessRequest{ConfigHome: home, RuntimeRoot: runtimeRoot, Target: test.target, Direction: test.direction}
		var broker *activationStageReconciler
		for _, owner := range program.releaseTransitionReconcilers(request) {
			if stage, ok := owner.(*activationStageReconciler); ok && stage.ID() == "test-vm-broker" {
				broker = stage
			}
		}
		if broker == nil || (broker.recreation != nil) != test.bound {
			t.Fatalf("%+v: broker owner %+v", test, broker)
		}
	}
}

// A refused recreation keeps the previous engine on the next same-release gate.
func TestRefusedRecreationStaysRefusedOnSameReleaseGate(t *testing.T) {
	_, _, selection, stage, calls := serviceRecreationFixture(t)
	foreign := selection.record
	foreign.Owner = strings.Repeat("f", 32)
	if err := selection.registry.Remove(selection.record, selection.publication); err != nil {
		t.Fatal(err)
	}
	if err := selection.registry.Save(foreign); err != nil {
		t.Fatal(err)
	}
	for _, releases := range []releasetransition.ReleasePair{{From: "previous-release", Target: "next-release"}, {From: "next-release", Target: "next-release"}} {
		links := releasetransition.ReleaseLinks{Active: releases.Target}
		observed, err := stage.Observe(context.Background(), releases, links)
		if err != nil || !observed.Converged || len(observed.Warnings) != 1 || !strings.Contains(observed.Warnings[0], "keeps its previous engine") {
			t.Fatalf("%+v: refused observation %+v %v", releases, observed, err)
		}
		if err := stage.Reconcile(context.Background(), links); err != nil || len(calls.calls) != 0 || len(calls.platform.applied) != 0 {
			t.Fatalf("%+v: refused runtime changed: %v %v %v", releases, err, calls.calls, calls.platform.applied)
		}
	}
}

// legacyTestYardFixture registers a pre-v0.11 test yard beside a default yard.
func legacyTestYardFixture(t *testing.T) (*CLI, string) {
	t.Helper()
	cliFixture := newFixture(t, withWorkingDir(""))
	root, environment := cliFixture.Root, cliFixture.Environment
	home := environmentValue(environment, "SUBYARD_CONFIG_HOME")
	writeConfigCommandFile(t, filepath.Join(home, "yards", legacyTestYardName, "config.env"), "SSH_PORT=2240\n")
	program := cliFixture.New(Options{RepositoryRoot: root, Environment: environment, Incus: &testkit.Incus{}})
	return program, home
}

func TestLegacyTestYardIsLeftToItsRecreation(t *testing.T) {
	t.Run("readiness-warning", func(t *testing.T) {
		program, home := legacyTestYardFixture(t)
		request := releasetransition.ProcessRequest{ConfigHome: home}
		applicability, err := program.brokerActivationWithFiles(request, nil).inspectApplicability(context.Background())
		if err != nil || !slices.Contains(applicability.warnings, legacyTestYardWarning) {
			t.Fatalf("legacy warning: %+v %v", applicability, err)
		}
	})
	t.Run("config-targets", func(t *testing.T) {
		program, _ := legacyTestYardFixture(t)
		legacy, err := program.loadContext(legacyTestYardName)
		if err != nil {
			t.Fatal(err)
		}
		if targets, err := program.releaseConfigTargets(context.Background(), legacy, false); err != nil || len(targets) != 0 {
			t.Fatalf("release work selected the legacy yard: %+v %v", targets, err)
		}
		if targets, err := program.localConfigTargets(legacy, false); err != nil || len(targets) != 1 {
			t.Fatalf("ordinary config work lost the legacy yard: %+v %v", targets, err)
		}
		all, err := program.releaseConfigTargets(context.Background(), legacy, true)
		if err != nil || slices.ContainsFunc(all, func(target configTarget) bool { return target.Name == legacyTestYardName }) || len(all) == 0 {
			t.Fatalf("all-local release work: %+v %v", all, err)
		}
	})
	t.Run("registered-yard-migration", func(t *testing.T) {
		program, home := legacyTestYardFixture(t)
		request := releasetransition.ProcessRequest{ConfigHome: home}
		owner, ok := program.registeredYardMigration(request, false, legacyTestYardName).(*migration.RegisteredYardMigration)
		if !ok {
			t.Fatal("registered yard migration owner changed type")
		}
		if targets, err := owner.LoadTargets(context.Background(), nil); err != nil || len(targets) != 0 {
			t.Fatalf("legacy yard became a migration target: %+v %v", targets, err)
		}
	})
}

// Prospective materialized activation leaves a staged legacy yard to its recreation.
func TestPreparedActivationSkipsLegacyTestYard(t *testing.T) {
	fixture := newSourceScopeFixture(t)
	reconciler := fixture.reconciler(false).materializedConfigActivationReconciler
	reconciler.allLocal = true
	releases := releasetransition.ReleasePair{From: "release-b", Target: "release-b"}
	plan := func(names []string, snapshots map[string]config.PersistentFileSnapshot) releasetransition.V2SourceActivationPlan {
		t.Helper()
		view := preparedActivationSnapshotFixture{home: fixture.configHome, names: names, snapshots: snapshots}
		projected, err := reconciler.PrepareSourceActivation(context.Background(), releases, releasetransition.ReleaseLinks{}, releasetransition.V2SourceActivationView{Settings: view})
		if err != nil {
			t.Fatal(err)
		}
		return projected
	}
	names, err := config.YardNames(fixture.configHome)
	if err != nil {
		t.Fatal(err)
	}
	without := plan(names, map[string]config.PersistentFileSnapshot{})
	legacy := filepath.Join(fixture.configHome, "yards", legacyTestYardName, "config.env")
	with := plan(append(slices.Clone(names), legacyTestYardName), map[string]config.PersistentFileSnapshot{legacy: {Exists: true, Content: []byte("SSH_PORT=2240\n")}})
	if with.Desired != without.Desired {
		t.Fatal("prospective activation planned the legacy yard")
	}
}

// A same-release repair caches each yard's installed view. Teardown still uses
// it; the install after teardown reads the desired context it applies.
func TestRecreationInstallReadsDesiredContextAfterTeardown(t *testing.T) {
	program, _, _, stage, _ := serviceRecreationFixture(t)
	home := environmentValue(program.options.Environment, "SUBYARD_CONFIG_HOME")
	installed, err := program.loadReleaseTransitionContext("fixture-runtime", home, nil)
	if err != nil {
		t.Fatal(err)
	}
	program.activation = &releaseConfiguration{request: releasetransition.ProcessRequest{ConfigHome: home}, repair: true,
		yards: map[string]releaseYardConfiguration{home + "/fixture-runtime": {loaded: installed}}}
	run := stage.recreation.runYard
	var views []string
	stage.recreation.runYard = func(ctx context.Context, yard string, output io.Writer, arguments ...string) error {
		if _, err := program.resolveReleaseTransitionContext(ctx, yard, home); err != nil {
			return err
		}
		views = append(views, arguments[0]+map[bool]string{false: ":installed", true: ":desired"}[program.unobservedReleaseYard(yard, home)])
		return run(ctx, yard, output, arguments...)
	}
	releases := releasetransition.ReleasePair{From: "next-release", Target: "next-release"}
	if _, err := stage.Observe(context.Background(), releases, releasetransition.ReleaseLinks{Active: releases.Target}); err != nil {
		t.Fatal(err)
	}
	if err := stage.Reconcile(context.Background(), releasetransition.ReleaseLinks{Active: releases.Target}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(views, []string{"teardown:installed", "service:desired"}) {
		t.Fatalf("child context views: %v", views)
	}
}

// The engine-only transition ingress hands the engine its broker owner with
// recreation bound.
func TestReleaseTransitionIngressBindsServiceRecreation(t *testing.T) {
	fixture, _, _, _, _ := serviceRecreationFixtureFor(t, "test-vm-broker")
	home := environmentValue(fixture.options.Environment, "SUBYARD_CONFIG_HOME")
	// The ingress verifies the active release's sealed files before composing.
	runtimeRoot := testkit.TempDir(t)
	registry, err := os.ReadFile(frozenRegistryPath(t))
	if err != nil {
		t.Fatal(err)
	}
	writeSealedRollbackTarget(t, runtimeRoot, "0.30.0-aaaaaaaaaaaa", "0.30.0", registry)
	if err := os.Symlink("releases/0.30.0-aaaaaaaaaaaa", filepath.Join(runtimeRoot, "current")); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(releasetransition.ProcessRequest{
		SchemaVersion: releasetransition.ProcessProtocolSchemaV1, Mode: releasetransition.ProcessInspect,
		RuntimeRoot: runtimeRoot, ConfigHome: home, Yard: "default",
		Target: "next-release", Direction: releasetransition.DirectionActivateTarget,
		ArtifactDigest: releasetransition.Fingerprint(strings.Repeat("a", 64)),
	})
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	program := mustNew(t, Options{RepositoryRoot: fixture.options.RepositoryRoot, Environment: fixture.options.Environment,
		Incus: fixture.options.Incus, Stdin: bytes.NewReader(payload), Stdout: io.Discard, Stderr: &stderr})
	executor := releaseTransitionExecutor
	t.Cleanup(func() { releaseTransitionExecutor = executor })
	var broker *activationStageReconciler
	releaseTransitionExecutor = func(_ context.Context, _ string, _ releasetransition.ProcessRequest, _ func(releasetransition.PlanToken, releasetransition.Authorization) bool,
		reconcilers []releasetransition.V2ActivationReconciler, _ []string,
		_ func(releasetransition.ReleasePair) (releasetransition.V2Ingress, error), _ ...*releasetransition.ActivationOnlyRecoveryRequest,
	) (releasetransition.ProcessResponse, error) {
		for _, owner := range reconcilers {
			if stage, ok := owner.(*activationStageReconciler); ok && stage.ID() == "test-vm-broker" {
				broker = stage
			}
		}
		return releasetransition.ProcessResponse{}, errors.New("observed participants")
	}
	if code := program.runReleaseTransition(context.Background(), nil); code != 1 || !strings.Contains(stderr.String(), "observed participants") {
		t.Fatalf("transition ingress: code=%d stderr=%q", code, stderr.String())
	}
	if broker == nil || broker.recreation == nil {
		t.Fatalf("ingress broker owner has no recreation: %+v", broker)
	}
}

// productionBroker is the shipped broker owner, with its projection of
// prepared settings, bound to the recreation fixture's runtime and children.
func productionBroker(t *testing.T) (*CLI, *activationStageReconciler, *serviceRecreationCalls, *int) {
	t.Helper()
	program, _, _, fixture, calls := serviceRecreationFixtureFor(t, "test-vm-broker")
	home := environmentValue(program.options.Environment, "SUBYARD_CONFIG_HOME")
	broker := program.brokerActivationWithFiles(releasetransition.ProcessRequest{ConfigHome: home}, nil)
	broker.platform, broker.recreation = fixture.platform, fixture.recreation
	projections := new(int)
	project := broker.sourceActivation
	broker.sourceActivation = func(ctx context.Context, releases releasetransition.ReleasePair, links releasetransition.ReleaseLinks, view releasetransition.V2SourceActivationView) (releasetransition.V2SourceActivationPlan, error) {
		*projections++
		return project(ctx, releases, links, view)
	}
	return program, broker, calls, projections
}

func TestForwardUpdateConfirmationDisclosesBrokerRecreation(t *testing.T) {
	fixture, root, environment, runtimeRoot := newUpdateReleaseFixture(t)
	program, broker, calls, _ := productionBroker(t)
	brokerRoot := program.options.RepositoryRoot
	// A retiring registry refuses an installation without migration history.
	registry, err := os.ReadFile(shippedRegistryPath(t))
	if err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(brokerRoot, "config", "release-transition.json"), registry, 0o600)
	seedRetiredFloorLedger(t, environmentValue(program.options.Environment, "SUBYARD_CONFIG_HOME"), registry)
	const target = "1.2.3-f16d05ec6b29"
	request := releasetransition.ProcessRequest{
		SchemaVersion: releasetransition.ProcessProtocolSchemaV1, Mode: releasetransition.ProcessInspect,
		RuntimeRoot: runtimeRoot, ConfigHome: environmentValue(program.options.Environment, "SUBYARD_CONFIG_HOME"),
		Target: target, Direction: releasetransition.DirectionActivateTarget,
		ArtifactDigest: releasetransition.Fingerprint(strings.Repeat("a", 64)),
	}
	refuse := func(releasetransition.PlanToken, releasetransition.Authorization) bool { return false }
	response, err := executeReleaseTransitionRequest(context.Background(), brokerRoot, request, refuse,
		[]releasetransition.V2ActivationReconciler{broker}, nil, nil)
	if err != nil || response.Inspection == nil {
		t.Fatalf("inspect changed broker engine: %#v %v", response, err)
	}
	const recreate = "recreate service fixture-service in yard fixture-runtime"
	if !slices.ContainsFunc(response.Inspection.Assessment.Consequences, func(line string) bool { return strings.HasPrefix(line, recreate) }) {
		t.Fatalf("native inspection omitted recreation: %q", response.Inspection.Assessment.Consequences)
	}
	const compact = "compact completed migration history checkpoint"
	const replace = "replace the unfinished release transition with this release's plan, keeping its journal as evidence; completed effects stay in place"
	response.Inspection.Assessment.Consequences = append(response.Inspection.Assessment.Consequences, compact, replace)
	response.Inspection.Decisions = append(response.Inspection.Decisions,
		releasetransition.RedactedDecision{Resource: "migration-history.checkpoint", Scope: "migration-history", Decision: releasetransition.DecisionTransform, Result: "compact-migration-history"},
		releasetransition.RedactedDecision{Resource: "transition.journal", Scope: "migration-history", Decision: releasetransition.DecisionTransform, Result: replace},
		releasetransition.RedactedDecision{Resource: "activation.host-power", Scope: "activation", Decision: releasetransition.DecisionCanonicalize, Result: "converged"},
	)
	serviceProfile := "config/profiles/synthetic-service/profile.json"
	profileData, err := os.ReadFile(filepath.Join(brokerRoot, serviceProfile))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, filepath.Dir(serviceProfile)), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(root, serviceProfile), profileData, 0o644)
	encoded, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	responsePath := filepath.Join(root, "forward-inspection.json")
	testkit.WriteFile(t, responsePath, encoded, 0o600)
	installer := filepath.Join(root, "scripts", "install-runtime-release.sh")
	script, err := os.ReadFile(installer)
	if err != nil {
		t.Fatal(err)
	}
	const inspect = `if [ "$mode" = inspect ]; then`
	const replay = `if [ "$mode" = inspect ] && [ -n "$UPDATE_FORWARD_INSPECTION" ]; then
      cat "$UPDATE_FORWARD_INSPECTION"
      exit 0
    fi
    `
	testkit.WriteFile(t, installer, []byte(strings.Replace(string(script), inspect, replay+inspect, 1)), 0o700)
	var stdout, stderr bytes.Buffer
	update := fixture.New(Options{RepositoryRoot: root, WorkingDir: root, Program: "yard",
		Arguments:   []string{"update", "--version", "1.2.3", "--runtime-root", runtimeRoot},
		Environment: append(environment, "UPDATE_FORWARD_INSPECTION="+responsePath),
		Stdin:       strings.NewReader("n\n"), Stdout: &stdout, Stderr: &stderr})
	update.promptInputTerminal = func() bool { return true }
	if code := update.Run(context.Background()); code == 0 || !strings.Contains(stderr.String(), "operation declined") {
		t.Fatalf("update did not reach confirmation: exit=%d stdout=%s stderr=%s", code, &stdout, &stderr)
	}
	_, prompt, _ := strings.Cut(stdout.String(), "This will:\n")
	plan, _, _ := strings.Cut(prompt, "\nProceed?")
	for _, duplicate := range []string{"transform power-metadata", "canonicalize activation runtime activation.test-vm-broker", "transform migration-history"} {
		if strings.Contains(plan, duplicate) {
			t.Errorf("unexpected %q in confirmation:\n%s", duplicate, plan)
		}
	}
	for _, expected := range append([]string{
		"publish immutable release " + target,
		"canonicalize activation runtime activation.host-power to converged",
		"activate and verify release " + target,
	}, response.Inspection.Assessment.Consequences...) {
		if strings.Count(plan, "  - "+expected+"\n") != 1 {
			t.Fatalf("expected %q once in confirmation, got:\n%s", expected, plan)
		}
	}
	_, details, _ := strings.Cut(plan, "  - "+recreate)
	line, _, _ := strings.Cut(details, "\n")
	for _, removed := range []string{"VMs", "leases", "base images", "/srv volume", "SSH config", "service registration"} {
		if !strings.Contains(line, removed) {
			t.Errorf("recreation did not disclose %q in %q", removed, line)
		}
	}
	if len(calls.calls) != 0 {
		t.Fatalf("broker changed before consent: %v", calls.calls)
	}
}

func TestUpdateConfirmationKeepsUncoveredReleaseSteps(t *testing.T) {
	cli, _, _, _, _ := serviceRecreationFixture(t)
	for _, test := range []struct {
		name, target, desired, step, candidate string
	}{
		{
			name: "missing compaction disclosure", target: "migration-history.checkpoint migration-history",
			desired: "transform compact-migration-history", step: "transform migration-history setting migration-history.checkpoint to compact-migration-history",
			candidate: "apply the exact typed migration and release activation plan",
		},
		{
			name: "different service", target: "activation.fixture-owner activation",
			desired: "canonicalize converged", step: "canonicalize activation runtime activation.fixture-owner to converged",
			candidate: "recreate service other-service in yard fixture-runtime for the new release",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan := domain.OperationPlan{
				Steps: []domain.OperationStep{{ID: "release.resource.0", Decision: domain.StepApply,
					Target: test.target, Desired: test.desired, Consequence: test.step}},
				Consequences: []string{test.candidate, test.step},
			}
			if cli.redundantReleaseConsequences(plan)[test.step] {
				t.Errorf("suppressed %q with unrelated consequence %q", test.step, test.candidate)
			}
		})
	}
}

// brokerUpdate runs `yard update` through the engine with the broker owner.
// With pending source work the engine first projects the broker's Desired
// from the imported settings, then verifies it against the native one.
func brokerUpdate(t *testing.T, program *CLI, broker *activationStageReconciler, pendingSource bool) func() releasetransition.ProcessResponse {
	t.Helper()
	root := program.options.RepositoryRoot
	home := environmentValue(program.options.Environment, "SUBYARD_CONFIG_HOME")
	payload, err := os.ReadFile(shippedRegistryPath(t))
	if err != nil {
		t.Fatal(err)
	}
	writeReleaseTransitionTestFile(t, filepath.Join(root, "config", "release-transition.json"), payload, 0o600)
	seedRetiredFloorLedger(t, home, payload)
	var ingressFactory func(releasetransition.ReleasePair) (releasetransition.V2Ingress, error)
	if pendingSource {
		// The broker yard's port still comes from Git settings; the update
		// imports the same effective port into its local settings first.
		writeConfigCommandFile(t, filepath.Join(home, "yards/fixture-runtime/config.env"), "YARD_KIND=container\n")
		writeConfigCommandFile(t, filepath.Join(home, config.GitSettingsRelativePath, "yards/fixture-runtime/config.env"), "SSH_PORT=3333\n")
		ingress := &brokerSourceIngress{t: t, home: home}
		ingressFactory = func(releasetransition.ReleasePair) (releasetransition.V2Ingress, error) { return ingress, nil }
	}
	runtimeRoot := testkit.TempDir(t)
	for _, release := range []string{"release-a", "release-b"} {
		if err := os.MkdirAll(filepath.Join(runtimeRoot, "releases", release), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("releases/release-a", filepath.Join(runtimeRoot, "current")); err != nil {
		t.Fatal(err)
	}
	request := releasetransition.ProcessRequest{SchemaVersion: releasetransition.ProcessProtocolSchemaV1,
		RuntimeRoot: runtimeRoot, ConfigHome: home, Target: "release-b", Direction: releasetransition.DirectionActivateTarget,
		ArtifactDigest: releasetransition.Fingerprint(strings.Repeat("a", 64))}
	verify := func(releasetransition.PlanToken, releasetransition.Authorization) bool { return true }
	return func() releasetransition.ProcessResponse {
		t.Helper()
		inspect := request
		inspect.Mode = releasetransition.ProcessInspect
		inspected, err := executeReleaseTransitionRequest(context.Background(), root, inspect, verify,
			[]releasetransition.V2ActivationReconciler{broker}, nil, ingressFactory)
		if err != nil || inspected.Inspection == nil {
			t.Fatalf("inspect: %#v %v", inspected, err)
		}
		converge := request
		converge.Mode = releasetransition.ProcessConverge
		converge.Execution = &releasetransition.Execution{Plan: inspected.Inspection.Plan, Authorization: "confirmed"}
		converged, err := executeReleaseTransitionRequest(context.Background(), root, converge, verify,
			[]releasetransition.V2ActivationReconciler{broker}, nil, ingressFactory)
		if err != nil || converged.Outcome == nil {
			t.Fatalf("converge: %#v %v", converged, err)
		}
		return converged
	}
}

// brokerSourceIngress imports the broker yard's local settings as pending
// source work; its prospective view already holds the imported file.
type brokerSourceIngress struct {
	t        *testing.T
	home     string
	imported bool
}

func (source *brokerSourceIngress) path() string {
	return filepath.Join(source.home, "yards", "fixture-runtime", "config.env")
}

func (source *brokerSourceIngress) Inspect(context.Context, *releasetransition.V2IngressBinding) (releasetransition.V2IngressInspection, error) {
	return releasetransition.V2IngressInspection{
		Operations: []releasetransition.V2IngressOperation{{
			Kind: releasetransition.V2SourceImport, Decision: releasetransition.DecisionCanonicalize,
			Expected: releasetransition.Fingerprint(strings.Repeat("a", 64)),
			Desired:  releasetransition.Fingerprint(strings.Repeat("b", 64)),
		}},
		Prospective: source,
	}, nil
}

func (source *brokerSourceIngress) ListYards() ([]string, error) {
	return config.YardNames(source.home)
}

func (source *brokerSourceIngress) ReadSnapshot(path string) (config.PersistentFileSnapshot, error) {
	if path == source.path() {
		return config.PersistentFileSnapshot{Exists: true, Content: []byte("YARD_KIND=container\nSSH_PORT=3333\n")}, nil
	}
	return config.ReadPersistentFileSnapshot(source.home, path)
}

func (source *brokerSourceIngress) Observe(context.Context, releasetransition.V2IngressStep) (releasetransition.Fingerprint, error) {
	if source.imported {
		return releasetransition.Fingerprint(strings.Repeat("b", 64)), nil
	}
	return releasetransition.Fingerprint(strings.Repeat("a", 64)), nil
}

func (source *brokerSourceIngress) Apply(context.Context, releasetransition.V2IngressStep) error {
	writeReleaseTransitionTestFile(source.t, source.path(), []byte("YARD_KIND=container\nSSH_PORT=3333\n"), 0o600)
	source.imported = true
	return nil
}

func (*brokerSourceIngress) Verify(context.Context, releasetransition.V2IngressStep) error {
	return nil
}

// deferBrokerYard models release repair with pending configuration of the
// broker yard, which leaves that yard to its own decision.
func deferBrokerYard(program *CLI) {
	program.activation = &releaseConfiguration{repair: true, yards: map[string]releaseYardConfiguration{}}
	program.activation.pending.record(map[string]bool{"fixture-runtime": true})
}

// The projection of prepared settings and the native observation derive the
// same Desired for every broker yard state.
func TestBrokerProjectionMatchesNativeDesired(t *testing.T) {
	for _, state := range []string{"absent", "unfinished-init", "running", "deferred"} {
		t.Run(state, func(t *testing.T) {
			program, broker, calls, projections := productionBroker(t)
			home := environmentValue(program.options.Environment, "SUBYARD_CONFIG_HOME")
			switch state {
			case "absent":
				delete(calls.incus.Instances, calls.key)
			case "unfinished-init":
				half := calls.instance
				half.Config = maps.Clone(half.Config)
				half.Config["user.subyard.initialized"] = "false"
				calls.incus.Instances[calls.key] = half
			case "deferred":
				deferBrokerYard(program)
			}
			names, err := config.YardNames(home)
			if err != nil {
				t.Fatal(err)
			}
			releases := releasetransition.ReleasePair{From: "release-a", Target: "release-b"}
			view := releasetransition.V2SourceActivationView{Settings: preparedActivationSnapshotFixture{home: home, names: names}}
			projected, err := broker.PrepareSourceActivation(context.Background(), releases, releasetransition.ReleaseLinks{Active: releases.From}, view)
			if err != nil || *projections != 1 {
				t.Fatalf("projection: %+v %v (%d)", projected, err, *projections)
			}
			native, err := broker.Observe(context.Background(), releases, releasetransition.ReleaseLinks{Active: releases.From})
			if err != nil || native.Desired != projected.Desired {
				t.Fatalf("native Desired %s differs from projected %s: %v", native.Desired, projected.Desired, err)
			}
		})
	}
}

// An update whose reinstall fails reports its next step; retrying the update
// finishes the release ready and keeps naming the reinstall, whether the
// failed install left no runtime or a half-initialized one, and whether the
// update also carries pending source work.
func TestRetriedUpdateAfterFailedReinstallEndsReadyWithItsNextStep(t *testing.T) {
	for _, half := range []bool{false, true} {
		for _, pendingSource := range []bool{false, true} {
			t.Run(fmt.Sprintf("half=%v/pending-source=%v", half, pendingSource), func(t *testing.T) {
				program, broker, calls, projections := productionBroker(t)
				calls.fail, calls.halfInstall = "service", half
				update := brokerUpdate(t, program, broker, pendingSource)
				install := "yard service install fixture-service --yard fixture-runtime"
				failed := update()
				if failed.Outcome.Status == releasetransition.StatusReady || !strings.Contains(fmt.Sprintf("%+v", *failed.Outcome), install) {
					t.Fatalf("failed reinstall outcome: %+v", failed.Outcome)
				}
				retried := update()
				if retried.Outcome.Status != releasetransition.StatusReady ||
					!slices.ContainsFunc(retried.Outcome.Warnings, func(warning string) bool { return strings.Contains(warning, install) }) {
					t.Fatalf("retried update outcome: %+v", retried.Outcome)
				}
				if want := [][]string{{"stop"}, {"-Y", "fixture-runtime", "teardown", "--yes"}, {"-Y", "fixture-runtime", "service", "install", "fixture-service", "--yard", "fixture-runtime", "--yes"}}; !slices.EqualFunc(calls.calls, want, slices.Equal) {
					t.Fatalf("retry repeated effects: %v", calls.calls)
				}
				if pendingSource != (*projections != 0) {
					t.Fatalf("source projections: %d", *projections)
				}
				if values, err := config.ReadAssignments(filepath.Join(environmentValue(program.options.Environment, "SUBYARD_CONFIG_HOME"), "yards/fixture-runtime/config.env")); err != nil || values["SSH_PORT"] != "3333" {
					t.Fatalf("pending source work did not finish: %v %v", values, err)
				}
			})
		}
	}
}

// An update with pending source work ends ready whatever state the broker
// yard is in: the engine verifies the projected Desired against the native one.
func TestUpdateWithPendingSourceWorkEndsReadyForEveryBrokerState(t *testing.T) {
	install := "yard service install fixture-service --yard fixture-runtime"
	for _, state := range []string{"absent", "unfinished-init", "running", "deferred"} {
		t.Run(state, func(t *testing.T) {
			program, broker, calls, projections := productionBroker(t)
			switch state {
			case "absent":
				delete(calls.incus.Instances, calls.key)
			case "unfinished-init":
				half := calls.instance
				half.Config = maps.Clone(half.Config)
				half.Config["user.subyard.initialized"] = "false"
				calls.incus.Instances[calls.key] = half
			case "running":
				calls.sameEngine = true
			case "deferred":
				deferBrokerYard(program)
			}
			outcome := brokerUpdate(t, program, broker, true)().Outcome
			if outcome.Status != releasetransition.StatusReady || *projections == 0 {
				t.Fatalf("update with pending source work: %+v (%d projections)", outcome, *projections)
			}
			if named := slices.ContainsFunc(outcome.Warnings, func(warning string) bool { return strings.Contains(warning, install) }); named != (state == "absent" || state == "unfinished-init") {
				t.Fatalf("reinstall warning: %v", outcome.Warnings)
			}
			if len(calls.calls) != 0 {
				t.Fatalf("unexpected children: %v", calls.calls)
			}
		})
	}
}

// Refusal happens before both the transition journal and the first destructive child.
func TestRecreationStartPrerequisitesRefuseBeforeJournalAndTeardown(t *testing.T) {
	for _, state := range []string{"unread-init", "unread-migration", "unbound"} {
		t.Run(state, func(t *testing.T) {
			program, _, _, broker, calls := serviceRecreationFixture(t)
			home := environmentValue(program.options.Environment, "SUBYARD_CONFIG_HOME")
			currentState := state
			prepared := 0
			calls.prepareRecreation = func() error {
				prepared++
				if currentState == "unbound" {
					currentState = "unread-init"
				}
				return nil
			}
			unsafeRoute := true
			calls.checkRecreation = func() error {
				guard := hostruntime.NetworkGuard{
					State: func() string { return currentState }, NextStep: "yard update",
					Lookup: func(name string) (string, bool) { return name, true },
					Run: func(_ context.Context, name string, args ...string) ([]byte, error) {
						switch name {
						case "systemctl":
							return []byte("active"), nil
						case "NetworkManager":
							return []byte("[device-subyard]\nmatch-device=type:veth,driver:veth,interface-name:tap????????,interface-name:incusbr0\nmanaged=0"), nil
						case "nmcli":
							return []byte("incusbr0:unmanaged"), nil
						case "ip":
							if unsafeRoute {
								return []byte(`[{"dev":"incusbr0"}]`), nil
							}
							return []byte(`[]`), nil
						}
						return nil, errors.New("unexpected guard command")
					},
				}
				return guard.Check(context.Background(), []string{"incusbr0"})
			}
			update := brokerUpdate(t, program, broker, false)
			result := update()
			if result.Outcome.Status != releasetransition.StatusOperatorActionRequired || prepared != 1 || len(calls.calls) != 0 {
				t.Fatalf("unsafe recreation changed runtime or lost preparation: %+v prepared=%d calls=%v", result.Outcome, prepared, calls.calls)
			}
			for _, finding := range []string{"has not read", "default route", "yard update"} {
				if !strings.Contains(result.Outcome.Message+result.Outcome.Retry, finding) {
					t.Errorf("missing %s: %+v", finding, result.Outcome)
				}
			}
			store, err := releasetransition.NewPOSIXV2Store(home)
			if err != nil {
				t.Fatal(err)
			}
			if journal, err := store.ReadCurrentJournal(); err != nil || journal.Exists {
				t.Fatalf("refusal opened transition: %+v %v", journal, err)
			}
			// One reboot loads the prepared binding; a fresh approved update can recreate.
			currentState, unsafeRoute = "loaded", false
			result = update()
			if result.Outcome.Status != releasetransition.StatusReady || len(calls.calls) != 3 {
				t.Fatalf("retry did not recreate: %+v %v", result.Outcome, calls.calls)
			}
		})
	}
}
