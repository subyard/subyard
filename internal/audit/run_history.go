package audit

import (
	"bytes"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

const (
	RunHistorySchema    = "yard.run-output.v1"
	RunHistoryRetention = 10
	// MaxRunOutput bounds the kept output of one run, which is its end.
	MaxRunOutput = 512 << 10
	// JSON may escape a character of the output as six.
	maxRunRecordBytes = 6*MaxRunOutput + 4<<10
)

// RunRecord is one `yard init` or `yard provision` on this owner that failed or was
// interrupted. Unlike the other histories it holds what the run printed, third-party
// installers included, so it may hold a secret and never leaves this owner.
type RunRecord struct {
	SchemaVersion string    `json:"schema"`
	RunID         string    `json:"runId"`
	Yard          string    `json:"yard"`
	Command       string    `json:"command"`
	Status        string    `json:"status"`
	StartedAt     time.Time `json:"startedAt"`
	// Truncated means that the beginning of the output was dropped.
	Truncated bool   `json:"truncated,omitempty"`
	Output    string `json:"output"`
}

// RunHistory keeps the newest runs under logs/runs of the Subyard data home.
type RunHistory SetupHistory

// Write records a run with the end of its output and returns its ID.
func (history RunHistory) Write(record RunRecord, output []byte) (string, error) {
	id, err := newUpdateAttemptID()
	if err != nil {
		return "", err
	}
	if _, whole, found := bytes.Cut(output, []byte("\n")); record.Truncated && found {
		output = whole // The rest of a line may be the rest of a credential.
	}
	record.SchemaVersion, record.RunID, record.Output = RunHistorySchema, "run-"+id[len("attempt-"):], printedText(output)
	if !validRunRecord(record) {
		return "", errors.New("run history record is invalid")
	}
	return record.RunID, history.store().write(record)
}

// Read returns the newest runs first, at most limit of them.
func (history RunHistory) Read(limit int) ([]RunRecord, error) {
	return history.store().read(limit)
}

func (history RunHistory) store() attemptStore[RunRecord] {
	return attemptStore[RunRecord]{
		home: history.Home, beforeWrite: history.BeforeWrite, label: "run history",
		directory: "runs", lock: ".runs.lock", temp: ".run-*.tmp",
		retention: RunHistoryRetention, maxBytes: maxRunRecordBytes,
		identity: func(record RunRecord) (string, time.Time) { return record.RunID, record.StartedAt },
		valid:    validRunRecord,
		group:    func(record RunRecord) string { return record.Yard },
	}
}

func validRunRecord(record RunRecord) bool {
	return record.SchemaVersion == RunHistorySchema && safeHistoryID(record.RunID) &&
		safeSetupYard(record.Yard) && safeHistoryToken(record.Command) && !record.StartedAt.IsZero() &&
		slices.Contains([]string{"failure", "interrupted"}, record.Status)
}

var terminalSequence = regexp.MustCompile(`\x1b(\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b\n]*(\x07|\x1b\\)?|[ -/]*[0-~])`)

// printedText is what stays readable of terminal output: the last state of a line
// that was redrawn, without control sequences and credentials in URLs.
func printedText(output []byte) string {
	lines := strings.Split(terminalSequence.ReplaceAllString(strings.ToValidUTF8(string(output), "?"), ""), "\n")
	for index, line := range lines {
		line = strings.TrimRight(line, "\r")
		line = line[strings.LastIndexByte(line, '\r')+1:]
		line = strings.Map(func(character rune) rune {
			if character != '\t' && !unicode.IsPrint(character) {
				return -1
			}
			return character
		}, line)
		line = credentialURL.ReplaceAllString(line, `${1}${2}***@`)
		lines[index] = urlQueryValue.ReplaceAllString(line, `${1}***`)
	}
	return strings.Join(lines, "\n")
}
