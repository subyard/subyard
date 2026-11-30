package architecture

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The published Yard RPC contract is the only copy clients build against, so it holds only
// regular, parseable contract files and every golden fixture keeps its encoded frame.
func TestYardRPCContractLayout(t *testing.T) {
	root := filepath.Join("..", "..", "api", "yard-rpc", "v1")
	fixtures := map[string]map[string]bool{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		if entry.IsDir() {
			if relative != "." && relative != "fixtures" {
				t.Errorf("unexpected contract directory: %s", relative)
			}
			return nil
		}
		if !entry.Type().IsRegular() {
			t.Errorf("contract file is not a regular file: %s", relative)
			return nil
		}
		directory, name := filepath.Split(relative)
		switch {
		case directory == "" && (name == "README.md" || name == "vocabulary.json" || strings.HasSuffix(name, ".schema.json")):
		case directory == "fixtures/" && (strings.HasSuffix(name, ".json") || strings.HasSuffix(name, ".frame")):
			extension := filepath.Ext(name)
			base := strings.TrimSuffix(name, extension)
			if fixtures[base] == nil {
				fixtures[base] = map[string]bool{}
			}
			fixtures[base][extension] = true
		default:
			t.Errorf("unexpected contract file: %s", relative)
			return nil
		}
		if strings.HasSuffix(name, ".json") {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if !json.Valid(data) {
				t.Errorf("contract file is not valid JSON: %s", relative)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(fixtures) == 0 {
		t.Fatal("contract has no golden fixtures")
	}
	for base, extensions := range fixtures {
		if !extensions[".json"] || !extensions[".frame"] {
			t.Errorf("golden fixture %s needs both .json and .frame", base)
		}
	}
}
