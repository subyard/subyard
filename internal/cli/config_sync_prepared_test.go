package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/testkit"
)

// connectedConfigSource connects one owner host to a bare repository and
// returns a session on it, its checkout and a second clone that can publish.
func connectedConfigSource(t *testing.T) (fixture *cliFixture, handler *rpcHandler, checkout, publisher string) {
	t.Helper()
	fixture = newFixture(t, withCheckoutConfig())
	remote, publisher := configBareSourceRepository(t, "owner-a", "DEV_UID=2295\n")
	var stderr strings.Builder
	connect := fixture.New(Options{Arguments: []string{"config", "sync", "connect", remote, "--host-id", "owner-a", "--yes"}, Stdout: io.Discard, Stderr: &stderr})
	if code := connect.Run(context.Background()); code != 0 {
		t.Fatalf("connect: code=%d stderr=%s", code, &stderr)
	}
	program := fixture.New(Options{Stdout: io.Discard, Stderr: io.Discard})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	handler = &rpcHandler{cli: program, loaded: loaded}
	t.Cleanup(handler.closePlans)
	return fixture, handler, filepath.Join(fixture.Home, ".local", "share", "subyard-config"), publisher
}

func TestConfigSyncPlansShowNoChangeForSkippedSteps(t *testing.T) {
	_, handler, checkout, publisher := connectedConfigSource(t)
	remote := strings.TrimSpace(configSourceGitOutput(t, checkout, "remote", "get-url", "origin"))
	planned := 0
	plan := func(arguments ...string) map[string]domain.OperationStep {
		t.Helper()
		planned++
		params, _ := json.Marshal(map[string]any{"command": "config", "arguments": append([]string{"sync"}, arguments...), "exact": true, "stepSchema": 1})
		value, err := handler.Handle(context.Background(), rpc.Call{Method: rpc.MethodOperationPlan, OperationID: fmt.Sprintf("plan-%d", planned), Params: params}, nil)
		if err != nil {
			t.Fatalf("%v: %v", arguments, err)
		}
		steps := map[string]domain.OperationStep{}
		for _, step := range value.(appoperation.ExactPlan).Plan.Steps {
			steps[step.ID] = step
			if (step.Decision == domain.StepSkip) != (step.Observed == step.Desired) {
				t.Errorf("%v: %s step %s goes from %q to %q", arguments, step.Decision, step.ID, step.Observed, step.Desired)
			}
		}
		return steps
	}
	for _, arguments := range [][]string{{"connect", remote}, {"pull"}, {"push"}} {
		for id, step := range plan(arguments...) {
			if step.Decision != domain.StepSkip {
				t.Errorf("%v changes %s on a converged host", arguments, id)
			}
		}
	}

	// Only ahead: a pull leaves the checkout at its own commit, a push moves the upstream.
	writeConfigCommandFile(t, filepath.Join(checkout, "hosts/owner-a/config.env"), "DEV_UID=2296\n")
	commitConfigSource(t, checkout, "local change")
	head := strings.TrimSpace(configSourceGitOutput(t, checkout, "rev-parse", "HEAD"))
	if step := plan("pull")["config.sync.checkout"]; step.Decision != domain.StepSkip || step.Observed != head {
		t.Errorf("pull while ahead: %+v", step)
	}
	if step := plan("push")["config.sync.upstream"]; step.Decision != domain.StepApply {
		t.Errorf("push while ahead: %+v", step)
	}

	// Only behind: the pull does move the checkout.
	runConfigSyncGit(t, checkout, "reset", "-q", "--hard", "@{upstream}")
	writeConfigCommandFile(t, filepath.Join(publisher, "hosts/owner-a/config.env"), "DEV_UID=2297\n")
	commitConfigSource(t, publisher, "remote change")
	runConfigSyncGit(t, publisher, "push", "-q")
	published := strings.TrimSpace(configSourceGitOutput(t, publisher, "rev-parse", "HEAD"))
	if step := plan("pull")["config.sync.checkout"]; step.Decision != domain.StepApply || step.Desired != published {
		t.Errorf("pull while behind: %+v", step)
	}
}

// Several facts change while the operator decides: the first broken check is
// the one reported, and neither the checkout nor the remote moves.
func TestConfigSyncOrdersRefusalsAfterConfirmation(t *testing.T) {
	const registration, files, head, upstream, settings = "registration", "files", "head", "upstream", "settings"
	pull, push := []string{"pull"}, []string{"push"}
	for _, test := range []struct {
		arguments []string
		changes   []string
		want      string
	}{
		{pull, []string{registration, files, head, settings, upstream}, "configuration source registration changed after preview"},
		{pull, []string{files, head, settings, upstream}, "registered checkout changed after preview"},
		{pull, []string{head, settings, upstream}, "checkout HEAD changed after preview"},
		{pull, []string{settings, upstream}, ".sync/settings/config.env changed after preview"},
		{pull, []string{upstream}, "upstream changed after preview"},
		{push, []string{registration, files, head, settings, upstream}, "configuration source registration changed after preview"},
		{push, []string{files, head, settings, upstream}, "registered checkout or upstream changed after preview"},
		{push, []string{head, settings, upstream}, "checkout HEAD changed after preview"},
		{push, []string{settings, upstream}, ".sync/settings/config.env changed after preview"},
		{push, []string{upstream}, "upstream changed after preview"},
	} {
		t.Run(test.arguments[0]+" "+strings.Join(test.changes, "+"), func(t *testing.T) {
			fixture, _, checkout, publisher := connectedConfigSource(t)
			remote := strings.TrimSpace(configSourceGitOutput(t, checkout, "remote", "get-url", "origin"))
			if test.arguments[0] == "push" {
				writeConfigCommandFile(t, filepath.Join(checkout, "hosts/owner-a/config.env"), "DEV_UID=2301\n")
				commitConfigSource(t, checkout, "local change")
			} else {
				receivePublish(t, publisher, "other", map[string]string{"hosts/owner-a/config.env": "DEV_UID=2302\n"})
			}
			change := map[string]func(){
				registration: func() {
					if err := os.Remove(filepath.Join(fixture.ConfigHome, config.SourceRecordRelativePath)); err != nil {
						t.Fatal(err)
					}
				},
				files: func() { writeConfigCommandFile(t, filepath.Join(checkout, "late.txt"), "late\n") },
				head: func() {
					runConfigSyncGit(t, checkout, "-c", "user.name=Test", "-c", "user.email=test@invalid", "commit", "-q", "--allow-empty", "-m", "late")
				},
				settings: func() {
					writeConfigCommandFile(t, filepath.Join(fixture.ConfigHome, config.GitSettingsRelativePath, "config.env"), "DEV_UID=2600\n")
				},
				upstream: func() { receivePublish(t, publisher, "late", map[string]string{"notes/late": "late\n"}) },
			}
			var before map[string]string
			var published string
			prompt := &callbackPrompt{callback: func() {
				// The head moves before a new file could enter its commit.
				for _, name := range []string{head, registration, files, settings, upstream} {
					if slices.Contains(test.changes, name) {
						change[name]()
					}
				}
				before, published = checkoutState(t, checkout), receiveHead(t, remote)
			}}
			var stderr strings.Builder
			program := fixture.New(Options{Arguments: append([]string{"config", "sync"}, test.arguments...), Prompt: prompt, Stdout: io.Discard, Stderr: &stderr})
			if code := program.Run(context.Background()); code != 1 || !strings.Contains(stderr.String(), test.want) ||
				!strings.Contains(stderr.String(), domain.ErrPlanStale.Error()) || len(prompt.requests) != 1 {
				t.Errorf("code=%d prompts=%d stderr=%s", code, len(prompt.requests), &stderr)
			}
			if after := checkoutState(t, checkout); !maps.Equal(after, before) || receiveHead(t, remote) != published {
				t.Errorf("the refused sync moved the checkout or the remote: %v, %v", before, after)
			}
			if got := receiveSetting(t, fixture, "DEV_UID"); got == "2301" || got == "2302" {
				t.Errorf("the refused sync applied DEV_UID=%s", got)
			}
		})
	}
}

func checkoutState(t *testing.T, checkout string) map[string]string {
	t.Helper()
	return map[string]string{"head": receiveHead(t, checkout), "status": configSourceGitOutput(t, checkout, "status", "--porcelain"),
		"heads": configSourceGitOutput(t, checkout, "for-each-ref", "refs/heads")}
}

// movingApplier changes something while it refreshes a yard.
type movingApplier struct {
	*recordingConfigApplier
	move func()
}

func (applier movingApplier) ApplyConfig(ctx context.Context, yard string, consent *ports.ConfigConsent) error {
	applier.move()
	return applier.recordingConfigApplier.ApplyConfig(ctx, yard, consent)
}

// A push refreshes the yards between its apply and its push. A checkout that
// moves there keeps the applied settings, and nothing reaches the remote.
func TestConfigSyncPushStopsWhenTheCheckoutMovesDuringApply(t *testing.T) {
	for _, moved := range []bool{false, true} {
		t.Run(fmt.Sprint(moved), func(t *testing.T) {
			fixture, _, checkout, _ := connectedConfigSource(t)
			remote := strings.TrimSpace(configSourceGitOutput(t, checkout, "remote", "get-url", "origin"))
			published := receiveHead(t, remote)
			writeConfigCommandFile(t, filepath.Join(checkout, "hosts/owner-a/config.env"), "DEV_UID=2301\n")
			writeConfigCommandFile(t, filepath.Join(checkout, "hosts/owner-a/overrides/agents/codex/config.toml"), "model = \"approved\"\n")
			commitConfigSource(t, checkout, "local change")
			approved := receiveHead(t, checkout)

			loaded := loadConfigCommandContext(t, fixture.Root, fixture.Environment, "default")
			instance := loaded.Context.YardInstanceName
			fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{loaded.Context.IncusProject + "/" + instance: {
				Name: instance, Project: loaded.Context.IncusProject, Status: "Running"}}}
			recorded := &recordingConfigApplier{}
			executor := syncUnreadableExecutor{applier: recorded, yards: map[string]string{instance: "default"}, desired: map[string]string{}}
			appliedFirst := false
			applier := movingApplier{recorded, func() {
				refreshed := loadConfigCommandContext(t, fixture.Root, fixture.Environment, "default")
				materialization, _, _, err := settings.DesiredMaterialization(settings.Target{Name: "default", Loaded: refreshed}, true, nil)
				if err != nil {
					t.Fatal(err)
				}
				for _, asset := range materialization.Assets {
					executor.desired[instance+"/"+asset.Destination] = asset.DesiredHash
				}
				appliedFirst = receiveSetting(t, fixture, "DEV_UID") == "2301" && receiveHead(t, remote) == published
				if moved {
					runConfigSyncGit(t, checkout, "-c", "user.name=Test", "-c", "user.email=test@invalid", "commit", "-q", "--allow-empty", "-m", "late")
				}
			}}
			var output strings.Builder
			program := fixture.New(Options{Arguments: []string{"config", "sync", "push", "--apply", "--yes"}, Incus: fake,
				Executor: executor, Config: applier, Stdout: &output, Stderr: &output})
			code := program.Run(context.Background())
			if !slices.Equal(recorded.yards, []string{"default"}) || !appliedFirst {
				t.Fatalf("yards %v, settings before the refresh and the push after it: %t\n%s", recorded.yards, appliedFirst, &output)
			}
			if got := receiveSetting(t, fixture, "DEV_UID"); got != "2301" {
				t.Errorf("DEV_UID = %q", got)
			}
			if !moved {
				if code != 0 || receiveHead(t, remote) != approved || !strings.Contains(output.String(), "config sync push: pushed "+approved) {
					t.Errorf("code=%d output=%s", code, &output)
				}
				return
			}
			if code != 1 || !strings.Contains(output.String(), domain.ErrPlanStale.Error()+": checkout changed before push") || strings.Contains(output.String(), "config sync push: pushed") {
				t.Errorf("code=%d output=%s", code, &output)
			}
			if receiveHead(t, remote) != published {
				t.Error("the stopped push reached the remote")
			}
		})
	}
}
