package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/state"
	"github.com/Subyard/Subyard/internal/testkit"
)

// rpcPlanRequestSession is a host-free owner session where every operation.plan request
// fixture can plan: the release gate is ready, the shipped keys command is declared, a
// named-yard preset exists, the sample profile has a configuration and one owner host can be added.
func rpcPlanRequestSession(t *testing.T) *rpcHandler {
	t.Helper()
	fixture := newConfigApplyRepairFixture(t, false)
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

// rpcPlanRequestSessions are the forms that need another owner than rpcPlanRequestSession: a
// release to install, an unfinished migration, a running yard with a project, or a resource.
var rpcPlanRequestSessions = map[string]func(*testing.T) *rpcHandler{
	"request-plan-update": func(t *testing.T) *rpcHandler {
		fixture, root, environment, runtimeRoot := newUpdateReleaseFixture(t)
		original := http.DefaultTransport
		http.DefaultTransport = latestReleaseTransport{tag: "v1.2.3"}
		t.Cleanup(func() { http.DefaultTransport = original })
		return rpcFixtureSession(t, fixture, Options{RepositoryRoot: root, WorkingDir: root,
			Environment: append(environment, "YARD_RUNTIME_ROOT="+runtimeRoot)})
	},
	"request-plan-migrate": func(t *testing.T) *rpcHandler {
		fixture, root, environment, _ := newMigrateCLIFixture(t, true)
		return rpcFixtureSession(t, fixture, Options{RepositoryRoot: root, Environment: environment})
	},
	"request-plan-resource": func(t *testing.T) *rpcHandler {
		fixture, _ := newResourceExactFixture(t)
		return rpcFixtureSession(t, fixture, Options{})
	},
	"request-plan-access-add-from-yard": func(t *testing.T) *rpcHandler {
		fixture := newGrantFixture(t)
		return rpcFixtureSession(t, fixture.cliFixture, fixture.options())
	},
	"request-plan-access-revoke-from-yard": func(t *testing.T) *rpcHandler {
		fixture := newGrantFixture(t)
		fixture.must(add, "--from-yard", "agents", yes)
		return rpcFixtureSession(t, fixture.cliFixture, fixture.options())
	},
	"request-plan-clone":               rpcRunningYardSession,
	"request-plan-remove":              rpcRunningYardSession,
	"request-plan-cleanup":             rpcRunningYardSession,
	"request-plan-teardown":            rpcRunningYardSession,
	"request-plan-integration-enable":  rpcRunningYardSession,
	"request-plan-integration-disable": rpcRunningYardSession,
}

// rpcFixtureSession is an RPC session of the fixture's default yard with the shipped commands.
func rpcFixtureSession(t *testing.T, fixture *cliFixture, options Options) *rpcHandler {
	t.Helper()
	return operationSession(t, configApplyRepairFixture{cli: fixture.New(options)})
}

// rpcRunningYardSession serves a running yard with one project, one disposable cache and one
// known integration.
func rpcRunningYardSession(t *testing.T) *rpcHandler {
	t.Helper()
	fixture := newFixture(t)
	fixture.Write(filepath.Join(fixture.Root, "scripts/lib/yard-cleanup.py"), "# fixture\n")
	fixture.Write(filepath.Join(fixture.Root, "config/profiles/selected/profile.conf"), "CLEANUP_CACHES=/srv/cache/test\n")
	store, err := state.NewFileStore(filepath.Join(fixture.ConfigHome, "projects"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(context.Background(), projectRemovalRecord(domain.ProjectSync)); err != nil {
		t.Fatal(err)
	}
	incus := lifecycleIncus()
	incus.Reconcile.InstanceFound = true
	instance := incus.Instances["subyard/yard"]
	instance.Status = "Running"
	incus.Instances["subyard/yard"] = instance
	return rpcFixtureSession(t, fixture, Options{Incus: incus, ProjectData: rpcPlanYardData{}, NetworkPolicy: allowTestNetworkPolicy(),
		Environment: append(fixture.Environment, "ENVIRONMENT_PROFILES=selected"),
		IntegrationRuntime: func(config.Loaded) IntegrationRuntime {
			return &integrationRuntimeFixture{plan: reconcileruntime.IntegrationPlan{Scope: "fixture integrations", Fingerprint: "stable", Changed: true, Steps: []string{"reconcile"}}}
		}})
}

// rpcPlanYardData answers the yard probes of planning.
type rpcPlanYardData struct{ ports.YardExecutor }

func (rpcPlanYardData) Execute(_ context.Context, _ domain.Context, request ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
	output := "present"
	switch {
	case slices.Contains(request.Command, "ls-remote"):
		output = strings.Repeat("a", 40) + "\tHEAD\n"
	case slices.Contains(request.Command, "assess"):
		output = `[{"path":"/srv/cache/test","identity":null}]`
	}
	return ports.InstanceExecResult{Stdout: []byte(output)}, nil
}

// Refusals the session of rpcPlanRequestSession reaches inside preparation, after the arguments
// are parsed, because it lacks a configuration source or pinned credential tools; every other
// form plans completely. Keyed by fixture name, for current and released fixtures alike.
var rpcPlanRequestsInPreparation = map[string]string{
	"request-plan-config-sync-connect":        "configuration source checkout must not overlap",
	"request-plan-config-set-pull":            "no source is registered",
	"request-plan-config-sync-pull":           "no source is registered",
	"request-plan-config-sync-pull-apply":     "no source is registered",
	"request-plan-config-sync-pull-set-aside": "no source is registered",
	"request-plan-config-sync-push":           "no source is registered",
	"request-plan-keys-sync":                  "pinned SOPS is missing",
	"request-plan-keys-trust":                 "pinned SOPS is missing",
	"request-plan-keys-untrust":               "pinned SOPS is missing",
	"request-plan-keys-auto-sync-pause":       "pinned SOPS is missing",
	"request-plan-keys-resolve-choose":        "pinned SOPS is missing",
	"request-plan-access-add":                 "this host's own SSH key",
	"request-plan-access-revoke":              "this host's own SSH key",
	"request-plan-host-remove":                `OwnerHost "owner-b" is not registered`,
	"request-plan-host-repair":                `OwnerHost "owner-b" is not registered`,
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
		session := rpcPlanRequestSessions[name]
		if session == nil {
			session = rpcPlanRequestSession
		}
		handler := session(t)
		handler.cli.effectiveUID = func() int { return 0 } // a plan states its privilege; do not probe this machine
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
