package guestconfig

import (
	"bytes"
	"errors"
	"fmt"
	"github.com/Subyard/Subyard/internal/domain"
	"strings"
	"testing"
)

// A refusal report carries each file's destination and state; the
// decoded refusal renders as the writer's. Anything else relays nothing.
func TestRefusalReportRoundTripsOnlyTheClosedVocabulary(t *testing.T) {
	files := []File{
		{Label: "private-label", Destination: "/home/dev/.config/agent.md", Token: TokenUnreadable},
		{Destination: "/home/dev/.config/a.json", Token: PayloadToken([]byte("x")), Problem: ProblemChanged},
		{Destination: "/home/dev/.config/b.json", Problem: ProblemUnownedInvalid},
		{Destination: "/home/dev/.config/c.toml", Problem: ProblemUnassessed},
	}
	written := domain.CollectRefusals(Refusals("named", files)...)
	payload := EncodeRefusals(written)
	if !bytes.Contains(payload, []byte(`{"destination":"/home/dev/.config/b.json","state":"unowned-invalid"}`)) || bytes.Contains(payload, []byte("private-label")) {
		t.Fatalf("report %s", payload)
	}
	if relayed := domain.CollectRefusals(DecodeRefusals("named", payload)...); relayed == nil || relayed.Error() != written.Error() {
		t.Fatalf("relayed %v, written %v", relayed, written)
	}
	for _, state := range []string{"unreadable", "changed", "unowned-invalid", "unassessed"} {
		single := []byte(`{"files":[{"destination":"/home/dev/a","state":"` + state + `"}]}`)
		if relayed := DecodeRefusals("named", single); len(relayed) != 1 || relayed[0].(FileRefusal).File.State() != state {
			t.Fatalf("%s relayed as %v", state, relayed)
		}
	}
	// Only a failure that consists of file refusals has a report.
	for _, failure := range []error{nil, errors.New("apply agent: failed"), domain.CollectRefusals(FileRefusal{Yard: "named", File: files[0]}, errors.New("other")), fmt.Errorf("wrapped: %w", FileRefusal{Yard: "named", File: files[0]})} {
		if payload := EncodeRefusals(failure); payload != nil {
			t.Fatalf("report %s for %v", payload, failure)
		}
	}
	for name, payload := range map[string]string{
		"empty":             ``,
		"no files":          `{"files":[]}`,
		"unknown state":     `{"files":[{"destination":"/home/dev/a","state":"drift"}]}`,
		"unknown field":     `{"files":[{"destination":"/home/dev/a","state":"changed","message":"guest text"}]}`,
		"outside the home":  `{"files":[{"destination":"/etc/passwd","state":"changed"}]}`,
		"unclean path":      `{"files":[{"destination":"/home/dev/../root/a","state":"changed"}]}`,
		"trailing value":    `{"files":[]} {}`,
		"garbage":           `not json`,
		"oversized":         `{"files":[` + strings.Repeat(`{"destination":"/home/dev/a","state":"changed"},`, MaxRefusalReport/40) + `{"destination":"/home/dev/a","state":"changed"}]}`,
		"one invalid entry": `{"files":[{"destination":"/home/dev/a","state":"changed"},{"destination":"/home/dev/b","state":"other"}]}`,
	} {
		if relayed := DecodeRefusals("named", []byte(payload)); len(relayed) != 0 {
			t.Fatalf("%s relayed %v", name, relayed)
		}
	}
}
