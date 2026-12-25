package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/testkit"
)

// receiveSource is connectedConfigSource with a Git identity to commit with.
func receiveSource(t *testing.T) (fixture *cliFixture, handler *rpcHandler, checkout, publisher string) {
	fixture, handler, checkout, publisher = connectedConfigSource(t)
	for _, name := range []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL"} {
		handler.cli.env[name] = "test@invalid"
	}
	return fixture, handler, checkout, publisher
}

// receivePublish commits files on another host and pushes them.
func receivePublish(t *testing.T, publisher, subject string, files map[string]string) {
	t.Helper()
	for path, content := range files {
		writeConfigCommandFile(t, filepath.Join(publisher, path), content)
	}
	commitConfigSource(t, publisher, subject)
	runConfigSyncGit(t, publisher, "push", "-q")
}

func receivePlan(t *testing.T, handler *rpcHandler, id string, arguments ...string) (appoperation.ExactPlan, error) {
	t.Helper()
	params, _ := json.Marshal(map[string]any{"command": "config", "arguments": arguments, "exact": true, "stepSchema": 1})
	value, err := handler.Handle(context.Background(), rpc.Call{Method: rpc.MethodOperationPlan, OperationID: id, Params: params}, nil)
	if err != nil {
		return appoperation.ExactPlan{}, err
	}
	return value.(appoperation.ExactPlan), nil
}

func receiveExecute(handler *rpcHandler, id string, plan appoperation.ExactPlan) error {
	params, _ := json.Marshal(map[string]any{"confirmed": true, "digest": plan.Digest})
	_, err := handler.Handle(context.Background(), rpc.Call{Method: rpc.MethodOperationExecute, OperationID: id, Params: params}, nil)
	return err
}

func receiveSteps(plan appoperation.ExactPlan, prefix string) (steps []domain.OperationStep) {
	for _, step := range plan.Plan.Steps {
		if strings.HasPrefix(step.ID, prefix) {
			steps = append(steps, step)
		}
	}
	return steps
}

func receiveHead(t *testing.T, repository string) string {
	t.Helper()
	return strings.TrimSpace(configSourceGitOutput(t, repository, "rev-parse", "HEAD"))
}

func receiveSetting(t *testing.T, fixture *cliFixture, name string) string {
	t.Helper()
	return loadConfigCommandContext(t, fixture.Root, fixture.Environment, "default").Environment[name]
}

func TestConfigSetPullReceivesThenSaves(t *testing.T) {
	for _, commits := range []int{1, maxReceivedCommits + 2} {
		t.Run(fmt.Sprint(commits), func(t *testing.T) {
			fixture, handler, checkout, publisher := receiveSource(t)
			base := receiveHead(t, checkout)
			for index := range commits {
				receivePublish(t, publisher, fmt.Sprintf("other change %d", index), map[string]string{
					"shared/config.env":        fmt.Sprintf("GIT_USER_NAME='Name %d'\nDEV_SUDO=no\n", index),
					"hosts/owner-b/config.env": fmt.Sprintf("DEV_UID=%d\n", 2300+index)})
			}
			upstream := receiveHead(t, publisher)
			plan, err := receivePlan(t, handler, "save", "set", "GIT_USER_EMAIL", "jane@example.com", "--scope", "shared", "--git", "--pull")
			if err != nil {
				t.Fatal(err)
			}
			if receiveHead(t, checkout) != base || receiveSetting(t, fixture, "GIT_USER_NAME") != "" {
				t.Fatal("planning changed the checkout or the settings")
			}
			listed := receiveSteps(plan, "config.sync.receive.")
			if len(listed) != min(commits, maxReceivedCommits+1) || listed[0].Target != "commit "+upstream ||
				!strings.HasSuffix(listed[0].Consequence, fmt.Sprintf("other change %d", commits-1)) {
				t.Errorf("received commits: %+v", listed)
			}
			// Another host's settings change nothing here.
			settings := receiveSteps(plan, "config.sync.received-setting.")
			if len(settings) != 2 || settings[0].Desired != `"no"` || !strings.Contains(settings[0].Consequence, "after yard init of default") ||
				settings[1].Observed != "not set" || settings[1].Desired != fmt.Sprintf(`"Name %d"`, commits-1) {
				t.Errorf("received settings: %+v", settings)
			}
			if own := receiveSteps(plan, "config.sync.checkout"); own[0].Observed != base || !strings.Contains(own[0].Consequence, "set GIT_USER_EMAIL in shared settings") {
				t.Errorf("own change: %+v", own)
			}
			if err := receiveExecute(handler, "save", plan); err != nil {
				t.Fatal(err)
			}
			for name, want := range map[string]string{"GIT_USER_NAME": fmt.Sprintf("Name %d", commits-1), "GIT_USER_EMAIL": "jane@example.com", "DEV_SUDO": "no", "DEV_UID": "2295"} {
				if got := receiveSetting(t, fixture, name); got != want {
					t.Errorf("%s = %q, want %q", name, got, want)
				}
			}
			runConfigSyncGit(t, publisher, "pull", "-q", "--ff-only")
			if receiveHead(t, publisher) != receiveHead(t, checkout) || strings.TrimSpace(configSourceGitOutput(t, publisher, "rev-parse", "HEAD^")) != upstream {
				t.Error("the saved commit is not the published child of the received one")
			}
		})
	}
}

func TestConfigSetPullShowsTheReplacedValue(t *testing.T) {
	for _, test := range []struct {
		name      string
		arguments []string
		published string
		received  string // the replaced value of others, if any
		observed  string
		desired   string
		effective string
	}{
		{"set", []string{"set", "DEV_UID", "2401"}, "DEV_UID=2400\n", `"2400"`, `"2295"`, `"2401"`, "2401"},
		{"keep the present value", []string{"set", "DEV_UID", "2295"}, "DEV_UID=2400\n", `"2400"`, `"2295"`, `"2295"`, "2295"},
		{"unset", []string{"unset", "DEV_UID"}, "DEV_UID=2400\n", `"2400"`, `"2295"`, "not set", ""},
		{"removed by others", []string{"set", "DEV_UID", "2401"}, "DEV_SUDO=no\n", "not set", `"2295"`, `"2401"`, "2401"},
		{"same value", []string{"set", "DEV_UID", "2400"}, "DEV_UID='2400'\n", "", `"2295"`, `"2400"`, "2400"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture, handler, checkout, publisher := receiveSource(t)
			receivePublish(t, publisher, "same key", map[string]string{"hosts/owner-a/config.env": test.published})
			plan, err := receivePlan(t, handler, "save", append(test.arguments, "--scope", "host", "--git", "--pull")...)
			if err != nil {
				t.Fatal(err)
			}
			var step domain.OperationStep
			for _, candidate := range receiveSteps(plan, "config.sync.received-setting.") {
				if strings.Contains(candidate.Target, "DEV_UID") {
					step = candidate
				}
			}
			if step.Observed != test.observed || step.Desired != test.desired || (step.Decision == domain.StepSkip) != (test.observed == test.desired) ||
				strings.HasPrefix(step.Consequence, "replace ") != (test.received != "") || !strings.Contains(step.Consequence, `"2295" -> `+test.received) ||
				test.received != "" && !strings.HasSuffix(step.Target, "received as "+test.received) {
				t.Errorf("same key: %+v", step)
			}
			if err := receiveExecute(handler, "save", plan); err != nil {
				t.Fatal(err)
			}
			if got := receiveSetting(t, fixture, "DEV_UID"); test.effective != "" && got != test.effective || test.effective == "" && got == "2400" {
				t.Errorf("DEV_UID = %q", got)
			}
			received := receiveHead(t, publisher)
			runConfigSyncGit(t, publisher, "pull", "-q", "--ff-only")
			if head := receiveHead(t, publisher); head != receiveHead(t, checkout) || (head == received) != (test.received == "") {
				t.Errorf("published %s after %s", head, received)
			}
		})
	}
}

func TestConfigSetPullIsStaleWhenTheUpstreamMoves(t *testing.T) {
	fixture, handler, checkout, publisher := receiveSource(t)
	receivePublish(t, publisher, "first", map[string]string{"hosts/owner-a/config.env": "DEV_UID=2400\n"})
	plan, err := receivePlan(t, handler, "save", "set", "DEV_SUDO", "no", "--scope", "host", "--git", "--pull")
	if err != nil {
		t.Fatal(err)
	}
	receivePublish(t, publisher, "second", map[string]string{"hosts/owner-a/config.env": "DEV_UID=2500\n"})
	head, published := receiveHead(t, checkout), receiveHead(t, publisher)
	var fault *rpc.Error
	if err := receiveExecute(handler, "save", plan); !errors.As(err, &fault) || fault.Code != rpc.CodePlanStale {
		t.Fatalf("moved upstream: %v", err)
	}
	if receiveHead(t, checkout) != head || receiveSetting(t, fixture, "DEV_UID") != "2295" ||
		!strings.HasPrefix(configSourceGitOutput(t, checkout, "ls-remote", "origin", "HEAD"), published) {
		t.Error("a stale plan changed the checkout, the settings or the upstream")
	}
}

func TestConfigSetPullRefusals(t *testing.T) {
	for _, test := range []struct {
		name, refusal string
		pull          bool
		change        func(t *testing.T, fixture *cliFixture, checkout string)
	}{
		{"without the option", "upstream is behind; run yard config sync pull before pushing", false, func(*testing.T, *cliFixture, string) {}},
		{"dirty", "checkout is dirty", true, func(t *testing.T, _ *cliFixture, checkout string) {
			writeConfigCommandFile(t, filepath.Join(checkout, "shared/config.env"), "DEV_SUDO=no\n")
		}},
		{"diverged", "upstream is diverged", true, func(t *testing.T, _ *cliFixture, checkout string) {
			writeConfigCommandFile(t, filepath.Join(checkout, "shared/config.env"), "DEV_SUDO=no\n")
			commitConfigSource(t, checkout, "local")
		}},
		{"changed cache", "outside this scalar edit", true, func(t *testing.T, fixture *cliFixture, _ string) {
			writeConfigCommandFile(t, filepath.Join(fixture.ConfigHome, ".sync/settings/config.env"), "DEV_UID=2600\n")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture, _, checkout, publisher := connectedConfigSource(t)
			test.change(t, fixture, checkout)
			receivePublish(t, publisher, "other", map[string]string{"hosts/owner-a/config.env": "DEV_UID=2400\n"})
			before := snapshotConfigCheckoutRaw(t, checkout)
			arguments := []string{"config", "set", "GIT_USER_NAME", "Jane", "--scope", "shared", "--git", "--yes"}
			if test.pull {
				arguments = append(arguments, "--pull")
			}
			var stderr strings.Builder
			if code := fixture.New(Options{Arguments: arguments, Stdout: &stderr, Stderr: &stderr}).Run(context.Background()); code != 1 || !strings.Contains(stderr.String(), test.refusal) {
				t.Errorf("code=%d output=%s", code, &stderr)
			}
			if !reflect.DeepEqual(before, snapshotConfigCheckoutRaw(t, checkout)) {
				t.Error("a refused save changed the checkout")
			}
		})
	}
	for _, arguments := range [][]string{
		{"config", "set", "DEV_SUDO", "no", "--scope", "host", "--pull"},
		{"config", "import", "AGENT_CLAUDE_SETTINGS", "file", "--scope", "host", "--git", "--pull"},
	} {
		if code := newFixture(t, withCheckoutConfig()).New(Options{Arguments: arguments}).Run(context.Background()); code != 2 {
			t.Errorf("%v: code=%d", arguments, code)
		}
	}
}

func TestConfigSetPullListsOnlyThisHostCompletely(t *testing.T) {
	for _, test := range []struct{ name, owner string }{{"broken file of another host", "owner-b"}, {"many settings of this host", "owner-a"}} {
		t.Run(test.name, func(t *testing.T) {
			_, handler, _, publisher := receiveSource(t)
			files := map[string]string{"shared/config.env": "GIT_USER_NAME=Jane\n"}
			if test.owner == "owner-b" {
				files["hosts/owner-b/config.env"] = "not an assignment\n"
			} else {
				// The shipped defaults of every setting that Git accepts, on three levels.
				catalog, count := handler.loaded.Catalog, 0
				for _, definition := range config.ResolvedSettingCatalog(handler.loaded) {
					for scope, path := range map[config.SettingScope]string{config.ScopeShared: "shared/config.env",
						config.ScopeHost: "hosts/owner-a/config.env", config.ScopeYard: "hosts/owner-a/yards/default/config.env"} {
						if definition.Kind == config.SettingScalar && definition.Default != "" && definition.Name != "DEV_UID" &&
							catalog.ValidateSetting(scope, definition.Name, definition.Default, true) == nil {
							files[path] += definition.Name + "='" + definition.Default + "'\n"
							count++
						}
					}
				}
				if count <= 64 {
					t.Fatalf("only %d settings", count)
				}
			}
			receivePublish(t, publisher, "other", files)
			plan, err := receivePlan(t, handler, "save", "set", "GIT_USER_EMAIL", "jane@example.com", "--scope", "host", "--git", "--pull")
			if test.owner == "owner-a" {
				if err == nil || !strings.Contains(err.Error(), "cannot be listed completely") {
					t.Fatalf("incomplete list: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if settings := receiveSteps(plan, "config.sync.received-setting."); len(settings) != 1 || settings[0].ID != "config.sync.received-setting.0" {
				t.Errorf("received settings: %+v", settings)
			}
		})
	}
}

func TestConfigSetPullFailedPushIsPublishedLater(t *testing.T) {
	f := newConfigGitAuthoringFixture(t)
	publisher := filepath.Join(testkit.TempDir(t), "publisher")
	runConfigSyncGit(t, filepath.Dir(publisher), "clone", "-q", f.remote, publisher)
	receivePublish(t, publisher, "other", map[string]string{"shared/config.env": "GIT_USER_NAME=Jane\n"})
	hook := filepath.Join(f.remote, "hooks", "pre-receive")
	testkit.WriteFile(t, hook, []byte("#!/bin/sh\nexit 1\n"), 0o700)
	arguments := []string{"config", "set", "DEV_UID", "2301", "--scope", "host", "--git", "--pull", "--yes"}
	f.run(1, arguments...)
	if !strings.Contains(f.stderr.String(), "can be retried with yard config sync push") {
		t.Fatalf("failed push: %s", f.stderr.String())
	}
	f.assertSetting("DEV_UID", "2301")
	f.assertSetting("GIT_USER_NAME", "Jane")
	checkout := filepath.Join(f.home, ".local", "share", "subyard-config")
	saved := receiveHead(t, checkout)
	f.run(1, arguments...) // The commit is unpublished now.
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	f.run(0, "config", "sync", "push", "--yes")
	if receiveHead(t, f.remote) != saved {
		t.Fatal("the next push did not publish the saved commit")
	}
}
