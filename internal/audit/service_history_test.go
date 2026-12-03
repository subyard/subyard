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
