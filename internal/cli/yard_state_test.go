package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/uninstall"
	"github.com/Subyard/Subyard/internal/yardstate"
)

// yardStateFixture is a registered default yard with a stable ID, a data home
// and one stopped instance.
func yardStateFixture(t *testing.T) (*cliFixture, string, *testkit.Incus) {
	t.Helper()
	fixture := newFixture(t, withCheckoutConfig())
	id := writeTestYardID(t, fixture.ConfigHome, "default")
	if err := os.MkdirAll(fixture.DataHome, 0o700); err != nil {
		t.Fatal(err)
	}
	incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"subyard/yard": {
		Name: "yard", Project: "subyard", Type: domain.YardContainer, Status: "Stopped",
		Config: map[string]string{"volatile.uuid": "uuid-1"}, Devices: map[string]map[string]string{},
	}}}
	return fixture, id, incus
}

// runYardStateCLI runs one invocation and returns its output and how many
// refreshes it requested.
func runYardStateCLI(t *testing.T, fixture *cliFixture, incus *testkit.Incus, arguments ...string) (string, int) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{Program: "yard", Arguments: arguments, Incus: incus, Executor: incus, Stdout: &stdout, Stderr: &stderr})
	requests := 0
	program.yardStateRefresh = func(string) bool { requests++; return true }
	program.Run(context.Background())
	return stdout.String(), requests
}

// Detailed status writes the records it observed through to the snapshot.
// The refresh worker leaves a current snapshot and observes an outdated one.
func TestYardStateWriteThroughAndRefreshWorker(t *testing.T) {
	fixture, id, incus := yardStateFixture(t)
	store := yardstate.Store{Root: filepath.Join(fixture.DataHome, yardstate.Directory)}
	if _, requests := runYardStateCLI(t, fixture, incus, "-Y", "default", "status"); requests != 0 {
		t.Fatalf("detailed status requested %d refreshes after writing through", requests)
	}
	written := store.Read(id)
	if written == nil || written.Inputs.Instance != "uuid-1" || written.Inputs.Running || written.Inputs.Engine != Version ||
		len(written.Records) != 1 || written.Records[0].Source != yardstate.SourceSecurity {
		t.Fatalf("detailed status wrote %+v", written)
	}
	runYardStateCLI(t, fixture, incus, yardStateRefreshCommand)
	if again := store.Read(id); again == nil || !again.ObservedAt.Equal(written.ObservedAt) {
		t.Fatalf("the worker probed a current snapshot: %+v", again)
	}
	instance := incus.Instances["subyard/yard"]
	instance.Config = map[string]string{"volatile.uuid": "uuid-2"}
	incus.Instances["subyard/yard"] = instance
	runYardStateCLI(t, fixture, incus, yardStateRefreshCommand)
	if refreshed := store.Read(id); refreshed == nil || refreshed.Inputs.Instance != "uuid-2" {
		t.Fatalf("the worker kept an outdated snapshot: %+v", refreshed)
	}
}

// The summary renders the snapshot without probing: a row only for drift, a
// security failure, or stale or pending data, and one refresh request.
func TestYardStateSummaryRow(t *testing.T) {
	now := time.Now()
	drift := []yardstate.Record{
		{Source: "resource/orca.orca", State: yardstate.StateDrift, Findings: []yardstate.Finding{
			{ID: "launch", Reason: "Launch settings differ", Repair: "orca up"}, {ID: "core", Reason: "Core is stopped", Repair: "init"}}},
		{Source: yardstate.SourceSecurity, State: yardstate.StateDrift, Findings: []yardstate.Finding{{ID: "check", Reason: "The security check fails", Repair: "security"}}},
		{Source: "resource/demo.x", State: yardstate.StateUnknown, Diagnostic: "profile check reason=deadline"},
	}
	clean := []yardstate.Record{{Source: yardstate.SourceSecurity, State: yardstate.StateReady}}
	for name, test := range map[string]struct {
		records  []yardstate.Record
		age      time.Duration
		outdated bool
		absent   bool
		row      string
		requests int
	}{
		"clean current": {records: clean, age: time.Minute},
		"drift current": {records: drift, age: time.Minute,
			row: "  drift    2 findings, security FAIL  (as of " + yardStateTime(now.Add(-time.Minute), now) + "; details: yard -Y default status)\n"},
		"clean stale": {records: clean, age: 25 * time.Hour, requests: 1,
			row: "  checks   ready  (as of " + now.Add(-25*time.Hour).Local().Format("2006-01-02 15:04") + ", stale, refresh started)\n"},
		"drift outdated": {records: drift, age: time.Minute, outdated: true, requests: 1, row: "  drift    recheck pending after a change  (refresh started)\n"},
		"absent":         {absent: true, requests: 1, row: "  checks   pending  (refresh started)\n"},
	} {
		t.Run(name, func(t *testing.T) {
			fixture, id, incus := yardStateFixture(t)
			store := yardstate.Store{Root: filepath.Join(fixture.DataHome, yardstate.Directory)}
			if !test.absent {
				inputs := yardstate.Inputs{Engine: Version, Boot: yardstate.BootID(), Instance: "uuid-1", Change: store.Change(id)}
				if test.outdated {
					inputs.Change = "0123456789abcdef/"
				}
				if err := store.Write(id, yardstate.Snapshot{Schema: yardstate.Schema, Inputs: inputs, ObservedAt: now.Add(-test.age), Records: test.records}); err != nil {
					t.Fatal(err)
				}
			}
			stdout, requests := runYardStateCLI(t, fixture, incus, "status")
			row := ""
			for _, line := range strings.SplitAfter(stdout, "\n") {
				if strings.HasPrefix(line, "  drift ") || strings.HasPrefix(line, "  checks ") {
					row += line
				}
			}
			if row != test.row || requests != test.requests {
				t.Fatalf("row %q with %d refresh requests; want %q\n%s", row, requests, test.row, stdout)
			}
		})
	}
}

// A read invocation keeps a current snapshot; a mutating one, even refused,
// outdates it and starts the refresh.
func TestYardStateChangeAfterDispatch(t *testing.T) {
	fixture, id, incus := yardStateFixture(t)
	store := yardstate.Store{Root: filepath.Join(fixture.DataHome, yardstate.Directory)}
	runYardStateCLI(t, fixture, incus, "-Y", "default", "status")
	before := store.Change(id)
	if stdout, requests := runYardStateCLI(t, fixture, incus, "-Y", "default", "config", "show", "YARD_INSTANCE_NAME"); requests != 0 || store.Change(id) != before || !strings.Contains(stdout, "effective: yard") {
		t.Fatalf("a read changed the counter or requested %d refreshes: %s", requests, stdout)
	}
	if _, requests := runYardStateCLI(t, fixture, incus, "config", "set", "SSH_PORT", "nope", "--scope", "host", "--yes"); requests != 1 || store.Change(id) == before {
		t.Fatalf("a change kept the counter %q or requested %d refreshes", before, requests)
	}
	if _, requests := runYardStateCLI(t, fixture, incus, "-Y", "default", "config", "show", "YARD_INSTANCE_NAME"); requests != 1 {
		t.Fatalf("a read of an outdated snapshot requested %d refreshes", requests)
	}
}

// A change that meets another mutation's barrier never waits: a detached
// engine records it once the barrier is free.
func TestYardStateChangeUnderContentionGoesToTheWorker(t *testing.T) {
	fixture, id, incus := yardStateFixture(t)
	store := yardstate.Store{Root: filepath.Join(fixture.DataHome, yardstate.Directory)}
	runYardStateCLI(t, fixture, incus, "-Y", "default", "status")
	before := store.Change(id)
	calls := filepath.Join(testkit.TempDir(t), "calls")
	engine := filepath.Join(testkit.TempDir(t), "engine")
	testkit.WriteFile(t, engine, []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" > "+calls+".tmp && mv "+calls+".tmp "+calls+"\n"), 0o700)
	program := fixture.New(Options{Program: "yard", YardStateWorker: engine, Incus: incus, Executor: incus})
	busy := func(context.Context) (func(), bool, error) { return func() {}, false, nil }
	program.recordYardStateChange(context.Background(), store, "", busy)
	var call []byte
	for deadline := time.Now().Add(10 * time.Second); call == nil && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		call, _ = os.ReadFile(calls)
	}
	if string(call) != yardStateRefreshCommand+" --changed host\n" || store.Change(id) != before {
		t.Fatalf("engine call %q; counter %q -> %q", call, before, store.Change(id))
	}
	runYardStateCLI(t, fixture, incus, yardStateRefreshCommand, "--changed", yardStateHostChange)
	if store.Change(id) == before {
		t.Fatal("the worker did not record the change")
	}
}

// Aborting a project copy over RPC records its yard's change.
func TestYardStateRPCProjectCopyAbortRecordsTheChange(t *testing.T) {
	fixture, id, incus := yardStateFixture(t)
	store := yardstate.Store{Root: filepath.Join(fixture.DataHome, yardstate.Directory)}
	runYardStateCLI(t, fixture, incus, "-Y", "default", "status")
	before := store.Change(id)
	program := fixture.New(Options{Program: "yard", Incus: incus, Executor: incus})
	program.yardStateRefresh = func(string) bool { return true }
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	handler := &rpcHandler{cli: program, loaded: loaded, activeProjectCopies: map[string]activeProjectCopy{
		"op": {prepared: &preparedCommand{CLI: program, Loaded: loaded}}}}
	if _, err := handler.Handle(context.Background(), rpc.Call{ID: "1", OperationID: "op", Method: rpc.MethodProjectCopyAbort, Params: []byte("{}")}, nil); err != nil {
		t.Fatal(err)
	}
	if store.Change(id) == before {
		t.Fatalf("abort kept the counter %q", before)
	}
}

// A prepared local execution records its change under the barrier it holds.
func TestYardStatePreparedExecuteRecordsTheChange(t *testing.T) {
	fixture, id, incus := yardStateFixture(t)
	store := yardstate.Store{Root: filepath.Join(fixture.DataHome, yardstate.Directory)}
	runYardStateCLI(t, fixture, incus, "-Y", "default", "status")
	before := store.Change(id)
	program := fixture.New(Options{Program: "yard", Arguments: []string{"config", "set", "DEV_SUDO", "yes", "--scope", "host", "--yes"}, Incus: incus, Executor: incus})
	program.yardStateRefresh = func(string) bool { return true }
	if code := program.Run(context.Background()); code != 0 || program.yardStateBumped == 0 || store.Change(id) == before {
		t.Fatalf("code=%d: the execution did not record its change under the barrier", code)
	}
}

// A drift settles only when an observation at least SettleAge later repeats
// it; a probe diagnostic does not count.
func TestYardStateSettlesOnlyAfterSettleAge(t *testing.T) {
	fixture, id, incus := yardStateFixture(t)
	store := yardstate.Store{Root: filepath.Join(fixture.DataHome, yardstate.Directory)}
	program := fixture.New(Options{Program: "yard", Incus: incus, Executor: incus})
	inputs := yardstate.Inputs{Engine: Version, Change: "/"}
	unknown := func(elapsed string) []yardstate.Record {
		return []yardstate.Record{{Source: "resource/demo.x", State: yardstate.StateUnknown, Diagnostic: "profile check elapsed_ms=" + elapsed}}
	}
	start := time.Now().Add(-time.Hour)
	for _, step := range []struct {
		at      time.Duration
		elapsed string
		settled bool
	}{{0, "1", false}, {time.Minute, "2", false}, {time.Minute + yardstate.SettleAge, "3", true}} {
		if !program.writeYardState(context.Background(), time.Second, store, id, inputs, start.Add(step.at), unknown(step.elapsed)) {
			t.Fatal("write failed")
		}
		if got := store.Read(id); got == nil || got.Settled != step.settled {
			t.Fatalf("at %v: %+v, want settled=%v", step.at, got, step.settled)
		}
	}
	// An older observation under the same inputs leaves the newer one.
	newest := store.Read(id).ObservedAt
	program.writeYardState(context.Background(), time.Second, store, id, inputs, start, unknown("4"))
	if !store.Read(id).ObservedAt.Equal(newest) {
		t.Fatal("an older observation replaced a newer one")
	}
	// One stamped in the future, as after a clock step back, is replaced.
	program.writeYardState(context.Background(), time.Second, store, id, inputs, time.Now().Add(time.Hour), unknown("5"))
	if program.writeYardState(context.Background(), time.Second, store, id, inputs, time.Now(), unknown("6")); store.Read(id).ObservedAt.After(time.Now()) {
		t.Fatal("a future-stamped snapshot stayed")
	}
}

// Detailed status reads a current snapshot instead of rewriting it, asks for a
// refresh when a live check disagrees, and rechecks on --refresh.
func TestYardStateDetailedStatusReadsCurrentSnapshot(t *testing.T) {
	fixture, id, incus := yardStateFixture(t)
	store := yardstate.Store{Root: filepath.Join(fixture.DataHome, yardstate.Directory)}
	runYardStateCLI(t, fixture, incus, "-Y", "default", "status")
	written := store.Read(id)
	if _, requests := runYardStateCLI(t, fixture, incus, "-Y", "default", "status"); requests != 0 || !store.Read(id).ObservedAt.Equal(written.ObservedAt) {
		t.Fatalf("a current snapshot was probed again or refreshed (%d requests)", requests)
	}
	disagreeing := *written
	disagreeing.Records = []yardstate.Record{{Source: yardstate.SourceSecurity, State: yardstate.StateReady}}
	if written.Records[0].State == yardstate.StateReady {
		disagreeing.Records[0] = yardstate.Record{Source: yardstate.SourceSecurity, State: yardstate.StateDrift,
			Findings: []yardstate.Finding{{ID: "check", Reason: "The security check fails", Repair: "security"}}}
	}
	if err := store.Write(id, disagreeing); err != nil {
		t.Fatal(err)
	}
	if _, requests := runYardStateCLI(t, fixture, incus, "-Y", "default", "status"); requests != 1 {
		t.Fatalf("a live check that disagrees with the record requested %d refreshes", requests)
	}
	runYardStateCLI(t, fixture, incus, "-Y", "default", "status", "--refresh")
	if refreshed := store.Read(id); refreshed.ObservedAt.Equal(written.ObservedAt) || !yardstate.SameRecords(refreshed.Records, written.Records) {
		t.Fatalf("--refresh did not recheck: %+v", refreshed)
	}
	// Past DetailReuseAge a settled current snapshot is probed again.
	aged := *written
	aged.ObservedAt, aged.Settled = time.Now().Add(-yardstate.DetailReuseAge-time.Minute), true
	if err := store.Write(id, aged); err != nil {
		t.Fatal(err)
	}
	runYardStateCLI(t, fixture, incus, "-Y", "default", "status")
	if again := store.Read(id); !again.ObservedAt.After(aged.ObservedAt.Add(time.Minute)) {
		t.Fatalf("an aged snapshot was shown without a probe: %+v", again)
	}
}

// The owner serves each yard's condensed check to controllers, and a
// controller prints a remote yard's drift row from it.
func TestYardStateServedToNeighbours(t *testing.T) {
	fixture, id, incus := yardStateFixture(t)
	store := yardstate.Store{Root: filepath.Join(fixture.DataHome, yardstate.Directory)}
	runYardStateCLI(t, fixture, incus, "-Y", "default", "status")
	var stdout bytes.Buffer
	program := fixture.New(Options{Program: "yard", Incus: incus, Executor: incus, Stdout: &stdout})
	requests := 0
	program.yardStateRefresh = func(string) bool { requests++; return true }
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	inventory, err := program.owners().InventoryServed(context.Background(), loaded)
	want := yardstate.Summary(store.Read(id), yardstate.Current)
	if err != nil || len(inventory.Yards) != 1 || inventory.Yards[0].Readiness == nil ||
		!reflect.DeepEqual(*inventory.Yards[0].Readiness, want) || requests != 0 || inventory.Validate() != nil {
		t.Fatalf("served %+v (%d refreshes), want %+v: %v", inventory.Yards, requests, want, err)
	}
	observed := time.Now().Add(-time.Minute)
	program.printYardReadinessRow(domain.OwnerYardReadiness{Freshness: domain.ReadinessCurrent, ObservedAt: &observed, Findings: 2},
		"refresh on the owner", "yard -Y owner-b/build status")
	if got := stdout.String(); got != "  drift    2 findings  (as of "+yardStateTime(observed, time.Now())+"; details: yard -Y owner-b/build status)\n" {
		t.Fatalf("remote row %q", got)
	}
}

// An installed release's refresh run arms the next one through the stable
// launcher with a transient user timer, never in the slot it runs in, and
// keeps the command's other environment out of it. A development engine
// arms nothing.
func TestYardStateRefreshArmsTheNextRun(t *testing.T) {
	fixture, _, incus := yardStateFixture(t)
	runtime := filepath.Join(testkit.TempDir(t), "runtime")
	release := filepath.Join(runtime, "releases", "0.39.0")
	launcher := filepath.Join(runtime, "current", "bin", "yard")
	for _, directory := range []string{filepath.Dir(release), filepath.Dir(launcher)} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(fixture.Root, release); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, launcher, []byte("#!/bin/sh\n"), 0o700)
	environment := append(slices.Clone(fixture.Environment), "SECRET_TOKEN=hidden")
	var armed []string
	for _, run := range []struct{ root, own string }{{fixture.Root, ""}, {release, ""}, {release, "a"}} {
		program := fixture.New(Options{Program: "yard", Arguments: []string{yardStateRefreshCommand}, Incus: incus, Executor: incus,
			YardStateWorker: "/engine/yard", Environment: environment, RepositoryRoot: run.root})
		program.yardStateRefresh = func(string) bool { return true }
		if run.own != "" {
			program.env[yardStateUnitVariable] = strings.TrimSuffix(armed[len(armed)-1], "a") + run.own
		}
		program.yardStateSystemd = func(_ context.Context, arguments ...string) error {
			if arguments[0] != "systemd-run" {
				return nil
			}
			command := strings.Join(arguments, " ")
			if !slices.Contains(arguments, "--on-active=21600") || !strings.HasSuffix(command, " "+launcher+" "+yardStateRefreshCommand) ||
				strings.Contains(command, "hidden") {
				t.Fatalf("timer %v", arguments)
			}
			for _, argument := range arguments {
				if unit, ok := strings.CutPrefix(argument, "--unit="); ok {
					armed = append(armed, unit)
				}
			}
			return nil
		}
		if code := program.Run(context.Background()); code != 0 {
			t.Fatalf("code=%d", code)
		}
	}
	if len(armed) != 2 || !strings.HasSuffix(armed[0], "-a") || !strings.HasSuffix(armed[1], "-b") {
		t.Fatalf("armed %v, want one run per release run in alternating slots", armed)
	}
}

// A full uninstall waits for a running refresh worker, keeps any other from
// starting a pass while the data home goes, then stops both timer slots of
// the installation and warns of each one it could not stop.
func TestFullUninstallEndsTheYardStateRefresh(t *testing.T) {
	fixture, _, incus := yardStateFixture(t)
	store := yardstate.Store{Root: filepath.Join(fixture.DataHome, yardstate.Directory)}
	if err := os.MkdirAll(store.Root, 0o700); err != nil {
		t.Fatal(err)
	}
	program := fixture.New(Options{Program: "yard", Incus: incus, Executor: incus})
	slots := yardStateTimerSlots(store)
	var stopped []string
	program.yardStateSystemd = func(_ context.Context, arguments ...string) error {
		stopped = append(stopped, strings.Join(arguments, " "))
		if strings.HasSuffix(arguments[len(arguments)-1], "-a.timer") {
			return exec.Command("sh", "-c", "exit 5").Run() // not loaded
		}
		return errors.New("user manager refused")
	}
	workerRelease, ok := store.LockRefresh()
	if !ok {
		t.Fatal("fixture worker lock")
	}
	held, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := program.retireYardStateRefresh(held, fixture.DataHome); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the uninstall did not wait for the running worker: %v", err)
	}
	workerRelease()
	finish, err := program.retireYardStateRefresh(context.Background(), fixture.DataHome)
	if err != nil {
		t.Fatal(err)
	}
	if release, ok := store.LockRefresh(); ok {
		release()
		t.Fatal("a worker started a pass while the uninstall removes the data home")
	}
	var diagnostics strings.Builder
	finish(&diagnostics)
	want := []string{"systemctl --user stop " + slots[0] + ".timer", "systemctl --user stop " + slots[1] + ".timer"}
	if !slices.Equal(stopped, want) || strings.Count(diagnostics.String(), "Warning:") != 1 ||
		!strings.Contains(diagnostics.String(), slots[1]+".timer: user manager refused") {
		t.Fatalf("stopped %v, want %v; diagnostics %q", stopped, want, diagnostics.String())
	}
	release, ok := store.LockRefresh()
	if !ok {
		t.Fatal("the uninstall kept the refresh lock")
	}
	release()
	// Without a reachable user manager nothing was armed: no warning.
	stopped, diagnostics = nil, strings.Builder{}
	program.yardStateSystemd = func(context.Context, ...string) error {
		stopped = append(stopped, "unreachable")
		return errUserManagerUnreachable
	}
	if finish, err = program.retireYardStateRefresh(context.Background(), fixture.DataHome); err != nil {
		t.Fatal(err)
	}
	finish(&diagnostics)
	if len(stopped) != 1 || diagnostics.Len() != 0 {
		t.Fatalf("unreachable user manager: calls %v, diagnostics %q", stopped, diagnostics.String())
	}
}

// A store write shares the owner barrier with observations: the release gate
// admits a command while the worker writes, and a mutation waits only for the
// write. Owner writers and other store writers stay excluded.
func TestYardStateWriteLeavesTheOwnerBarrierToCommands(t *testing.T) {
	fixture, id, incus := yardStateFixture(t)
	store := yardstate.Store{Root: filepath.Join(fixture.DataHome, yardstate.Directory)}
	runYardStateCLI(t, fixture, incus, "-Y", "default", "status")
	before := store.Change(id)
	admit := fixture.New(Options{Program: "yard", Incus: incus, Executor: incus}).yardStateWriteAdmission(store)
	release, admitted, err := admit(context.Background())
	if err != nil || !admitted {
		t.Fatalf("store write admitted=%v: %v", admitted, err)
	}
	_, observe, err := uninstall.TryOwnerSharedLock(context.Background(), fixture.DataHome)
	if err != nil {
		t.Fatalf("a store write refused the release gate's observation: %v", err)
	}
	observe()
	if _, unlock, err := uninstall.TryOwnerLock(context.Background(), fixture.DataHome); err == nil {
		unlock()
		t.Fatal("an owner writer was admitted during a store write")
	}
	wait, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, _, err := admit(wait); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a second store writer was not serialized: %v", err)
	}
	go func() { time.Sleep(100 * time.Millisecond); release() }()
	var stderr bytes.Buffer
	program := fixture.New(Options{Program: "yard", Arguments: []string{"config", "set", "DEV_SUDO", "yes", "--scope", "host", "--yes"},
		Incus: incus, Executor: incus, Stderr: &stderr})
	program.yardStateRefresh = func(string) bool { return true }
	if code := program.Run(context.Background()); code != 0 || store.Change(id) == before {
		t.Fatalf("code=%d: a mutation during a store write kept the counter %q: %s", code, before, stderr.String())
	}
}
