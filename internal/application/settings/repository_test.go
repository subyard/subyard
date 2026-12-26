package settings

import (
	"testing"
)

func TestConfigGitStatusParsingAndURLRedaction(t *testing.T) {
	state := GitState{}
	parseGitPorcelain(&state, []byte(
		"M  hosts/owner/config.env\x00"+
			" M shared/config.env\x00"+
			"?? scratch\x00"+
			"UU hosts/owner/conflict\x00",
	))
	if state.Worktree != "conflicted" || state.Staged != 2 ||
		state.Unstaged != 2 || state.Untracked != 1 || state.Conflicts != 1 {
		t.Fatalf("parsed Git state: %#v", state)
	}
	for input, expected := range map[string]string{
		"https://user:secret@example.invalid/private.git?token=secret#fragment": "https://example.invalid/private.git",
		"ssh://git@example.invalid/private.git":                                 "ssh://git@example.invalid/private.git",
		"git@example.invalid:private/config.git":                                "git@example.invalid:private/config.git",
	} {
		if actual := sanitizeGitURL(input); actual != expected {
			t.Fatalf("sanitize %q = %q, want %q", input, actual, expected)
		}
	}
}
