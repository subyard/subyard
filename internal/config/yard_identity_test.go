package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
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

func TestEnsureYardIdentityMintsOnceAndKeepsTheRecord(t *testing.T) {
	home := identityFixture(t, map[string]string{"work": "SSH_PORT=2223\n"})
	first, created, err := EnsureYardIdentity(home, "work")
	if err != nil || !created || !LooksLikeYardID(first.ID) {
		t.Fatalf("first mint = %+v, %v, %v", first, created, err)
	}
	second, created, err := EnsureYardIdentity(home, "work")
	if err != nil || created || second.ID != first.ID {
		t.Fatalf("second mint = %+v, %v, %v; want the first record", second, created, err)
	}
	info, err := os.Stat(YardIdentityPath(home, "work"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("identity mode = %v, %v", info, err)
	}
}

func TestYardIdentityDecodingIsStrict(t *testing.T) {
	for name, payload := range map[string]string{
		"unknown field":    `{"schema":1,"id":"0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b","extra":true}`,
		"bad id":           `{"schema":1,"id":"work"}`,
		"bad schema":       `{"schema":2,"id":"0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"}`,
		"own former name":  `{"schema":1,"id":"0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b","formerNames":["work"]}`,
		"duplicate former": `{"schema":1,"id":"0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b","formerNames":["old","old"]}`,
		"trailing data":    `{"schema":1,"id":"0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"} {}`,
	} {
		if _, err := DecodeYardIdentity("work", []byte(payload)); err == nil {
			t.Errorf("%s: decoded", name)
		}
	}
	identity, err := DecodeYardIdentity("work", []byte(`{"schema":1,"id":"0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b","formerNames":["old"]}`))
	if err != nil || identity.FormerNames[0] != "old" {
		t.Fatalf("valid record = %+v, %v", identity, err)
	}
}

func TestResolveYardSelectorMapsIDsToCurrentNames(t *testing.T) {
	home := identityFixture(t, map[string]string{"work": "", "play": ""})
	work, _, err := EnsureYardIdentity(home, "work")
	if err != nil {
		t.Fatal(err)
	}
	if name, err := ResolveYardSelector(home, work.ID); err != nil || name != "work" {
		t.Fatalf("resolve ID = %q, %v", name, err)
	}
	if name, err := ResolveYardSelector(home, "play"); err != nil || name != "play" {
		t.Fatalf("resolve name = %q, %v", name, err)
	}
	if _, err := ResolveYardSelector(home, "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"); !errors.Is(err, ErrUnknownYardID) {
		t.Fatalf("unknown ID error = %v", err)
	}
	payload, err := os.ReadFile(YardIdentityPath(home, "work"))
	if err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, YardIdentityPath(home, "play"), payload, 0o600)
	if _, err := ResolveYardSelector(home, work.ID); err == nil || !strings.Contains(err.Error(), "share ID") {
		t.Fatalf("duplicate ID error = %v", err)
	}
}

func TestValidateNewYardNameRefusesIDShapedNames(t *testing.T) {
	if err := ValidateNewYardName("0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"); err == nil {
		t.Fatal("ID-shaped yard name was accepted")
	}
	if err := ValidateNewYardName("vpn"); err != nil {
		t.Fatal(err)
	}
	if err := ValidateNewYardName("Bad"); err == nil {
		t.Fatal("unsafe yard name was accepted")
	}
}

func TestMissingYardIdentitiesSkipsRemoteAliasesAndMintedYards(t *testing.T) {
	home := identityFixture(t, map[string]string{
		"work":   "SSH_PORT=2223\n",
		"done":   "SSH_PORT=2224\n",
		"remote": "ACCESS_KIND=remote\nOWNER_ENDPOINT=dev@owner\nOWNER_YARD_NAME=work\n",
	})
	if _, _, err := EnsureYardIdentity(home, "done"); err != nil {
		t.Fatal(err)
	}
	missing, err := MissingYardIdentities(home)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(missing, ",") != "default,work" {
		t.Fatalf("missing = %v, want default and work", missing)
	}
}

// The default yard exists through its own settings or the SSH snippet its init
// writes; named yards and host-wide settings alone do not define it.
func TestDefaultYardDefinedNeedsEvidenceOfTheDefaultYard(t *testing.T) {
	home := identityFixture(t, map[string]string{"hermes": "SSH_PORT=35001\n"})
	testkit.WriteFile(t, filepath.Join(home, "config.env"), []byte("STORAGE_PATH=/srv/pool\n"), 0o600)
	operator := testkit.TempDir(t)
	if defined, err := DefaultYardDefined(home, operator); err != nil || defined {
		t.Fatalf("named yards and host settings only: %v, %v", defined, err)
	}
	if err := BackfillYardIdentities(home, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(home, "yards", "default")); !os.IsNotExist(err) {
		t.Fatalf("backfill wrote an undefined default yard: %v", err)
	}
	for _, path := range []string{"yards/default.env", "yards/default/config.env", "operator/.ssh/subyard.config"} {
		root := testkit.TempDir(t)
		home, operator := filepath.Join(root, "config"), filepath.Join(root, "operator")
		target := filepath.Join(home, path)
		if strings.HasPrefix(path, "operator/") {
			target = filepath.Join(root, path)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, target, []byte("SSH_PORT=2222\n"), 0o600)
		if defined, err := DefaultYardDefined(home, operator); err != nil || !defined {
			t.Fatalf("%s: %v, %v", path, defined, err)
		}
	}
}
