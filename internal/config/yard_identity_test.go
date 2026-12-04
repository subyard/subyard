package config

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/testkit"
)

const (
	testYardID      = "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"
	otherTestYardID = "1c9d8e7f-2a3b-4c5d-8e9f-0a1b2c3d4e5f"
)

func identityHome(t *testing.T, yards ...string) string {
	t.Helper()
	home := testkit.TempDir(t)
	for _, name := range yards {
		if err := os.MkdirAll(filepath.Join(home, "yards", name), 0o700); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, filepath.Join(home, "yards", name, "config.env"), []byte("SSH_PORT=2223\n"), 0o600)
	}
	return home
}

func TestYardIdentityRecordIsCreatedOnceAndReplacedOnlyUnchanged(t *testing.T) {
	home := identityHome(t, "work")
	id, absent, err := ReadYardIdentity(home, "work")
	if err != nil || id != "" || absent.Exists {
		t.Fatalf("absent = %q %+v %v", id, absent, err)
	}
	minted, err := NewYardID()
	if err != nil || !domain.YardIDShape(minted) {
		t.Fatalf("minted %q, %v", minted, err)
	}
	if err := WriteYardIdentity(home, "work", minted, absent); err != nil {
		t.Fatal(err)
	}
	// A concurrent creator won: the stale creation refuses instead of replacing.
	if err := WriteYardIdentity(home, "work", testYardID, absent); !errors.Is(err, ErrPersistentTargetStale) {
		t.Fatalf("second create = %v", err)
	}
	id, current, err := ReadYardIdentity(home, "work")
	if err != nil || id != minted {
		t.Fatalf("read = %q, %v", id, err)
	}
	info, err := os.Stat(YardIdentityPath(home, "work"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, %v", info, err)
	}
	if err := WriteYardIdentity(home, "work", testYardID, current); err != nil {
		t.Fatal(err)
	}
	if err := WriteYardIdentity(home, "work", otherTestYardID, current); !errors.Is(err, ErrPersistentTargetStale) {
		t.Fatalf("stale replace = %v", err)
	}
	if id, err := ReadYardID(home, "work"); err != nil || id != testYardID {
		t.Fatalf("replaced = %q, %v", id, err)
	}
	// The record lives in the yard's directory, so a configuration reset removes it.
	paths, err := YardResetPaths(home, "work")
	if err != nil || !slices.Contains(paths, YardIdentityPath(home, "work")) {
		t.Fatalf("reset paths = %v, %v", paths, err)
	}
}

func TestYardIdentityDecodingIsStrict(t *testing.T) {
	for name, payload := range map[string]string{
		"unknown field": `{"schema":1,"id":"` + testYardID + `","extra":true}`,
		"bad id":        `{"schema":1,"id":"work"}`,
		"upper case":    `{"schema":1,"id":"` + strings.ToUpper(testYardID) + `"}`,
		"bad schema":    `{"schema":2,"id":"` + testYardID + `"}`,
		"trailing data": `{"schema":1,"id":"` + testYardID + `"} {}`,
	} {
		if _, err := DecodeYardIdentity([]byte(payload)); err == nil {
			t.Errorf("%s: decoded", name)
		}
	}
	home := identityHome(t, "work")
	testkit.WriteFile(t, YardIdentityPath(home, "work"), []byte(`{"schema":1,"id":"work"}`), 0o600)
	if _, err := ReadYardID(home, "work"); err == nil {
		t.Fatal("an invalid record was read")
	}
}

func TestLocalYardRegistrationAndIDs(t *testing.T) {
	home := identityHome(t, "work", "other", "copy")
	synced := filepath.Join(home, GitSettingsRelativePath, "yards", "synced")
	if err := os.MkdirAll(synced, 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(synced, "config.env"), []byte("SSH_PORT=2224\n"), 0o600)
	testkit.WriteFile(t, filepath.Join(home, "yards", "flat.env"), []byte("SSH_PORT=2225\n"), 0o600)
	for name, want := range map[string]bool{"work": true, "synced": false, "flat": false, "absent": false} {
		if got, err := LocalYardRegistered(home, name); err != nil || got != want {
			t.Errorf("%s registered = %t, %v", name, got, err)
		}
	}
	for name, id := range map[string]string{"work": testYardID, "other": otherTestYardID} {
		if err := WriteYardIdentity(home, name, id, PersistentFileSnapshot{}); err != nil {
			t.Fatal(err)
		}
	}
	ids, err := LocalYardIDs(home)
	if err != nil || len(ids) != 2 || ids["work"] != testYardID || ids["other"] != otherTestYardID {
		t.Fatalf("ids = %v, %v", ids, err)
	}
	if err := WriteYardIdentity(home, "copy", testYardID, PersistentFileSnapshot{}); err != nil {
		t.Fatal(err)
	}
	if _, err := LocalYardIDs(home); err == nil || !strings.Contains(err.Error(), "share one stable yard ID") {
		t.Fatalf("duplicate = %v", err)
	}
}
