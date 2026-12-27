package audit

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/testkit"
)

func TestRunHistoryKeepsTheReadableOutputOfAFailure(t *testing.T) {
	home := testkit.TempDir(t)
	history := RunHistory{Home: home}
	record, err := history.Begin("op-run", "default", "init")
	if err != nil {
		t.Fatal(err)
	}
	// A process killed here leaves the run unfinished, not absent.
	if records, err := history.Read(1); err != nil || len(records) != 1 || records[0].Status != "unfinished" {
		t.Fatalf("records=%#v err=%v", records, err)
	}
	output := "cret@example.invalid/cut\n\x1b[32m[ .. ]\x1b[0m image\r\nget 10%\rget 100%\r\n\x1b]0;title\x07# step <1>\n" +
		"fetch https://user:sentinel@example.invalid/a?token=sentinel\n"
	if err := history.Finish(record, "failure", []byte(output), true); err != nil {
		t.Fatal(err)
	}
	records, err := history.Read(10)
	if err != nil || len(records) != 1 || !records[0].Truncated || records[0].FinishedAt.IsZero() ||
		records[0].Output != "[ .. ] image\nget 100%\n# step <1>\nfetch https://user:***@example.invalid/a?token=***\n" {
		t.Fatalf("records=%#v err=%v", records, err)
	}
	directory := filepath.Join(home, "logs", "runs")
	for path, mode := range map[string]os.FileMode{directory: 0o700, filepath.Join(directory, record.RunID+".json"): 0o600} {
		if info, err := os.Lstat(path); err != nil || info.Mode().Perm() != mode {
			t.Errorf("%s: %v %v", path, info, err)
		}
	}
	// The largest output fits even if JSON escapes every character of it.
	if err := history.Finish(record, "failure", []byte(strings.Repeat("<", MaxRunOutput)), true); err != nil {
		t.Fatal(err)
	}
}

func TestRunHistoryIsBoundedPerYardAndSuccessEvictsNoFailure(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	history := RunHistory{Home: testkit.TempDir(t), Now: func() time.Time { now = now.Add(time.Second); return now }}
	run := func(operation, yard, status string) {
		t.Helper()
		record, err := history.Begin(operation, yard, "provision")
		if err == nil {
			err = history.Finish(record, status, []byte("text\n"), false)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	run("other", "work", "failure")
	for index := range RunHistoryRetention + 2 {
		run(fmt.Sprintf("failure-%d", index), "default", "failure")
	}
	for range RunHistoryRetention + 2 {
		run("success", "default", "success")
	}
	records, err := history.Read(100)
	if err != nil {
		t.Fatal(err)
	}
	kept := map[string]int{}
	for _, record := range records {
		kept[record.Yard+" "+record.Status]++
		if (record.Output == "") != (record.Status == "success") || record.OperationID == "failure-1" {
			t.Errorf("record=%#v", record)
		}
	}
	if len(kept) != 3 || kept["work failure"] != 1 || kept["default failure"] != RunHistoryRetention || kept["default success"] != RunHistoryRetention {
		t.Fatalf("kept=%v", kept)
	}
}
