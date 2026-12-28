package collector

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/testkit"
	"golang.org/x/sys/unix"
)

func fixtureSpoolStream(run string) string {
	digest := sha256.Sum256([]byte(run))
	return hex.EncodeToString(digest[:16])
}

func TestUnorderedLifecycleProjection(t *testing.T) {
	ctx := context.Background()
	initialTime := "2026-10-01T01:00:00Z"
	finalTime := "2026-10-01T02:00:00Z"
	makeRecord := func(kind, at string, body map[string]any) Record {
		r := record(kind, body)
		r.SourceTime = at
		return r
	}
	initial := []Record{
		makeRecord("run", initialTime, map[string]any{"agent_run_id": "unordered", "state": "starting", "agent": "other", "agent_version": "1.2.3", "project_id": "project", "session_id": "session", "parent_run_id": "parent"}),
		makeRecord("allocation", initialTime, map[string]any{"object_id": "vm", "state": "held", "parent_object_id": "owner", "accounting": "qemu-process-and-threads", "allocated_cpu": 4, "allocated_memory_bytes": 4096, "allocated_disk_bytes": 8192, "acquired_at": initialTime}),
		makeRecord("process", initialTime, map[string]any{"object_id": "process", "state": "running", "parent_object_id": "old-parent", "accounting": "inclusive", "pid": 123}),
	}
	final := []Record{
		makeRecord("run", finalTime, map[string]any{"agent_run_id": "unordered", "state": "resources_complete", "exit_code": 7}),
		makeRecord("allocation", finalTime, map[string]any{"object_id": "vm", "state": "ended", "stopped_at": finalTime}),
		makeRecord("process", finalTime, map[string]any{"object_id": "process", "state": "ended", "parent_object_id": "new-parent", "accounting": "direct"}),
	}
	for _, reverse := range []bool{false, true} {
		for _, transport := range []string{"ingest", "spool", "replay"} {
			t.Run(fmt.Sprintf("%s/final_first=%t", transport, reverse), func(t *testing.T) {
				s := fixtureStore(t)
				records := append(append([]Record{}, initial...), final...)
				if reverse {
					records = append(append([]Record{}, final...), initial...)
				}
				switch transport {
				case "ingest":
					if err := s.Ingest(ctx, records); err != nil {
						t.Fatal(err)
					}
				case "spool":
					p := DefaultPolicy()
					if err := s.publishCapturePolicy(context.Background(), p); err != nil {
						t.Fatal(err)
					}
					appendPython(t, s, records)
					if err := s.drainSpool(ctx, p); err != nil {
						t.Fatal(err)
					}
				case "replay":
					var stream bytes.Buffer
					for _, r := range records {
						body, _ := json.Marshal(r.Body)
						e := Envelope{Schema: ExportSchema, OriginID: "producer:" + fixtureSourceID, EventID: r.EventID, SourceID: r.SourceID, SourceVersion: r.SourceVersion, SourceTime: r.SourceTime, Kind: r.Kind, Encoding: "json", Body: body}
						if err := json.NewEncoder(&stream).Encode(e); err != nil {
							t.Fatal(err)
						}
					}
					for i := 0; i < 2; i++ {
						if err := s.Replay(ctx, bytes.NewReader(stream.Bytes())); err != nil {
							t.Fatal(err)
						}
					}
				}
				check := func(query, id string, expected map[string]string) {
					t.Helper()
					var raw, at string
					if err := s.db.QueryRow(query, id).Scan(&raw, &at); err != nil {
						t.Fatal(err)
					}
					body, err := decodeBody([]byte(raw))
					if err != nil {
						t.Fatal(err)
					}
					for k, want := range expected {
						if fmt.Sprint(body[k]) != want {
							t.Errorf("%s: %s=%v, want %s", query, k, body[k], want)
						}
					}
					if at != "2026-10-01T02:00:00.000000000Z" {
						t.Errorf("source time rolled back: %s", at)
					}
				}
				check("SELECT body,source_time FROM runs WHERE agent_run_id=?", "unordered", map[string]string{"state": "resources_complete", "agent": "other", "agent_version": "1.2.3", "project_id": "project", "session_id": "session", "parent_run_id": "parent", "exit_code": "7"})
				allocation := map[string]string{"state": "ended", "allocated_cpu": "4", "allocated_memory_bytes": "4096", "allocated_disk_bytes": "8192", "acquired_at": "2026-10-01T01:00:00.000000000Z", "stopped_at": "2026-10-01T02:00:00.000000000Z"}
				check("SELECT body,source_time FROM allocations WHERE object_id=?", "vm", allocation)
				check("SELECT body,source_time FROM objects WHERE object_id=?", "vm", allocation)
				check("SELECT body,source_time FROM objects WHERE object_id=?", "process", map[string]string{"state": "ended", "pid": "123", "parent_object_id": "new-parent", "accounting": "direct"})
				for object, want := range map[string][2]string{"vm": {"owner", "qemu-process-and-threads"}, "process": {"new-parent", "direct"}} {
					var parent, accounting string
					if err := s.db.QueryRow("SELECT parent_object_id,accounting FROM objects WHERE object_id=?", object).Scan(&parent, &accounting); err != nil || parent != want[0] || accounting != want[1] {
						t.Errorf("typed %s: parent=%q accounting=%q err=%v", object, parent, accounting, err)
					}
				}
				var count int
				if err := s.db.QueryRow("SELECT count(*) FROM records").Scan(&count); err != nil || count != 6 {
					t.Fatalf("raw identities changed: %d %v", count, err)
				}
			})
		}
	}
}

func TestProducerRetryKeepsFirstTimestampAndBody(t *testing.T) {
	for _, original := range []string{"malformed legacy timestamp", "2026-01-01T00:00:00Z"} {
		t.Run(original, func(t *testing.T) {
			ctx := context.Background()
			store := fixtureStore(t)
			r := record("gap", map[string]any{"reason": "source_offline"})
			for _, at := range []string{original, unknownSourceTime} {
				r.SourceTime = at
				if err := store.Ingest(ctx, []Record{r}); err != nil {
					t.Fatal(err)
				}
			}
			var count int
			var at string
			want := canonicalTimestamp(original)
			if want == "" {
				want = unknownSourceTime
			}
			if err := store.db.QueryRow("SELECT count(*), min(source_time) FROM records").Scan(&count, &at); err != nil || count != 1 || at != want {
				t.Fatalf("retry count=%d, time=%s, err=%v", count, at, err)
			}
			r.Body["reason"] = "final_tail_missing"
			if err := store.Ingest(ctx, []Record{r}); err != nil {
				t.Fatal(err)
			}
			var reason string
			if err := store.db.QueryRow("SELECT json_extract(body,'$.reason') FROM records WHERE event_id=?", r.EventID).Scan(&reason); err != nil || reason != "source_offline" {
				t.Fatalf("changed retry modified the first row: %q (%v)", reason, err)
			}
		})
	}
}

func TestSpoolRecoveryAcrossCommitAndUnlink(t *testing.T) {
	for _, unlinked := range []bool{false, true} {
		t.Run(fmt.Sprintf("unlinked=%t", unlinked), func(t *testing.T) {
			ctx := context.Background()
			s := fixtureStore(t)
			p := DefaultPolicy()
			if err := s.publishCapturePolicy(context.Background(), p); err != nil {
				t.Fatal(err)
			}
			const runID = "recovery-run"
			first := record("gap", map[string]any{"reason": "source_offline", "agent_run_id": runID})
			appendPython(t, s, []Record{first})
			dir := filepath.Join(s.dir, "spool")
			path := filepath.Join(dir, fixtureSpoolStream(runID)+".open")
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = f.WriteString("{malformed}\n{torn"); err != nil {
				t.Fatal(err)
			}
			f.Close()
			if _, err = s.db.Exec(`CREATE TRIGGER interrupted BEFORE UPDATE ON spool_offsets
				BEGIN SELECT raise(ABORT,'before spool commit'); END`); err != nil {
				t.Fatal(err)
			}
			if err := s.drainSpool(ctx, p); !errors.Is(err, ErrStorage) {
				t.Fatalf("interrupted drain: %v", err)
			}
			assertCount := func(db *Store, count int) {
				t.Helper()
				var n int
				if err := db.db.QueryRow("SELECT count(*) FROM records").Scan(&n); err != nil || n != count {
					t.Fatalf("records = %d, want %d (%v)", n, count, err)
				}
			}
			assertCount(s, 0)
			if _, err := s.db.Exec("DROP TRIGGER interrupted"); err != nil {
				t.Fatal(err)
			}
			sealed, err := filepath.Glob(filepath.Join(dir, "*.sealed"))
			if err != nil || len(sealed) != 1 {
				t.Fatalf("collector did not seal torn segment: %v (%v)", sealed, err)
			}
			file, err := os.Open(sealed[0])
			if err != nil {
				t.Fatal(err)
			}
			id := strings.TrimSuffix(filepath.Base(sealed[0]), ".sealed")
			err = s.drainSegment(ctx, file, id, p)
			file.Close()
			if err != nil {
				t.Fatal(err)
			}
			assertCount(s, 3)
			var recoveryGaps, attributed int
			if err := s.db.QueryRow(`SELECT count(*),sum(agent_run_id<>'') FROM gaps
				WHERE json_extract(body,'$.reason') IN ('spool_invalid_frame','spool_torn_tail')`).
				Scan(&recoveryGaps, &attributed); err != nil || recoveryGaps != 2 || attributed != 2 {
				t.Fatalf("recovery gaps=%d attributed=%d (%v)", recoveryGaps, attributed, err)
			}
			conflict := first
			conflict.Body = map[string]any{"reason": "final_tail_missing", "agent_run_id": runID}
			appendPython(t, s, []Record{first, conflict, record("gap", map[string]any{"reason": "source_offline"})})
			if unlinked {
				if err = os.Remove(sealed[0]); err != nil {
					t.Fatal(err)
				}
			}
			foreign := filepath.Join(dir, fixtureSpoolStream("foreign")+".open")
			testkit.WriteFile(t, foreign, []byte("subyard-spool/99 fixture\n"), 0600)
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			restarted, err := Open(s.dir, DefaultLimits())
			if err != nil {
				t.Fatal(err)
			}
			defer restarted.Close()
			if err = restarted.drainSpool(ctx, p); !errors.Is(err, errInvalidRecord) {
				t.Fatalf("unknown version was not reported: %v", err)
			}
			assertCount(restarted, 4)
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(foreign) {
				t.Fatalf("only foreign spool evidence should remain: %v (%v)", entries, err)
			}
			var checkpoints int
			if err := restarted.db.QueryRow("SELECT count(*) FROM spool_offsets").Scan(&checkpoints); err != nil || checkpoints != 0 {
				t.Fatalf("retired offsets remain: %d (%v)", checkpoints, err)
			}
			if unlinked {
				const producer = `
import sys
sys.path.insert(0, '..')
import records
records.MAX_RECORDS = 0
for _ in range(2):
    assert not records.emit(sys.argv[1], 'run', {'agent_run_id':'quota-lost'})
`
				if output, err := pythonCollectorCommand(t, producer, restarted.dir).CombinedOutput(); err != nil {
					t.Fatalf("write reserved loss marker: %v\n%s", err, output)
				}
				for range 2 {
					if err := restarted.drainSpool(ctx, p); !errors.Is(err, errInvalidRecord) {
						t.Fatalf("marker drain next to foreign stream: %v", err)
					}
				}
				var count, missing int
				if err := restarted.db.QueryRow(`SELECT count(*),sum(json_extract(body,'$.missing')) FROM gaps
					WHERE agent_run_id='quota-lost' AND json_extract(body,'$.reason')='producer_spool_capacity'`).
					Scan(&count, &missing); err != nil || count != 1 || missing != 2 {
					t.Fatalf("marker-only recovery: gaps=%d losses=%d (%v)", count, missing, err)
				}
			}
		})
	}
}

func TestProducerLossLedgers(t *testing.T) {
	ctx := context.Background()
	policy := DefaultPolicy()
	s := fixtureStore(t)
	if err := s.publishCapturePolicy(ctx, policy); err != nil {
		t.Fatal(err)
	}
	const producer = `
import fcntl, sys
from pathlib import Path
sys.path.insert(0, '..')
import records
root = Path(sys.argv[1])
records.LOCK_WAIT = 0
with records.directory_lock(root, fcntl.LOCK_EX):
    assert not records.emit(root, 'run', {'agent_run_id': 'must-not-bind'})
    (root/'spool-loss-lock-contention').rename(root/'temporarily-removed')
    assert not records.emit(root, 'run', {'agent_run_id': 'legacy-fallback'})
    (root/'temporarily-removed').rename(root/'spool-loss-lock-contention')
`
	if out, err := pythonCollectorCommand(t, producer, s.dir).CombinedOutput(); err != nil {
		t.Fatalf("producer: %v\n%s", err, out)
	}
	if err := s.drainSpool(ctx, policy); err != nil {
		t.Fatal(err)
	}
	assertGap := func(reason string, want int) {
		t.Helper()
		var count, missing int
		var run string
		err := s.db.QueryRow(`SELECT count(*), coalesce(sum(json_extract(body,'$.missing')),0), coalesce(max(agent_run_id),'')
			FROM gaps WHERE json_extract(body,'$.reason')=?`, reason).Scan(&count, &missing, &run)
		if err != nil || count != 1 || missing != want || run != "" {
			t.Fatalf("%s: rows=%d missing=%d run=%q err=%v", reason, count, missing, run, err)
		}
	}
	assertGap("producer_spool_lock_contention", 1)
	assertGap("producer_spool_capacity", 1)

	const unavailable = `
import sys
from pathlib import Path
sys.path.insert(0, '..')
import records
for _ in range(int(sys.argv[2])):
    records.note_loss(Path(sys.argv[1]), None, 'producer_spool_unavailable')
`
	if out, err := pythonCollectorCommand(t, unavailable, s.dir, "2").CombinedOutput(); err != nil {
		t.Fatalf("producer: %v\n%s", err, out)
	}
	f, err := os.Open(filepath.Join(s.dir, "spool-loss-unavailable"))
	if err != nil {
		t.Fatal(err)
	}
	marker, err := readLoss(f)
	f.Close()
	if err != nil || marker.Count != 2 {
		t.Fatalf("marker: %+v, %v", marker, err)
	}
	if _, err := s.db.Exec("INSERT INTO spool_offsets VALUES(?,2,0)", "spool-loss-unavailable:"+marker.ID); err != nil {
		t.Fatal(err)
	}
	// An older collector can clean its own loss offsets and retired segments.
	if _, err := s.db.Exec("DELETE FROM spool_offsets WHERE id LIKE 'loss:%'"); err != nil {
		t.Fatal(err)
	}
	if err := s.reclaimOffsets(filepath.Join(s.dir, "spool")); err != nil {
		t.Fatal(err)
	}
	if out, err := pythonCollectorCommand(t, unavailable, s.dir, "1").CombinedOutput(); err != nil {
		t.Fatalf("grow marker: %v\n%s", err, out)
	}
	if err := s.drainSpool(ctx, policy); err != nil {
		t.Fatal(err)
	}
	assertGap("producer_spool_unavailable", 1)
}

func TestLossCheckpointReclaimRequiresEmptyLedgers(t *testing.T) {
	ctx := context.Background()
	policy := DefaultPolicy()
	s := fixtureStore(t)
	if err := s.publishCapturePolicy(ctx, policy); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("INSERT INTO spool_offsets VALUES('loss:stale',1,1)"); err != nil {
		t.Fatal(err)
	}
	assertOffsets := func(want int) {
		t.Helper()
		var count int
		if err := s.db.QueryRow("SELECT count(*) FROM spool_offsets").Scan(&count); err != nil || count != want {
			t.Fatalf("checkpoint rows=%d, want %d: %v", count, want, err)
		}
	}
	name := filepath.Join(s.dir, "spool-loss-unavailable")
	ledger, err := os.OpenFile(name, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	if err = unix.Flock(int(ledger.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if err = s.drainSpool(ctx, policy); err != nil {
		t.Fatal(err)
	}
	assertOffsets(1)
	if err = unix.Flock(int(ledger.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}

	const producer = `
import sys
from pathlib import Path
sys.path.insert(0, '..')
import records
records.note_loss(Path(sys.argv[1]), None, 'producer_spool_unavailable')
`
	if out, err := pythonCollectorCommand(t, producer, s.dir).CombinedOutput(); err != nil {
		t.Fatalf("producer: %v\n%s", err, out)
	}
	if _, err = s.db.Exec(`CREATE TRIGGER interrupt_loss_delete BEFORE DELETE ON spool_offsets
		WHEN OLD.id LIKE 'spool-loss-unavailable:%' BEGIN SELECT RAISE(FAIL,'interrupted checkpoint deletion'); END`); err != nil {
		t.Fatal(err)
	}
	if err = s.drainSpool(ctx, policy); err == nil || !strings.Contains(err.Error(), "interrupted checkpoint deletion") {
		t.Fatalf("expected interruption after clearing the marker: %v", err)
	}
	assertOffsets(2)
	marker, err := readLoss(ledger)
	if err != nil || marker.Count != 0 || marker.Revision != 2 {
		t.Fatalf("marker was not durably cleared: %+v, %v", marker, err)
	}
	var terminal bool
	if err = s.db.QueryRow("SELECT terminal FROM spool_offsets WHERE id LIKE 'spool-loss-unavailable:%'").Scan(&terminal); err != nil || terminal {
		t.Fatalf("new-ledger checkpoint terminal=%t: %v", terminal, err)
	}
	if _, err = s.db.Exec("DROP TRIGGER interrupt_loss_delete"); err != nil {
		t.Fatal(err)
	}
	if err = s.drainSpool(ctx, policy); err != nil {
		t.Fatal(err)
	}
	assertOffsets(0)
	var gaps int
	if err = s.db.QueryRow("SELECT count(*) FROM gaps").Scan(&gaps); err != nil || gaps != 1 {
		t.Fatalf("gap rows=%d: %v", gaps, err)
	}
}

func TestServeDrainsSealedSpoolAndStopsWithDirectoryLocked(t *testing.T) {
	s := fixtureStoreAt(t, testkit.SocketDir(t))
	p := DefaultPolicy()
	if err := s.publishCapturePolicy(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	spool := filepath.Join(s.dir, "spool")
	appendPython(t, s, []Record{record("gap", map[string]any{"reason": "source_offline"})})
	if err := sealSegment(spool, "broker.open"); err != nil {
		t.Fatal(err)
	}
	appendPython(t, s, []Record{record("gap", map[string]any{"agent_run_id": "busy", "reason": "source_offline"})})
	lock, err := lockDirectory(spool, unix.LOCK_EX|unix.LOCK_NB)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	authFile := filepath.Join(testkit.TempDir(t), "auth.token")
	testkit.WriteFile(t, authFile, []byte(strings.Repeat("a", 32)), 0600)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, s, Options{AuthFile: authFile, Receiver: func(ctx context.Context, _ *Store, _ Options, _ *localAuth) error {
			<-ctx.Done()
			return nil
		}})
	}()
	for {
		var count int
		if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM gaps").Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count == 1 {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("collector exited before draining the sealed segment: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(4 * time.Second): // Below the five seconds the server may take to shut down.
		t.Fatal("stalled producer blocked collector shutdown")
	}
	if _, err := os.Stat(filepath.Join(spool, fixtureSpoolStream("busy")+".open")); err != nil {
		t.Fatalf("busy segment was not retained: %v", err)
	}
}
