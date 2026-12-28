package application

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/guestreset"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

type networkGuardFunc func(context.Context, []string) error

type inventoryFunc func(context.Context) ([]ports.InstanceInfo, error)

type bootNetworkPolicyFunc func(context.Context, yardnetwork.Yard, func() error) error

type bootPowerWithContext struct{ *testkit.Incus }

func (power bootPowerWithContext) SetInstancePower(ctx context.Context, project, name, action string, force bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return power.Incus.SetInstancePower(ctx, project, name, action, force)
}

func (function inventoryFunc) ListInstances(ctx context.Context) ([]ports.InstanceInfo, error) {
	return function(ctx)
}

type advancingClock struct{ now time.Time }

func (clock *advancingClock) Now() time.Time { return clock.now }

func (clock *advancingClock) After(delay time.Duration) <-chan time.Time {
	clock.now = clock.now.Add(delay)
	ready := make(chan time.Time, 1)
	ready <- clock.now
	return ready
}

func (function networkGuardFunc) Check(ctx context.Context, bridges []string) error {
	return function(ctx, bridges)
}

func (function bootNetworkPolicyFunc) WithStart(
	ctx context.Context,
	yard yardnetwork.Yard,
	start func() error,
) error {
	return function(ctx, yard, start)
}

func allowBootNetworkPolicy(_ context.Context, _ yardnetwork.Yard, start func() error) error {
	return start()
}

func ensureBootNetworkLock() error { return nil }

func applyBootEgress(context.Context) error { return nil }

func managedPowerInstance(project, name, status string, desired domain.DesiredPower) ports.InstanceInfo {
	return ports.InstanceInfo{
		Project: project, Name: name, Status: status,
		Config: map[string]string{
			"user.subyard.managed": "true", "user.subyard.initialized": "true",
			"user.subyard.desired_power": string(desired), "user.subyard.bridge": "incusbr0",
			"user.subyard.name": name, "boot.autostart": "false",
		},
	}
}

func TestBootPowerMetadataPhaseMatrix(t *testing.T) {
	tests := []struct {
		name      string
		key       string
		value     string
		delete    bool
		wantCount int
		// wantUninitialized counts yards whose init did not finish.
		wantUninitialized int
		wantErr           bool
	}{
		{name: "valid", wantCount: 1},
		{name: "managed absent", key: "user.subyard.managed", delete: true},
		{name: "managed empty", key: "user.subyard.managed"},
		{name: "managed false", key: "user.subyard.managed", value: "false"},
		{name: "managed malformed", key: "user.subyard.managed", value: "yes", wantErr: true},
		{name: "initialized absent", key: "user.subyard.initialized", delete: true, wantErr: true},
		{name: "initialized empty", key: "user.subyard.initialized", wantErr: true},
		{name: "initialized false", key: "user.subyard.initialized", value: "false", wantUninitialized: 1},
		{name: "desired absent", key: "user.subyard.desired_power", delete: true, wantErr: true},
		{name: "desired malformed", key: "user.subyard.desired_power", value: "paused", wantErr: true},
		{name: "name absent is ignored", key: "user.subyard.name", delete: true, wantCount: 1},
		{name: "bridge absent", key: "user.subyard.bridge", delete: true, wantErr: true},
		{name: "bridge empty", key: "user.subyard.bridge", wantErr: true},
		{name: "autostart absent", key: "boot.autostart", delete: true, wantErr: true},
		{name: "autostart true", key: "boot.autostart", value: "true", wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			instance := managedPowerInstance("p", "yard", "Stopped", domain.PowerStopped)
			if test.key != "" {
				if test.delete {
					delete(instance.Config, test.key)
				} else {
					instance.Config[test.key] = test.value
				}
			}
			managed, uninitialized, err := filterManagedInstances([]ports.InstanceInfo{instance}, true)
			if len(managed) != test.wantCount || len(uninitialized) != test.wantUninitialized || (err != nil) != test.wantErr {
				t.Fatalf("managed=%#v uninitialized=%#v error=%v, want count=%d uninitialized=%d error=%v",
					managed, uninitialized, err, test.wantCount, test.wantUninitialized, test.wantErr)
			}
		})
	}
}

func TestBootPowerReconcilerRestoresDesiredState(t *testing.T) {
	fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
		"p/already": managedPowerInstance("p", "already", "Running", domain.PowerRunning),
		"p/start":   managedPowerInstance("p", "start", "Stopped", domain.PowerRunning),
		"p/stop":    managedPowerInstance("p", "stop", "Running", domain.PowerStopped),
	}}
	var checks [][]string
	policyChecks := 0
	reconciler := BootPowerReconciler{
		Inventory: fake, Instances: fake, Power: fake,
		NetworkPolicy: bootNetworkPolicyFunc(func(
			_ context.Context, yard yardnetwork.Yard, start func() error,
		) error {
			policyChecks++
			if yard.Project == "" || yard.Instance == "" || yard.Name == "" || yard.Network != "incusbr0" {
				t.Fatalf("incomplete boot network identity: %#v", yard)
			}
			return start()
		}),
		EnsureNetworkLock: ensureBootNetworkLock, ApplyEgress: applyBootEgress,
		Network: networkGuardFunc(func(_ context.Context, bridges []string) error {
			checks = append(checks, append([]string(nil), bridges...))
			return nil
		}),
	}
	result, err := reconciler.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(result.Started, []string{"p/start"}) ||
		!reflect.DeepEqual(result.Stopped, []string{"p/stop"}) ||
		!reflect.DeepEqual(result.AlreadyRunning, []string{"p/already"}) {
		t.Fatalf("unexpected result: %#v", result)
	}
	wantUpdates := []testkit.InstancePowerUpdate{
		{Project: "p", Name: "stop", Action: "stop"},
		{Project: "p", Name: "start", Action: "start"},
	}
	if !reflect.DeepEqual(fake.PowerUpdates, wantUpdates) {
		t.Fatalf("unexpected power updates: %#v", fake.PowerUpdates)
	}
	if len(checks) != 3 || !reflect.DeepEqual(checks[0], []string{"incusbr0"}) {
		t.Fatalf("unexpected network checks: %#v", checks)
	}
	if policyChecks != 2 {
		t.Fatalf("boot policy checks = %d, want both running-intent yards", policyChecks)
	}
}

// A yard whose init did not finish is never powered, in any state and with
// any desired power, and the other yards are still restored.
func TestBootPowerSkipsUninitializedYardsAndRestoresOthers(t *testing.T) {
	instances := map[string]ports.InstanceInfo{
		"p/start": managedPowerInstance("p", "start", "Stopped", domain.PowerRunning),
		"p/stop":  managedPowerInstance("p", "stop", "Running", domain.PowerStopped),
	}
	var want []BootUninitialized
	for _, state := range []string{"Stopped", "Running", "Starting", "Stopping", "Frozen"} {
		for _, desired := range []domain.DesiredPower{domain.PowerRunning, domain.PowerStopped} {
			name := strings.ToLower(state) + "-" + string(desired)
			instance := managedPowerInstance("p", name, state, desired)
			instance.Config["user.subyard.initialized"] = "false"
			instances["p/"+name] = instance
			want = append(want, BootUninitialized{Instance: "p/" + name, Yard: name})
		}
	}
	sort.Slice(want, func(left, right int) bool { return want[left].Instance < want[right].Instance })
	fake := &testkit.Incus{Instances: instances}
	reconciler := BootPowerReconciler{
		Inventory: fake, Instances: fake, Power: fake,
		NetworkPolicy: bootNetworkPolicyFunc(allowBootNetworkPolicy), EnsureNetworkLock: ensureBootNetworkLock, ApplyEgress: applyBootEgress,
		Network: networkGuardFunc(func(context.Context, []string) error { return nil }),
	}
	result, err := reconciler.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(result.Started, []string{"p/start"}) || !reflect.DeepEqual(result.Stopped, []string{"p/stop"}) ||
		!reflect.DeepEqual(result.Uninitialized, want) {
		t.Fatalf("unexpected result: %#v", result)
	}
	wantUpdates := []testkit.InstancePowerUpdate{
		{Project: "p", Name: "stop", Action: "stop"},
		{Project: "p", Name: "start", Action: "start"},
	}
	if !reflect.DeepEqual(fake.PowerUpdates, wantUpdates) {
		t.Fatalf("unexpected power updates: %#v", fake.PowerUpdates)
	}
}

// Init's instance stage marks a yard uninitialized before its other effects; a
// yard that init entered after the listing is left to it, not powered.
func TestBootPowerLeavesYardThatEnteredInitAfterListing(t *testing.T) {
	for _, desired := range []domain.DesiredPower{domain.PowerRunning, domain.PowerStopped} {
		t.Run(string(desired), func(t *testing.T) {
			status := map[domain.DesiredPower]string{domain.PowerRunning: "Stopped", domain.PowerStopped: "Running"}[desired]
			listed := managedPowerInstance("p", "entering", status, desired)
			entered := managedPowerInstance("p", "entering", status, desired)
			entered.Config["user.subyard.initialized"] = "false"
			inventory := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"p/entering": listed}}
			fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"p/entering": entered}}
			reconciler := BootPowerReconciler{
				Inventory: inventory, Instances: fake, Power: fake,
				NetworkPolicy: bootNetworkPolicyFunc(allowBootNetworkPolicy), EnsureNetworkLock: ensureBootNetworkLock, ApplyEgress: applyBootEgress,
				Network: networkGuardFunc(func(context.Context, []string) error { return nil }),
			}
			result, err := reconciler.Run(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(fake.PowerUpdates) != 0 || !reflect.DeepEqual(result.Uninitialized, []BootUninitialized{{Instance: "p/entering", Yard: "entering"}}) {
				t.Fatalf("result=%#v updates=%#v", result, fake.PowerUpdates)
			}
		})
	}
}

// Init can enter a yard while boot reconciles its publications or waits for
// the host network policy lock. Boot rechecks the yard under that lock, which
// init's uninitialized mark also takes, and never powers it.
func TestBootPowerRechecksInitAtThePowerBoundary(t *testing.T) {
	for _, moment := range []string{"during publications", "before the start lock", "before the running lock"} {
		t.Run(moment, func(t *testing.T) {
			status := "Stopped"
			if moment == "before the running lock" {
				status = "Running"
			}
			fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
				"p/entering": managedPowerInstance("p", "entering", status, domain.PowerRunning),
			}}
			enter := func() {
				instance := fake.Instances["p/entering"]
				instance.Config["user.subyard.initialized"] = "false"
				fake.Instances["p/entering"] = instance
			}
			locks, reconciled := 0, 0
			reconciler := BootPowerReconciler{
				Inventory: fake, Instances: fake, Power: fake,
				NetworkPolicy: bootNetworkPolicyFunc(func(_ context.Context, _ yardnetwork.Yard, start func() error) error {
					locks++
					if moment != "during publications" && locks == 2 {
						enter() // init held the lock first and marked the yard
					}
					return start()
				}),
				EnsureNetworkLock: ensureBootNetworkLock, ApplyEgress: applyBootEgress,
				Network: networkGuardFunc(func(context.Context, []string) error { return nil }),
				ReconcilePublications: func(context.Context, yardnetwork.Yard) ([]string, error) {
					if moment == "during publications" {
						enter()
					}
					return nil, nil
				},
				ReconcileRunning: func(context.Context, yardnetwork.Yard) error { reconciled++; return nil },
			}
			result, err := reconciler.Run(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(fake.PowerUpdates) != 0 || reconciled != 0 || len(result.Started)+len(result.AlreadyRunning) != 0 ||
				!reflect.DeepEqual(result.Uninitialized, []BootUninitialized{{Instance: "p/entering", Yard: "entering"}}) {
				t.Fatalf("result=%#v updates=%#v reconciled=%d", result, fake.PowerUpdates, reconciled)
			}
		})
	}
}

// The network guard check powers nothing, so it still covers the bridge of a
// yard left to its init.
func TestBootPowerGuardsBridgesOfUninitializedYards(t *testing.T) {
	left := managedPowerInstance("p", "left", "Running", domain.PowerRunning)
	left.Config["user.subyard.initialized"] = "false"
	left.Config["user.subyard.bridge"] = "leftbr0"
	fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
		"p/left": left, "p/start": managedPowerInstance("p", "start", "Stopped", domain.PowerRunning),
	}}
	var checked []string
	reconciler := BootPowerReconciler{
		Inventory: fake, Instances: fake, Power: fake,
		NetworkPolicy: bootNetworkPolicyFunc(allowBootNetworkPolicy), EnsureNetworkLock: ensureBootNetworkLock, ApplyEgress: applyBootEgress,
		Network: networkGuardFunc(func(_ context.Context, bridges []string) error { checked = bridges; return nil }),
	}
	if _, err := reconciler.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(checked, []string{"incusbr0", "leftbr0"}) {
		t.Fatalf("guarded bridges: %v", checked)
	}
}

// bootPowerLockFunc is a host network policy lock fixture.
type bootPowerLockFunc func() (func(), error)

func (lock bootPowerLockFunc) Acquire(context.Context) (func(), error) { return lock() }

// A stop of a stopped-intent yard rechecks init under the power lock, without
// the policy check: a yard init entered while boot waited is not stopped, and
// an initialized one is stopped while the lock is held.
func TestBootPowerStopsOnlyUnderThePowerLock(t *testing.T) {
	for _, entered := range []bool{false, true} {
		t.Run(fmt.Sprintf("entered=%t", entered), func(t *testing.T) {
			fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
				"p/stop": managedPowerInstance("p", "stop", "Running", domain.PowerStopped),
			}}
			held, policies := false, 0
			reconciler := BootPowerReconciler{
				Inventory: fake, Instances: fake, Power: powerDuringLock{fake, &held, t},
				NetworkPolicy: bootNetworkPolicyFunc(func(_ context.Context, _ yardnetwork.Yard, start func() error) error {
					policies++
					return start()
				}),
				EnsureNetworkLock: ensureBootNetworkLock, ApplyEgress: applyBootEgress,
				Network: networkGuardFunc(func(context.Context, []string) error { return nil }),
				PowerLock: bootPowerLockFunc(func() (func(), error) {
					if entered {
						instance := fake.Instances["p/stop"]
						instance.Config["user.subyard.initialized"] = "false"
						fake.Instances["p/stop"] = instance
					}
					held = true
					return func() { held = false }, nil
				}),
			}
			result, err := reconciler.Run(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if entered != (len(fake.PowerUpdates) == 0) || entered != (len(result.Uninitialized) == 1) || policies != 0 {
				t.Fatalf("result=%#v updates=%#v policy checks=%d", result, fake.PowerUpdates, policies)
			}
		})
	}
}

// powerDuringLock fails a power change made without the power lock held.
type powerDuringLock struct {
	*testkit.Incus
	held *bool
	t    *testing.T
}

func (power powerDuringLock) SetInstancePower(ctx context.Context, project, name, action string, force bool) error {
	if !*power.held {
		power.t.Errorf("%s %s/%s outside the power lock", action, project, name)
	}
	return power.Incus.SetInstancePower(ctx, project, name, action, force)
}

// With only yards left to their init, boot still checks the host network over
// their valid bridges, and its failure stops the running ones fail-closed. A
// malformed bridge of such a yard is left out of the check.
func TestBootPowerChecksNetworkWithOnlyUninitializedYards(t *testing.T) {
	left := managedPowerInstance("p", "left", "Running", domain.PowerRunning)
	left.Config["user.subyard.initialized"] = "false"
	malformed := managedPowerInstance("p", "malformed", "Stopped", domain.PowerRunning)
	malformed.Config["user.subyard.initialized"] = "false"
	malformed.Config["user.subyard.bridge"] = ""
	for _, failing := range []bool{false, true} {
		t.Run(fmt.Sprintf("failing=%t", failing), func(t *testing.T) {
			fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"p/left": left, "p/malformed": malformed}}
			var checked []string
			reconciler := BootPowerReconciler{
				Inventory: fake, Instances: fake, Power: fake,
				NetworkPolicy: bootNetworkPolicyFunc(allowBootNetworkPolicy), EnsureNetworkLock: ensureBootNetworkLock, ApplyEgress: applyBootEgress,
				Network: networkGuardFunc(func(_ context.Context, bridges []string) error {
					checked = bridges
					if failing {
						return errors.New("route hijacked")
					}
					return nil
				}),
			}
			_, err := reconciler.Run(context.Background())
			if !reflect.DeepEqual(checked, []string{"incusbr0"}) || (err != nil) != failing {
				t.Fatalf("checked=%v err=%v", checked, err)
			}
			stopped := len(fake.PowerUpdates) == 1 && fake.PowerUpdates[0].Name == "left" && fake.PowerUpdates[0].Action == "stop"
			if failing != stopped || !failing && len(fake.PowerUpdates) != 0 {
				t.Fatalf("power updates: %#v", fake.PowerUpdates)
			}
		})
	}
}

func TestBootPowerPostStartRunsOnlyAfterSuccessfulStartInsidePolicyLock(t *testing.T) {
	fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
		"p/running": managedPowerInstance("p", "running", "Running", domain.PowerRunning),
		"p/start":   managedPowerInstance("p", "start", "Stopped", domain.PowerRunning),
	}}
	locked, cleanups, reconciles := false, 0, 0
	reconciler := BootPowerReconciler{
		Inventory: fake, Instances: fake, Power: fake,
		Network: networkGuardFunc(func(context.Context, []string) error { return nil }),
		NetworkPolicy: bootNetworkPolicyFunc(func(_ context.Context, _ yardnetwork.Yard, start func() error) error {
			locked = true
			defer func() { locked = false }()
			return start()
		}),
		AfterStart: func(_ context.Context, yard yardnetwork.Yard) error {
			cleanups++
			if !locked || yard.Name != "start" || fake.Instances["p/start"].Status != "Running" {
				t.Fatalf("cleanup ran before start or outside network lock: yard=%+v locked=%t", yard, locked)
			}
			return nil
		},
		ReconcileRunning: func(_ context.Context, yard yardnetwork.Yard) error {
			reconciles++
			if !locked || yard.Name != "running" {
				t.Fatal("running policy reconciliation escaped its network lock")
			}
			return nil
		},
		EnsureNetworkLock: ensureBootNetworkLock, ApplyEgress: applyBootEgress,
	}
	if _, err := reconciler.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if cleanups != 1 || reconciles != 1 {
		t.Fatalf("cleanup=%d running reconciliation=%d; expected each once", cleanups, reconciles)
	}
}

func TestBootPowerReconcilerInitializesLockBeforeInventory(t *testing.T) {
	inventoryCalled := false
	failure := errors.New("lock unavailable")
	reconciler := BootPowerReconciler{
		Inventory: inventoryFunc(func(context.Context) ([]ports.InstanceInfo, error) {
			inventoryCalled = true
			return nil, nil
		}),
		Instances: &testkit.Incus{}, Power: &testkit.Incus{},
		Network:           networkGuardFunc(func(context.Context, []string) error { return nil }),
		NetworkPolicy:     bootNetworkPolicyFunc(allowBootNetworkPolicy),
		EnsureNetworkLock: func() error { return failure }, ApplyEgress: applyBootEgress,
	}
	_, err := reconciler.Run(context.Background())
	if !errors.Is(err, failure) || inventoryCalled {
		t.Fatalf("lock error=%v inventoryCalled=%v", err, inventoryCalled)
	}
}

func TestBootRunningPolicyFailureStopsOnlyItsOwnedTarget(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancelled=%t", cancelled), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
				"p/priority": managedPowerInstance("p", "priority", "Running", domain.PowerRunning),
				"p/ordinary": managedPowerInstance("p", "ordinary", "Running", domain.PowerRunning),
			}}
			failure := errors.New("scheduling placement cannot preserve host ceilings")
			if cancelled {
				failure = context.Canceled
			}
			reconciler := BootPowerReconciler{
				Inventory: fake, Instances: fake, Power: bootPowerWithContext{fake},
				Network:       networkGuardFunc(func(context.Context, []string) error { return nil }),
				NetworkPolicy: bootNetworkPolicyFunc(allowBootNetworkPolicy),
				ReconcileRunning: func(_ context.Context, yard yardnetwork.Yard) error {
					if yard.Name == "priority" {
						if cancelled {
							cancel()
						}
						return failure
					}
					return nil
				}, EnsureNetworkLock: ensureBootNetworkLock, ApplyEgress: applyBootEgress,
			}
			_, err := reconciler.Run(ctx)
			if !errors.Is(err, failure) || fake.Instances["p/priority"].Status != "Stopped" || fake.Instances["p/ordinary"].Status != "Running" {
				t.Fatalf("policy failure crossed another yard: states=%+v err=%v", fake.Instances, err)
			}
		})
	}
}

func TestBootPowerReconcilerPolicyFailurePreventsStart(t *testing.T) {
	fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
		"p/yard": managedPowerInstance("p", "yard", "Stopped", domain.PowerRunning),
	}}
	reconciler := BootPowerReconciler{
		Inventory: fake, Instances: fake, Power: fake,
		Network: networkGuardFunc(func(context.Context, []string) error { return nil }),
		NetworkPolicy: bootNetworkPolicyFunc(func(
			context.Context, yardnetwork.Yard, func() error,
		) error {
			return errors.New("policy drift")
		}),
		EnsureNetworkLock: ensureBootNetworkLock, ApplyEgress: applyBootEgress,
	}
	_, err := reconciler.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "policy drift") {
		t.Fatalf("policy failure = %v", err)
	}
	if len(fake.PowerUpdates) != 0 {
		t.Fatalf("policy failure started a yard: %#v", fake.PowerUpdates)
	}
}

func TestBootPowerReconcilerRejectsInvalidMetadataBeforeMutation(t *testing.T) {
	invalid := managedPowerInstance("p", "yard", "Stopped", domain.PowerRunning)
	invalid.Config["boot.autostart"] = "true"
	fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"p/yard": invalid}}
	reconciler := BootPowerReconciler{
		Inventory: fake, Instances: fake, Power: fake,
		NetworkPolicy:     bootNetworkPolicyFunc(allowBootNetworkPolicy),
		EnsureNetworkLock: ensureBootNetworkLock, ApplyEgress: applyBootEgress,
		Network: networkGuardFunc(func(context.Context, []string) error { return nil }),
	}
	_, err := reconciler.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "boot.autostart=false") {
		t.Fatalf("expected metadata error, got %v", err)
	}
	if len(fake.PowerUpdates) != 0 {
		t.Fatalf("invalid metadata caused mutations: %#v", fake.PowerUpdates)
	}
}

func TestBootPowerReconcilerStopsRunningYardsAfterGuardFailure(t *testing.T) {
	fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
		"p/first":  managedPowerInstance("p", "first", "Running", domain.PowerRunning),
		"p/second": managedPowerInstance("p", "second", "Stopped", domain.PowerRunning),
	}}
	checks := 0
	reconciler := BootPowerReconciler{
		Inventory: fake, Instances: fake, Power: fake,
		NetworkPolicy:     bootNetworkPolicyFunc(allowBootNetworkPolicy),
		EnsureNetworkLock: ensureBootNetworkLock, ApplyEgress: applyBootEgress,
		Network: networkGuardFunc(func(context.Context, []string) error {
			checks++
			if checks == 3 {
				return errors.New("unsafe route")
			}
			return nil
		}),
	}
	_, err := reconciler.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "running yards stopped fail-closed") {
		t.Fatalf("expected fail-closed error, got %v", err)
	}
	want := []testkit.InstancePowerUpdate{
		{Project: "p", Name: "second", Action: "start"},
		{Project: "p", Name: "first", Action: "stop", Force: true},
		{Project: "p", Name: "second", Action: "stop", Force: true},
	}
	if !reflect.DeepEqual(fake.PowerUpdates, want) {
		t.Fatalf("unexpected fail-closed updates: %#v", fake.PowerUpdates)
	}
}

func TestBootPowerReconcilerReReadsIntentBeforeStart(t *testing.T) {
	fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
		"p/yard": managedPowerInstance("p", "yard", "Stopped", domain.PowerRunning),
	}}
	reconciler := BootPowerReconciler{
		Inventory: fake, Instances: fake, Power: fake,
		NetworkPolicy:     bootNetworkPolicyFunc(allowBootNetworkPolicy),
		EnsureNetworkLock: ensureBootNetworkLock, ApplyEgress: applyBootEgress,
		Network: networkGuardFunc(func(context.Context, []string) error {
			instance := fake.Instances["p/yard"]
			instance.Config["user.subyard.desired_power"] = string(domain.PowerStopped)
			fake.Instances["p/yard"] = instance
			return nil
		}),
	}
	result, err := reconciler.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Started) != 0 || len(fake.PowerUpdates) != 0 {
		t.Fatalf("stale intent caused a start: %#v %#v", result, fake.PowerUpdates)
	}
}

func TestBootPowerReconcilerHasManaged(t *testing.T) {
	fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
		"p/unmanaged": {Project: "p", Name: "unmanaged"},
	}}
	reconciler := BootPowerReconciler{Inventory: fake}
	managed, err := reconciler.HasManaged(context.Background())
	if err != nil || managed {
		t.Fatalf("unexpected unmanaged result: %v, %v", managed, err)
	}
	fake.Instances["p/yard"] = managedPowerInstance("p", "yard", "Stopped", domain.PowerStopped)
	managed, err = reconciler.HasManaged(context.Background())
	if err != nil || !managed {
		t.Fatalf("unexpected managed result: %v, %v", managed, err)
	}
}

func TestBootPowerReconcilerWaitsForIncusInventory(t *testing.T) {
	instance := managedPowerInstance("p", "yard", "Stopped", domain.PowerRunning)
	attempts := 0
	clock := &advancingClock{now: time.Unix(1_000, 0)}
	fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"p/yard": instance}}
	reconciler := BootPowerReconciler{
		Inventory: inventoryFunc(func(context.Context) ([]ports.InstanceInfo, error) {
			attempts++
			if attempts < 3 {
				return nil, errors.New("Incus is starting")
			}
			return []ports.InstanceInfo{instance}, nil
		}),
		Instances: fake, Power: fake,
		NetworkPolicy:     bootNetworkPolicyFunc(allowBootNetworkPolicy),
		EnsureNetworkLock: ensureBootNetworkLock, ApplyEgress: applyBootEgress,
		Network: networkGuardFunc(func(context.Context, []string) error { return nil }),
		Clock:   clock, IncusWait: 5 * time.Second,
	}
	result, err := reconciler.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if attempts != 3 || !reflect.DeepEqual(result.Started, []string{"p/yard"}) {
		t.Fatalf("unexpected readiness result: attempts=%d result=%#v", attempts, result)
	}
}

func TestBootPowerReconcilerTimesOutWaitingForIncus(t *testing.T) {
	clock := &advancingClock{now: time.Unix(1_000, 0)}
	reconciler := BootPowerReconciler{
		Inventory: inventoryFunc(func(context.Context) ([]ports.InstanceInfo, error) {
			return nil, errors.New("offline")
		}),
		Instances: &testkit.Incus{}, Power: &testkit.Incus{},
		NetworkPolicy:     bootNetworkPolicyFunc(allowBootNetworkPolicy),
		EnsureNetworkLock: ensureBootNetworkLock, ApplyEgress: applyBootEgress,
		Network: networkGuardFunc(func(context.Context, []string) error { return nil }),
		Clock:   clock, IncusWait: 2 * time.Second,
	}
	_, err := reconciler.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "within 2s") {
		t.Fatalf("expected readiness timeout, got %v", err)
	}
}

func TestBootPowerReconcilerBoundsBlockedIncusInventory(t *testing.T) {
	reconciler := BootPowerReconciler{
		Inventory: inventoryFunc(func(ctx context.Context) ([]ports.InstanceInfo, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}),
		Instances: &testkit.Incus{}, Power: &testkit.Incus{},
		NetworkPolicy:     bootNetworkPolicyFunc(allowBootNetworkPolicy),
		EnsureNetworkLock: ensureBootNetworkLock, ApplyEgress: applyBootEgress,
		Network:   networkGuardFunc(func(context.Context, []string) error { return nil }),
		IncusWait: 20 * time.Millisecond,
	}
	result := make(chan error, 1)
	go func() {
		_, err := reconciler.Run(context.Background())
		result <- err
	}()
	select {
	case err := <-result:
		if !errors.Is(err, ports.ErrIncusUnavailable) ||
			!strings.Contains(err.Error(), "within 20ms") {
			t.Fatalf("blocked readiness error = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("blocked Incus inventory outlived its readiness budget")
	}
}

// A yard stop that commits between the boot pass's read and its start under the power lock is
// kept: that yard stays stopped without an error, and the others start.
func TestBootStartKeepsAStopCommittedBeforeTheLock(t *testing.T) {
	fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
		"p/a": managedPowerInstance("p", "a", "Stopped", domain.PowerRunning),
		"p/b": managedPowerInstance("p", "b", "Stopped", domain.PowerRunning),
	}}
	reconciler := BootPowerReconciler{
		Inventory: fake, Instances: fake, Power: fake, EnsureNetworkLock: ensureBootNetworkLock, ApplyEgress: applyBootEgress,
		Network: networkGuardFunc(func(context.Context, []string) error { return nil }),
		NetworkPolicy: bootNetworkPolicyFunc(func(_ context.Context, yard yardnetwork.Yard, start func() error) error {
			if yard.Instance == "a" {
				fake.Instances["p/a"] = managedPowerInstance("p", "a", "Stopped", domain.PowerStopped)
			}
			return start()
		}),
	}
	result, err := reconciler.Run(context.Background())
	if err != nil || !reflect.DeepEqual(result.Started, []string{"p/b"}) || len(fake.PowerUpdates) != 1 ||
		fake.Instances["p/a"].Status != "Stopped" {
		t.Fatalf("result=%+v updates=%+v err=%v", result, fake.PowerUpdates, err)
	}
}

// A guest-reset pass starts only the stopped yards it admits, stops none on desired power,
// leaves running yards alone and has no effect without an admitted yard; the admission
// asked under the power lock right before the start can still decline it.
func TestBootGuestResetPassStartsOnlyAdmittedYards(t *testing.T) {
	for _, test := range []struct {
		name     string
		admit    func(name string, starting bool) bool
		guard    string // the host network guard that fails
		started  []string
		effected bool
	}{
		{name: "admitted", admit: func(name string, _ bool) bool { return name == "lost" }, started: []string{"p/lost"}, effected: true},
		{name: "none admitted", admit: func(string, bool) bool { return false }},
		{name: "declined under the lock", admit: func(name string, starting bool) bool { return name == "lost" && !starting }, effected: true},
		// A guard failure refuses the start and, unlike boot, stops no running yard.
		{name: "egress apply fails", admit: func(name string, _ bool) bool { return name == "lost" }, guard: "egress", effected: true},
		{name: "network check fails", admit: func(name string, _ bool) bool { return name == "lost" }, guard: "check", effected: true},
		{name: "start policy fails", admit: func(name string, _ bool) bool { return name == "lost" }, guard: "policy", effected: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
				"p/lost": managedPowerInstance("p", "lost", "Stopped", domain.PowerRunning),
				"p/off":  managedPowerInstance("p", "off", "Stopped", domain.PowerRunning),
				"p/stop": managedPowerInstance("p", "stop", "Running", domain.PowerStopped),
				"p/up":   managedPowerInstance("p", "up", "Running", domain.PowerRunning),
			}}
			effects := 0
			var locked bool
			reconciler := BootPowerReconciler{
				Inventory: fake, Instances: fake, Power: fake, EnsureNetworkLock: ensureBootNetworkLock,
				NetworkPolicy: bootNetworkPolicyFunc(func(_ context.Context, _ yardnetwork.Yard, start func() error) error {
					if test.guard == "policy" {
						return errors.New("policy refused")
					}
					locked = true
					defer func() { locked = false }()
					return start()
				}),
				ApplyEgress: func(context.Context) error {
					effects++
					if test.guard == "egress" {
						return errors.New("egress refused")
					}
					return nil
				},
				Network: networkGuardFunc(func(context.Context, []string) error {
					effects++
					if test.guard == "check" {
						return errors.New("guard refused")
					}
					return nil
				}),
				ReconcileRunning: func(context.Context, yardnetwork.Yard) error {
					t.Fatal("a guest-reset pass reconciled a running yard")
					return nil
				},
				GuestResetStart: func(_ context.Context, instance ports.InstanceInfo, starting bool) (bool, error) {
					if starting != locked {
						t.Fatalf("admission starting=%v outside the matching lock state", starting)
					}
					return test.admit(instance.Name, starting), nil
				},
			}
			result, err := reconciler.Run(context.Background())
			if (err != nil) != (test.guard != "") {
				t.Fatalf("guard %q: %v", test.guard, err)
			}
			var started []string
			for _, update := range fake.PowerUpdates {
				if update.Action != "start" {
					t.Fatalf("a guest-reset pass changed power: %+v", update)
				}
				started = append(started, update.Project+"/"+update.Name)
			}
			if !reflect.DeepEqual(started, test.started) || !reflect.DeepEqual(result.Started, test.started) ||
				(effects != 0) != test.effected {
				t.Fatalf("started=%v result=%+v effects=%d", started, result, effects)
			}
		})
	}
}

// A pass that finds a yard Incus lost again after RestartLimit restarts leaves it stopped and
// logs the refusal once.
func TestBootGuestResetPassRecordsTheRestartBound(t *testing.T) {
	stoppedAt := time.Unix(1797720104, 0)
	log := fmt.Sprintf(`[x] Event: {"timestamp": {"seconds": %d, "microseconds": 0}, "event": "RESET", "data": {"guest": true, "reason": "guest-reset"}}`+"\n"+
		`[x] Event: {"timestamp": {"seconds": %d, "microseconds": 5000}, "event": "SHUTDOWN", "data": {"guest": false, "reason": "host-qmp-quit"}}`+"\n",
		stoppedAt.Unix(), stoppedAt.Unix())
	lost := managedPowerInstance("p", "lost", "Stopped", domain.PowerRunning)
	lost.Type, lost.Config["volatile.uuid"] = domain.YardVM, "uuid-1"
	fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"p/lost": lost}}
	var out strings.Builder
	admission := &guestreset.Admission{
		Log:   func(context.Context, string, string) (string, bool, error) { return log, false, nil },
		Store: guestreset.Store{Dir: testkit.TempDir(t)}, Now: func() time.Time { return stoppedAt.Add(time.Hour) }, Out: &out,
	}
	reconciler := BootPowerReconciler{
		Inventory: fake, Instances: fake, Power: fake, EnsureNetworkLock: ensureBootNetworkLock,
		NetworkPolicy:   bootNetworkPolicyFunc(func(_ context.Context, _ yardnetwork.Yard, start func() error) error { return start() }),
		ApplyEgress:     func(context.Context) error { return nil },
		Network:         networkGuardFunc(func(context.Context, []string) error { return nil }),
		GuestResetStart: admission.Admit,
	}
	for pass := 1; pass <= guestreset.RestartLimit+2; pass++ {
		result, err := reconciler.Run(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if started := len(result.Started) == 1; started != (pass <= guestreset.RestartLimit) {
			t.Fatalf("pass %d started=%v", pass, result.Started)
		}
		fake.Instances["p/lost"] = lost // Incus loses the reboot again.
	}
	if refusals := strings.Count(out.String(), "again after 3 restarts; left stopped"); refusals != 1 {
		t.Fatalf("the restart limit was logged %d times:\n%s", refusals, out.String())
	}
}
