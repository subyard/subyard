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
	event := ServiceEvent{OperationID: "op-1", Service: "test-vms", Yard: "test-yard", Action: "recreate",
		Reason: "release-update", Status: "declined", TargetRelease: "0.35.0",
		LiveWork: []ServiceLiveWork{{Kind: "lease", ID: "slot-001", State: "held", Yard: "client"}}}
	for index := 0; index < ServiceHistoryRetention+2; index++ {
		at = at.Add(time.Second)
		if err := history.Record(event); err != nil {
			t.Fatal(err)
		}
	}
	events, err := history.Read(ServiceHistoryRetention + 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != ServiceHistoryRetention || !events[0].At.After(events[1].At) || events[0].LiveWork[0].Yard != "client" ||
		events[0].Status != "declined" || events[0].SchemaVersion != ServiceHistorySchema {
		t.Fatalf("events=%#v", events)
	}
	info, err := os.Stat(filepath.Join(home, "logs", "services"))
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("history directory: %v %v", info, err)
	}
	for _, invalid := range []ServiceEvent{
		func() ServiceEvent { e := event; e.Status = "unknown"; return e }(),
		func() ServiceEvent { e := event; e.Service = "../x"; return e }(),
		func() ServiceEvent { e := event; e.Action = "restart"; return e }(),
		func() ServiceEvent { e := event; e.ErrorCode = "Text With Spaces"; return e }(),
		func() ServiceEvent {
			e := event
			e.LiveWork = []ServiceLiveWork{{Kind: "lease", ID: "slot 1", State: "held"}}
			return e
		}(),
		func() ServiceEvent {
			e := event
			e.LiveWork = make([]ServiceLiveWork, ServiceLiveWorkLimit+1)
			return e
		}(),
	} {
		if err := history.Record(invalid); err == nil {
			t.Fatalf("invalid event recorded: %#v", invalid)
		}
	}
	if empty, err := (ServiceHistory{Home: testkit.TempDir(t)}).Read(1); err != nil || len(empty) != 0 {
		t.Fatalf("missing history: %v %v", empty, err)
	}
}

// The frozen fixture is an event in the form the next release records, with
// the stable IDs of the service yard and of a live work item's yard. One such
// record must not make the history unreadable after a rollback.
func TestServiceHistoryReadsEventsWithStableYardIDs(t *testing.T) {
	home := testkit.TempDir(t)
	history := ServiceHistory{Home: home, Now: func() time.Time { return time.Date(2026, 12, 5, 13, 0, 0, 0, time.UTC) }}
	if err := history.Record(ServiceEvent{OperationID: "op-2", Service: "test-vms", Yard: "test-yard", Action: "recreate",
		Reason: "release-update", Status: "success"}); err != nil {
		t.Fatal(err)
	}
	fixture, err := os.ReadFile("testdata/r3-service-event.json")
	if err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(home, "logs", "services", "event-20261205T120000Z-0f2b6c1e.json"), fixture, 0o600)
	events, err := history.Read(10)
	if err != nil || len(events) != 2 || events[1].YardID != "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b" ||
		events[1].LiveWork[0].Yard != "client" || events[1].LiveWork[0].YardID != "1c9d8e7f-2a3b-4c5d-8e9f-0a1b2c3d4e5f" {
		t.Fatalf("events = %#v, %v", events, err)
	}
	invalid := events[1]
	invalid.EventID, invalid.YardID = "", "work"
	if err := history.Record(invalid); err == nil {
		t.Fatal("an event with a malformed stable yard ID was recorded")
	}
}
