package settings

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/testkit"
)

func TestTreeRefusesForeignOwner(t *testing.T) {
	path := filepath.Join(testkit.TempDir(t), "config.env")
	testkit.WriteFile(t, path, []byte("value\n"), 0o600)
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateOwnerMode(path, info, false, uint32(os.Getuid()+1)); err == nil ||
		!strings.Contains(err.Error(), "not operator-owned") {
		t.Fatalf("foreign owner error = %v", err)
	}
}
