package migration

import (
	"bytes"
	"context"
	"errors"
	"maps"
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
	return ports.InstanceInfo{Name: "yard", Project: "fixture", Status: status, Config: maps.Clone(config), LocalConfig: maps.Clone(config), Devices: maps.Clone(devices), LocalDevices: maps.Clone(devices)}
}

func retiredOwner(incus *testkit.Incus, stderr *bytes.Buffer) *RetiredLeftovers {
	target := RegisteredYardTarget{
		Loaded:  config.Loaded{Context: domain.Context{YardName: "default", IncusProject: "fixture", YardInstanceName: "yard"}},
		Runtime: reconcileruntime.Runtime{Incus: incus, Executor: incus},
	}
	return &RetiredLeftovers{RepositoryRoot: "../..", Stderr: stderr, LoadTargets: func(context.Context) ([]RegisteredYardTarget, error) {
		return []RegisteredYardTarget{target}, nil
	}}
}

func TestRetiredLeftoversRemoveEveryOwnedShapeOnUpdate(t *testing.T) {
	tailscale := map[string]string{"type": "proxy", "bind": "host", "listen": "tcp:100.101.102.103:22222", "connect": "tcp:127.0.0.1:3000"}
	loopback := map[string]string{"type": "proxy", "bind": "host", "listen": "tcp:127.0.0.1:22222", "connect": "tcp:127.0.0.1:3000"}
	clean := testkit.IncusExecStep{}
	for name, test := range map[string]struct {
		config  map[string]string
		devices map[string]map[string]string
		listen  string
	}{
		"loopback route":       {map[string]string{"user.subyard.openlit_dashboard": "v1:22222"}, map[string]map[string]string{"openlit-dashboard": loopback}, "127.0.0.1:22222"},
		"tailscale route":      {map[string]string{"user.subyard.openlit_dashboard": "v2:100.101.102.103:22222"}, map[string]map[string]string{"openlit-dashboard": tailscale}, "100.101.102.103:22222"},
		"interrupted creation": {map[string]string{"user.subyard.openlit_dashboard": "v2:pending:100.101.102.103:22222"}, map[string]map[string]string{}, "100.101.102.103:22222"},
		"deferred publication": {map[string]string{"user.subyard.openlit_dashboard": "v2:100.101.102.103:22222", ownerpublication.Prefix + "openlit-dashboard": openLITReceipt}, map[string]map[string]string{}, "100.101.102.103:22222"},
	} {
		t.Run(name, func(t *testing.T) {
			// A stopped yard is never booted: its listener goes, its receipt
			// stays as evidence until an update while the yard runs.
			incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"fixture/yard": openLITInstance("Stopped", test.config, test.devices)}}
			owner := retiredOwner(incus, &bytes.Buffer{})
			observed, err := owner.Observe(context.Background(), releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
			listener := test.devices["openlit-dashboard"] != nil || test.config[ownerpublication.Prefix+"openlit-dashboard"] != ""
			if err != nil || len(observed.Warnings) != 1 || !strings.Contains(observed.Warnings[0], "removed by an update while the yard runs") ||
				listener != (len(observed.Consequences) == 1 && strings.Contains(observed.Consequences[0], "yard default: remove the retired openlit listener "+test.listen)) {
				t.Fatalf("stopped observation: %+v %v", observed, err)
			}
			if err := owner.Reconcile(context.Background(), releasetransition.ReleaseLinks{}); err != nil {
				t.Fatal(err)
			}
			after := incus.Instances["fixture/yard"]
			if after.LocalDevices["openlit-dashboard"] != nil || after.LocalConfig[ownerpublication.Prefix+"openlit-dashboard"] != "" || after.LocalConfig["user.subyard.openlit_dashboard"] != test.config["user.subyard.openlit_dashboard"] || len(incus.ExecCalls) != 0 {
				t.Fatalf("stopped cleanup: %+v exec=%d", after, len(incus.ExecCalls))
			}
			// The update while the yard runs checks the guest and removes the receipt.
			after.Status = "Running"
			incus.Instances["fixture/yard"] = after
			incus.ExecSteps = []testkit.IncusExecStep{clean}
			running := retiredOwner(incus, &bytes.Buffer{})
			observed, err = running.Observe(context.Background(), releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
			if err != nil || observed.Converged || len(observed.Consequences) != 1 || len(observed.Warnings) != 0 || running.Reconcile(context.Background(), releasetransition.ReleaseLinks{}) != nil {
				t.Fatalf("running observation: %+v %v", observed, err)
			}
			after = incus.Instances["fixture/yard"]
			if after.LocalConfig["user.subyard.openlit_dashboard"] != "" || after.LocalConfig["user.subyard.name"] != "default" || after.LocalDevices["root"] == nil {
				t.Fatalf("running cleanup: %+v", after)
			}
			// Nothing is left, so later updates never check the guest again.
			again := retiredOwner(incus, &bytes.Buffer{})
			observed, err = again.Observe(context.Background(), releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
			if err != nil || !observed.Converged || len(observed.Warnings) != 0 || len(incus.ExecCalls) != 1 {
				t.Fatalf("not idempotent: %+v %v exec=%d", observed, err, len(incus.ExecCalls))
			}
		})
	}
}

func TestRetiredLeftoversLeaveStateThatIsNotOursUntouched(t *testing.T) {
	tailscale := map[string]string{"type": "proxy", "bind": "host", "listen": "tcp:100.101.102.103:22222", "connect": "tcp:127.0.0.1:3000"}
	divergent := maps.Clone(tailscale)
	divergent["connect"] = "tcp:127.0.0.1:8080"
	for name, instance := range map[string]ports.InstanceInfo{
		"device without receipt": openLITInstance("Stopped", map[string]string{}, map[string]map[string]string{"openlit-dashboard": tailscale}),
		"divergent device":       openLITInstance("Stopped", map[string]string{"user.subyard.openlit_dashboard": "v2:100.101.102.103:22222"}, map[string]map[string]string{"openlit-dashboard": divergent}),
		"receipt without marker": openLITInstance("Stopped", map[string]string{ownerpublication.Prefix + "openlit-dashboard": openLITReceipt}, map[string]map[string]string{}),
	} {
		t.Run(name, func(t *testing.T) {
			incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"fixture/yard": instance}}
			owner := retiredOwner(incus, &bytes.Buffer{})
			observed, err := owner.Observe(context.Background(), releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
			if err != nil || !observed.Converged || len(observed.Consequences) != 0 || owner.Reconcile(context.Background(), releasetransition.ReleaseLinks{}) != nil {
				t.Fatalf("foreign state planned: %+v %v", observed, err)
			}
			if after := incus.Instances["fixture/yard"]; !maps.EqualFunc(after.LocalDevices, instance.LocalDevices, maps.Equal) || !maps.Equal(after.LocalConfig, instance.LocalConfig) {
				t.Fatalf("foreign state changed: %+v", after)
			}
		})
	}
}

func TestRetiredLeftoversRefuseARemovalThatChangedAfterApproval(t *testing.T) {
	tailscale := map[string]string{"type": "proxy", "bind": "host", "listen": "tcp:100.101.102.103:22222", "connect": "tcp:127.0.0.1:3000"}
	incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"fixture/yard": openLITInstance("Stopped", map[string]string{"user.subyard.openlit_dashboard": "v2:100.101.102.103:22222"}, map[string]map[string]string{"openlit-dashboard": tailscale})}}
	owner := retiredOwner(incus, &bytes.Buffer{})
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

func TestRetiredLeftoversCleanRunningGuestsWithoutBlockingTheUpdate(t *testing.T) {
	pending := testkit.IncusExecStep{Result: ports.InstanceExecResult{ExitCode: retiredGuestPending}, Err: &ports.GuestExitError{Code: retiredGuestPending}}
	failed := testkit.IncusExecStep{Result: ports.InstanceExecResult{ExitCode: 1}, Err: &ports.GuestExitError{Code: 1}}
	evidence := map[string]string{"user.subyard.openlit_dashboard": "v1:22222"}
	loopback := map[string]map[string]string{"openlit-dashboard": {"type": "proxy", "bind": "host", "listen": "tcp:127.0.0.1:22222", "connect": "tcp:127.0.0.1:3000"}}
	incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"fixture/yard": openLITInstance("Running", evidence, loopback)}, ExecSteps: []testkit.IncusExecStep{pending, failed}}
	var stderr bytes.Buffer
	owner := retiredOwner(incus, &stderr)
	observed, err := owner.Observe(context.Background(), releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
	if err != nil || observed.Converged || len(observed.Consequences) != 2 || observed.Consequences[1] != "yard default: remove what openlit left in the guest" {
		t.Fatalf("observation: %+v %v", observed, err)
	}
	if err := owner.Reconcile(context.Background(), releasetransition.ReleaseLinks{}); err != nil {
		t.Fatalf("guest failure blocked the update: %v", err)
	}
	after := incus.Instances["fixture/yard"]
	if len(incus.ExecCalls) != 2 || strings.Join(incus.ExecCalls[1].Request.Command, " ") != "sh -s -- apply" || !strings.Contains(stderr.String(), "warning: yard default: removing what openlit left in the guest is pending") ||
		after.LocalDevices["openlit-dashboard"] != nil || after.LocalConfig["user.subyard.openlit_dashboard"] != "v1:22222" {
		t.Fatalf("failed guest cleanup: exec=%d %s %+v", len(incus.ExecCalls), stderr.String(), after)
	}
	// The fixed-point observation of the same update reports the pending guest
	// work as a warning, so the update converges.
	incus.ExecSteps = []testkit.IncusExecStep{pending}
	observed, err = owner.Observe(context.Background(), releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
	if err != nil || !observed.Converged || len(observed.Consequences) != 0 || len(observed.Warnings) != 1 || !strings.Contains(observed.Warnings[0], "the next update retries") {
		t.Fatalf("failed guest cleanup did not converge: %+v %v", observed, err)
	}
	// A guest that cannot be checked warns, keeps the receipt and lets the update converge.
	incus.ExecSteps = []testkit.IncusExecStep{failed}
	again := retiredOwner(incus, &stderr)
	observed, err = again.Observe(context.Background(), releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
	if err != nil || !observed.Converged || len(observed.Warnings) != 1 || !strings.Contains(observed.Warnings[0], "could not check what openlit left") {
		t.Fatalf("unreadable guest: %+v %v", observed, err)
	}
}

func TestRetiredLeftoversNeverCheckGuestsWithoutTheirRoute(t *testing.T) {
	incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"fixture/yard": openLITInstance("Running", map[string]string{}, map[string]map[string]string{})}}
	owner := retiredOwner(incus, &bytes.Buffer{})
	observed, err := owner.Observe(context.Background(), releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
	if err != nil || !observed.Converged || len(incus.ExecCalls) != 0 {
		t.Fatalf("guest checked without evidence: %+v %v exec=%d", observed, err, len(incus.ExecCalls))
	}
}

func TestRetiredLeftoversBindAFreshRecoveryPlan(t *testing.T) {
	evidence := map[string]string{"user.subyard.openlit_dashboard": "v1:22222"}
	loopback := map[string]map[string]string{"openlit-dashboard": {"type": "proxy", "bind": "host", "listen": "tcp:127.0.0.1:22222", "connect": "tcp:127.0.0.1:3000"}}
	for name, instance := range map[string]ports.InstanceInfo{
		"clean":     openLITInstance("Stopped", map[string]string{}, map[string]map[string]string{}),
		"leftovers": openLITInstance("Stopped", evidence, loopback),
	} {
		incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"fixture/yard": instance}}
		owner := retiredOwner(incus, &bytes.Buffer{})
		binding, err := owner.PrepareActivationRecovery(context.Background(), releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
		observed, observeErr := owner.Observe(context.Background(), releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
		if err != nil || observeErr != nil || len(binding) != 64 || strings.Trim(string(binding), "0123456789abcdef") != "" || observed.Binding != binding {
			t.Fatalf("%s: recovery binding %q %v %+v", name, binding, err, observed)
		}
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
		if _, err := runRetiredGuestCleanup(context.Background(), executor, "../..", "retired/openlit-guest-cleanup.sh", "p", "yard", action); err != nil {
			t.Fatal(err)
		}
	}
	if len(executor.bounded) != 2 || !executor.bounded[0] || !executor.bounded[1] {
		t.Fatalf("unbounded guest calls: %v", executor.bounded)
	}
}
