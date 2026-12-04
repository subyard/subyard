package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Subyard/Subyard/internal/testkit"
)

func identityFixture(t *testing.T, yards map[string]string) string {
	t.Helper()
	home := testkit.TempDir(t)
	for name, content := range yards {
		directory := filepath.Join(home, "yards", name)
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, filepath.Join(directory, "config.env"), []byte(content), 0o600)
	}
	return home
}

func TestEnsureYardIdentityMintsOnceAndOnlyForLocalYards(t *testing.T) {
	home := identityFixture(t, map[string]string{
		"work":   "SSH_PORT=2223\n",
		"remote": "ACCESS_KIND=remote\nOWNER_ENDPOINT=dev@owner\nOWNER_YARD_NAME=work\n",
	})
	first, err := EnsureYardIdentity(home, "work")
	if err != nil || first == nil || !LooksLikeYardID(first.ID) {
		t.Fatalf("first mint = %+v, %v", first, err)
	}
	second, err := EnsureYardIdentity(home, "work")
	if err != nil || second == nil || second.ID != first.ID {
		t.Fatalf("second mint = %+v, %v; want the first record", second, err)
	}
	info, err := os.Stat(YardIdentityPath(home, "work"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("identity mode = %v, %v", info, err)
	}
	// A remote alias, an unknown yard, a yard only in the synced Git source
	// and a default yard without yards/default stay unwritten.
	synced := filepath.Join(home, GitSettingsRelativePath, "yards", "synced")
	if err := os.MkdirAll(synced, 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(synced, "config.env"), []byte("DEV_UID=2234\n"), 0o600)
	for _, name := range []string{"remote", "absent", "synced", "default"} {
		if identity, err := EnsureYardIdentity(home, name); err != nil || identity != nil {
			t.Fatalf("%s: minted %+v, %v", name, identity, err)
		}
		if _, err := os.Lstat(YardIdentityPath(home, name)); !os.IsNotExist(err) {
			t.Fatalf("%s: identity written: %v", name, err)
		}
	}
}

func TestYardIdentityDecodingIsStrict(t *testing.T) {
	for name, payload := range map[string]string{
		"unknown field": `{"schema":1,"id":"0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b","extra":true}`,
		"bad id":        `{"schema":1,"id":"work"}`,
		"bad schema":    `{"schema":2,"id":"0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"}`,
		"trailing data": `{"schema":1,"id":"0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"} {}`,
	} {
		if _, err := DecodeYardIdentity([]byte(payload)); err == nil {
			t.Errorf("%s: decoded", name)
		}
	}
	if _, err := DecodeYardIdentity([]byte(`{"schema":1,"id":"0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"}`)); err != nil {
		t.Fatal(err)
	}
}
