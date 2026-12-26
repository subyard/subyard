package settings

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Subyard/Subyard/internal/testkit"
)

func TestHardenCandidateReplacesHardLinkedFile(t *testing.T) {
	root := testkit.TempDir(t)
	path := filepath.Join(root, "config.env")
	testkit.WriteFile(t, path, []byte("A=1\n"), 0o664)
	outside := filepath.Join(testkit.TempDir(t), "linked")
	if err := os.Link(path, outside); err != nil {
		t.Fatal(err)
	}
	if err := hardenCandidate(root); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o644 {
		t.Fatalf("candidate metadata: %v %v", info, err)
	}
	other, err := os.Stat(outside)
	if err != nil || os.SameFile(info, other) {
		t.Fatalf("hard link not broken: %v", err)
	}
	if content, _ := os.ReadFile(path); string(content) != "A=1\n" {
		t.Fatalf("candidate content %q", content)
	}
}
