package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/application/projects"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/testkit"
)

type hostMutationPrompt func(context.Context, domain.ConfirmationRequest) (bool, error)

func (prompt hostMutationPrompt) Confirm(ctx context.Context, request domain.ConfirmationRequest) (bool, error) {
	return prompt(ctx, request)
}

func TestHostRemoveRefreshesInventoryAfterConfirmation(t *testing.T) {
	cliFixture := newFixture(t, withCheckoutConfig(), withWorkingDir(""))
	root, home, configHome, environment := cliFixture.Root, cliFixture.Home, cliFixture.ConfigHome, cliFixture.Environment
	writeConfigCommandFile(t, configsync.HostIDPath(configHome), "local-owner\n", 0o600)
	empty := inventoryResult("owner-a", "default", "").Inventory
	_, trust := hostAddSSHFixture(t, empty)
	store := ownerinventory.Connections{Root: filepath.Join(home, ".subyard", "owner-inventory")}
	connection := ownerinventory.Connection{HostID: "owner-a", Destination: "owner-alias", Trust: &trust}
	if err := store.Register(connection, ownerinventory.Snapshot{FetchedAt: time.Now(), Inventory: empty}); err != nil {
		t.Fatal(err)
	}
	prompts := 0
	prompt := hostMutationPrompt(func(context.Context, domain.ConfirmationRequest) (bool, error) {
		prompts++
		writeHostRPCFixture(t, os.Getenv("SSH_RPC_RESPONSE"), inventoryResult("owner-a", "default", "NewProject").Inventory)
		return true, nil
	})
	var stderr bytes.Buffer
	program := cliFixture.New(Options{RepositoryRoot: root, Program: "yard", Arguments: []string{"host", "remove", "owner-a"},
		Environment: environment, WorkingDir: root, Stdout: io.Discard, Stderr: &stderr, Prompt: prompt})
	if code := program.Run(context.Background()); code != 1 || prompts != 1 || !strings.Contains(stderr.String(), "project reference") {
		t.Fatalf("removal used pre-confirmation inventory: code=%d prompts=%d stderr=%s", code, prompts, stderr.String())
	}
	if records, err := store.List(); err != nil || len(records) != 1 {
		t.Fatalf("removal lost registration: %#v, %v", records, err)
	}
}

func TestPreparedProjectRejectsRemovedOwnerBeforeRefreshOrPhysicalWork(t *testing.T) {
	ctx := context.Background()
	data := testkit.TempDir(t)
	store := ownerinventory.Connections{Root: filepath.Join(data, "owner-inventory")}
	connection := ownerinventory.Connection{HostID: "owner-a", Destination: "owner-alias",
		Yards: map[string]ownerinventory.YardRoute{"default": {SSHHost: "yard-alias"}}}
	snapshot := ownerinventory.Snapshot{FetchedAt: time.Now(), Inventory: inventoryResult("owner-a", "default", "").Inventory}
	_, trust := hostAddSSHFixture(t, snapshot.Inventory)
	connection.Trust = &trust
	if err := store.Register(connection, snapshot); err != nil {
		t.Fatal(err)
	}
	routing := filepath.Join(store.Root, "routing", connection.HostID)
	yard := domain.Context{AccessKind: domain.AccessRemote, OwnerEndpoint: connection.Destination,
		OwnerYardName: "default", SSHHost: "yard-alias"}
	yard.Paths.DataHome = data
	yard.Paths.StateDir = filepath.Join(routing, "default", "projects")
	project := &projects.Execution{Loaded: config.Loaded{Context: yard}}
	cli := &CLI{}
	if err := cli.projects().CaptureOwner(ctx, project); err != nil {
		t.Fatal(err)
	}
	if _, err := projects.OpenPreparationStore(ctx, yard); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(routing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("preparation created routing state: %v", err)
	}
	plan, err := store.PrepareRemoval(connection, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyRemoval(ctx, plan, func(context.Context, ownerinventory.Connection) (ownerinventory.Snapshot, error) {
		return snapshot, nil
	}); err != nil {
		t.Fatal(err)
	}
	called := false
	prepared := &preparedCommand{lifecycle: &appoperation.Lifecycle{}, CLI: admitPreparedFixture(cli), Project: project,
		Plan: domain.OperationPlan{Confirmed: true, Assessment: &domain.ActionAssessment{Action: "project.sync", Changed: true, Effect: domain.ActionMutation}},
		refresh: func(context.Context) (domain.ActionID, domain.ActionDelta, error) {
			called = true
			return "project.sync", domain.ActionDelta{Changed: true}, nil
		},
		execute: func(context.Context, *application.Orchestrator, io.Writer) (domain.AdapterResult, error) {
			called = true
			return domain.AdapterResult{Status: "ok"}, nil
		},
	}
	authorizePreparedFixture(prepared)
	if _, err := prepared.Execute(ctx, &application.Orchestrator{}, io.Discard); err == nil || called {
		t.Fatalf("removed owner reached project execution: called=%v err=%v", called, err)
	}
	if err := prepared.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(routing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale command recreated routing state: %v", err)
	}
	if err := cli.projects().CaptureOwner(ctx, &projects.Execution{Loaded: config.Loaded{Context: yard}}); !errors.Is(err, domain.ErrPlanStale) {
		t.Fatalf("removed canonical route still prepares: %v", err)
	}
}

func TestPreparedProjectRejectsChangedOwnerBeforeRoleCheckOrPhysicalWork(t *testing.T) {
	for _, change := range []string{"route", "endpoint", "trust"} {
		t.Run(change, func(t *testing.T) {
			ctx := context.Background()
			data := testkit.TempDir(t)
			store := ownerinventory.Connections{Root: filepath.Join(data, "owner-inventory")}
			snapshot := ownerinventory.Snapshot{FetchedAt: time.Now(), Inventory: inventoryResult("owner-a", "build", "").Inventory}
			_, trust := hostAddSSHFixture(t, snapshot.Inventory)
			connection := ownerinventory.Connection{HostID: "owner-a", Destination: "owner-alias", Trust: &trust,
				Yards: map[string]ownerinventory.YardRoute{"build": {SSHHost: "yard-alias"}}}
			if err := store.Register(connection, snapshot); err != nil {
				t.Fatal(err)
			}
			routing := filepath.Join(store.Root, "routing", connection.HostID)
			yard := domain.Context{YardName: "build", AccessKind: domain.AccessRemote,
				OwnerEndpoint: connection.Destination, OwnerYardName: "build", SSHHost: "yard-alias"}
			yard.Paths.DataHome = data
			yard.Paths.StateDir = filepath.Join(routing, "build", "projects")
			project := &projects.Execution{Loaded: config.Loaded{Context: yard}, RequiresProjects: true}
			cli := &CLI{options: Options{WorkingDir: data, Stderr: io.Discard}}
			if err := cli.projects().CaptureOwner(ctx, project); err != nil {
				t.Fatal(err)
			}
			if _, err := projects.OpenPreparationStore(ctx, yard); err != nil {
				t.Fatal(err)
			}
			changed := connection
			switch change {
			case "route":
				changed.Yards = map[string]ownerinventory.YardRoute{"build": {SSHHost: "yard-replacement"}}
			case "endpoint":
				changed.Destination = "replacement-owner"
			case "trust":
				_, replacement := hostAddSSHFixture(t, snapshot.Inventory)
				changed.Trust = &replacement
			}
			if err := changed.Validate(); err != nil {
				t.Fatal(err)
			}
			payload, err := json.Marshal(changed)
			if err != nil {
				t.Fatal(err)
			}
			connectionPath := filepath.Join(store.Root, "connections", connection.HostID+".json")
			// Replace persisted routing metadata after assessment, keeping a valid connection.
			testkit.WriteFile(t, connectionPath, payload, 0o600)
			protected := []struct {
				path    string
				payload []byte
				mode    os.FileMode
			}{
				{path: connectionPath},
				{path: filepath.Join(store.Root, "owners", connection.HostID+".json")},
			}
			for index := range protected {
				protected[index].payload, err = os.ReadFile(protected[index].path)
				if err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(protected[index].path)
				if err != nil {
					t.Fatal(err)
				}
				protected[index].mode = info.Mode().Perm()
			}
			cliFixture := newFixture(t, withCommands("ssh"))
			cli.env = map[string]string{"PATH": cliFixture.Bin}
			called := false
			prepared := &preparedCommand{lifecycle: &appoperation.Lifecycle{}, CLI: admitPreparedFixture(cli), Project: project,
				Plan: domain.OperationPlan{Confirmed: true, Assessment: &domain.ActionAssessment{
					Action: "project.sync", Changed: true, Effect: domain.ActionMutation}},
				refresh: func(context.Context) (domain.ActionID, domain.ActionDelta, error) {
					called = true
					return "project.sync", domain.ActionDelta{Changed: true}, nil
				},
				execute: func(context.Context, *application.Orchestrator, io.Writer) (domain.AdapterResult, error) {
					called = true
					return domain.AdapterResult{Status: "ok"}, nil
				},
			}
			authorizePreparedFixture(prepared)
			if _, err := prepared.Execute(ctx, &application.Orchestrator{}, io.Discard); !errors.Is(err, domain.ErrPlanStale) || called {
				t.Fatalf("changed owner reached project execution: called=%v err=%v", called, err)
			}
			if err := prepared.Close(); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{routing, yard.Paths.StateDir} {
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("stale command created %s: %v", path, err)
				}
			}
			for _, before := range protected {
				after, err := os.ReadFile(before.path)
				if err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(before.path)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(after, before.payload) || info.Mode().Perm() != before.mode {
					t.Fatalf("stale command changed controller metadata: %s", before.path)
				}
			}
		})
	}
}

func TestHostRemoveIdentityChangeDoesNotAdoptBeforeConsent(t *testing.T) {
	cliFixture := newFixture(t, withCheckoutConfig(), withWorkingDir(""))
	root, home, configHome, environment := cliFixture.Root, cliFixture.Home, cliFixture.ConfigHome, cliFixture.Environment
	writeConfigCommandFile(t, configsync.HostIDPath(configHome), "local-owner\n", 0o600)
	inventory := inventoryResult("owner-a", "default", "").Inventory
	_, trust := hostAddSSHFixture(t, inventory)
	store := ownerinventory.Connections{Root: filepath.Join(home, ".subyard", "owner-inventory")}
	connection := ownerinventory.Connection{HostID: "owner-a", Destination: "owner-alias", Trust: &trust}
	if err := store.Register(connection, ownerinventory.Snapshot{FetchedAt: time.Now(), Inventory: inventory}); err != nil {
		t.Fatal(err)
	}
	paths := []string{filepath.Join(store.Root, "connections", "owner-a.json"), filepath.Join(store.Root, "owners", "owner-a.json")}
	before := make([][]byte, len(paths))
	for index, path := range paths {
		var err error
		before[index], err = os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
	}
	writeHostRPCFixture(t, os.Getenv("SSH_RPC_RESPONSE"), inventoryResult("owner-b", "default", "").Inventory)
	prompt := &testkit.Prompt{Answers: []bool{true}}
	var stderr bytes.Buffer
	program := cliFixture.New(Options{RepositoryRoot: root, Program: "yard", Arguments: []string{"host", "remove", "owner-a"},
		Environment: environment, WorkingDir: root, Stdout: io.Discard, Stderr: &stderr, Prompt: prompt})
	if code := program.Run(context.Background()); code != 1 || len(prompt.Requests) != 0 || !strings.Contains(stderr.String(), "identity changed") {
		t.Fatalf("identity drift reached consent: code=%d requests=%#v stderr=%s", code, prompt.Requests, stderr.String())
	}
	for index, path := range paths {
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(after, before[index]) {
			t.Fatalf("preflight rewrote captured owner state: %s, %v", path, err)
		}
	}
	for _, path := range []string{filepath.Join(store.Root, "connections", "owner-b.json"), filepath.Join(store.Root, "owners", "owner-b.json")} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("preflight adopted unapproved HostID: %s, %v", path, err)
		}
	}
}
