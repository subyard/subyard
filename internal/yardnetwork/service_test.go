package yardnetwork_test

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/resource"
	. "github.com/Subyard/Subyard/internal/yardnetwork"
)

func TestStatusReportsStoredIntentAndConvergenceWithoutWriting(t *testing.T) {
	for _, scenario := range []string{"converged", "pending", "unsupported-host"} {
		t.Run(scenario, func(t *testing.T) {
			h := newMemoryHost()
			if scenario != "converged" {
				h.Stored.Policy.Revision = 3
			}
			if scenario == "unsupported-host" {
				h.Stored.Policy.Isolation = true
				h.Snapshot.Firewall = "xtables"
			}
			status, err := memoryService(h).Status(context.Background(), fixtureYards(h))
			if err != nil {
				t.Fatal(err)
			}
			if status.Revision != h.Stored.Policy.Revision || status.Isolation != h.Stored.Policy.Isolation || status.Converged != (scenario == "converged") {
				t.Fatalf("status lost stored intent or convergence: %+v", status)
			}
			if scenario == "unsupported-host" {
				if !strings.Contains(status.Diagnostic, "standalone Incus host using nftables") {
					t.Fatalf("missing host diagnostic: %+v", status)
				}
			} else if status.Diagnostic != "" {
				t.Fatalf("unexpected diagnostic: %s", status.Diagnostic)
			}
			if len(h.Events) != 0 {
				t.Fatalf("status mutated host: %v", h.Events)
			}
		})
	}
}

type unreadablePolicyHost struct{ Host }

func (unreadablePolicyHost) ReadPolicy(context.Context) (StoredPolicy, error) {
	return StoredPolicy{}, errors.New("policy unavailable")
}

func TestStatusFailsWhenStoredPolicyCannotBeRead(t *testing.T) {
	s := Service{Host: unreadablePolicyHost{}}
	if _, err := s.Status(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "policy unavailable") {
		t.Fatalf("unreadable policy status: %v", err)
	}
}

type rollbackDeadlineHost struct {
	*memoryHost
	started         bool
	stopHadDeadline bool
	stopWait        time.Duration
	failStop        bool
}

func (h *rollbackDeadlineHost) NetworkPower(ctx context.Context, y Yard, action string) error {
	if action == "stop" && h.started {
		var deadline time.Time
		deadline, h.stopHadDeadline = ctx.Deadline()
		h.stopWait = time.Until(deadline)
		if h.failStop {
			return errors.New("injected clean stop timeout")
		}
	}
	if err := h.memoryHost.NetworkPower(ctx, y, action); err != nil {
		return err
	}
	if action == "start" {
		h.started = true
	}
	return nil
}

func fixtureYards(h *memoryHost) []Yard {
	var result []Yard
	for _, y := range h.Snapshot.Yards {
		result = append(result, y.Yard)
	}
	return result
}

func TestApplyStopsDetachesVerifiesAndRestarts(t *testing.T) {
	h := newMemoryHost()
	// This host has no guest-agent access. A VM restart must not prevent
	// either container from resuming or leave host policy pending.
	h.Snapshot.Yards[0].InstanceInfo.Type = domain.YardVM
	h.Snapshot.Yards[1].InstanceInfo.Type = domain.YardContainer
	h.Snapshot.Yards[2].InstanceInfo.Type = domain.YardContainer
	s := memoryService(h)
	on := true
	plan, err := s.Prepare(context.Background(), fixtureYards(h), Change{Isolation: &on, Link: &Link{A: "a", B: "b"}})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if !h.Stored.Policy.AppliedIsolation || len(h.Stored.Policy.PendingStart) != 0 {
		t.Fatalf("not applied: %+v", h.Stored.Policy)
	}
	for _, y := range h.Snapshot.Yards {
		if y.InstanceInfo.Status != "Running" {
			t.Fatalf("%s not resumed", y.Name)
		}
	}
	plan, err = s.Prepare(context.Background(), fixtureYards(h), Change{})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Changed {
		t.Fatal("second apply is not idempotent")
	}
}

func TestPartialApplyPreventsStartAndReconcileRecovers(t *testing.T) {
	h := newMemoryHost()
	h.FailACL = true
	s := bootService(h)
	on := true
	plan, err := s.Prepare(context.Background(), fixtureYards(h), Change{Isolation: &on})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Apply(context.Background(), plan); err == nil || !strings.Contains(err.Error(), "injected") {
		t.Fatalf("error=%v", err)
	}
	called := false
	if err = s.WithStart(context.Background(), h.Snapshot.Yards[0].Yard, func() error { called = true; return nil }); !errors.Is(err, ErrNotConverged) || called {
		t.Fatalf("incomplete policy admitted start: called=%t err=%v", called, err)
	}
	for _, y := range h.Snapshot.Yards {
		if y.InstanceInfo.Status != "Stopped" {
			t.Fatalf("%s running after partial update", y.Name)
		}
	}
	plan, err = s.Prepare(context.Background(), fixtureYards(h), Change{})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	for _, y := range h.Snapshot.Yards {
		if y.InstanceInfo.Status != "Running" {
			t.Fatalf("%s lost restart intent", y.Name)
		}
	}
}

func TestReconcileAcknowledgesAlreadyRunningYardAfterPolicyWriteFailure(t *testing.T) {
	h := newMemoryHost()
	h.FailPolicyAfterStart = true
	s := memoryService(h)
	on := true
	plan, err := s.Prepare(context.Background(), fixtureYards(h), Change{Isolation: &on})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Apply(context.Background(), plan); err == nil || !strings.Contains(err.Error(), "acknowledgement") {
		t.Fatalf("restart acknowledgement failure = %v", err)
	}
	if h.Snapshot.Yards[0].InstanceInfo.Status != "Running" || len(h.Stored.Policy.PendingStart) != 3 {
		t.Fatalf("failed acknowledgement state = status %q policy %+v",
			h.Snapshot.Yards[0].InstanceInfo.Status, h.Stored.Policy)
	}

	plan, err = s.Prepare(context.Background(), fixtureYards(h), Change{})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	starts := map[string]int{}
	for _, event := range h.Events {
		if name, found := strings.CutPrefix(event, "start:"); found {
			starts[name]++
		}
	}
	if starts["a"] != 1 || starts["b"] != 1 || starts["c"] != 1 || len(h.Stored.Policy.PendingStart) != 0 {
		t.Fatalf("reconcile repeated or lost restart: starts=%v policy=%+v", starts, h.Stored.Policy)
	}
}

func TestPostStartGuardFailureRollsBackWithDeadline(t *testing.T) {
	h := &rollbackDeadlineHost{memoryHost: newMemoryHost()}
	s := Service{
		Host: h,
		Lock: &memoryLock{},
		Guard: func(context.Context) error {
			if h.started {
				return errors.New("injected post-start guard failure")
			}
			return nil
		},
	}
	on := true
	plan, err := s.Prepare(context.Background(), fixtureYards(h.memoryHost), Change{Isolation: &on})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Apply(context.Background(), plan); err == nil || !strings.Contains(err.Error(), "post-start") {
		t.Fatalf("post-start guard failure = %v", err)
	}
	if !h.stopHadDeadline || h.Snapshot.Yards[0].InstanceInfo.Status != "Stopped" {
		t.Fatalf("rollback was not bounded and completed: deadline=%t status=%q", h.stopHadDeadline, h.Snapshot.Yards[0].InstanceInfo.Status)
	}
	// The rollback stop must not cut short the clean stop's own wait.
	if _, stopWait := NetworkPowerTimeouts("stop"); h.stopWait < stopWait-time.Second {
		t.Fatalf("rollback stop bound %s clips the clean stop wait %s", h.stopWait, stopWait)
	}
}

func TestPostStartGuardFailureReportsFailedRollbackStop(t *testing.T) {
	h := &rollbackDeadlineHost{memoryHost: newMemoryHost(), failStop: true}
	s := Service{Host: h, Lock: &memoryLock{}, Guard: func(context.Context) error {
		if h.started {
			return errors.New("injected post-start guard failure")
		}
		return nil
	}}
	on := true
	plan, err := s.Prepare(context.Background(), fixtureYards(h.memoryHost), Change{Isolation: &on})
	if err != nil {
		t.Fatal(err)
	}
	err = s.Apply(context.Background(), plan)
	y := h.Snapshot.Yards[0].Yard
	force := "incus stop --force " + y.Instance + " --project " + y.Project
	// Both independent failures are reported, with the recovery for the yard left running.
	if err == nil || !strings.Contains(err.Error(), "post-start guard failure") ||
		!strings.Contains(err.Error(), "injected clean stop timeout") || !strings.Contains(err.Error(), force) {
		t.Fatalf("guard and failed stop were not both reported: %v", err)
	}
}

type failedStopHost struct {
	*memoryHost
	stops      bool
	unreadable bool
	stopTried  bool
}

func (h *failedStopHost) NetworkPower(_ context.Context, y Yard, action string) error {
	if action != "stop" {
		return errors.New("unexpected start")
	}
	h.stopTried = true
	if h.stops {
		h.Snapshot.Yards[h.Index(y)].InstanceInfo.Status = "Stopped"
	}
	return errors.New("Failed shutting down instance")
}

func (h *failedStopHost) InspectNetwork(ctx context.Context, yards []Yard) (Snapshot, error) {
	if h.unreadable && h.stopTried {
		return Snapshot{}, errors.New("injected unreadable state")
	}
	return h.memoryHost.InspectNetwork(ctx, yards)
}

func TestFailedNetworkStopKeepsPolicyPendingAndNamesRecovery(t *testing.T) {
	for _, test := range []struct {
		name       string
		stops      bool
		unreadable bool
		want       string
		force      bool
	}{
		{name: "guest still running", want: "a is still Running; run yard network reconcile to retry the clean stop", force: true},
		{name: "guest stopped late", stops: true, want: "; run yard network reconcile"},
		{name: "state unreadable", unreadable: true, want: "could not read the power state"},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := &failedStopHost{memoryHost: newMemoryHost(), stops: test.stops, unreadable: test.unreadable}
			s := Service{Host: h, Lock: &memoryLock{}, Guard: func(context.Context) error { return nil }}
			on := true
			plan, err := s.Prepare(context.Background(), fixtureYards(h.memoryHost), Change{Isolation: &on})
			if err != nil {
				t.Fatal(err)
			}
			err = s.Apply(context.Background(), plan)
			if err == nil || !strings.Contains(err.Error(), "Failed shutting down instance") || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("failed stop lost its cause or recovery: %v", err)
			}
			y := h.Snapshot.Yards[0].Yard
			force := "incus stop --force " + y.Instance + " --project " + y.Project
			if strings.Contains(err.Error(), force) != test.force || strings.Contains(err.Error(), "yard stop --force") {
				t.Fatalf("untrue recovery: %v", err)
			}
			if test.force && !strings.Contains(err.Error(), "lose data") {
				t.Fatalf("forced stop lacks its data-loss warning: %v", err)
			}
			if len(h.Stored.Policy.PendingStart) == 0 || h.Stored.Policy.AppliedIsolation || slices.Contains(h.Events, "acl") {
				t.Fatalf("failed stop lost pending policy or changed ACLs: %+v %v", h.Stored.Policy, h.Events)
			}
		})
	}
}

func TestDisableReleasesBindingsAndReenableCapturesCurrentSettings(t *testing.T) {
	h := newMemoryHost()
	s := memoryService(h)
	yards := fixtureYards(h)
	on := true
	plan, err := s.Prepare(context.Background(), yards, Change{Isolation: &on})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	off := false
	plan, err = s.Prepare(context.Background(), yards, Change{Isolation: &off})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if len(h.Stored.Policy.Bindings) != 0 {
		t.Fatalf("disabled isolation retained stale bindings: %+v", h.Stored.Policy.Bindings)
	}

	h.Snapshot.Yards[0].ProfileDevices["eth0"]["mtu"] = "1400"
	h.Snapshot.Yards[0].ProjectConfig["restricted.networks.access"] = "incusbr0,operator-net"
	plan, err = s.Prepare(context.Background(), yards, Change{Isolation: &on})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	var captured Binding
	for _, binding := range h.Stored.Policy.Bindings {
		if binding.Yard.Name == "a" {
			captured = binding
		}
	}
	if captured.OriginalNIC["mtu"] != "1400" || captured.OriginalAccess != "incusbr0,operator-net" {
		t.Fatalf("re-enable reused stale originals: %+v", captured)
	}
}

func TestWithStartHoldsLockForEmptyPolicy(t *testing.T) {
	h := newMemoryHost()
	lock := &memoryLock{}
	s := Service{Host: IDKeyedHost{Host: h}, Lock: lock}
	called := false
	err := s.WithStart(context.Background(), h.Snapshot.Yards[0].Yard, func() error {
		called = true
		if !lock.Held() {
			return errors.New("start ran outside the host network lock")
		}
		return nil
	})
	if err != nil || !called || lock.Held() {
		t.Fatalf("empty-policy start lock: called=%t held-after=%t err=%v", called, lock.Held(), err)
	}
}

func TestWithRemovalRequiresLockBeforePhysicalTeardown(t *testing.T) {
	h := newMemoryHost()
	s := Service{Host: h}
	plan, err := s.PrepareRemoval(context.Background(), h.Snapshot.Yards[0].Yard)
	if err != nil {
		t.Fatal(err)
	}
	called := false
	err = s.WithRemoval(context.Background(), plan, func() error { called = true; return nil })
	if err == nil || !strings.Contains(err.Error(), "lock is required") || called {
		t.Fatalf("nil-lock removal: called=%t err=%v", called, err)
	}
}

func TestWithRemovalHoldsLockDuringPhysicalTeardown(t *testing.T) {
	h := newMemoryHost()
	lock := &memoryLock{}
	s := Service{Host: h, Lock: lock}
	plan, err := s.PrepareRemoval(context.Background(), h.Snapshot.Yards[0].Yard)
	if err != nil {
		t.Fatal(err)
	}
	called := false
	err = s.WithRemoval(context.Background(), plan, func() error {
		called = true
		if !lock.Held() {
			return errors.New("physical teardown ran outside the host network lock")
		}
		return nil
	})
	if err != nil || !called || lock.Held() {
		t.Fatalf("removal lock: called=%t held-after=%t err=%v", called, lock.Held(), err)
	}
}

func TestWithRemovalRejectsStalePolicyBeforePhysicalTeardown(t *testing.T) {
	h := newMemoryHost()
	s := memoryService(h)
	plan, err := s.PrepareRemoval(context.Background(), h.Snapshot.Yards[0].Yard)
	if err != nil {
		t.Fatal(err)
	}
	h.Stored.ETag = "changed"
	called := false
	err = s.WithRemoval(context.Background(), plan, func() error { called = true; return nil })
	if !errors.Is(err, domain.ErrPlanStale) || called {
		t.Fatalf("stale removal reached physical teardown: called=%t err=%v", called, err)
	}
}

func TestApplyRejectsChangedObservationBeforeAnyWrite(t *testing.T) {
	for _, on := range []bool{false, true} {
		h := newMemoryHost()
		s := memoryService(h)
		plan, err := s.Prepare(context.Background(), fixtureYards(h), Change{Isolation: &on})
		if err != nil {
			t.Fatal(err)
		}
		h.Snapshot.Yards[0].ProfileETag = "changed"
		if err = s.Apply(context.Background(), plan); !errors.Is(err, domain.ErrPlanStale) {
			t.Fatalf("isolation=%t changed=%t err=%v", on, plan.Changed, err)
		}
		if len(h.Events) != 0 {
			t.Fatalf("mutated before stale rejection: %v", h.Events)
		}
	}
}

func TestApprovedNetworkAllowsOneYardToConvergeWithoutRestartingIt(t *testing.T) {
	h := newMemoryHost()
	s := memoryService(h)
	on := true
	plan, err := s.Prepare(context.Background(), fixtureYards(h), Change{Isolation: &on})
	if err != nil {
		t.Fatal(err)
	}
	// The persisted desired revision already owns both bindings, while actual
	// networking still needs reconciliation independently on each yard.
	h.Stored.Policy = cloneValue(plan.Policy)
	h.Stored.ETag = "desired"
	plan, err = s.Prepare(context.Background(), fixtureYards(h), Change{})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Updates) < 2 {
		t.Fatal("fixture needs independently changing yards")
	}
	update := plan.Updates[0]
	i := h.Index(update.Yard.Yard)
	h.Snapshot.Yards[i].ProfileDevices["eth0"] = maps.Clone(update.NIC)
	h.Snapshot.Yards[i].ProjectConfig["restricted.networks.access"] = update.Access
	h.Snapshot.Yards[i].ACL = cloneValue(update.ACL)
	h.Snapshot.Yards[i].ACL.Exists = !update.RemoveACL
	if err := s.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	for _, event := range h.Events {
		if event == "stop:"+update.Yard.Name || event == "start:"+update.Yard.Name {
			t.Fatalf("converged approved yard was restarted: %v", h.Events)
		}
	}
	status, err := s.Status(context.Background(), fixtureYards(h))
	if err != nil || !status.Converged {
		t.Fatalf("remaining approved work did not converge: %+v %v", status, err)
	}
}

func TestApprovedNetworkRefusesNewRepairInsideAlreadyChangingYard(t *testing.T) {
	h := newMemoryHost()
	h.Snapshot.Yards[0].ProfileDevices["eth0"]["security.mac_filtering"] = "true"
	s := memoryService(h)
	on := true
	plan, err := s.Prepare(context.Background(), fixtureYards(h), Change{Isolation: &on})
	if err != nil {
		t.Fatal(err)
	}
	// ACL installation was approved, while MAC filtering already had its
	// desired value. Losing it must not silently extend the same yard update.
	h.Snapshot.Yards[0].ProfileDevices["eth0"]["security.mac_filtering"] = "false"
	if err := s.Apply(context.Background(), plan); !errors.Is(err, domain.ErrPlanStale) {
		t.Fatalf("fresh repair absorbed by approved update: %v", err)
	}
	if len(h.Events) != 0 {
		t.Fatalf("new repair mutated before rejection: %v", h.Events)
	}
}

func TestTeardownRestoresRetainedProfileAndRemovesOnlyEndpointLinks(t *testing.T) {
	h := newMemoryHost()
	s := memoryService(h)
	on := true
	plan, err := s.Prepare(context.Background(), fixtureYards(h), Change{Isolation: &on, Link: &Link{A: "a", B: "b"}})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	removal, err := s.PrepareRemoval(context.Background(), h.Snapshot.Yards[0].Yard)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.WithRemoval(context.Background(), removal, func() error {
		h.Snapshot.Yards[0].InstanceFound = false
		h.Snapshot.Yards[0].InstanceInfo.Status = "Stopped"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if h.Snapshot.Yards[0].ACL.Exists || h.Snapshot.Yards[0].ProfileDevices["eth0"]["security.acls"] != "" {
		t.Fatal("retained profile still references deleted endpoint ACL")
	}
	if len(h.Stored.Policy.Links) != 0 || len(h.Stored.Policy.Bindings) != 2 || len(h.Stored.Policy.Removing) != 0 {
		t.Fatalf("teardown not converged: %+v", h.Stored.Policy)
	}
}

func TestRemovalDoesNotDeleteForeignACLAfterProjectDisappears(t *testing.T) {
	h := newMemoryHost()
	s := memoryService(h)
	on := true
	plan, err := s.Prepare(context.Background(), fixtureYards(h), Change{Isolation: &on})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	y := &h.Snapshot.Yards[0]
	removal, err := s.PrepareRemoval(context.Background(), y.Yard)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.WithRemoval(context.Background(), removal, func() error {
		y.InstanceFound = false
		y.ProjectFound = false
		y.ProfileFound = false
		y.ACL.Config = map[string]string{"user.operator.owner": "foreign"}
		return nil
	}); err == nil {
		t.Fatal("accepted foreign ACL during removed-project cleanup")
	}
	if !y.ACL.Exists || y.ACL.Config["user.operator.owner"] != "foreign" {
		t.Fatal("foreign ACL was changed")
	}
}

func TestLinkChangeDoesNotRestartUnchangedYards(t *testing.T) {
	h := newMemoryHost()
	s := memoryService(h)
	on := true
	plan, err := s.Prepare(context.Background(), fixtureYards(h), Change{Isolation: &on})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	h.Events = nil
	plan, err = s.Prepare(context.Background(), fixtureYards(h), Change{Link: &Link{A: "a", B: "b"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Updates) != 2 {
		t.Fatalf("updates=%d, want linked endpoints only", len(plan.Updates))
	}
	if err = s.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	for _, event := range h.Events {
		if event == "stop:c" || event == "start:c" {
			t.Fatalf("unrelated yard was interrupted: %v", h.Events)
		}
	}
}

// Inject at the existing native policy CAS seam, not at the batch algorithm.
type interruptedRemovalHost struct {
	Host
	phase string
}

func (h *interruptedRemovalHost) WritePolicy(ctx context.Context, before StoredPolicy, policy Policy) (StoredPolicy, error) {
	interrupt := h.phase == "after-intent" && len(policy.Removing) > 0 || h.phase == "before-final" && policy.AppliedRevision == policy.Revision && len(policy.Removing) == 0
	if !interrupt {
		return h.Host.WritePolicy(ctx, before, policy)
	}
	phase := h.phase
	h.phase = ""
	if phase == "after-intent" {
		if _, err := h.Host.WritePolicy(ctx, before, policy); err != nil {
			return StoredPolicy{}, err
		}
	}
	return StoredPolicy{}, errors.New("interrupted policy publication")
}

func TestBatchRemovalUsesOriginalIntentAcrossInterruption(t *testing.T) {
	for _, scenario := range []string{"complete", "before-intent", "after-intent", "before-final", "after-start", "foreign-policy", "foreign-etag", "late-drift", "foreign-ACL"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			h := newMemoryHost()
			s := memoryService(h)
			on := true
			plan, err := s.Prepare(ctx, fixtureYards(h), Change{Isolation: &on, Link: &Link{A: "a", B: "c"}})
			if err != nil {
				t.Fatal(err)
			}
			if err = s.Apply(ctx, plan); err != nil {
				t.Fatal(err)
			}
			plan, err = s.Prepare(ctx, fixtureYards(h), Change{Link: &Link{A: "b", B: "c"}})
			if err != nil {
				t.Fatal(err)
			}
			if err = s.Apply(ctx, plan); err != nil {
				t.Fatal(err)
			}
			foreign := map[string]string{"type": "disk", "source": "/foreign/control", "path": "/control"}
			h.Snapshot.Yards[2].ProfileDevices["control"] = maps.Clone(foreign)
			h.Snapshot.Yards[2].ProjectConfig["user.operator.control"] = "preserve"
			approved := []RemovalPlan{}
			for _, yard := range h.Snapshot.Yards[:2] {
				p, err := s.PrepareRemoval(ctx, yard.Yard)
				if err != nil {
					t.Fatal(err)
				}
				approved = append(approved, p)
			}
			wrapped := &interruptedRemovalHost{Host: h, phase: scenario}
			s.Host = wrapped
			calls := 0
			remove := func() error {
				if !s.Lock.(*memoryLock).Held() {
					t.Fatal("batch callback escaped the real lock")
				}
				calls++
				for index := 0; index < 2; index++ {
					y := &h.Snapshot.Yards[index]
					y.InstanceFound = false
					y.ProjectFound = false
					y.ProfileFound = false
					y.InstanceInfo.Status = "Stopped"
					y.ProfileDevices = nil
				}
				if scenario == "before-intent" && calls == 1 {
					return errors.New("interrupted physical removal")
				}
				if scenario == "late-drift" {
					p := cloneValue(h.Stored.Policy)
					p.Isolation = false
					_, err := h.WritePolicy(ctx, h.Stored, p)
					return err
				}
				return nil
			}
			if scenario == "after-start" {
				h.FailPolicyAfterStart = true
			}
			if scenario == "foreign-policy" {
				p := cloneValue(h.Stored.Policy)
				p.Isolation = false
				if _, err = h.WritePolicy(ctx, h.Stored, p); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "foreign-ACL" {
				h.Snapshot.Yards[2].ACL.Config = map[string]string{"user.operator.owner": "foreign"}
			}
			if scenario == "foreign-etag" {
				h.Stored.ETag = "foreign"
			}
			err = s.WithRemovals(ctx, approved, remove, nil)
			if scenario == "foreign-ACL" {
				if err == nil || calls != 0 || h.Snapshot.Yards[2].ACL.Config["user.operator.owner"] != "foreign" {
					t.Fatalf("foreign ACL admitted/mutated: %v calls=%d", err, calls)
				}
				return
			}
			if scenario == "foreign-policy" || scenario == "foreign-etag" {
				if !errors.Is(err, domain.ErrPlanStale) || calls != 0 {
					t.Fatalf("foreign policy admitted: %v calls=%d", err, calls)
				}
				return
			}
			if scenario == "late-drift" {
				if !errors.Is(err, domain.ErrPlanStale) {
					t.Fatalf("late policy mutation admitted: %v", err)
				}
				return
			}
			if scenario != "complete" {
				if err == nil {
					t.Fatal("interruption disappeared")
				}
				if err = s.WithRemovals(ctx, approved, remove, nil); err != nil {
					t.Fatal("original batch retry failed", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if len(h.Stored.Policy.Bindings) != 1 || h.Stored.Policy.Bindings[0].Yard.Name != "c" || len(h.Stored.Policy.Links) != 0 || len(h.Stored.Policy.Removing) != 0 || len(h.Stored.Policy.PendingStart) != 0 {
				t.Fatalf("batch did not retire only its endpoints: %+v", h.Stored.Policy)
			}
			if !h.Snapshot.Yards[2].InstanceFound || h.Snapshot.Yards[2].InstanceInfo.Status != "Running" || !h.Snapshot.Yards[2].ACL.Exists || !maps.Equal(h.Snapshot.Yards[2].ProfileDevices["control"], foreign) || h.Snapshot.Yards[2].ProjectConfig["user.operator.control"] != "preserve" {
				t.Fatal("foreign endpoint or ACL rule lost")
			}
		})
	}
}

func TestApprovedNetworkSurvivesVolatileInstanceConfig(t *testing.T) {
	h := newMemoryHost()
	s := memoryService(h)
	ctx := context.Background()
	h.Snapshot.Yards[0].InstanceInfo.Config = map[string]string{"volatile.uuid": "original"}
	on := true
	plan, err := s.Prepare(ctx, fixtureYards(h), Change{Isolation: &on})
	if err != nil || len(plan.Updates) == 0 {
		t.Fatalf("prepare network update: %v", err)
	}
	h.Snapshot.Yards[0].InstanceInfo.Config["volatile.last_state.power"] = "RUNNING"
	fresh, err := s.Prepare(ctx, fixtureYards(h), Change{Isolation: &on})
	if err != nil || fresh.Fingerprint != plan.Fingerprint || fresh.StateBinding() != plan.StateBinding() {
		t.Fatalf("volatile config changed plan binding: %v", err)
	}

	if err := s.Apply(ctx, plan); err != nil {
		t.Fatalf("unchanged running status and network inputs: %v", err)
	}
}

func TestApprovedNetworkRefusesChangedInstanceInputs(t *testing.T) {
	for name, change := range map[string]func(*ports.InstanceInfo){
		"uuid":  func(instance *ports.InstanceInfo) { instance.Config["volatile.uuid"] = "replacement" },
		"power": func(instance *ports.InstanceInfo) { instance.Status = "Stopped" },
		"device": func(instance *ports.InstanceInfo) {
			instance.LocalDevices = map[string]map[string]string{"extra": {"type": "disk"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newMemoryHost()
			s := memoryService(h)
			ctx := context.Background()
			h.Snapshot.Yards[0].InstanceInfo.Config = map[string]string{"volatile.uuid": "original"}
			on := true
			plan, err := s.Prepare(ctx, fixtureYards(h), Change{Isolation: &on})
			if err != nil {
				t.Fatal(err)
			}
			change(&h.Snapshot.Yards[0].InstanceInfo)
			if err := s.Apply(ctx, plan); !errors.Is(err, domain.ErrPlanStale) {
				t.Fatalf("changed instance inputs admitted: %v", err)
			}
		})
	}
}

// A status checks the other yards beside one it cannot read, whose sources it
// never asks; a plan and a start need every yard and refuse.
func TestStatusLeavesOutOnlyTheYardsItCannotRead(t *testing.T) {
	ctx := context.Background()
	unreadB := []UnreadYard{{Name: "b", Err: errors.New("broken settings")}}
	contractsFail := func(y Yard) ([]resource.ProxyContract, error) {
		if y.Name == "b" {
			return nil, errors.New("broken settings")
		}
		return nil, nil
	}
	drift := func(h *memoryHost, index int) {
		h.Snapshot.Yards[index].ProjectConfig["restricted.networks.access"] = "foreign"
	}
	const repair = "; repair the yards that could not be checked, then run yard network reconcile"
	for _, test := range []struct {
		name       string
		unread     []UnreadYard
		prepare    func(*memoryHost, *Service, []Yard)
		notChecked string
		diagnostic string
		drifted    bool
	}{
		{name: "unread", unread: unreadB, notChecked: "yard b could not be checked: broken settings"},
		{name: "its own findings are unknown", unread: unreadB, prepare: func(h *memoryHost, _ *Service, _ []Yard) {
			drift(h, 1)
			h.Snapshot.Yards[1].ProjectConfig["features.networks"] = "true"
			h.Snapshot.ReservationClaims = map[string]map[string][]ReservationClaim{"incusbr0": {"10.80.0.11": {{Project: "other", Instance: "other"}}}}
		},
			notChecked: "yard b could not be checked: broken settings"},
		{name: "another yard drifted", unread: unreadB, prepare: func(h *memoryHost, _ *Service, _ []Yard) { drift(h, 2) }, drifted: true,
			notChecked: "yard b could not be checked: broken settings", diagnostic: "the network settings of yard c are not converged" + repair},
		{name: "another yard refused", unread: unreadB, prepare: func(h *memoryHost, _ *Service, _ []Yard) { h.Snapshot.Yards[2].ProfileFound = false }, drifted: true,
			notChecked: "yard b could not be checked: broken settings", diagnostic: "yard c is missing its project/profile; restore it or complete teardown"},
		{name: "one cause", unread: []UnreadYard{{Name: "c", Err: errors.New("broken profile")}, {Name: "b", Err: errors.New("broken profile")}},
			notChecked: "yards b, c could not be checked: broken profile"},
		{name: "contracts", prepare: func(_ *memoryHost, s *Service, _ []Yard) { s.ContractSource = contractsFail },
			notChecked: "yard b could not be checked: resolve its resource contracts: broken settings"},
		{name: "binding", prepare: func(_ *memoryHost, _ *Service, yards []Yard) { yards[1].Network = "otherbr0" },
			notChecked: "yard b could not be checked: its registration differs from its saved network binding, instance yard-b in project subyard-b on bridge incusbr0 (next: restore these settings)"},
		{name: "a pair to it stays saved", unread: unreadB, prepare: func(h *memoryHost, s *Service, _ []Yard) {
			// Without a binding or an instance only its registration names b.
			h.Snapshot.Yards = append(h.Snapshot.Yards[:1:1], h.Snapshot.Yards[2])
			p := h.Stored.Policy
			p.Bindings = append(p.Bindings[:1:1], p.Bindings[2])
			p.Pairs = []Pair{{From: "a", To: "b", Protocol: "tcp", Port: 22, Profile: "pool"}}
			if _, err := h.WritePolicy(ctx, h.Stored, p); err != nil {
				t.Fatal(err)
			}
			s.PairSource = func(y Yard) ([]Pair, bool, error) {
				if y.Name == "a" {
					return p.Pairs, true, nil
				}
				return nil, true, nil
			}
		}, notChecked: "yard b could not be checked: broken settings"},
		{name: "a pair to it stays saved beside a failed declaration", unread: unreadB, prepare: func(h *memoryHost, s *Service, _ []Yard) {
			h.Snapshot.Yards = append(h.Snapshot.Yards[:1:1], h.Snapshot.Yards[2])
			p := h.Stored.Policy
			p.Bindings = append(p.Bindings[:1:1], p.Bindings[2])
			p.Pairs = []Pair{{From: "a", To: "b", Protocol: "tcp", Port: 22, Profile: "pool"}}
			if _, err := h.WritePolicy(ctx, h.Stored, p); err != nil {
				t.Fatal(err)
			}
			s.PairSource = func(y Yard) ([]Pair, bool, error) {
				if y.Name == "a" {
					return p.Pairs, true, nil
				}
				return nil, false, errors.New("broken profile")
			}
		}, drifted: true, notChecked: "yard b could not be checked: broken settings", diagnostic: "resolve network pairs for yard c: broken profile"},
		{name: "binding differs from its instance", prepare: func(h *memoryHost, _ *Service, yards []Yard) {
			yards[1].Network, h.Snapshot.Yards[1].Network = "otherbr0", "otherbr0"
		}, notChecked: "yard b could not be checked: its registration differs from its saved network binding, instance yard-b in project subyard-b on bridge incusbr0 (next: restore these settings)"},
		{name: "unknown ID beside a policy keyed by name", prepare: func(_ *memoryHost, s *Service, _ []Yard) {
			s.UnreadIDs = func() ([]UnreadYard, error) { return unreadB, nil }
		}, notChecked: "yard b could not be checked: broken settings"},
		{name: "a pair to its unknown ID stays saved", prepare: func(h *memoryHost, s *Service, _ []Yard) {
			const id = "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"
			p := h.Stored.Policy
			p.Schema = SchemaIDKeyed
			p.Bindings = slices.Clone(p.Bindings)
			p.Bindings[1].Yard.Name = id
			p.Pairs = []Pair{{From: "a", To: id, Protocol: "tcp", Port: 22, Profile: "pool"}}
			h.Stored.Policy = p
			s.Host = IDKeyedHost{Host: h, IDs: func() (map[string]string, error) { return nil, nil }}
			s.UnreadIDs = func() ([]UnreadYard, error) { return unreadB, nil }
			s.PairSource = func(y Yard) ([]Pair, bool, error) {
				if y.Name == "a" {
					return []Pair{{From: "a", To: "b", Protocol: "tcp", Port: 22, Profile: "pool"}}, true, nil
				}
				return nil, true, nil
			}
		}, notChecked: "yard b could not be checked: broken settings"},
	} {
		t.Run(test.name, func(t *testing.T) {
			h, s, _ := isolatedEgressHost(t)
			yards := fixtureYards(h)
			sources := func(y Yard) error {
				if y.Name == "b" && len(test.unread) != 0 {
					return errors.New("asked an unread yard")
				}
				return nil
			}
			s.PairSource = func(y Yard) ([]Pair, bool, error) { return nil, true, sources(y) }
			s.ServiceSource = func(y Yard) ([]HostService, bool, error) { return nil, true, sources(y) }
			s.ContractSource = func(y Yard) ([]resource.ProxyContract, error) { return nil, sources(y) }
			if test.prepare != nil {
				test.prepare(h, &s, yards)
			}
			status, err := s.Status(ctx, yards, test.unread...)
			notChecked := UnreadRefusals(status.Unread, NotChecked)
			if err != nil || status.Converged || status.Drifted != test.drifted || status.Diagnostic != test.diagnostic ||
				len(notChecked) != 1 || notChecked[0].Error() != test.notChecked {
				t.Fatalf("status = converged %t, drifted %t, unread %v, %q, %v", status.Converged, status.Drifted, status.Unread, status.Diagnostic, err)
			}
		})
	}

	h, s, egress := isolatedEgressHost(t)
	if err := s.ApplyEgress(ctx, ""); err != nil || egress.Applied != 1 {
		t.Fatal(err)
	}
	if err := startRefusal(s, h); err != nil {
		t.Fatalf("start with every yard readable = %v", err)
	}
	s.ContractSource = contractsFail
	if err := startRefusal(s, h); err == nil || !strings.Contains(err.Error(), "resolve resource contracts for yard b: broken settings") {
		t.Fatalf("start beside an unreadable yard = %v", err)
	}
	if _, err := s.Prepare(ctx, fixtureYards(h), Change{}); err == nil || !strings.Contains(err.Error(), "yard b: broken settings") {
		t.Fatalf("plan beside an unreadable yard = %v", err)
	}
}
