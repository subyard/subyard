package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/testkit"
)

// rpcPlanRequestSession is a host-free owner session where every operation.plan request
// fixture can plan: the release gate is ready, the shipped keys command is declared, a
// named-yard preset exists and the sample profile has a configuration.
func rpcPlanRequestSession(t *testing.T) *rpcHandler {
	t.Helper()
	fixture := blockedGateAdmissionFixture(t, "keys|")
	writeCLIFile(t, fixture.readyMarker, "ready\n", 0o600)
	root := fixture.cli.options.RepositoryRoot
	script, err := os.ReadFile(filepath.Join(repositoryRoot(t), "config/projects-changed.sh"))
	if err != nil {
		t.Fatal(err)
	}
	writeCLIFile(t, filepath.Join(root, "config/projects-changed.sh"), string(script), 0o755)
	if err := os.MkdirAll(filepath.Join(root, "config/profiles/sample-preset"), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(root, "config/profiles/sample-preset/yard.env"), []byte("SSH_PORT=2234\nENVIRONMENT_PROFILES=\n"), 0o644)
	testkit.WriteFile(t, filepath.Join(root, "config/profiles/sample/profile.conf"), nil, 0o644)
	handler := operationSession(t, fixture)
	// A preset owns its port; the command environment must not override it.
	delete(handler.cli.baseEnv, "SSH_PORT")
	// An initialized credential ledger outside the checkout.
	keys := filepath.Join(testkit.TempDir(t), "keys")
	handler.loaded.Environment["SUBYARD_KEYS_ROOT"] = keys
	installCLICredentialStore(t, keys)
	return handler
}

// TestYardRPCPlanRequestsReachPreparation sends every operation.plan request fixture, the
// invocation forms released clients send, to the engine. Each must reach operation preparation,
// so renaming a command, subcommand or flag they use fails here.
func TestYardRPCPlanRequestsReachPreparation(t *testing.T) {
	// Refusals this fixture reaches inside preparation, after the arguments are parsed, because
	// it lacks a configuration source or pinned credential tools; every other form plans completely.
	inPreparation := map[string]string{
		"request-plan-config-sync-connect": "configuration source checkout must not overlap",
		"request-plan-config-sync-pull":    "no source is registered",
		"request-plan-config-sync-push":    "no source is registered",
		"request-plan-keys-sync":           "pinned SOPS is missing",
	}
	paths, err := filepath.Glob(filepath.Join(repositoryRoot(t), "api/yard-rpc/v1/fixtures/request-plan-*.json"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("request fixtures=%v err=%v", paths, err)
	}
	for _, path := range paths {
		name := strings.TrimSuffix(filepath.Base(path), ".json")
		want, refused := inPreparation[name]
		delete(inPreparation, name)
		t.Run(name, func(t *testing.T) {
			var frame struct {
				Method      string          `json:"method"`
				OperationID string          `json:"operationId"`
				Params      json.RawMessage `json:"params"`
			}
			readRPCJSON(t, path, &frame)
			if frame.Method != rpc.MethodOperationPlan {
				t.Fatalf("request fixture method %q", frame.Method)
			}
			handler := rpcPlanRequestSession(t)
			result, err := handler.Handle(context.Background(), rpc.Call{Method: frame.Method, OperationID: frame.OperationID, Params: frame.Params},
				func(string, any) (uint64, error) { return 1, nil })
			fault, _ := err.(*rpc.Error)
			switch {
			case refused && (fault == nil || fault.Code != rpc.CodePlanFailed || !strings.HasPrefix(fault.Message, want)):
				t.Fatalf("want a preparation refusal %q, got result=%v err=%v", want, result, err)
			case !refused && err != nil:
				t.Fatalf("the form no longer plans: %v", err)
			case !refused:
				if exact, ok := result.(exactOperationPlan); !ok || exact.StepSchema != 1 || len(exact.Plan.Steps) == 0 {
					t.Fatalf("the form did not return a complete exact plan: %#v", result)
				}
			}
		})
	}
	for name := range inPreparation {
		t.Errorf("expected refusal names a missing fixture %s", name)
	}
}
