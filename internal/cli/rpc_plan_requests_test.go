package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/testkit"
)

// rpcPlanRequestSession is a host-free owner session where every operation.plan request
// fixture can plan: the release gate is ready, the shipped keys command is declared, a
// named-yard preset exists, the sample profile has a configuration and one owner host can be added.
func rpcPlanRequestSession(t *testing.T) *rpcHandler {
	t.Helper()
	fixture := blockedGateAdmissionFixture(t, "keys|", "host|")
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
	// This host has an identity, and owner-alias answers as a new owner host.
	testkit.WriteFile(t, configsync.HostIDPath(handler.loaded.Context.Paths.ConfigHome), []byte("local-owner\n"), 0o600)
	hostAddSSHFixture(t, inventoryResult("owner-a", "default", "").Inventory)
	return handler
}

// Refusals the session of rpcPlanRequestSession reaches inside preparation, after the arguments
// are parsed, because it lacks a configuration source or pinned credential tools; every other
// form plans completely. Keyed by fixture name, for current and released fixtures alike.
var rpcPlanRequestsInPreparation = map[string]string{
	"request-plan-config-sync-connect":  "configuration source checkout must not overlap",
	"request-plan-config-sync-pull":     "no source is registered",
	"request-plan-config-sync-push":     "no source is registered",
	"request-plan-keys-sync":            "pinned SOPS is missing",
	"request-plan-keys-trust":           "pinned SOPS is missing",
	"request-plan-keys-untrust":         "pinned SOPS is missing",
	"request-plan-keys-auto-sync-pause": "pinned SOPS is missing",
	"request-plan-keys-resolve-choose":  "pinned SOPS is missing",
	"request-plan-host-remove":          `OwnerHost "owner-b" is not registered`,
	"request-plan-host-repair":          `OwnerHost "owner-b" is not registered`,
}

// rpcPlanRequestFixtures lists operation.plan request fixtures from the current contract and the
// latest released revision.
func rpcPlanRequestFixtures(t *testing.T, root string) (current, released []string) {
	t.Helper()
	current, err := filepath.Glob(filepath.Join(root, "api/yard-rpc/v1/fixtures/request-plan-*.json"))
	if err != nil {
		t.Fatal(err)
	}
	released, err = filepath.Glob(filepath.Join(root, "api/yard-rpc/revisions/released/fixtures/request-plan-*.json"))
	if err != nil {
		t.Fatal(err)
	}
	return current, released
}

// rpcPlanRequestRefusals sends each request fixture to a fresh owner session and reports every
// fixture that does not reach operation preparation.
func rpcPlanRequestRefusals(t *testing.T, root string, paths []string) []error {
	t.Helper()
	var refusals []error
	for _, path := range paths {
		label, _ := filepath.Rel(root, path)
		name := strings.TrimSuffix(filepath.Base(path), ".json")
		want, refused := rpcPlanRequestsInPreparation[name]
		var frame struct {
			Method      string          `json:"method"`
			OperationID string          `json:"operationId"`
			Params      json.RawMessage `json:"params"`
		}
		readRPCJSON(t, path, &frame)
		if frame.Method != rpc.MethodOperationPlan {
			refusals = append(refusals, fmt.Errorf("%s: request fixture method %q", label, frame.Method))
			continue
		}
		handler := rpcPlanRequestSession(t)
		result, err := handler.Handle(context.Background(), rpc.Call{Method: frame.Method, OperationID: frame.OperationID, Params: frame.Params},
			func(string, any) (uint64, error) { return 1, nil })
		fault, _ := err.(*rpc.Error)
		switch {
		case refused && (fault == nil || fault.Code != rpc.CodePlanFailed || !strings.HasPrefix(fault.Message, want)):
			refusals = append(refusals, fmt.Errorf("%s: want a preparation refusal %q, got %v", label, want, err))
		case !refused && err != nil:
			refusals = append(refusals, fmt.Errorf("%s: the form no longer plans: %v", label, err))
		case !refused:
			if exact, ok := result.(appoperation.ExactPlan); !ok || exact.StepSchema != 1 || len(exact.Plan.Steps) == 0 {
				refusals = append(refusals, fmt.Errorf("%s: the form did not return a complete exact plan", label))
			}
		}
	}
	return refusals
}

// TestYardRPCPlanRequestsReachPreparation sends every current and released operation.plan
// request fixture, the invocation forms clients send, to the engine. Each must reach operation
// preparation, so renaming a command, subcommand or flag a released client uses fails here.
func TestYardRPCPlanRequestsReachPreparation(t *testing.T) {
	root := repositoryRoot(t)
	current, released := rpcPlanRequestFixtures(t, root)
	if len(current) == 0 {
		t.Fatal("no current request fixtures")
	}
	names := map[string]bool{}
	for _, path := range current {
		names[strings.TrimSuffix(filepath.Base(path), ".json")] = true
	}
	refusals := rpcPlanRequestRefusals(t, root, append(current, released...))
	for name := range rpcPlanRequestsInPreparation {
		if !names[name] {
			refusals = append(refusals, fmt.Errorf("expected refusal names a missing fixture %s", name))
		}
	}
	if err := domain.CollectRefusals(refusals...); err != nil {
		t.Fatal(err)
	}
}

// A released request fixture is checked even when the current one changed with the engine: after
// a freeze, renaming a flag and updating only the current fixture must fail.
func TestYardRPCReleasedPlanRequestsReachPreparation(t *testing.T) {
	root := testkit.TempDir(t)
	source, err := os.ReadFile(filepath.Join(repositoryRoot(t), "api/yard-rpc/v1/fixtures/request-plan-config-set.json"))
	if err != nil {
		t.Fatal(err)
	}
	// The engine here accepts --scope; the released client still sends the old spelling --level.
	renamed := strings.Replace(string(source), `"--scope"`, `"--level"`, 1)
	if renamed == string(source) {
		t.Fatal("fixture does not use --scope")
	}
	for path, content := range map[string]string{
		"api/yard-rpc/v1/fixtures/request-plan-config-set.json":                 string(source),
		"api/yard-rpc/revisions/released/fixtures/request-plan-config-set.json": renamed,
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0o700); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, filepath.Join(root, path), []byte(content), 0o600)
	}
	current, released := rpcPlanRequestFixtures(t, root)
	refusals := rpcPlanRequestRefusals(t, root, append(current, released...))
	if len(refusals) != 1 || !strings.HasPrefix(refusals[0].Error(), "api/yard-rpc/revisions/released/fixtures/request-plan-config-set.json: the form no longer plans") {
		t.Fatalf("a released form the engine no longer accepts was not refused: %v", refusals)
	}
}
