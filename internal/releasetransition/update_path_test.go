package releasetransition

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/blang/semver/v4"
)

const syntheticUpdatePath = `{
  "schemaVersion": 1,
  "minimumSourceVersion": "0.11.0",
  "boundaries": [
    {"anchor": "0.28.0", "hop": "0.28.1"},
    {"anchor": "0.40.0", "hop": "0.40.2"},
    {"anchor": "0.50.0", "hop": "0.50.0"}
  ]
}`

func TestUpdatePathTableWalksEveryRequiredHop(t *testing.T) {
	table, err := ParseUpdatePathTable([]byte(syntheticUpdatePath))
	if err != nil {
		t.Fatal(err)
	}
	if table.Anchor() != "0.50.0" {
		t.Fatalf("anchor = %s", table.Anchor())
	}
	for _, test := range []struct {
		source, target string
		want           []string
		refusal        string
	}{
		{source: "0.11.0", target: "0.55.0", want: []string{"0.28.1", "0.40.2", "0.50.0"}},
		{source: "0.33.0", target: "0.55.0", want: []string{"0.40.2", "0.50.0"}},
		{source: "0.40.2", target: "0.55.0", want: []string{"0.50.0"}},
		{source: "0.50.0", target: "0.55.0"},
		// A hop equal to the target is the target itself.
		{source: "0.33.0", target: "0.50.0", want: []string{"0.40.2"}},
		{source: "0.10.9", target: "0.55.0", refusal: "predates the supported update path from v0.11.0"},
		{source: "0.33.0", target: "0.45.0", refusal: "hop v0.50.0 is newer than its target v0.45.0"},
	} {
		hops, err := table.Hops(semver.MustParse(test.source), semver.MustParse(test.target))
		if test.refusal != "" {
			if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), test.refusal) {
				t.Fatalf("%s -> %s: refusal = %v", test.source, test.target, err)
			}
			continue
		}
		if err != nil || !slices.Equal(hops, test.want) {
			t.Fatalf("%s -> %s: hops = %q, %v; want %q", test.source, test.target, hops, err, test.want)
		}
	}
}

func TestUpdatePathTableRejectsUnsafeTables(t *testing.T) {
	for name, payload := range map[string]string{
		"schema":            `{"schemaVersion":2,"minimumSourceVersion":"0.11.0","boundaries":[{"anchor":"0.28.0","hop":"0.28.1"}]}`,
		"unknown field":     `{"schemaVersion":1,"minimumSourceVersion":"0.11.0","boundaries":[{"anchor":"0.28.0","hop":"0.28.1","next":"x"}]}`,
		"trailing JSON":     `{"schemaVersion":1,"minimumSourceVersion":"0.11.0","boundaries":[{"anchor":"0.28.0","hop":"0.28.1"}]} {}`,
		"no boundaries":     `{"schemaVersion":1,"minimumSourceVersion":"0.11.0","boundaries":[]}`,
		"prerelease":        `{"schemaVersion":1,"minimumSourceVersion":"0.11.0","boundaries":[{"anchor":"0.28.0","hop":"0.28.1-rc.1"}]}`,
		"noncanonical":      `{"schemaVersion":1,"minimumSourceVersion":"0.11","boundaries":[{"anchor":"0.28.0","hop":"0.28.1"}]}`,
		"hop below anchor":  `{"schemaVersion":1,"minimumSourceVersion":"0.11.0","boundaries":[{"anchor":"0.28.0","hop":"0.27.9"}]}`,
		"anchor at minimum": `{"schemaVersion":1,"minimumSourceVersion":"0.28.0","boundaries":[{"anchor":"0.28.0","hop":"0.28.1"}]}`,
		"anchors descend":   `{"schemaVersion":1,"minimumSourceVersion":"0.11.0","boundaries":[{"anchor":"0.40.0","hop":"0.40.1"},{"anchor":"0.28.0","hop":"0.41.0"}]}`,
		"hops repeat":       `{"schemaVersion":1,"minimumSourceVersion":"0.11.0","boundaries":[{"anchor":"0.28.0","hop":"0.41.0"},{"anchor":"0.40.0","hop":"0.41.0"}]}`,
		"oversized":         `{"schemaVersion":1,"minimumSourceVersion":"0.11.0","boundaries":[]}` + strings.Repeat(" ", MaxUpdatePathBytes),
	} {
		if _, err := ParseUpdatePathTable([]byte(payload)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: accepted or failed without ErrInvalid: %v", name, err)
		}
	}
}

func TestRenderUpdatePath(t *testing.T) {
	if got := RenderUpdatePath([]string{"0.33.0", "0.40.2", "0.55.0"}); got != "v0.33.0 -> v0.40.2 -> v0.55.0, 2 steps" {
		t.Fatalf("rendered %q", got)
	}
	if got := RenderUpdatePath([]string{"0.33.0", "0.55.0"}); got != "v0.33.0 -> v0.55.0, 1 step" {
		t.Fatalf("rendered %q", got)
	}
}
