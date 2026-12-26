package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/releasetransition"
)

type interruptedRenamedSettings struct{ *renamedSettingsActivation }

func (owner interruptedRenamedSettings) Reconcile(ctx context.Context, links releasetransition.ReleaseLinks) error {
	if err := owner.renamedSettingsActivation.Reconcile(ctx, links); err != nil {
		return err
	}
	return errors.New("interrupted after atomic copy")
}

// renamedSettingsFixture declares a synthetic profile that renames a setting and
// introduces a preset setting.
func renamedSettingsFixture(t *testing.T) (*CLI, string) {
	t.Helper()
	f := newFixture(t, withWorkingDir(""))
	if err := os.MkdirAll(filepath.Join(f.Root, "config/profiles/sample"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeCLIFile(t, filepath.Join(f.Root, "config/profiles/sample/renamed-settings.json"), `{"schema_version":1,"settings":[{"from":"RESOURCE_OLD_PORT","to":"RESOURCE_NEW_PORT"}],"introduced":["SAMPLE_ADDED_PORT"]}`, 0o600)
	writeCLIFile(t, filepath.Join(f.Root, "config/profiles/sample/profile.json"), `{"schema_version":1,"selected_provision_only":true,"settings":[{"name":"SAMPLE_ADDED_PORT","type":"port","scopes":["shipped","yard"],"application":"yard-init","minimum":1,"maximum":65535}]}`, 0o600)
	writeCLIFile(t, filepath.Join(f.Root, "config/profiles/sample/yard.env"), "ENVIRONMENT_PROFILES=sample\nSAMPLE_ADDED_PORT=443\n", 0o600)
	home := environmentValue(f.Environment, "SUBYARD_CONFIG_HOME")
	return f.New(Options{RepositoryRoot: f.Root, Environment: f.Environment, Stdout: &strings.Builder{}, Stderr: &strings.Builder{}}), home
}

// A synthetic profile renames a setting and introduces a preset setting; each
// activation copies the former value and adds the preset value in yards that
// select it, and leaves other yards and values assigned in any layer alone.
func TestRenamedSettingsTransitionCopiesFormerValueOnce(t *testing.T) {
	for _, fault := range []string{"uninterrupted", "after-copy"} {
		t.Run(fault, func(t *testing.T) {
			cli, home := renamedSettingsFixture(t)
			yards := map[string]string{
				"selected": "ENVIRONMENT_PROFILES=sample\nRESOURCE_OLD_PORT=51821\n",
				"explicit": "ENVIRONMENT_PROFILES=sample\nRESOURCE_OLD_PORT=51821\nRESOURCE_NEW_PORT=51822\nSAMPLE_ADDED_PORT=8443\n",
				"synced":   "ENVIRONMENT_PROFILES=sample\nRESOURCE_NEW_PORT=51822\n",
				"other":    "ENVIRONMENT_PROFILES=\nRESOURCE_OLD_PORT=51821\n",
			}
			synced := filepath.Join(home, config.GitSettingsRelativePath, "yards", "synced", "config.env")
			if err := os.MkdirAll(filepath.Dir(synced), 0o700); err != nil {
				t.Fatal(err)
			}
			writeCLIFile(t, synced, "SAMPLE_ADDED_PORT=8443\n", 0o600)
			for name, content := range yards {
				if err := os.MkdirAll(filepath.Join(home, "yards", name), 0o700); err != nil {
					t.Fatal(err)
				}
				writeCLIFile(t, filepath.Join(home, "yards", name, "config.env"), content, 0o600)
			}
			var owner releasetransition.V2ActivationReconciler = &renamedSettingsActivation{cli: cli, home: home}
			if fault == "after-copy" {
				owner = interruptedRenamedSettings{&renamedSettingsActivation{cli: cli, home: home}}
			}
			options := releasetransition.V2Options{ConfigHome: home,
				Releases: releasetransition.ReleasePair{From: "release-a", Target: "release-a"},
				ObserveLinks: func(context.Context) (releasetransition.ReleaseLinks, error) {
					return releasetransition.ReleaseLinks{Active: "release-a"}, nil
				},
				RegistryPayload:     []byte(`{"schemaVersion":2,"minimumEpochs":{"settings":1},"currentEpochs":{"settings":1},"migrations":[]}`),
				ArtifactDigest:      releasetransition.Fingerprint(strings.Repeat("a", 64)),
				Reconcilers:         []releasetransition.V2ActivationReconciler{owner},
				VerifyAuthorization: func(releasetransition.PlanToken, releasetransition.Authorization) bool { return true },
			}
			transition, err := releasetransition.NewV2Transition(options)
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			goal := releasetransition.Goal{Target: "release-a", Direction: releasetransition.DirectionActivateTarget}
			preview, err := transition.Inspect(ctx, goal)
			if err != nil || len(preview.Blockers) != 0 || strings.Count(strings.Join(preview.Assessment.Consequences, "\n"), "RESOURCE_OLD_PORT is now RESOURCE_NEW_PORT") != 1 ||
				strings.Count(strings.Join(preview.Assessment.Consequences, "\n"), "now presets SAMPLE_ADDED_PORT") != 1 {
				t.Fatalf("preview=%+v err=%v", preview, err)
			}
			outcome, err := transition.Converge(ctx, releasetransition.Execution{Plan: preview.Plan})
			if fault == "after-copy" {
				if err != nil || outcome.Status != releasetransition.StatusRecovering {
					t.Fatalf("interrupted=%+v err=%v", outcome, err)
				}
				options.Reconcilers = []releasetransition.V2ActivationReconciler{&renamedSettingsActivation{cli: cli, home: home}}
				if transition, err = releasetransition.NewV2Transition(options); err != nil {
					t.Fatal(err)
				}
				resume, inspectErr := transition.Inspect(ctx, goal)
				if inspectErr != nil || len(resume.Blockers) != 0 {
					t.Fatalf("resume=%+v err=%v", resume, inspectErr)
				}
				outcome, err = transition.Converge(ctx, releasetransition.Execution{Plan: resume.Plan})
			}
			if err != nil || outcome.Status != releasetransition.StatusReady {
				t.Fatalf("outcome=%+v err=%v", outcome, err)
			}
			yards["selected"] += "RESOURCE_NEW_PORT='51821'\nSAMPLE_ADDED_PORT='443'\n"
			for name, want := range yards {
				if content, _ := os.ReadFile(filepath.Join(home, "yards", name, "config.env")); string(content) != want {
					t.Fatalf("yard %s:\n%s", name, content)
				}
			}
			repeat, err := transition.Inspect(ctx, goal)
			if err != nil || len(repeat.Blockers) != 0 || repeat.Assessment.Changed {
				t.Fatalf("repeat=%+v err=%v", repeat, err)
			}
		})
	}
}
