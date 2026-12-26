package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/Subyard/Subyard/internal/application/cleanup"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/testkit"
)

// fillRecord sets every stored field of value to a fixed non-zero value, so a
// field that a release adds, drops or renames changes the record's bytes.
func fillRecord(value reflect.Value, name string) {
	switch value.Kind() {
	case reflect.Struct:
		for index := range value.NumField() {
			field := value.Type().Field(index)
			if field.IsExported() && field.Tag.Get("json") != "-" {
				fillRecord(value.Field(index), field.Name)
			}
		}
	case reflect.Pointer:
		value.Set(reflect.New(value.Type().Elem()))
		fillRecord(value.Elem(), name)
	case reflect.Slice:
		if value.Type() == reflect.TypeFor[json.RawMessage]() {
			value.SetBytes([]byte(`{"projects":[]}`))
			return
		}
		value.Set(reflect.MakeSlice(value.Type(), 1, 1))
		fillRecord(value.Index(0), name)
	case reflect.Map:
		element := reflect.New(value.Type().Elem()).Elem()
		fillRecord(element, name)
		value.Set(reflect.MakeMap(value.Type()))
		value.SetMapIndex(reflect.ValueOf("key").Convert(value.Type().Key()), element)
	case reflect.Interface:
		value.Set(reflect.ValueOf(name))
	case reflect.String:
		value.SetString(name)
	case reflect.Bool:
		value.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		value.SetInt(1)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		value.SetUint(1)
	default:
		panic("unsupported stored field " + name)
	}
}

// The pending journal and the retirement receipt are read by later releases,
// which refuse unknown fields: their bytes stay as they are, and a record of an
// earlier release is read back whole.
func TestHardCleanupRecordsKeepTheirBytes(t *testing.T) {
	yard := domain.Context{YardName: "Yard", IncusProject: "Project", YardInstanceName: "Instance", IncusBridge: "Bridge", Paths: domain.RuntimePaths{DataHome: testkit.TempDir(t)}}
	const token = "0123456789abcdef0123456789abcdef"
	var journal cleanup.Journal
	fillRecord(reflect.ValueOf(&journal).Elem(), "")
	journal.Token = token
	var receipt cleanup.Retirement
	fillRecord(reflect.ValueOf(&receipt).Elem(), "")
	receipt.Token = token
	for _, record := range []struct {
		golden, path string
		value        any
		read         func() (any, error)
	}{
		{"journal.json", cleanup.JournalPath(yard), &journal, func() (any, error) { return cleanup.ReadJournal(cleanup.JournalPath(yard)) }},
		{"retired.json", cleanup.RetirementPath(yard), &receipt, func() (any, error) { return cleanup.ReadRetirement(yard) }},
	} {
		t.Run(record.golden, func(t *testing.T) {
			golden, err := os.ReadFile(filepath.Join("testdata", "cleanup", record.golden))
			if err != nil {
				t.Fatal(err)
			}
			if err := cleanup.SaveRecord(record.path, record.value); err != nil {
				t.Fatal(err)
			}
			saved, err := os.ReadFile(record.path)
			if err != nil || !bytes.Equal(saved, golden) {
				t.Fatalf("stored record changed (%v):\n got %s\nwant %s", err, saved, golden)
			}
			testkit.WriteFile(t, record.path, golden, 0o600)
			read, err := record.read()
			if err != nil || !reflect.DeepEqual(read, record.value) {
				t.Fatalf("stored record reads as %+v: %v", read, err)
			}
			testkit.WriteFile(t, record.path, bytes.Replace(golden, []byte("{"), []byte(`{"Later":1,`), 1), 0o600)
			if _, err := record.read(); err == nil || !strings.Contains(err.Error(), "unknown field") {
				t.Fatalf("a record of a later release was accepted: %v", err)
			}
		})
	}
}

// A later release compares these stored digests and paths with its own
// calculation, so the calculation is part of the format.
func TestStoredCleanupAndIdentityBindingsKeepTheirCalculation(t *testing.T) {
	yard := domain.Context{YardName: "default", AccessKind: domain.AccessLocal, YardKind: domain.YardContainer, IncusProject: "subyard", YardInstanceName: "yard", IncusBridge: "incusbr0", DevUser: "dev", DevUID: 1000,
		Paths: domain.RuntimePaths{ConfigHome: "/config", DataHome: "/data", StateDir: "/config/projects"}}
	loaded := config.Loaded{Context: yard, Settings: map[string]config.SettingTrace{"SRV_POOL": {Name: "SRV_POOL", EffectiveValue: "default", Owner: "not bound by cleanup"}}}
	root := testkit.TempDir(t)
	for path, mode := range map[string]os.FileMode{"scripts/setup.sh": 0o755, "config/subyard.env": 0o644,
		"scripts/tests/skipped.sh": 0o644, "scripts/__pycache__/skipped": 0o644, "scripts/skipped.pyc": 0o644, "config/profile.env": 0o600} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0o700); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, filepath.Join(root, path), []byte(path+"\n"), mode)
	}
	source, err := cleanup.SourceBinding(root)
	if err != nil {
		t.Fatal(err)
	}
	baseline := &ownerInputBaseline{initial: loaded, preset: "not bound", peers: []domain.Context{yard}, files: map[string]ownerInputFile{
		"/config/config.env": {Exists: true, Mode: 0o600, Size: 1, Device: 2, Inode: 3, UID: 4, GID: 5, Modified: syscall.Timespec{Sec: 6, Nsec: 7}, Changed: syscall.Timespec{Sec: 8, Nsec: 9}}}}
	for _, stored := range []struct{ name, got, want string }{
		{"journal path", cleanup.JournalPath(yard), "/data/cleanup/b6025de87e89dacd7151c0db/journal.json"},
		{"cleanup configuration", cleanup.ConfigBinding(loaded), "6822b67e9cd994bf3ba818ef03de83436f54a4b4640f1e827c839eb8dd2821aa"},
		{"cleanup runtime source", source, "d72f08c09f8807e4439c98994a8b41ac30aec6a42b181449ca86baf773d2151b"},
		{"cleanup registry", appoperation.StateDigest([]cleanup.StateEntry{{Path: ".", Mode: 0o700, GID: 1000, Directory: true}, {Path: "sample.json", Mode: 0o600, GID: 1000, Content: []byte("{}")}}), "aee86ad021faad3b35f115e3398decccfcf3bbff49fe4d3634787a72f92baccc"},
		{"developer identity inputs", baseline.binding(), "bf0b76be0fae31a20c3f8918d5d37cf07533bb7d4b4b801b4965b809d603a5c0"},
	} {
		if stored.got != stored.want {
			t.Errorf("%s = %q, want %q", stored.name, stored.got, stored.want)
		}
	}
}
