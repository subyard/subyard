package migration

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerpublication"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/testkit"
)

const openLITReceipt = `{"version":1,"ownership":"v2:100.101.102.103:22222","device":{"bind":"host","connect":"tcp:127.0.0.1:3000","listen":"tcp:100.101.102.103:22222","type":"proxy"}}`

func openLITInstance(status string, config map[string]string, devices map[string]map[string]string) ports.InstanceInfo {
	devices["root"] = map[string]string{"type": "disk", "path": "/"}
	config["user.subyard.name"] = "default"
	if config["volatile.uuid"] == "" {
		config["volatile.uuid"] = "fixture-uuid"
	}
	return ports.InstanceInfo{Name: "yard", Project: "fixture", Status: status, Config: maps.Clone(config), LocalConfig: maps.Clone(config), Devices: maps.Clone(devices), LocalDevices: maps.Clone(devices)}
}

func retiredOwner(incus *testkit.Incus, stderr *bytes.Buffer, data string) *RetiredLeftovers {
	target := RegisteredYardTarget{
		Loaded:  config.Loaded{Context: domain.Context{YardName: "default", IncusProject: "fixture", YardInstanceName: "yard", DevUser: "dev", Paths: domain.RuntimePaths{DataHome: data}}},
		Runtime: reconcileruntime.Runtime{Incus: incus, Executor: incus},
	}
	return &RetiredLeftovers{RepositoryRoot: "../..", Stderr: stderr, LoadTargets: func(context.Context) ([]RegisteredYardTarget, error) {
		return []RegisteredYardTarget{target}, nil
	}}
}

var observe = func(owner *RetiredLeftovers) (releasetransition.V2ActivationObservation, error) {
	return owner.Observe(context.Background(), releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
}

func pendingGuest(groups ...string) testkit.IncusExecStep {
	return testkit.IncusExecStep{Result: ports.InstanceExecResult{ExitCode: retiredGuestPending, Stdout: []byte(strings.Join(groups, "\n") + "\n")}, Err: &ports.GuestExitError{Code: retiredGuestPending}}
}

func TestRetiredLeftoversRemoveTheRouteOnStoppedYards(t *testing.T) {
	tailscale := map[string]string{"type": "proxy", "bind": "host", "listen": "tcp:100.101.102.103:22222", "connect": "tcp:127.0.0.1:3000"}
	divergent := maps.Clone(tailscale)
	divergent["connect"] = "tcp:127.0.0.1:8080"
	for name, test := range map[string]struct {
		config  map[string]string
		devices map[string]map[string]string
	}{
		"published route":      {map[string]string{"user.subyard.openlit_dashboard": "v2:100.101.102.103:22222"}, map[string]map[string]string{"openlit-dashboard": tailscale}},
		"interrupted creation": {map[string]string{"user.subyard.openlit_dashboard": "v2:pending:100.101.102.103:22222"}, map[string]map[string]string{}},
		"deferred publication": {map[string]string{"user.subyard.openlit_dashboard": "v2:100.101.102.103:22222", ownerpublication.Prefix + "openlit-dashboard": openLITReceipt}, map[string]map[string]string{}},
		"divergent device":     {map[string]string{}, map[string]map[string]string{"openlit-dashboard": divergent}},
	} {
		t.Run(name, func(t *testing.T) {
			test.devices["other-dashboard"] = tailscale
			incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"fixture/yard": openLITInstance("Stopped", test.config, test.devices)}}
			owner := retiredOwner(incus, &bytes.Buffer{}, t.TempDir())
			observed, err := observe(owner)
			if err != nil || observed.Converged || len(observed.Consequences) != 1 || !strings.HasPrefix(observed.Consequences[0], "yard default: remove the retired openlit ") || len(observed.Warnings) != 1 || !strings.Contains(observed.Warnings[0], "while the yard runs") {
				t.Fatalf("observation: %+v %v", observed, err)
			}
			if err := owner.Reconcile(context.Background(), releasetransition.ReleaseLinks{}); err != nil {
				t.Fatal(err)
			}
			after := incus.Instances["fixture/yard"]
			if after.LocalDevices["openlit-dashboard"] != nil || after.LocalConfig["user.subyard.openlit_dashboard"] != "" || after.LocalConfig[ownerpublication.Prefix+"openlit-dashboard"] != "" ||
				after.LocalDevices["other-dashboard"] == nil || after.LocalConfig["user.subyard.name"] != "default" || len(incus.RetiredGuestCalls) != 0 {
				t.Fatalf("cleanup: %+v guest=%d", after, len(incus.RetiredGuestCalls))
			}
			// A stopped yard without the route is left for an update while it runs.
			if observed, err = observe(retiredOwner(incus, &bytes.Buffer{}, t.TempDir())); err != nil || !observed.Converged || len(observed.Warnings) != 0 {
				t.Fatalf("not idempotent: %+v %v", observed, err)
			}
		})
	}
}

func TestRetiredLeftoversCleanEachRunningGuestOnce(t *testing.T) {
	incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"fixture/yard": openLITInstance("Running", map[string]string{}, map[string]map[string]string{})}}
	incus.RetiredGuestSteps = []testkit.IncusExecStep{pendingGuest("containers", "agent-settings", "unknown")}
	data := t.TempDir()
	owner := retiredOwner(incus, &bytes.Buffer{}, data)
	observed, err := observe(owner)
	want := []string{"yard default: remove the openlit containers", "yard default: remove agent telemetry exporters that point to the removed openlit collector"}
	if err != nil || observed.Converged || !slices.Equal(observed.Consequences, want) {
		t.Fatalf("observation: %+v %v", observed, err)
	}
	if err := owner.Reconcile(context.Background(), releasetransition.ReleaseLinks{}); err != nil {
		t.Fatal(err)
	}
	if calls := incus.RetiredGuestCalls; len(calls) != 2 || strings.Join(calls[1].Request.Command, " ") != "python3 - apply dev" || !bytes.Contains(calls[1].Request.Stdin, []byte("sys.modules['tomli_w']")) {
		t.Fatalf("guest calls: %+v", calls)
	}
	// The clean guest is recorded: later updates never check it again.
	for range 2 {
		if observed, err = observe(retiredOwner(incus, &bytes.Buffer{}, data)); err != nil || !observed.Converged || len(incus.RetiredGuestCalls) != 2 {
			t.Fatalf("recorded guest checked again: %+v %v calls=%d", observed, err, len(incus.RetiredGuestCalls))
		}
	}
	// A guest found clean by assessment alone is recorded too.
	other := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"fixture/yard": openLITInstance("Running", map[string]string{"volatile.uuid": "other"}, map[string]map[string]string{})}}
	owner = retiredOwner(other, &bytes.Buffer{}, data)
	if observed, err = observe(owner); err != nil || !observed.Converged || owner.Reconcile(context.Background(), releasetransition.ReleaseLinks{}) != nil {
		t.Fatalf("clean guest: %+v %v", observed, err)
	}
	if records := readRetiredRecords(filepath.Join(data, retiredRecordsName)); !slices.Equal(records.Clean["fixture-uuid"], []string{"openlit"}) || !slices.Equal(records.Clean["other"], []string{"openlit"}) {
		t.Fatalf("records: %+v", records)
	}
}

func TestRetiredLeftoversCleanRunningGuestsWithoutBlockingTheUpdate(t *testing.T) {
	failed := testkit.IncusExecStep{Result: ports.InstanceExecResult{ExitCode: 1}, Err: &ports.GuestExitError{Code: 1}}
	incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"fixture/yard": openLITInstance("Running", map[string]string{}, map[string]map[string]string{})}}
	incus.RetiredGuestSteps = []testkit.IncusExecStep{pendingGuest("volumes"), failed}
	var stderr bytes.Buffer
	data := t.TempDir()
	owner := retiredOwner(incus, &stderr, data)
	if observed, err := observe(owner); err != nil || observed.Converged {
		t.Fatalf("observation: %+v %v", observed, err)
	}
	if err := owner.Reconcile(context.Background(), releasetransition.ReleaseLinks{}); err != nil {
		t.Fatalf("guest failure blocked the update: %v", err)
	}
	if !strings.Contains(stderr.String(), "warning: yard default: removing what openlit left in the guest is pending") {
		t.Fatalf("no warning: %s", stderr.String())
	}
	// The fixed-point observation of the same update converges with a warning.
	incus.RetiredGuestSteps = []testkit.IncusExecStep{pendingGuest("volumes")}
	observed, err := observe(owner)
	if err != nil || !observed.Converged || len(observed.Warnings) != 1 || !strings.Contains(observed.Warnings[0], "the next update retries") {
		t.Fatalf("failed guest cleanup did not converge: %+v %v", observed, err)
	}
	// Nothing was recorded, so the next update checks again; an unreadable guest only warns.
	incus.RetiredGuestSteps = []testkit.IncusExecStep{failed}
	observed, err = observe(retiredOwner(incus, &stderr, data))
	if err != nil || !observed.Converged || len(observed.Warnings) != 1 || !strings.Contains(observed.Warnings[0], "could not check what openlit left") {
		t.Fatalf("unreadable guest: %+v %v", observed, err)
	}
}

func TestRetiredLeftoversBindAFreshRecoveryPlan(t *testing.T) {
	tailscale := map[string]map[string]string{"openlit-dashboard": {"type": "proxy", "bind": "host", "listen": "tcp:100.101.102.103:22222", "connect": "tcp:127.0.0.1:3000"}}
	for name, instance := range map[string]ports.InstanceInfo{
		"clean":     openLITInstance("Stopped", map[string]string{}, map[string]map[string]string{}),
		"leftovers": openLITInstance("Stopped", map[string]string{}, tailscale),
	} {
		incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"fixture/yard": instance}}
		owner := retiredOwner(incus, &bytes.Buffer{}, t.TempDir())
		binding, err := owner.PrepareActivationRecovery(context.Background(), releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
		observed, observeErr := observe(owner)
		if err != nil || observeErr != nil || len(binding) != 64 || strings.Trim(string(binding), "0123456789abcdef") != "" || observed.Binding != binding {
			t.Fatalf("%s: recovery binding %q %v %+v", name, binding, err, observed)
		}
	}
}

func TestRetiredLeftoversRefuseARemovalThatChangedAfterApproval(t *testing.T) {
	tailscale := map[string]string{"type": "proxy", "bind": "host", "listen": "tcp:100.101.102.103:22222", "connect": "tcp:127.0.0.1:3000"}
	incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"fixture/yard": openLITInstance("Stopped", map[string]string{"user.subyard.openlit_dashboard": "v2:100.101.102.103:22222"}, map[string]map[string]string{"openlit-dashboard": tailscale})}}
	owner := retiredOwner(incus, &bytes.Buffer{}, t.TempDir())
	if _, err := owner.Observe(context.Background(), releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{}); err != nil {
		t.Fatal(err)
	}
	changed := incus.Instances["fixture/yard"]
	changed.LocalDevices = maps.Clone(changed.LocalDevices)
	changed.LocalDevices["openlit-dashboard"] = map[string]string{"type": "proxy", "bind": "host", "listen": "tcp:100.101.102.103:22223", "connect": "tcp:127.0.0.1:3000"}
	changed.Devices = changed.LocalDevices
	incus.Instances["fixture/yard"] = changed
	if err := owner.Reconcile(context.Background(), releasetransition.ReleaseLinks{}); !errors.Is(err, domain.ErrPlanStale) {
		t.Fatalf("changed listener removed: %v", err)
	}
	if incus.Instances["fixture/yard"].LocalDevices["openlit-dashboard"] == nil {
		t.Fatal("stale plan removed a device")
	}
}

// deadlineExecutor records whether each guest call is bounded.
type deadlineExecutor struct{ bounded []bool }

func (executor *deadlineExecutor) Exec(ctx context.Context, _, _ string, _ ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
	_, ok := ctx.Deadline()
	executor.bounded = append(executor.bounded, ok)
	return ports.InstanceExecResult{}, nil
}

func TestRetiredGuestCleanupIsTimeBounded(t *testing.T) {
	executor := &deadlineExecutor{}
	for _, action := range []string{"assess", "apply"} {
		if _, err := runRetiredGuestCleanup(context.Background(), executor, "../..", "retired/openlit-guest-cleanup.py", "p", "yard", "dev", action); err != nil {
			t.Fatal(err)
		}
	}
	if len(executor.bounded) != 2 || !executor.bounded[0] || !executor.bounded[1] {
		t.Fatalf("unbounded guest calls: %v", executor.bounded)
	}
}
