package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Subyard/Subyard/internal/adapters/networkruntime"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardnetwork"
	"github.com/Subyard/Subyard/internal/yardnetwork/yardnetworktest"
)

// The host lock reports its absence, which isolation off acts on.
var _ interface{ Ready() error } = networkruntime.HostLock{}

// markerLock is a host lock that exists once its marker file does, as the
// root helper creates it.
type markerLock struct{ marker string }

func (lock markerLock) Ready() error {
	if _, err := os.Stat(lock.marker); err != nil {
		return fmt.Errorf("host network policy lock is not initialized: %w", err)
	}
	return nil
}

func (lock markerLock) Acquire(context.Context) (func(), error) {
	if err := lock.Ready(); err != nil {
		return nil, err
	}
	return func() {}, nil
}

// After yard init refused a new host that cannot isolate, before its network
// stage created the host lock, yard network isolation off creates the lock
// through the root helper and saves isolation off.
func TestIsolationOffCreatesAnAbsentHostLock(t *testing.T) {
	fixture := newFixture(t, withCommands("sudo"))
	marker := filepath.Join(testkit.TempDir(t), "lock")
	fixture.Exec().On(testkit.Match{Tool: "sudo", Args: []string{"-n", "true"}}, testkit.Reply{})
	fixture.Exec().On(testkit.Match{Tool: "sudo", Contains: []string{"_network-lock", "ensure"}}, testkit.Reply{
		Script: "echo created > " + marker})
	host := yardnetworktest.NewHost(yardnetwork.Snapshot{})
	service := &yardnetwork.Service{Host: host, Lock: markerLock{marker: marker},
		Guard: func(context.Context) error { return nil }}
	program := fixture.New(Options{Incus: &testkit.Incus{}, DispatcherPath: "/engine/yard", NetworkPolicy: service})
	program.effectiveUID = func() int { return 1000 }
	program.operatorTerminal = func() bool { return false }
	program.findNFT = func() (string, bool) { return "", false }
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	bridge := loaded.Context.IncusBridge
	y := networkYard(loaded.Context)
	host.Snapshot = yardnetwork.Snapshot{Firewall: "xtables", Networks: map[string]yardnetwork.Network{
		bridge: {Name: bridge, Type: "bridge", Managed: true, Config: map[string]string{"ipv4.address": "10.80.0.1/24"}}},
		Yards: []yardnetwork.ObservedYard{{Yard: y, ProjectFound: true, ProfileFound: true,
			ProjectConfig:  map[string]string{"restricted": "true"},
			ProfileDevices: map[string]map[string]string{"eth0": {"type": "nic", "network": bridge, "name": "eth0"}},
			ACL:            yardnetwork.ACL{Name: yardnetwork.ACLName(y)},
			InstanceInfo:   ports.InstanceInfo{Type: domain.YardContainer, Status: "Stopped"}}}}
	definition := command.Definition{Name: "network", Family: command.FamilyNetwork, Remote: command.RemoteLocal,
		Effect: command.EffectMutate, Confirmation: command.ConfirmationDynamic, Visibility: command.VisibilityPublic}
	isolationOff := func() {
		t.Helper()
		prepared, err := admitPreparedFixture(program).prepareCommand(context.Background(),
			prepareCommandRequest{Loaded: loaded, Definition: definition, Arguments: []string{"isolation", "off"}})
		if err != nil {
			t.Fatal(err)
		}
		defer prepared.Close()
		if steps := prepared.steps(); len(steps) == 0 || steps[0].ID != networkLockStep.ID {
			t.Fatalf("plan steps = %+v", steps)
		}
		orchestrator := program.operationOrchestrator(prepared.Plan.OperationID, loaded, nil, &definition)
		if _, err = prepared.Confirm(context.Background(), orchestrator, true); err != nil {
			t.Fatal(err)
		}
		if _, err = prepared.Execute(context.Background(), orchestrator, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	helperRuns := func() int {
		return len(slices.DeleteFunc(fixture.Exec().Calls(), func(call testkit.Call) bool {
			return !slices.Equal(call.Args, []string{"-n", "--", "/engine/yard", "_network-lock", "ensure", "1000"})
		}))
	}
	isolationOff()
	if helperRuns() != 1 || host.Stored.Content == "" || host.Stored.Policy.Isolation {
		t.Fatalf("lock helper runs=%d, saved %+v", helperRuns(), host.Stored)
	}
	// The lock lives in /run: after a reboot an already-off host has none,
	// and the opt-out creates it again although the policy is unchanged.
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	isolationOff()
	if helperRuns() != 2 {
		t.Fatalf("lock helper runs=%d", helperRuns())
	}
}
