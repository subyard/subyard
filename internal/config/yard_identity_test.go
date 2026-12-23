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
	for name, want := range map[string]bool{"work": true, "synced": false, "flat": true, "absent": false} {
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

// Only an endpoint state keyed by ID reads the identity record, so a malformed
// record leaves a name-keyed endpoint usable.
func TestMalformedIdentityLeavesNameKeyedEndpointsReadable(t *testing.T) {
	root := syntheticResourceRoot(t)
	operatorHome := testkit.TempDir(t)
	dataHome := filepath.Join(operatorHome, ".subyard")
	configHome := filepath.Join(operatorHome, ".config", "subyard")
	writeSavedEndpointFixture(t, dataHome, `{"schema":1,"allocations":[{"yard":"default","resource":"fixture.fixture","host":"owner.example.ts.net","port":17678}]}`)
	if err := os.MkdirAll(filepath.Join(configHome, "yards", "default"), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, YardIdentityPath(configHome, "default"), []byte(`{"schema":1,"id":"default"}`), 0o600)
	loaded, err := Load(LoadOptions{RepositoryRoot: root, OperatorHome: operatorHome,
		Environment: map[string]string{"SUBYARD_OPERATOR_HOME": operatorHome, "SUBYARD_HOME": dataHome,
			"SUBYARD_CONFIG_HOME": configHome, "ENVIRONMENT_PROFILES": "fixture"}})
	if err != nil || loaded.Environment["FIXTURE_HOST_PORT"] != "17678" {
		t.Fatalf("endpoint = %q, %v", loaded.Environment["FIXTURE_HOST_PORT"], err)
	}
}

func TestFlatLayoutYardsAreRegisteredAndCopiedIDsAreShared(t *testing.T) {
	home := identityHome(t)
	if err := os.MkdirAll(filepath.Join(home, "yards"), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(home, "yards", "flat.env"), []byte("SSH_PORT=2225\n"), 0o600)
	if registered, err := LocalYardRegistered(home, "flat"); err != nil || !registered {
		t.Fatalf("flat = %t, %v", registered, err)
	}
	if err := WriteYardIdentity(home, "flat", testYardID, PersistentFileSnapshot{}); err != nil {
		t.Fatal(err)
	}
	if path, err := LocalYardSettingsFile(filepath.Join(home, "yards"), "flat"); err != nil || path != filepath.Join(home, "yards", "flat.env") {
		t.Fatalf("settings = %q, %v", path, err)
	}
	records := YardIDRecords(home)
	if records["flat"] != testYardID || YardIDShared(records, "flat", testYardID) || !YardIDShared(records, "copy", testYardID) {
		t.Fatalf("records = %v", records)
	}
}

func TestYardSelectorOfTheIDFormResolvesToItsLocalYard(t *testing.T) {
	const unused = "2d0e9f8a-3b4c-4d5e-9f0a-1b2c3d4e5f60"
	home := identityHome(t, "work", "spare", otherTestYardID)
	record := func(name, id string) {
		t.Helper()
		_, absent, err := ReadYardIdentity(home, name)
		if err == nil {
			err = WriteYardIdentity(home, name, id, absent)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	record("work", testYardID)
	// A record left beside no registration addresses nothing.
	if err := os.MkdirAll(filepath.Join(home, "yards", "gone"), 0o700); err != nil {
		t.Fatal(err)
	}
	record("gone", unused)
	for selector, want := range map[string]string{
		testYardID:      "work",
		otherTestYardID: otherTestYardID, // a registered yard with that exact name wins
		unused:          unused,
		"work":          "work",
	} {
		if got, err := ResolveYardSelector(home, selector); err != nil || got != want {
			t.Errorf("%s = %q, %v", selector, got, err)
		}
	}
	record("spare", testYardID)
	if _, err := ResolveYardSelector(home, testYardID); err == nil || !strings.Contains(err.Error(), "yards spare and work share") {
		t.Fatalf("a shared ID resolved: %v", err)
	}
}

// A report names each yard without a usable ID and maps none of them.
func TestReportYardIDsLeavesOutBadAndSharedRecords(t *testing.T) {
	home := identityHome(t, "work", "one", "two", "bad")
	for name, id := range map[string]string{"work": otherTestYardID, "one": testYardID, "two": testYardID} {
		if err := WriteYardIdentity(home, name, id, PersistentFileSnapshot{}); err != nil {
			t.Fatal(err)
		}
	}
	testkit.WriteFile(t, YardIdentityPath(home, "bad"), []byte("garbage"), 0o600)
	ids, unread, err := ReportYardIDs(home)
	if err != nil || len(ids) != 1 || ids["work"] != otherTestYardID || len(unread) != 3 ||
		unread[0].Name != "bad" || unread[0].ID != "" || unread[0].Err == nil ||
		unread[1].Name != "one" || unread[1].ID != testYardID || unread[2].Name != "two" || unread[2].ID != testYardID {
		t.Fatalf("ids = %v, unread = %v, %v", ids, unread, err)
	}
}
