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
	record := RunRecord{Yard: "default", Command: "init", Status: "failure", StartedAt: time.Now(), Truncated: true}
	output := "cret@example.invalid/cut\n\x1b[32m[ .. ]\x1b[0m image\r\nget 10%\rget 100%\r\n\x1b]0;title\x07# step <1>\n" +
		"fetch https://user:sentinel@example.invalid/a?token=sentinel\n"
	run, err := history.Write(record, []byte(output))
	if err != nil {
		t.Fatal(err)
	}
	records, err := history.Read(10)
	if err != nil || len(records) != 1 || !records[0].Truncated ||
		records[0].Output != "[ .. ] image\nget 100%\n# step <1>\nfetch https://user:***@example.invalid/a?token=***\n" {
		t.Fatalf("records=%#v err=%v", records, err)
	}
	directory := filepath.Join(home, "logs", "runs")
	for path, mode := range map[string]os.FileMode{directory: 0o700, filepath.Join(directory, run+".json"): 0o600} {
		if info, err := os.Lstat(path); err != nil || info.Mode().Perm() != mode {
			t.Errorf("%s: %v %v", path, info, err)
		}
	}
	// The largest output fits even if JSON escapes every character of it.
	if _, err := history.Write(record, []byte(strings.Repeat("<", MaxRunOutput))); err != nil {
		t.Fatal(err)
	}
}

func TestRunHistoryIsBoundedPerYard(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	history := RunHistory{Home: testkit.TempDir(t)}
	for index := range RunHistoryRetention + 3 {
		yard := "default"
		if index == 0 {
			yard = "work"
		}
		record := RunRecord{Yard: yard, Command: "provision", Status: "failure", StartedAt: now.Add(time.Duration(index) * time.Second)}
		if _, err := history.Write(record, fmt.Appendf(nil, "%d", index)); err != nil {
			t.Fatal(err)
		}
	}
	records, err := history.Read(100)
	if err != nil || len(records) != RunHistoryRetention+1 || records[0].Output != fmt.Sprint(RunHistoryRetention+2) ||
		records[RunHistoryRetention-1].Output != "3" || records[RunHistoryRetention].Yard != "work" {
		t.Fatalf("records=%#v err=%v", records, err)
	}
}
