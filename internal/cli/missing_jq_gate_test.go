package cli

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/testkit"
)

// newHarnessWithoutJQ converges both yards and then removes jq from the host.
// The sample handler itself works without jq.
func newHarnessWithoutJQ(t *testing.T, path string) *repairHarness {
	t.Helper()
	harness := newRepairHarnessWith(t, func(scenario yardFailureScenario, _ string) {
		options := &scenario.fixture.cli.options
		options.Environment = append(slices.Clone(options.Environment), "PATH="+path)
	})
	harness.scenario.owners = []releasetransition.V2ActivationReconciler{
		mustNew(t, harness.scenario.fixture.cli.options).profileActivationReconciler(harness.scenario.request, "core-guest-runtime")}
	recordReadiness(t, harness.scenario, harness.inspect)
	return harness
}

// A set-up yard on a host without jq needs its init, whatever its handlers
// need. Only init, stop and shell run before that. Every other command is
// refused before consent and any effect, and names one command.
func TestSetUpYardWithoutJQWaitsForItsInit(t *testing.T) {
	path := pathWithoutJQ(t)
	const next, packages = "yard -Y named init", "sudo apt-get install jq"
	for _, row := range []struct{ arguments, names string }{
		{"init", ""},
		{"init --reset", ""},
		{"stop", ""},
		{"shell -- true", ""},
		{"start", next},
		{"config set --scope yard --local SSH_PORT 2230", next},
		{"profile disable owned", next},
		{"integration disable codex", next},
		{"relay down", next},
		{"relay up", next},
		{"provision", next},
		{"teardown", packages},
		{"teardown --full", packages},
	} {
		t.Run(row.arguments, func(t *testing.T) {
			harness := newHarnessWithoutJQ(t, path)
			marker := harness.installRelay(t)
			log, environment := harness.installIncusCLI(t)
			tools, _, _ := strings.Cut(environment[0], string(filepath.ListSeparator))
			environment = []string{tools + string(filepath.ListSeparator) + path}
			if row.arguments == "start" {
				harness.scenario.fixture.setPower(t, "named", "Stopped")
			}
			effects := func() int {
				return harness.effects() + len(mustReadConfigFixtureOrEmpty(marker)) + len(mustReadConfigFixtureOrEmpty(log))
			}
			before, asked := effects(), false
			code, output := harness.runWith(t, environment, func() { asked = true }, append([]string{"-Y", "named"}, strings.Fields(row.arguments)...)...)
			if row.names == "" {
				if code != 0 || effects() == before {
					t.Fatalf("code %d: %s", code, output)
				}
				return
			}
			if code == 0 || asked || effects() != before {
				t.Fatalf("code %d, asked %t: %s", code, asked, output)
			}
			if !strings.Contains(output, "not installed on this host: jq") ||
				strings.Contains(output, next) != (row.names == next) || strings.Contains(output, packages) != (row.names == packages) {
				t.Fatalf("want only %q: %s", row.names, output)
			}
		})
	}
	harness := newHarnessWithoutJQ(t, path)
	before := harness.effects()
	if output := harness.rpcPlanExecute(t, "start", nil, func() {}); !strings.HasPrefix(output, "plan: ") || harness.effects() != before {
		t.Fatalf("RPC start: %s", output)
	}
	if output := harness.rpcPlanExecute(t, "stop", nil, func() {}); output != "executed" {
		t.Fatalf("RPC stop: %s", output)
	}
}

// An update is refused in its plan where a yard is set up, beside the other
// findings and once for its yard, also when that yard waits for its disk-/tmp
// migration. A computer without a local installation has no yard that needs jq.
// Both hold while pending source migrations hide the yards.
func TestUpdateWithoutJQIsRefusedOnlyWhereAYardIsSetUp(t *testing.T) {
	for _, pending := range []bool{false, true} {
		for _, yard := range []string{"cold", "current", "waiting for disk-/tmp"} {
			cold := yard == "cold"
			scenario := newYardFailureScenario(t, true, true, "default")
			markYard(t, scenario.fixture, "default", "true")
			if yard == "waiting for disk-/tmp" {
				for _, instance := range scenario.fixture.cli.options.Incus.(*testkit.Incus).Instances {
					delete(instance.Config, "user.subyard.disk_tmp")
				}
			}
			options := scenario.fixture.cli.options
			options.Environment = append(slices.Clone(options.Environment), "PATH="+pathWithoutJQ(t))
			if cold {
				options.Incus = coldInstalledIncus{options.Incus.(*testkit.Incus)}
			}
			if pending {
				scenario.request.ConfigHome = testkit.TempDir(t)
			}
			links := releasetransition.ReleaseLinks{Active: "release-installed"}
			reconcilers := []releasetransition.V2ActivationReconciler{refusingReconciler{}}
			for _, id := range []string{"sample-runtime", "core-guest-runtime"} {
				reconcilers = append(reconcilers, mustNew(t, options).profileActivationReconciler(scenario.request, id))
			}
			transition, err := releasetransition.NewV2Transition(releasetransition.V2Options{
				ConfigHome: testkit.TempDir(t), Releases: releasetransition.ReleasePair{From: links.Active, Target: "release-current"},
				RegistryPayload:     []byte(`{"schemaVersion":2,"minimumEpochs":{"settings":1},"currentEpochs":{"settings":1},"migrations":[]}`),
				ArtifactDigest:      releasetransition.Fingerprint(strings.Repeat("d", 64)),
				Reconcilers:         reconcilers,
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
			refused, others := 0, 0
			for _, blocker := range inspection.Blockers {
				switch {
				case strings.Contains(blocker.Message, "not installed on this host: jq") && strings.Contains(blocker.Retry, "apt-get install jq, then repeat the command"):
					refused++
				case blocker.Resource == "activation.other-runtime":
					others++
				default:
					t.Errorf("pending %t, yard %s: %+v", pending, yard, blocker)
				}
			}
			want := 1
			if cold {
				want = 0
			}
			if refused != want || others != 1 {
				t.Errorf("pending %t, yard %s: blockers = %+v", pending, yard, inspection.Blockers)
			}
		}
	}
}

// A computer without a local installation runs its commands without jq. An
// invalid configuration is named instead of jq: init could not run with it.
func TestCommandsThatNeedNoLocalYardDoNotAskForJQ(t *testing.T) {
	path := pathWithoutJQ(t)
	for _, row := range []struct {
		arguments     string
		cold, invalid bool
	}{
		{"config unset SSH_PORT --scope yard --local --yes", true, true},
		{"config unset SSH_PORT --scope yard --local --yes", false, true},
		{"config set SSH_PORT 2230 --scope yard --local --yes", true, false},
		{"teardown --yes", true, false},
	} {
		harness := newRepairHarnessWith(t, func(scenario yardFailureScenario, _ string) {
			options := &scenario.fixture.cli.options
			options.Environment = append(slices.Clone(options.Environment), "PATH="+path)
			if row.cold {
				options.Incus = coldInstalledIncus{options.Incus.(*testkit.Incus)}
			}
			if row.invalid {
				file := filepath.Join(scenario.request.ConfigHome, "yards", "default", "config.env")
				testkit.WriteFile(t, file, append(mustReadConfigFixture(t, file), []byte("SSH_PORT=99999\n")...), 0o600)
			}
		})
		code, output := harness.run(t, func() {}, append([]string{"-Y", "default"}, strings.Fields(row.arguments)...)...)
		if strings.Contains(output, "jq") || (code != 0) != row.invalid || strings.Contains(output, "SSH_PORT (local scalar settings): invalid port value") != row.invalid {
			t.Errorf("cold %t: yard %s: code %d: %s", row.cold, row.arguments, code, output)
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
