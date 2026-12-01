package collector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/testkit"

	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
)

// usageTotals is the task report shape: coordinator by session, native
// subagents by agent ID, workers through their parent-session binding.
const usageTotals = `SELECT client||'/'||coalesce(native_agent_id,'main') AS who,count(*) AS requests,
	coalesce(sum(input_tokens),0)+coalesce(sum(input_token_count),0) AS input,
	coalesce(sum(cache_read_tokens),0)+coalesce(sum(cached_token_count),0) AS cached
	FROM model_requests GROUP BY 1 ORDER BY 1`

func usageRows(t *testing.T, s *Store, sql string) []map[string]any {
	t.Helper()
	rows, err := Query(context.Background(), s.db, sql)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func usageSummary(t *testing.T, s *Store) string {
	t.Helper()
	var out []string
	for _, row := range usageRows(t, s, usageTotals) {
		out = append(out, stringValue(row, "who")+":"+numberText(row["requests"])+":"+numberText(row["input"])+":"+numberText(row["cached"]))
	}
	return strings.Join(out, " ")
}

func TestUsageFromNativeLogs(t *testing.T) {
	s := fixtureStore(t)
	captureNativeFixtures(t, s)
	const want = "claude/a1b2c3d4fixture:1:90:0 claude/main:1:1200:800 codex/main:1:1500:1024"
	if got := usageSummary(t, s); got != want {
		t.Fatalf("model request totals = %q, want %q", got, want)
	}
	// Codex counts cached input inside input; tool_token_count is the total.
	codex := usageRows(t, s, "SELECT * FROM model_requests WHERE client='codex'")[0]
	if codex["request_identity"] != "native_log" || codex["tool_token_count"] != int64(1720) || codex["cache_write_token_count"] != int64(0) {
		t.Fatalf("codex request: %v", codex)
	}
	// A reported zero stays zero; an absent counter stays unknown.
	sub := usageRows(t, s, "SELECT * FROM model_requests WHERE native_agent_id IS NOT NULL")[0]
	if sub["cache_read_tokens"] != int64(0) || sub["cache_creation_5m_tokens"] != nil || sub["request_id"] != "req_011CVfixture0002" || sub["request_identity"] != "provider" {
		t.Fatalf("subagent request: %v", sub)
	}
	tools := usageRows(t, s, "SELECT client,tool_use_id,tool_result_size_bytes,output_length FROM tool_outputs ORDER BY client,tool_use_id")
	if len(tools) != 3 || tools[1]["tool_result_size_bytes"] != int64(512) || tools[2]["output_length"] != int64(64) {
		t.Fatalf("tool outputs: %v", tools)
	}
	causes := usageRows(t, s, "SELECT group_concat(cause,' ') AS causes FROM (SELECT cause FROM model_turn_triggers ORDER BY client,source_time)")
	if causes[0]["causes"] != "new_prompt unknown new_prompt" {
		t.Fatalf("turn causes: %v", causes)
	}
	bindings := usageRows(t, s, "SELECT group_concat(json_extract(body,'$.relation'),' ') AS kinds FROM (SELECT body FROM records WHERE kind='relation' AND source_id='"+usageSource+"' ORDER BY event_id)")
	if kinds := stringValue(bindings[0], "kinds"); !strings.Contains(kinds, "subagent") || !strings.Contains(kinds, "child_thread") {
		t.Fatalf("bindings: %v", kinds)
	}
	for _, row := range usageRows(t, s, "SELECT body FROM records WHERE source_id='"+usageSource+"'") {
		if strings.Contains(stringValue(row, "body"), "canary") {
			t.Fatalf("private value in derived row: %v", row)
		}
	}
	// Codex agent responses are logged for their thread IDs; the text is not kept.
	stored, err := s.db.Query("SELECT coalesce(body,''),coalesce(protobuf,x'') FROM records")
	if err != nil {
		t.Fatal(err)
	}
	defer stored.Close()
	for stored.Next() {
		var body string
		var protobuf []byte
		if err = stored.Scan(&body, &protobuf); err != nil {
			t.Fatal(err)
		}
		raw, err := decompressOTLP(protobuf)
		if err != nil || strings.Contains(body+string(raw), "canary-codex-agent-response") {
			t.Fatalf("agent response text stored (%v): %s", err, body)
		}
	}
	var version int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != storeVersion {
		t.Fatalf("store version changed: %d (%v)", version, err)
	}
}

// A re-delivered export and a double replay add raw rows at most, never usage.
func TestUsageRedeliveryAndReplayAddNothing(t *testing.T) {
	ctx := context.Background()
	s := fixtureStore(t)
	captureNativeFixtures(t, s)
	want := usageSummary(t, s)
	captureNativeFixtures(t, s)
	if got := usageSummary(t, s); got != want {
		t.Fatalf("re-delivery changed totals: %q, want %q", got, want)
	}
	var export bytes.Buffer
	if _, err := Export(ctx, s.db, &export, 0, 10000); err != nil {
		t.Fatal(err)
	}
	copy := fixtureStore(t)
	for range 2 {
		if err := copy.Replay(ctx, bytes.NewReader(export.Bytes())); err != nil {
			t.Fatal(err)
		}
	}
	if got := usageSummary(t, copy); got != want {
		t.Fatalf("replay changed totals: %q, want %q", got, want)
	}
}

// A worker that inherited its coordinator's session reports it as a
// resource attribute; the collector records one durable binding.
func TestParentSessionBinding(t *testing.T) {
	s := fixtureStore(t)
	logs := plogotlp.NewExportRequest()
	if err := logs.UnmarshalJSON([]byte(`{"resourceLogs":[{"resource":{"attributes":[{"key":"subyard.parent_session.id","value":{"stringValue":"coordinator-session"}}]},
		"scopeLogs":[{"logRecords":[{"observedTimeUnixNano":"1792800000000000001","attributes":[{"key":"event.name","value":{"stringValue":"codex.sse_event"}},
		{"key":"event.kind","value":{"stringValue":"response.completed"}},{"key":"conversation.id","value":{"stringValue":"worker-thread"}},{"key":"input_token_count","value":{"stringValue":"5"}}]}]}]}]}`)); err != nil {
		t.Fatal(err)
	}
	consumers, err := makeConsumers(s, DefaultPolicy())
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err = consumers.logs.ConsumeLogs(context.Background(), logs.Logs()); err != nil {
			t.Fatal(err)
		}
	}
	rows := usageRows(t, s, `SELECT r.session_id AS worker,json_extract(r.body,'$.parent_session_id') AS parent,sum(m.input_token_count) AS input
		FROM relations r JOIN model_requests m ON m.session_id=r.session_id WHERE json_extract(r.body,'$.relation')='parent_session' GROUP BY 1,2`)
	if len(rows) != 1 || rows[0]["parent"] != "coordinator-session" || rows[0]["input"] != int64(5) {
		t.Fatalf("parent binding: %v", rows)
	}
}

func TestRawOTLPCompressionAndLegacyRows(t *testing.T) {
	ctx := context.Background()
	s := fixtureStore(t)
	captureNativeFixtures(t, s)
	legacy := []byte{0x0a, 0x00}
	if _, err := s.db.Exec(`INSERT INTO records(origin_id,event_id,received_time,source_id,source_version,source_time,kind,encoding,policy_version,redactions,protobuf)
		VALUES(?,'legacy-row',?,'native-otlp',?,'',"otlp/logs","otlp/logs",?,0,?)`, s.origin, spoolTime(), nativeSourceVersion, PolicyVersion, legacy); err != nil {
		t.Fatal(err)
	}
	var stored, raw int64
	if err := s.db.QueryRow("SELECT count(*) FROM records WHERE kind LIKE 'otlp/%' AND substr(protobuf,1,4)=?", zstdMagic).Scan(&stored); err != nil || stored != 4 {
		t.Fatalf("compressed rows: %d (%v)", stored, err)
	}
	var export bytes.Buffer
	if _, err := Export(ctx, s.db, &export, 0, 10000); err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(export.String()) {
		e, err := replayEnvelope([]byte(line))
		if err != nil {
			t.Fatal(err)
		}
		if e.Encoding == "otlp/logs" {
			r := plogotlp.NewExportRequest()
			if e.EventID != "legacy-row" && r.UnmarshalProto(e.Protobuf) != nil {
				t.Fatal("exported raw OTLP is not plain protobuf")
			}
			if e.EventID == "legacy-row" && bytes.Equal(e.Protobuf, legacy) {
				raw++
			}
		}
	}
	if raw != 1 {
		t.Fatal("uncompressed legacy row not readable")
	}
}

// Without partition reserve usage is still recorded, status names the
// cleanup, and a manual prune keeps usage unless asked.
func TestCapacityKeepsUsageAndPruneKeepsUsage(t *testing.T) {
	ctx := context.Background()
	s := fixtureStore(t)
	statfs := partitionSpace
	t.Cleanup(func() { partitionSpace = statfs })
	partitionSpace = func(string) (int64, int64, error) { return 0, 1 << 40, nil }
	logs := plogotlp.NewExportRequest()
	if err := logs.UnmarshalJSON(readFixture(t, "claude-code-2.1.327-logs.json")); err != nil {
		t.Fatal(err)
	}
	consumers, err := makeConsumers(s, DefaultPolicy())
	if err != nil {
		t.Fatal(err)
	}
	if err = consumers.logs.ConsumeLogs(ctx, logs.Logs()); err == nil {
		t.Fatal("raw OTLP accepted without capacity")
	}
	count := func(where string) (n int) {
		if err := s.db.QueryRow("SELECT count(*) FROM records WHERE " + where).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if count("kind LIKE 'otlp/%' OR source_id='collector:otlp-correlation'") != 0 || count("kind='usage'") != 5 {
		t.Fatal("capacity refusal did not keep usage and drop raw OTLP")
	}
	// Lifecycle and resource records keep flowing past the raw limit.
	if err = s.Ingest(ctx, []Record{record("run", map[string]any{"agent_run_id": "past-budget"}),
		record("sample", map[string]any{"object_id": "scope-1", "cpu_ns": 1})}); err != nil {
		t.Fatalf("lifecycle refused without raw capacity: %v", err)
	}
	stats, err := Stats(ctx, s.db)
	if err != nil {
		t.Fatal(err)
	}
	addStorageWarning(stats, s.dir)
	binary, _ := os.Executable()
	if want := binary + " prune --data-dir " + s.dir + " --older-than 60d"; !strings.HasSuffix(stats["warnings"].([]string)[0], want) {
		t.Fatalf("status names no runnable cleanup: %v, want %q", stats["warnings"], want)
	}
	marker := filepath.Join(s.dir, RawRefusedMarker)
	if info, err := os.Lstat(marker); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("refusal marker: %v %v", info, err)
	}
	// A prune that frees enough space clears the warning before the next commit.
	partitionSpace = statfs
	if _, err = s.Prune(time.Now().Add(-60*24*time.Hour), false); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Lstat(marker); !os.IsNotExist(err) {
		t.Fatalf("prune kept the refusal marker: %v", err)
	}
	if err = consumers.logs.ConsumeLogs(ctx, logs.Logs()); err != nil {
		t.Fatal(err)
	}
	if count("kind LIKE 'otlp/%'") != 1 {
		t.Fatal("raw capacity did not resume")
	}
	stats, _ = Stats(ctx, s.db)
	if addStorageWarning(stats, s.dir); stats["warnings"] != nil {
		t.Fatalf("warning after capacity resumed: %v", stats)
	}
	if _, err = s.db.Exec("UPDATE records SET received_time='2000-01-01T00:00:00.000000000Z'"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Prune(time.Now().Add(-60*24*time.Hour), false); err != nil {
		t.Fatal(err)
	}
	if count("kind LIKE 'otlp/%' OR kind IN ('session','sample')") != 0 || count("source_id='"+usageSource+"'") != 6 || count("kind='run'") != 1 {
		t.Fatal("prune removed usage or kept raw OTLP")
	}
	if _, err = s.Prune(time.Now().Add(-60*24*time.Hour), true); err != nil || count("source_id='"+usageSource+"'") != 0 {
		t.Fatalf("explicit usage prune kept usage (%v)", err)
	}
}

// A store that filled the former hard database bound accepts data once
// reopened.
func TestFullStoreResumesWithLargerBudget(t *testing.T) {
	ctx := context.Background()
	s := fixtureStore(t)
	if _, err := s.db.Exec("PRAGMA max_page_count=1"); err != nil {
		t.Fatal(err)
	}
	var batch []Record
	for range 2000 {
		batch = append(batch, record("gap", map[string]any{"reason": "source_offline"}))
	}
	if err := s.Ingest(ctx, batch); !errors.Is(err, ErrStorage) {
		t.Fatalf("full store accepted data: %v", err)
	}
	dir := s.dir
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.Ingest(ctx, []Record{record("gap", map[string]any{"reason": "source_offline"})}); err != nil {
		t.Fatal(err)
	}
}

// The budget is soft: a store above a lowered budget still opens and keeps
// accepting every record kind, including raw OTLP.
func TestStoreAboveBudgetOpens(t *testing.T) {
	ctx := context.Background()
	s := fixtureStore(t)
	captureNativeFixtures(t, s)
	var batch []Record
	for range 2000 {
		batch = append(batch, record("gap", map[string]any{"reason": "source_offline"}))
	}
	if err := s.Ingest(ctx, batch); err != nil {
		t.Fatal(err)
	}
	dir := s.dir
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	limits := DefaultLimits()
	limits.DiskBytes = 1 << 20
	s, err := Open(dir, limits)
	if err != nil {
		t.Fatalf("store above a lowered budget did not open: %v", err)
	}
	defer s.Close()
	if err = s.Ingest(ctx, []Record{record("run", map[string]any{"agent_run_id": "after-lowering"})}); err != nil {
		t.Fatal(err)
	}
	before := usageSummary(t, s)
	consumers, err := makeConsumers(s, DefaultPolicy())
	if err != nil {
		t.Fatal(err)
	}
	logs := plogotlp.NewExportRequest()
	if err = logs.UnmarshalJSON([]byte(`{"resourceLogs":[{"scopeLogs":[{"logRecords":[{"observedTimeUnixNano":"1792800000000000009","attributes":[{"key":"event.name","value":{"stringValue":"codex.sse_event"}},
		{"key":"event.kind","value":{"stringValue":"response.completed"}},{"key":"conversation.id","value":{"stringValue":"late-thread"}},{"key":"input_token_count","value":{"stringValue":"7"}}]}]}]}]}`)); err != nil {
		t.Fatal(err)
	}
	if err = consumers.logs.ConsumeLogs(ctx, logs.Logs()); err != nil {
		t.Fatalf("raw OTLP refused above budget: %v", err)
	}
	if after := usageSummary(t, s); after == before {
		t.Fatal("usage above budget was not recorded")
	}
	// Every record is recent, so the budget prune keeps them and warns.
	waitBudgetPrune(t, s)
	stats, err := Stats(ctx, s.db)
	if err != nil {
		t.Fatal(err)
	}
	if addStorageWarning(stats, s.dir); stats["over_budget_since"] == nil || len(stats["warnings"].([]string)) != 1 ||
		!strings.Contains(stats["warnings"].([]string)[0], "TELEMETRY_DISK_BUDGET") {
		t.Fatalf("over-budget store without warning: %v", stats)
	}
}

// Filtered-event markers are kept until a prune removes records of their age.
func TestFilteredMarkersFollowPrune(t *testing.T) {
	s := fixtureStore(t)
	for _, id := range []string{"old", "new"} {
		tx, err := s.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err = s.putRecord(tx, Envelope{OriginID: s.origin, EventID: id, filtered: true}); err != nil {
			t.Fatal(err)
		}
		if err = tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec("UPDATE filtered_events SET expires_at='2000-01-01T00:00:00.000000000Z' WHERE event_id='old'"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Prune(time.Now().Add(-60*24*time.Hour), false); err != nil {
		t.Fatal(err)
	}
	rows := usageRows(t, s, "SELECT group_concat(event_id) AS ids FROM filtered_events")
	if rows[0]["ids"] != "new" {
		t.Fatalf("markers after prune: %v", rows)
	}
}

// prune asks a running collector over its control socket and falls back to
// the store when the collector is stopped.
func TestPruneCommand(t *testing.T) {
	ctx := context.Background()
	s := fixtureStoreAt(t, testkit.SocketDir(t))
	captureNativeFixtures(t, s)
	if _, err := s.db.Exec("UPDATE records SET received_time='2000-01-01T00:00:00.000000000Z'"); err != nil {
		t.Fatal(err)
	}
	dir := s.dir
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (int64, error) {
		var out bytes.Buffer
		age, usage := args[0], len(args) > 1
		if err := runPrune(ctx, &out, dir, age, usage, DefaultDiskBytes); err != nil {
			return 0, err
		}
		var result struct {
			Removed int64 `json:"removed_records"`
		}
		return result.Removed, json.Unmarshal(out.Bytes(), &result)
	}
	if _, err := run("0d"); err == nil {
		t.Fatal("zero age accepted")
	}
	// Stopped collector: the command opens the store itself.
	if n, err := run("60d"); err != nil || n == 0 {
		t.Fatalf("stopped prune: %d (%v)", n, err)
	}
	s, err := Open(dir, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	if rows := usageRows(t, s, "SELECT count(*) AS n FROM records WHERE source_id='"+usageSource+"'"); rows[0]["n"] == int64(0) {
		t.Fatal("prune removed usage without --include-usage")
	}
	// Running collector: it holds the store lock, so only the control socket works.
	authFile := filepath.Join(testkit.TempDir(t), "auth.token")
	testkit.WriteFile(t, authFile, []byte(strings.Repeat("a", 32)), 0600)
	serveCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Serve(serveCtx, s, Options{AuthFile: authFile, Receiver: func(ctx context.Context, _ *Store, _ Options, _ *localAuth) error {
			<-ctx.Done()
			return nil
		}})
	}()
	for {
		if _, err := os.Stat(filepath.Join(dir, "control.sock")); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n, err := run("1ns", "--include-usage"); err != nil || n == 0 {
		t.Fatalf("control prune: %d (%v)", n, err)
	}
	if rows := usageRows(t, s, "SELECT count(*) AS n FROM records WHERE source_id='"+usageSource+"'"); rows[0]["n"] != int64(0) {
		t.Fatal("--include-usage kept usage")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	s.Close()
}

// Producers cannot claim collector-derived sources, so a frame never carries
// data refused for space.
func TestProducerCannotUseCollectorSources(t *testing.T) {
	s := fixtureStore(t)
	for _, source := range []string{usageSource, "collector:otlp-correlation"} {
		r := record("run", map[string]any{"agent_run_id": "claimed"})
		r.SourceID = source
		if err := s.Ingest(context.Background(), []Record{r}); !errors.Is(err, errInvalidRecord) {
			t.Fatalf("%s accepted from a producer: %v", source, err)
		}
	}
}
