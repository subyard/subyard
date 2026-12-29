package githubbroker

import (
	"bytes"
	"strings"
	"testing"
)

func TestGitRemoteOptions(t *testing.T) {
	t.Setenv(runContext, "")
	var output, diagnostics bytes.Buffer
	input := strings.NewReader("option object-format\noption from-promisor 1\noption refetch true\noption push-option \"\"\n" +
		"option future-bool\noption future-option \"not-valid\noption depth bad\n\n")
	if code := RunGitRemote(t.Context(), []string{"origin", "git@github.com:owner/repo.git"}, input, &output, &diagnostics); code != 0 {
		t.Fatalf("exit %d: %s", code, &diagnostics)
	}
	if want := "ok\nok\nok\nok\nunsupported\nunsupported\nerror invalid depth\n"; output.String() != want {
		t.Errorf("replies = %q, want %q", &output, want)
	}
	if want := "subyard-github: depth: invalid depth\n"; diagnostics.String() != want {
		t.Errorf("diagnostics = %q, want %q", &diagnostics, want)
	}
}

func TestNativeGitObjectFormat(t *testing.T) {
	for _, test := range []struct{ advertisement, format string }{
		{`000000 capabilities^{}\0object-format=sha256 agent=git`, "sha256"},
		{`000000 capabilities^{}\0agent=git`, "sha1"},
		{"0000", "sha1"},
	} {
		trace := strings.NewReader("packet: ls-remote< " + test.advertisement + "\n")
		if got := nativeObjectFormat(trace); got != test.format {
			t.Errorf("format for %q = %q, want %q", test.advertisement, got, test.format)
		}
	}
}
