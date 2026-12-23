package application

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
)

func validPowerMetadata() map[string]string {
	return map[string]string{
		"boot.autostart":             "false",
		"user.subyard.managed":       "true",
		"user.subyard.name":          "default",
		"user.subyard.bridge":        "incusbr0",
		"user.subyard.desired_power": string(domain.PowerRunning),
		"user.subyard.initialized":   "true",
	}
}

func TestPowerMetadataConvergencePhaseMatrix(t *testing.T) {
	yard := domain.Context{
		YardName: "default", IncusProject: "subyard", YardInstanceName: "yard", IncusBridge: "incusbr0",
	}
	tests := []struct {
		name    string
		key     string
		value   string
		delete  bool
		want    bool
		wantErr bool
	}{
		{name: "valid", want: true},
		{name: "managed absent", key: "user.subyard.managed", delete: true},
		{name: "managed empty", key: "user.subyard.managed"},
		{name: "managed false", key: "user.subyard.managed", value: "false", wantErr: true},
		{name: "initialized false", key: "user.subyard.initialized", value: "false", want: true},
		{name: "initialized absent", key: "user.subyard.initialized", delete: true, wantErr: true},
		{name: "initialized empty", key: "user.subyard.initialized", wantErr: true},
		{name: "initialized malformed", key: "user.subyard.initialized", value: "yes", wantErr: true},
		{name: "desired absent", key: "user.subyard.desired_power", delete: true, wantErr: true},
		{name: "desired empty", key: "user.subyard.desired_power", wantErr: true},
		{name: "desired malformed", key: "user.subyard.desired_power", value: "paused", wantErr: true},
		{name: "name absent", key: "user.subyard.name", delete: true},
		{name: "name mismatch", key: "user.subyard.name", value: "other"},
		{name: "bridge absent", key: "user.subyard.bridge", delete: true},
		{name: "bridge mismatch", key: "user.subyard.bridge", value: "incusbr1"},
		{name: "autostart absent", key: "boot.autostart", delete: true},
		{name: "autostart empty", key: "boot.autostart"},
		{name: "autostart true", key: "boot.autostart", value: "true"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := maps.Clone(validPowerMetadata())
			if test.key != "" {
				if test.delete {
					delete(config, test.key)
				} else {
					config[test.key] = test.value
				}
			}
			converged, err := powerMetadataConverged(ports.InstanceInfo{Config: config}, yard)
			if converged != test.want || (err != nil) != test.wantErr {
				t.Fatalf("converged=%v error=%v, want converged=%v error=%v",
					converged, err, test.want, test.wantErr)
			}
		})
	}
}

func TestPowerServiceImportTreatsMissingAndEmptyManagedAsUnmanaged(t *testing.T) {
	for _, test := range []struct {
		name   string
		config map[string]string
	}{
		{name: "missing", config: map[string]string{}},
		{name: "empty", config: map[string]string{"user.subyard.managed": ""}},
	} {
		t.Run(test.name, func(t *testing.T) {
			incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
				"subyard/yard": {
					Name: "yard", Project: "subyard", Status: "Stopped", Config: test.config,
				},
			}}
			service := PowerService{Instances: incus, Config: incus}
			intent, err := service.Ensure(context.Background(), domain.Context{
				YardName: "default", IncusProject: "subyard", YardInstanceName: "yard",
			})
			if err != nil || !intent.Imported || intent.Desired != domain.PowerStopped {
				t.Fatalf("intent=%#v error=%v", intent, err)
			}
		})
	}
}

func TestPowerServiceWriterShapesUseEffectiveConfigAndPreserveUnownedKeys(t *testing.T) {
	const unownedKey = "user.fixture.keep"
	effective := maps.Clone(validPowerMetadata())
	effective[unownedKey] = "keep"
	incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
		"subyard/yard": {
			Name: "yard", Project: "subyard", Status: "Running",
			Config: effective,
			LocalConfig: map[string]string{
				"user.subyard.managed": "false",
				unownedKey:             "keep",
			},
		},
	}}
	yard := domain.Context{
		YardName: "default", IncusProject: "subyard", YardInstanceName: "yard", IncusBridge: "incusbr0",
	}
	service := PowerService{Instances: incus, Config: incus}
	intent, err := service.Ensure(context.Background(), yard)
	if err != nil || intent.Imported || intent.Desired != domain.PowerRunning {
		t.Fatalf("managed ensure failed: intent=%#v error=%v", intent, err)
	}
	wantPatch := map[string]string{
		"boot.autostart":      "false",
		"user.subyard.name":   "default",
		"user.subyard.bridge": "incusbr0",
	}
	if len(incus.ConfigUpdates) != 1 || !maps.Equal(incus.ConfigUpdates[0].Values, wantPatch) {
		t.Fatalf("managed ensure writer shape = %#v, want %#v", incus.ConfigUpdates, wantPatch)
	}
	if err := service.Set(context.Background(), yard, domain.PowerStopped, false); err != nil {
		t.Fatal(err)
	}
	wantFull := map[string]string{
		"boot.autostart":             "false",
		"user.subyard.managed":       "true",
		"user.subyard.name":          "default",
		"user.subyard.bridge":        "incusbr0",
		"user.subyard.desired_power": string(domain.PowerStopped),
		"user.subyard.initialized":   "false",
		// The yard had finished an init; clearing initialized keeps that fact.
		"user.subyard.ever_initialized": "true",
	}
	if len(incus.ConfigUpdates) != 2 || !maps.Equal(incus.ConfigUpdates[1].Values, wantFull) {
		t.Fatalf("full writer shape = %#v, want %#v", incus.ConfigUpdates, wantFull)
	}
	instance := incus.Instances["subyard/yard"]
	if instance.LocalConfig[unownedKey] != "keep" || instance.Config[unownedKey] != "keep" {
		t.Fatalf("unowned config was not preserved: %#v", instance)
	}
}

func TestPowerServiceImportsAndCommitsAtomically(t *testing.T) {
	incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
		"subyard/yard": {Name: "yard", Project: "subyard", Status: "Stopped"},
	}}
	yard := domain.Context{
		YardName: "default", IncusProject: "subyard", YardInstanceName: "yard", IncusBridge: "incusbr0",
	}
	service := PowerService{Instances: incus, Config: incus}
	intent, err := service.Ensure(context.Background(), yard)
	if err != nil || !intent.Imported || intent.Desired != domain.PowerStopped {
		t.Fatalf("power import failed: intent=%#v err=%v", intent, err)
	}
	if err := service.Commit(context.Background(), yard, domain.PowerRunning); err != nil {
		t.Fatal(err)
	}
	instance := incus.Instances["subyard/yard"]
	if instance.Config["user.subyard.desired_power"] != string(domain.PowerRunning) ||
		instance.Config["user.subyard.initialized"] != "true" ||
		instance.Config["boot.autostart"] != "false" {
		t.Fatalf("power commit did not converge metadata: %#v", instance.Config)
	}
}

func TestInitialPowerAndInitFence(t *testing.T) {
	if InitialPower(domain.Context{}) != domain.PowerRunning ||
		InitialPower(domain.Context{YardName: "build"}) != domain.PowerStopped ||
		InitialPower(domain.Context{YardName: "test-lab", NestedE2EVMs: true}) != domain.PowerRunning {
		t.Fatal("initial power policy drifted")
	}
	incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
		"subyard-build/yard-build": {Name: "yard-build", Project: "subyard-build", Status: "Running"},
	}}
	yard := domain.Context{
		YardName: "build", IncusProject: "subyard-build", YardInstanceName: "yard-build",
	}
	service := PowerService{Instances: incus, Config: incus}
	if err := service.Set(context.Background(), yard, domain.PowerStopped, false); err != nil {
		t.Fatal(err)
	}
	config := incus.Instances["subyard-build/yard-build"].Config
	if config["user.subyard.desired_power"] != string(domain.PowerStopped) ||
		config["user.subyard.initialized"] != "false" {
		t.Fatalf("init fence did not preserve named-yard intent: %#v", config)
	}
}

func TestLifecycleRunnerCommitsOnlyAfterPhysicalSuccess(t *testing.T) {
	yard := domain.Context{YardName: "default", IncusProject: "subyard", YardInstanceName: "yard"}
	newIncus := func() *testkit.Incus {
		return &testkit.Incus{Instances: map[string]ports.InstanceInfo{"subyard/yard": {
			Name: "yard", Project: "subyard", Status: "Stopped", Config: map[string]string{
				"user.subyard.managed": "true", "user.subyard.initialized": "true",
				"user.subyard.desired_power": string(domain.PowerStopped), "user.subyard.name": "default",
				"user.subyard.bridge": "incusbr0", "boot.autostart": "false",
			},
		}}}
	}
	request := domain.AdapterRequest{
		Schema: 1, OperationID: "operation-lifecycle", Adapter: "lifecycle", Action: "start",
	}

	failedIncus := newIncus()
	failed := &testkit.ScriptedAdapter{Steps: []testkit.AdapterStep{{Err: errors.New("guard failed")}}}
	runner := LifecycleRunner{
		Power: PowerService{Instances: failedIncus, Config: failedIncus}, Physical: failed, Yard: yard,
	}
	if _, _, err := runner.Run(context.Background(), request, nil); err == nil {
		t.Fatal("failed physical start committed desired power")
	}
	if got := failedIncus.Instances["subyard/yard"].Config["user.subyard.desired_power"]; got != string(domain.PowerStopped) {
		t.Fatalf("failed start changed desired power to %q", got)
	}

	falseSuccessIncus := newIncus()
	falseSuccess := &testkit.ScriptedAdapter{Steps: []testkit.AdapterStep{{Result: domain.AdapterResult{Schema: 1, OperationID: request.OperationID, Status: "ok"}}}}
	runner = LifecycleRunner{Power: PowerService{Instances: falseSuccessIncus, Config: falseSuccessIncus}, Physical: falseSuccess, Yard: yard}
	if _, _, err := runner.Run(context.Background(), request, nil); err == nil {
		t.Fatal("adapter ok without actual running state committed desired power")
	}
	if got := falseSuccessIncus.Instances["subyard/yard"].Config["user.subyard.desired_power"]; got != string(domain.PowerStopped) {
		t.Fatal("unverified power result changed desired power")
	}
	okIncus := newIncus()
	observed := okIncus.Instances["subyard/yard"]
	observed.Status = "Running"
	okIncus.Instances["subyard/yard"] = observed
	physical := &testkit.ScriptedAdapter{Steps: []testkit.AdapterStep{{Result: domain.AdapterResult{
		Schema: 1, OperationID: request.OperationID, Status: "ok",
	}}}}
	runner = LifecycleRunner{
		Power: PowerService{Instances: okIncus, Config: okIncus}, Physical: physical, Yard: yard,
	}
	result, _, err := runner.Run(context.Background(), request, nil)
	if err != nil || result.Output["desiredPower"] != string(domain.PowerRunning) {
		t.Fatalf("successful lifecycle failed: result=%#v err=%v", result, err)
	}
	if got := okIncus.Instances["subyard/yard"].Config["user.subyard.desired_power"]; got != string(domain.PowerRunning) {
		t.Fatalf("successful start did not commit desired power: %q", got)
	}
	if len(physical.Requests) != 1 || len(physical.Requests[0].Arguments) != 1 ||
		physical.Requests[0].Arguments[0] != "start" {
		t.Fatalf("physical adapter did not receive typed start: %#v", physical.Requests)
	}
}

// A stop commits desired power under the host power lock: when the guest-reset watcher
// started the yard while the stop waited for the lock, the stop commits nothing. The same
// holds for a stop that found the yard already stopped and runs no physical adapter.
func TestLifecycleStopCommitsUnderThePowerLock(t *testing.T) {
	yard := domain.Context{YardName: "default", IncusProject: "subyard", YardInstanceName: "yard"}
	for _, test := range []struct{ restarted, already bool }{{false, false}, {true, false}, {false, true}, {true, true}} {
		restarted := test.restarted
		physical := &testkit.ScriptedAdapter{Steps: []testkit.AdapterStep{{Result: domain.AdapterResult{Schema: 1, OperationID: "operation-lifecycle", Status: "ok"}}}}
		incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"subyard/yard": {
			Name: "yard", Project: "subyard", Status: "Stopped", Config: map[string]string{
				"user.subyard.managed": "true", "user.subyard.initialized": "true",
				"user.subyard.desired_power": string(domain.PowerRunning), "user.subyard.name": "default",
				"user.subyard.bridge": "incusbr0", "boot.autostart": "false",
			},
		}}}
		held := false
		runner := LifecycleRunner{
			Power: PowerService{Instances: incus, Config: incus}, Yard: yard,
			Physical: physical, AlreadyStopped: test.already,
			StopCommitLock: func(context.Context) (func(), error) {
				if restarted {
					instance := incus.Instances["subyard/yard"]
					instance.Status = "Running"
					incus.Instances["subyard/yard"] = instance
				}
				held = true
				return func() { held = false }, nil
			},
		}
		request := domain.AdapterRequest{Schema: 1, OperationID: "operation-lifecycle", Adapter: "lifecycle", Action: "stop"}
		_, _, err := runner.Run(context.Background(), request, nil)
		desired := incus.Instances["subyard/yard"].Config["user.subyard.desired_power"]
		if (err != nil) != restarted || held || desired != map[bool]string{false: "stopped", true: "running"}[restarted] {
			t.Fatalf("%+v: err=%v held=%v desired=%q", test, err, held, desired)
		}
		if ran := len(physical.Requests) != 0; ran == test.already {
			t.Fatalf("%+v: physical adapter ran=%v", test, ran)
		}
	}
}

// Start and stop keep the initialized mark as it is: only init's finalize
// stage marks a yard initialized.
func TestLifecycleRunnerPreservesInitializedMark(t *testing.T) {
	yard := domain.Context{YardName: "named", IncusProject: "subyard-named", YardInstanceName: "yard-named"}
	for _, action := range []string{"start", "stop"} {
		for _, initialized := range []string{"false", "true"} {
			t.Run(action+"-"+initialized, func(t *testing.T) {
				status := map[string]string{"start": "Running", "stop": "Stopped"}[action]
				incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"subyard-named/yard-named": {
					Name: "yard-named", Project: "subyard-named", Status: status, Config: map[string]string{
						"user.subyard.managed": "true", "user.subyard.initialized": initialized,
						"user.subyard.desired_power": string(domain.PowerRunning), "user.subyard.name": "named",
						"user.subyard.bridge": "incusbr0", "boot.autostart": "false",
					},
				}}}
				physical := &testkit.ScriptedAdapter{Steps: []testkit.AdapterStep{{Result: domain.AdapterResult{Schema: 1, OperationID: "operation-lifecycle", Status: "ok"}}}}
				runner := LifecycleRunner{Power: PowerService{Instances: incus, Config: incus}, Physical: physical, Yard: yard}
				request := domain.AdapterRequest{Schema: 1, OperationID: "operation-lifecycle", Adapter: "lifecycle", Action: action}
				if _, _, err := runner.Run(context.Background(), request, nil); err != nil {
					t.Fatal(err)
				}
				config := incus.Instances["subyard-named/yard-named"].Config
				if config["user.subyard.initialized"] != initialized {
					t.Fatalf("%s changed initialized %s to %q", action, initialized, config["user.subyard.initialized"])
				}
				if want := map[string]string{"start": "running", "stop": "stopped"}[action]; config["user.subyard.desired_power"] != want {
					t.Fatalf("%s committed desired power %q", action, config["user.subyard.desired_power"])
				}
			})
		}
	}
}

// Only a finished init marks a yard as ever initialized, and nothing clears
// the mark. A yard from a release before the mark counts as initialized.
func TestEverInitializedMark(t *testing.T) {
	instance := func(initialized, ever string) ports.InstanceInfo {
		config := map[string]string{"user.subyard.managed": "true", "user.subyard.initialized": initialized}
		if ever != "" {
			config["user.subyard.ever_initialized"] = ever
		}
		return ports.InstanceInfo{Config: config}
	}
	for _, test := range []struct {
		initialized, ever string
		never             bool
	}{
		{"false", "", true}, {"false", "true", false}, {"true", "", false}, {"true", "true", false}, {"", "", false}, {"maybe", "", false},
	} {
		if got := InstanceNeverInitialized(instance(test.initialized, test.ever)); got != test.never {
			t.Fatalf("initialized=%q ever=%q: never=%t", test.initialized, test.ever, got)
		}
	}
	yard := domain.Context{YardName: "named", IncusProject: "subyard-named", YardInstanceName: "yard-named"}
	incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"subyard-named/yard-named": {
		Name: "yard-named", Project: "subyard-named", Status: "Running", Config: map[string]string{
			"user.subyard.managed": "true", "user.subyard.initialized": "false",
			"user.subyard.desired_power": "running", "user.subyard.name": "named",
		},
	}}}
	service := PowerService{Instances: incus, Config: incus}
	if err := service.Commit(context.Background(), yard, domain.PowerRunning); err != nil {
		t.Fatal(err)
	}
	if config := incus.Instances["subyard-named/yard-named"].Config; config["user.subyard.ever_initialized"] != "true" || config["user.subyard.initialized"] != "true" {
		t.Fatalf("finalize commit: %#v", config)
	}
	// A yard from a release before the mark keeps its completed init when a
	// re-init clears initialized, so a failed re-init leaves it initialized.
	upgraded := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"subyard-named/yard-named": {
		Name: "yard-named", Project: "subyard-named", Status: "Running", Config: map[string]string{
			"user.subyard.managed": "true", "user.subyard.initialized": "true",
			"user.subyard.desired_power": "running", "user.subyard.name": "named",
		},
	}}}
	if err := (PowerService{Instances: upgraded, Config: upgraded}).Set(context.Background(), yard, domain.PowerRunning, false); err != nil {
		t.Fatal(err)
	}
	if after := upgraded.Instances["subyard-named/yard-named"]; InstanceNeverInitialized(after) || after.Config["user.subyard.ever_initialized"] != "true" {
		t.Fatalf("re-init of an upgraded yard lost its completed init: %#v", after.Config)
	}
	// An imported legacy yard was already working: it is initialized for good.
	legacy := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"subyard-named/yard-named": {
		Name: "yard-named", Project: "subyard-named", Status: "Stopped", Config: map[string]string{},
	}}}
	if _, err := (PowerService{Instances: legacy, Config: legacy}).Ensure(context.Background(), yard); err != nil {
		t.Fatal(err)
	}
	if config := legacy.Instances["subyard-named/yard-named"].Config; config["user.subyard.ever_initialized"] != "true" {
		t.Fatalf("import did not record the completed init: %#v", config)
	}
	// A later re-init writes initialized=false and keeps the mark.
	if err := service.Set(context.Background(), yard, domain.PowerRunning, false); err != nil {
		t.Fatal(err)
	}
	if after := incus.Instances["subyard-named/yard-named"]; after.Config["user.subyard.ever_initialized"] != "true" || InstanceNeverInitialized(after) {
		t.Fatalf("re-init cleared the completion mark: %#v", after.Config)
	}
}

func TestPowerRefusesForeignMarkerBeforeMutation(t *testing.T) {
	for _, operation := range []string{"set", "ensure-managed", "ensure-unmanaged"} {
		t.Run(operation, func(t *testing.T) {
			yard := domain.Context{YardName: "named", IncusProject: "same", YardInstanceName: "same"}
			values := validPowerMetadata()
			values["user.subyard.name"] = "owner"
			if operation == "ensure-unmanaged" {
				delete(values, "user.subyard.managed")
			}
			native := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"same/same": {Status: "Running", Config: values}}}
			before := maps.Clone(values)
			service := PowerService{Instances: native, Config: native}
			var err error
			if operation == "set" {
				err = service.Set(context.Background(), yard, domain.PowerRunning, true)
			} else {
				_, err = service.Ensure(context.Background(), yard)
			}
			if err == nil || !strings.Contains(err.Error(), "belongs to yard owner") || !maps.Equal(before, native.Instances["same/same"].Config) || len(native.ConfigUpdates) != 0 {
				t.Fatalf("foreign marker changed: %v", err)
			}
		})
	}
}
