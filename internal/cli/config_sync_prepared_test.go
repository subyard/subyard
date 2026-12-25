package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/rpc"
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
