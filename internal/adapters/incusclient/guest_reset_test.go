package incusclient

import (
	"strings"
	"testing"
)

// A QMP log longer than the limit keeps its end from a line start, where a lost reboot shows.
func TestReadTailKeepsTheLogEndFromALineStart(t *testing.T) {
	for _, test := range []struct {
		name, log, want string
		truncated       bool
	}{
		{name: "short", log: "a\nb\n", want: "a\nb\n"},
		{name: "long", log: strings.Repeat("command line\n", 20000) + "last\n", want: "last\n", truncated: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			tail, truncated, err := readTail(strings.NewReader(test.log), 64<<10+3)
			if err != nil || truncated != test.truncated || !strings.HasSuffix(tail, test.want) || len(tail) > 64<<10+3 ||
				len(test.log) > 64<<10+3 && !strings.HasPrefix(tail, "command line\n") {
				t.Fatalf("tail of %d bytes = %d bytes, %v", len(test.log), len(tail), err)
			}
		})
	}
}
