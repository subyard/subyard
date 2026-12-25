package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/testkit"
)

// On a set-up host without jq the gate reads the answer that this release's own
// owner gives. A missing package is no state of the release: init must get
// through and install it. Whoever removes a yard is not told to set it up.
func TestReleaseGateAdmitsCommandsOnAHostWithoutJQ(t *testing.T) {
	scenario := newYardFailureScenario(t, false, true, "default")
	fixture := scenario.fixture
	root := fixture.cli.options.RepositoryRoot
	testkit.WriteFile(t, scenario.runtime.state("default"), []byte(strings.Repeat("b", 64)), 0o600)
	handler := filepath.Join(root, "config/profiles/sample/runtime.sh")
	body := strings.TrimPrefix(string(mustReadConfigFixture(t, handler)), "#!/bin/sh\n")
	testkit.WriteFile(t, handler, []byte("#!/bin/sh\njq -n 1 >/dev/null || exit\n"+body), 0o700)

	answer := filepath.Join(root, "owner-answer.json")
	sealCurrentEngine(t, fixture.configApplyRepairFixture, `#!/bin/sh
if [ "$1" = --version ]; then echo 'yard-engine 1.2.3'; exit; fi
[ "$1" = _release-transition ] && exec cat '`+answer+"'\nexit 64\n")
	request, _ := repairRequest(t, fixture)
	scenario.request.ArtifactDigest = request.ArtifactDigest

	options := fixture.cli.options
	options.Environment = append(options.Environment, "PATH="+pathWithoutJQ(t))
	scenario.fixture.cli.options = options
	response, err := json.Marshal(scenario.invoke(t, releasetransition.ProcessInspect, nil))
	if err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, answer, response, 0o600)

	options.InitPlatform = newInitPlatformFixture()
	run := func(arguments ...string) string {
		var output bytes.Buffer
		options.Arguments, options.Stdout, options.Stderr = append([]string{"-Y", "default"}, arguments...), &output, &output
		mustNew(t, options).Run(context.Background())
		return output.String()
	}
	for _, arguments := range [][]string{{"init", "--yes"}, {"stop"}, {"teardown"}, {"teardown", "--full", "--yes"}} {
		output := run(arguments...)
		if strings.Contains(output, mutationGateRefusalPrefix) {
			t.Errorf("yard %s stopped at the release gate: %s\nowner: %s", arguments[0], output, response)
		}
		refused := strings.Contains(output, "not installed on this host: jq; run sudo apt-get install jq, then repeat the command")
		if refused != (arguments[0] == "teardown") {
			t.Errorf("yard %s refused for jq = %t: %s", arguments[0], refused, output)
		}
	}

	// A handler that refuses for another reason still closes the gate.
	for body, want := range map[string]string{
		`echo 'subyard-profile-observation-refusal-v1 {"message":"foreign files in the yard","retry":"run yard status"}' >&2; jq -n 1`: "foreign files in the yard",
		"exit 1": "sample-runtime observation failed (native-exit-1)",
	} {
		testkit.WriteFile(t, handler, []byte("#!/bin/sh\n"+body+"\n"), 0o700)
		response, err := json.Marshal(scenario.invoke(t, releasetransition.ProcessInspect, nil))
		if err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, answer, response, 0o600)
		outcome, err := mustNew(t, options).inspectMutationGate(context.Background(), "default")
		if text := fmt.Sprintf("%+v", outcome); err != nil || outcome == nil || !strings.Contains(text, want) || strings.Contains(text, "not installed on this host") {
			t.Errorf("handler %q: %s, %v", body, text, err)
		}
	}
}

// An update is refused in its plan, once and beside the other findings, also when
// no observation needs jq; a repair of the installed release at its preflight.
func TestUpdateOfASetUpHostWithoutJQIsRefusedInItsPlan(t *testing.T) {
	for _, handler := range []string{"jq -n 1", `echo '{"state":"absent","actual":"","desired":""}'`} {
		scenario := newYardFailureScenario(t, true, true, "default")
		program := scenario.fixture.cli
		root := program.options.RepositoryRoot
		testkit.WriteFile(t, filepath.Join(root, "config/profiles/sample/runtime.sh"), []byte("#!/bin/sh\n"+handler+"\n"), 0o700)
		options := program.options
		options.Environment = append(options.Environment, "PATH="+pathWithoutJQ(t))
		owner := func(id string) *profileRuntimeActivationReconciler {
			return mustNew(t, options).profileActivationReconciler(scenario.request, id).(*profileRuntimeActivationReconciler)
		}
		links := releasetransition.ReleaseLinks{Active: "release-installed"}
		transition, err := releasetransition.NewV2Transition(releasetransition.V2Options{
			ConfigHome: testkit.TempDir(t), Releases: releasetransition.ReleasePair{From: links.Active, Target: "release-current"},
			RegistryPayload:     []byte(`{"schemaVersion":2,"minimumEpochs":{"settings":1},"currentEpochs":{"settings":1},"migrations":[]}`),
			ArtifactDigest:      releasetransition.Fingerprint(strings.Repeat("d", 64)),
			Reconcilers:         []releasetransition.V2ActivationReconciler{owner("sample-runtime"), owner("core-guest-runtime"), refusingReconciler{}},
			VerifyAuthorization: func(releasetransition.PlanToken, releasetransition.Authorization) bool { return true },
			ObserveLinks:        func(context.Context) (releasetransition.ReleaseLinks, error) { return links, nil },
			ActivateLinks: func(context.Context, releasetransition.ReleasePair) (releasetransition.ReleaseLinks, error) {
				return links, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		inspection, err := transition.Inspect(context.Background(), releasetransition.Goal{Target: "release-current", Direction: releasetransition.DirectionActivateTarget})
		if err != nil {
			t.Fatal(err)
		}
		blockers := fmt.Sprintf("%+v", inspection.Blockers)
		if len(inspection.Blockers) != 2 || strings.Count(blockers, "not installed on this host: jq") != 1 || !strings.Contains(blockers, "apt-get install jq, then repeat the command") {
			t.Errorf("handler %q: blockers = %s", handler, blockers)
		}
		repair := owner("core-guest-runtime")
		if _, err := repair.Observe(context.Background(), releasetransition.ReleasePair{From: "release-current", Target: "release-current"}, links); err != nil {
			t.Errorf("handler %q: the installed release is refused: %v", handler, err)
		}
		if err := repair.PreflightActivation(context.Background()); err == nil || !strings.Contains(err.Error(), "not installed on this host: jq") {
			t.Errorf("handler %q: repair preflight: %v", handler, err)
		}
		// Pending source migrations hide the yards from the plan.
		pending := owner("core-guest-runtime")
		pending.request.ConfigHome = testkit.TempDir(t)
		if _, err := pending.Observe(context.Background(), releasetransition.ReleasePair{From: links.Active, Target: "release-current"}, links); err == nil || !strings.Contains(err.Error(), "not installed on this host: jq") {
			t.Errorf("handler %q: update with pending migrations: %v", handler, err)
		}
	}
}

// The teardown of a reset needs jq before the first stage could install it.
func TestResetInstallsJQBeforeItsTeardown(t *testing.T) {
	fixture := newFixture(t, withWorkingDir(""))
	platform := &resetOrderPlatform{initPlatformFixture: newInitPlatformFixture()}
	platform.converged[ports.ReconcileStageIncus] = false
	program := fixture.New(Options{Program: "yard", Arguments: []string{"init", "--reset", "--yes"},
		Environment: append(fixture.Environment, "PATH="+pathWithoutJQ(t)), InitPlatform: platform})
	if code := program.Run(context.Background()); code != 0 || !slices.Equal(platform.beforeTeardown, []ports.ReconcileStageID{ports.ReconcileStageIncus}) {
		t.Fatalf("code %d, stages before the teardown = %v", code, platform.beforeTeardown)
	}
}

type resetOrderPlatform struct {
	*initPlatformFixture
	beforeTeardown []ports.ReconcileStageID
}

func (platform *resetOrderPlatform) Teardown(ctx context.Context) error {
	platform.beforeTeardown = slices.Clone(platform.applied)
	return platform.initPlatformFixture.Teardown(ctx)
}

// A handler that fails without jq is refused with the command that installs it;
// one that needs no jq works, and its own usage error stays its own.
func TestResourcePlanOnAHostWithoutJQ(t *testing.T) {
	fixture, _ := newResourceExactFixture(t)
	nativeInstallationFixture(t, fixture.Environment)
	program := fixture.New(Options{Environment: append(fixture.Environment, "PATH="+pathWithoutJQ(t))})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	definition, _ := program.resources.Lookup("demo")
	for body, want := range map[string]string{
		"jq -n 1":                   "not installed on this host: jq; run sudo apt-get install jq, then repeat the command",
		"exec 2>/dev/null; jq -n 1": "prepare failed: exit status 127",
		"echo '{}'":                 "",
		"echo usage >&2; exit 2":    "usage",
	} {
		testkit.WriteFile(t, definition.HandlerPath(), []byte("#!/bin/sh\n"+body+"\n"), 0o700)
		_, err := program.prepareResource(context.Background(), loaded, definition, []string{"view"})
		if (err == nil) != (want == "") || err != nil && (!strings.Contains(err.Error(), want) || !strings.Contains(want, "jq") && strings.Contains(err.Error(), "jq")) {
			t.Errorf("handler %q: %v", body, err)
		}
	}
}

// pathWithoutJQ is the PATH of this host without jq.
func pathWithoutJQ(t *testing.T) string {
	t.Helper()
	bin := testkit.TempDir(t)
	for _, directory := range filepath.SplitList(os.Getenv("PATH")) {
		entries, _ := os.ReadDir(directory)
		for _, entry := range entries {
			if entry.Name() != "jq" {
				_ = os.Symlink(filepath.Join(directory, entry.Name()), filepath.Join(bin, entry.Name()))
			}
		}
	}
	return bin
}
