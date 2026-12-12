package networkruntime

import (
	"path/filepath"
	"testing"

	"github.com/Subyard/Subyard/internal/testkit"
)

func TestUFWActiveReadsTheEnabledSetting(t *testing.T) {
	directory := testkit.TempDir(t)
	for content, want := range map[string]bool{
		"# comment\nENABLED=yes\nLOGLEVEL=low\n": true,
		"ENABLED=no\n":                           false,
		"ENABLED=\"yes\"\n":                      true,
		"":                                       false,
	} {
		path := filepath.Join(directory, "ufw.conf")
		testkit.WriteFile(t, path, []byte(content), 0o644)
		if got := ufwActiveAt(path); got != want {
			t.Errorf("%q: active=%t, want %t", content, got, want)
		}
	}
	if ufwActiveAt(filepath.Join(directory, "absent")) {
		t.Error("a host without UFW is active")
	}
}
