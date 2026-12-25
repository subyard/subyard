package yardstate

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/testkit"
)

const testID = "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"

var observed = time.Date(2026, 12, 13, 14, 5, 0, 0, time.UTC)

func driftRecord() Record {
	return Record{Source: "resource/orca.orca", State: StateDrift, Findings: []Finding{{ID: "launch-settings", Reason: "Launch settings differ", Repair: "orca up"}}}
}

func TestSnapshotValidation(t *testing.T) {
	valid := Snapshot{Schema: Schema, ObservedAt: observed, Records: []Record{
		driftRecord(),
		{Source: SourceSecurity, State: StateReady},
		{Source: "resource/demo.y", State: StateAbsent},
		{Source: "resource/demo.x", State: StateUnknown, Diagnostic: "profile check reason=deadline native_exit=none elapsed_ms=30001 budget_ms=30000"},
	}}
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*Snapshot){
		"schema":          func(s *Snapshot) { s.Schema = 2 },
		"no time":         func(s *Snapshot) { s.ObservedAt = time.Time{} },
		"source":          func(s *Snapshot) { s.Records[0].Source = "resource/orca" },
		"duplicate":       func(s *Snapshot) { s.Records[1] = s.Records[0] },
		"state":           func(s *Snapshot) { s.Records[1].State = "up" },
		"ready findings":  func(s *Snapshot) { s.Records[1].Findings = s.Records[0].Findings },
		"absent findings": func(s *Snapshot) { s.Records[2].Findings = s.Records[0].Findings },
		"drift empty":     func(s *Snapshot) { s.Records[0].Findings = nil },
		"repair":          func(s *Snapshot) { s.Records[0].Findings[0].Repair = "yard -Y demo orca up" },
		"reason":          func(s *Snapshot) { s.Records[0].Findings[0].Reason = "bad\nreason" },
		"diagnostic":      func(s *Snapshot) { s.Records[3].Diagnostic = "" },
		"input":           func(s *Snapshot) { s.Inputs.Engine = "0.39 beta" },
	} {
		snapshot := valid
		snapshot.Records = []Record{driftRecord(), valid.Records[1], valid.Records[2], valid.Records[3]}
		mutate(&snapshot)
		if snapshot.Validate() == nil {
			t.Errorf("%s: invalid snapshot accepted", name)
		}
	}
}

func TestAssessFreshness(t *testing.T) {
	inputs := Inputs{Engine: "0.39.0", Boot: "boot", Instance: "uuid", Running: true, Change: "a/b"}
	snapshot := &Snapshot{Schema: Schema, Inputs: inputs, ObservedAt: observed}
	changed := inputs
	changed.Change = "c/b"
	// Drift seen once is trusted only until it settles; a repeat is trusted.
	unsettled := &Snapshot{Schema: Schema, Inputs: inputs, ObservedAt: observed, Records: []Record{driftRecord()}}
	settled := *unsettled
	settled.Settled = true
	// A resource that is not installed needs no second observation and counts nothing.
	absent := &Snapshot{Schema: Schema, Inputs: inputs, ObservedAt: observed, Records: []Record{{Source: "resource/demo.x", State: StateAbsent}}}
	if summary := Summary(absent, Current); summary.Findings != 0 || summary.Unknown != 0 || summary.SecurityFail {
		t.Errorf("absent resource counts: %+v", summary)
	}
	for name, test := range map[string]struct {
		snapshot *Snapshot
		inputs   Inputs
		now      time.Time
		want     Freshness
	}{
		"absent":        {nil, inputs, observed, Absent},
		"current":       {snapshot, inputs, observed.Add(RefreshPeriod), Current},
		"stale":         {snapshot, inputs, observed.Add(RefreshPeriod + time.Second), Stale},
		"future":        {snapshot, inputs, observed.Add(-2 * time.Minute), Stale},
		"outdated":      {snapshot, changed, observed, Outdated},
		"settling":      {unsettled, inputs, observed.Add(SettleAge), Current},
		"not installed": {absent, inputs, observed.Add(RefreshPeriod), Current},
		"unsettled":     {unsettled, inputs, observed.Add(SettleAge + time.Second), Stale},
		"settled":       {&settled, inputs, observed.Add(RefreshPeriod), Current},
	} {
		if got := Assess(test.snapshot, test.inputs, test.now); got != test.want {
			t.Errorf("%s: got %d, want %d", name, got, test.want)
		}
	}
}

func TestStoreRoundTripCountersAndPrune(t *testing.T) {
	store := Store{Root: filepath.Join(testkit.TempDir(t), Directory)}
	if store.Read(testID) != nil || store.Change(testID) != "/" {
		t.Fatal("an absent store has a snapshot or counters")
	}
	// Without a store directory no snapshot exists, so a change writes nothing.
	if err := store.Bump(""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(store.Root); !os.IsNotExist(err) {
		t.Fatalf("a change created the store: %v", err)
	}
	snapshot := Snapshot{Schema: Schema, Inputs: Inputs{Engine: "0.39.0", Running: true}, ObservedAt: observed, Records: []Record{driftRecord()}}
	if err := store.Write(testID, snapshot); err != nil {
		t.Fatal(err)
	}
	if got := store.Read(testID); got == nil || !reflect.DeepEqual(*got, snapshot) {
		t.Fatalf("round trip: %+v", got)
	}
	for path, mode := range map[string]os.FileMode{store.Root: os.ModeDir | 0o700, filepath.Join(store.Root, testID+".json"): 0o600} {
		if info, err := os.Stat(path); err != nil || info.Mode() != mode {
			t.Fatalf("%s mode: %v %v", path, info, err)
		}
	}
	before := store.Change(testID)
	if err := store.Bump(testID); err != nil {
		t.Fatal(err)
	}
	yardChange := store.Change(testID)
	if err := store.Bump(""); err != nil {
		t.Fatal(err)
	}
	if after := store.Change(testID); before == yardChange || yardChange == after || len(after) != 33 {
		t.Fatalf("counters did not change: %q %q %q", before, yardChange, after)
	}
	// A foreign schema is absent.
	testkit.WriteFile(t, filepath.Join(store.Root, testID+".json"), []byte(`{"schema":2}`), 0o600)
	if store.Read(testID) != nil {
		t.Fatal("foreign schema was read")
	}
	if err := store.Prune(map[string]bool{}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{testID + ".json", testID + ".changed"} {
		if _, err := os.Lstat(filepath.Join(store.Root, name)); !os.IsNotExist(err) {
			t.Fatalf("prune kept %s", name)
		}
	}
	if store.Change(testID) == "/" {
		t.Fatal("prune removed the host counter")
	}
	release, ok := store.LockRefresh()
	if !ok || !store.Refreshing() {
		t.Fatal("refresh lock was not taken")
	}
	if _, again := store.LockRefresh(); again {
		t.Fatal("a second worker took the refresh lock")
	}
	release()
	if store.Refreshing() {
		t.Fatal("released lock still reports a worker")
	}
}

func TestSummaryCountsAndDigestIgnoreDiagnostics(t *testing.T) {
	snapshot := &Snapshot{ObservedAt: observed, Records: []Record{driftRecord(),
		{Source: SourceSecurity, State: StateDrift, Findings: []Finding{{ID: "check", Reason: "The security check fails", Repair: "security"}}},
		{Source: "resource/demo.x", State: StateUnknown, Diagnostic: "elapsed_ms=1"}}}
	summary := Summary(snapshot, Stale)
	if summary.Freshness != "stale" || summary.Findings != 1 || summary.Unknown != 1 || !summary.SecurityFail || summary.Validate() != nil {
		t.Fatalf("summary %+v", summary)
	}
	snapshot.Records[2].Diagnostic = "elapsed_ms=2"
	if Summary(snapshot, Stale).Digest != summary.Digest {
		t.Fatal("a diagnostic changed the digest")
	}
	snapshot.Records[0].Findings[0].Repair = "orca sync"
	if Summary(snapshot, Stale).Digest == summary.Digest {
		t.Fatal("a changed finding kept the digest")
	}
	// Security findings compare by ID, not by their message.
	security := snapshot.Records[1]
	security.Findings = []Finding{{ID: "check", Reason: "3 failures", Repair: "security"}}
	if !SameRecords([]Record{snapshot.Records[1]}, []Record{security}) {
		t.Fatal("a changed security message counted as a change")
	}
	if absent := Summary(nil, Absent); absent.Freshness != "absent" || absent.Validate() != nil {
		t.Fatalf("absent summary %+v", absent)
	}
}
