package audit

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/testkit"
)

func TestServiceHistoryKeepsTheNewestValidEventsPrivately(t *testing.T) {
	home := testkit.TempDir(t)
	at := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	history := ServiceHistory{Home: home, Now: func() time.Time { return at }}
	event := ServiceEvent{OperationID: "op-1", Service: "test-vms", Yard: "test-yard", YardID: "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b",
		ErrorCode: "packages_unavailable", TargetRelease: "0.43.0"}
	for index := 0; index < ServiceHistoryRetention+2; index++ {
		at = at.Add(time.Second)
		if err := history.Record(event); err != nil {
			t.Fatal(err)
		}
	}
	// Releases up to 0.42 own logs/services. They fail on an event of this
	// release, and this release does not read theirs.
	if _, err := os.Lstat(filepath.Join(home, "logs", "services")); !os.IsNotExist(err) {
		t.Fatalf("the history of earlier releases was written: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(home, "logs", "services"), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(home, "logs", "services", "event-20261205T120000Z-0f2b6c1e.json"), []byte("{}\n"), 0o600)
	events, err := history.Read(ServiceHistoryRetention + 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != ServiceHistoryRetention || !events[0].At.After(events[1].At) || events[0].YardID != event.YardID ||
		events[0].ErrorCode != event.ErrorCode || events[0].SchemaVersion != ServiceHistorySchema {
		t.Fatalf("events=%#v", events)
	}
	info, err := os.Stat(filepath.Join(home, "logs", "service-updates"))
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("history directory: %v %v", info, err)
	}
	for _, change := range []func(*ServiceEvent){
		func(event *ServiceEvent) { event.Service = "../x" },
		func(event *ServiceEvent) { event.YardID = "work" },
		func(event *ServiceEvent) { event.ErrorCode = "Text With Spaces" },
		func(event *ServiceEvent) { event.TargetRelease = "" },
	} {
		invalid := event
		change(&invalid)
		if err := history.Record(invalid); err == nil {
			t.Fatalf("invalid event recorded: %#v", invalid)
		}
	}
	if empty, err := (ServiceHistory{Home: testkit.TempDir(t)}).Read(1); err != nil || len(empty) != 0 {
		t.Fatalf("missing history: %v %v", empty, err)
	}
}
