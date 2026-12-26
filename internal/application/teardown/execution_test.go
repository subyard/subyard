package teardown

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/uninstall"
	"github.com/Subyard/Subyard/internal/yardnetwork"
	"github.com/Subyard/Subyard/internal/yardnetwork/yardnetworktest"
)

type teardownBatchLock struct {
	held         bool
	acquisitions int
}

func (lock *teardownBatchLock) Acquire(context.Context) (func(), error) {
	if lock.held {
		return nil, errors.New("recursive network lock")
	}
	lock.held = true
	lock.acquisitions++
	return func() { lock.held = false }, nil
}

func TestTeardownBatchUsesOneApprovedYardSetAndOneLock(t *testing.T) {
	ctx := context.Background()
	service, policy := newTestService(t)
	first, second := testYard(t, service, "default"), testYard(t, service, "neighbor")
	execution := &Execution{Full: true, RevokeAgent: true}
	for _, loaded := range []config.Loaded{first, second} {
		if err := service.Observe(ctx, loaded, execution); err != nil {
			t.Fatal(err)
		}
	}
	execution.Assessed = true
	for _, yard := range execution.Yards {
		yard.Snapshot.Registered = execution.contexts()
	}
	original := appoperation.StateDigest(execution.RecoveryPlan)
	lock := &teardownBatchLock{}
	policy.Lock = lock
	sessions := 0
	before := false
	runner := &testkit.ScriptedAdapter{}
	for range execution.Yards {
		runner.Steps = append(runner.Steps, testkit.AdapterStep{Result: domain.AdapterResult{Schema: 1, Status: "ok"}, Apply: func(request domain.AdapterRequest) {
			if !lock.held || !before || sessions != 2 {
				t.Fatal("yard applied before aggregate guards or outside the real lock")
			}
			if request.Context["SUBYARD_TEARDOWN_KEEP_SHARED"] != "1" || request.Context["SUBYARD_TEARDOWN_FULL"] != "1" {
				t.Fatal("full yard leaf lost exact aggregate scope")
			}
			if err := os.Remove(request.Context["SUBYARD_STATE_DIR"]); err != nil {
				t.Fatal(err)
			}
		}})
	}
	leaf := func(action string, _ map[string]string) error {
		if action != "check-sessions" || !lock.held || len(runner.Requests) != 0 {
			t.Fatal("unexpected or late session preflight")
		}
		sessions++
		return nil
	}
	orchestrator := &application.Orchestrator{Runner: runner, Clock: clock{}}
	plan := confirmed(t, orchestrator, "batch")
	_, err := service.executeYards(ctx, orchestrator, first, plan, execution, io.Discard, func() error { before = true; return nil }, nil, leaf)
	if err != nil {
		t.Fatal(err)
	}
	if lock.held || lock.acquisitions != 1 || len(runner.Requests) != 2 || appoperation.StateDigest(execution.RecoveryPlan) != original {
		t.Fatal("batch duplicated locking, skipped a target, or changed original approved facts")
	}
}

func TestLifecycleOnlyManagedPathsWaitForInstallationCleanup(t *testing.T) {
	for _, full := range []bool{false, true} {
		t.Run(fmt.Sprintf("full=%t", full), func(t *testing.T) {
			service, _ := newTestService(t)
			loaded := testYard(t, service, "default")
			declaration := filepath.Join(service.RepositoryRoot, "config/profiles/synthetic")
			if err := os.MkdirAll(declaration, 0700); err != nil {
				t.Fatal(err)
			}
			testkit.WriteFile(t, filepath.Join(declaration, "profile.json"), []byte(`{"schema_version":1,"lifecycle_only":true,"full_cleanup":"cleanup.py","managed_paths":[{"root":"data","path":"routes/{yard}"}]}`), 0600)
			testkit.WriteFile(t, filepath.Join(declaration, "cleanup.py"), []byte("#!/usr/bin/env python3\n"), 0700)
			route := filepath.Join(loaded.Context.Paths.DataHome, "routes/default/owned")
			peer := filepath.Join(loaded.Context.Paths.DataHome, "routes/foreign/keep")
			for _, path := range []string{route, peer} {
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				testkit.WriteFile(t, path, []byte("preserve until owning phase"), 0600)
			}
			execution := &Execution{Full: full, RevokeAgent: true}
			ctx := context.Background()
			if err := service.Observe(ctx, loaded, execution); err != nil {
				t.Fatal(err)
			}
			execution.Assessed = true
			definitions, err := profile.Load(service.RepositoryRoot)
			if err != nil {
				t.Fatal(err)
			}
			// The service histories of this and of earlier releases.
			var histories []string
			for _, name := range []string{"services", "service-updates"} {
				path := filepath.Join(loaded.Context.Paths.DataHome, "logs", name, "events.jsonl")
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				testkit.WriteFile(t, path, []byte("{}\n"), 0o600)
				histories = append(histories, path)
			}
			namespaces, scoped, err := fullRootNamespaces(loaded.Context.Paths.DataHome, uninstall.Installation{DataHome: loaded.Context.Paths.DataHome}, execution, definitions)
			if err != nil || !scoped {
				t.Fatal("installation namespace assessment", err)
			}
			tree, err := uninstall.CaptureScoped(loaded.Context.Paths.DataHome, namespaces, nil)
			if err != nil {
				t.Fatal(err)
			}
			runner := &testkit.ScriptedAdapter{Steps: []testkit.AdapterStep{{Result: domain.AdapterResult{Schema: 1, Status: "ok"}, Apply: func(request domain.AdapterRequest) {
				if err := os.Remove(request.Context["SUBYARD_STATE_DIR"]); err != nil {
					t.Fatal(err)
				}
			}}}}
			leaf := func(string, map[string]string) error { return nil }
			orchestrator := &application.Orchestrator{Runner: runner, Clock: clock{}}
			plan := confirmed(t, orchestrator, "lifecycle-path")
			_, err = service.executeYards(ctx, orchestrator, loaded, plan, execution, io.Discard, nil, nil, leaf)
			if err != nil {
				t.Fatal("common yard executor must finish before installation file cleanup", err)
			}
			if _, err := os.Stat(route); err != nil {
				t.Fatal("yard phase removed installation-only path", err)
			}
			if full {
				// The full executor runs this owned file phase only after common yard verification.
				if err := tree.Remove(); err != nil {
					t.Fatal(err)
				}
				if err := tree.VerifyRemoved(); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(route); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("installation-owned path remains", err)
				}
				for _, path := range histories {
					if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
						t.Fatal("a service history remains", err)
					}
				}
			}
			if body, err := os.ReadFile(peer); err != nil || string(body) != "preserve until owning phase" {
				t.Fatal("foreign sibling changed", err)
			}
		})
	}
}

// A teardown whose root egress apply fails still finishes: it warns, and the
// rules of the removed yard stay drift for status until a reconcile.
func TestTeardownWarnsWhenTheHostRulesWereNotApplied(t *testing.T) {
	ctx := context.Background()
	yard := yardnetwork.Yard{Name: "client", Project: "subyard-client", Instance: "yard-client", Network: "incusbr0"}
	host := yardnetworktest.NewHost(yardnetwork.Snapshot{Firewall: "nftables", Networks: map[string]yardnetwork.Network{
		"incusbr0": {Name: "incusbr0", Type: "bridge", Managed: true, Config: map[string]string{"ipv4.address": "10.80.0.1/24"}}},
		Yards: []yardnetwork.ObservedYard{{Yard: yard, ProjectFound: true, ProfileFound: true,
			ProjectConfig:  map[string]string{"restricted": "true"},
			ProfileDevices: map[string]map[string]string{"eth0": {"type": "nic", "network": "incusbr0", "name": "eth0"}},
			IPv4:           "10.80.0.10", MAC: "00:16:3e:00:00:10", ACL: yardnetwork.ACL{Name: yardnetwork.ACLName(yard)},
			InstanceFound: true, InstanceInfo: ports.InstanceInfo{Type: domain.YardContainer, Status: "Stopped"}}}})
	service := yardnetworktest.Service(host)
	yards := []yardnetwork.Yard{}
	for _, observed := range host.Snapshot.Yards {
		yards = append(yards, observed.Yard)
	}
	on := true
	plan, err := service.Prepare(ctx, yards, yardnetwork.Change{Isolation: &on})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Apply(ctx, plan); err != nil {
		t.Fatal(err)
	}
	egress := &yardnetworktest.Egress{}
	service.Egress = egress
	service.Host.(*yardnetworktest.Host).Stored.Policy.Services = []yardnetwork.HostService{
		{From: yards[0].Name, Protocol: "tcp", Port: 5432, Destination: yardnetwork.ServiceGateway, Profile: "db"}}
	if err := service.ApplyEgress(ctx, ""); err != nil {
		t.Fatal(err)
	}
	var diagnostics strings.Builder
	service.ApplyEgressAsRoot = warnOnEgressFailure(&diagnostics, func(context.Context) error { return errors.New("root helper failed") })
	removal, err := service.PrepareRemoval(ctx, yards[0])
	if err != nil {
		t.Fatal(err)
	}
	remove := func() error {
		host.Snapshot.Yards[0].InstanceFound = false
		return nil
	}
	if err := service.WithRemovals(ctx, []yardnetwork.RemovalPlan{removal}, remove, nil); err != nil {
		t.Fatalf("teardown failed on the root egress apply: %v", err)
	}
	if !strings.Contains(diagnostics.String(), "root helper failed") || !strings.Contains(diagnostics.String(), "yard network reconcile") {
		t.Fatalf("no warning: %q", diagnostics.String())
	}
	if err := service.CheckEgress(ctx, ""); !errors.Is(err, yardnetwork.ErrEgressNotConverged) {
		t.Fatalf("rules of the removed yard are not drift: %v", err)
	}
}

// A full uninstall continues past a failed egress apply after its yards are
// gone, with a warning, and still removes its files, as an ordinary removal does.
func TestFullUninstallWarnsWhenTheHostRulesWereNotApplied(t *testing.T) {
	var diagnostics strings.Builder
	leaves := []string{}
	saved := &uninstall.RecoveryPlan{Yards: []uninstall.RecoveryYard{{}}}
	err := removeFilesAfterYards(context.Background(), &diagnostics, saved, func(action string) error {
		leaves = append(leaves, action)
		if action == "converge-egress" {
			return errors.New("nft refused")
		}
		return nil
	}, func() error { return nil })
	if err != nil || !slices.Equal(leaves, []string{"converge-egress", "remove-files"}) ||
		!strings.Contains(diagnostics.String(), "Warning: nft refused") || !strings.Contains(diagnostics.String(), "yard network reconcile") {
		t.Fatalf("err=%v leaves=%v diagnostics=%q", err, leaves, diagnostics.String())
	}
}
