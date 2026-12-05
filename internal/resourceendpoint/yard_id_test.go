package resourceendpoint

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/testkit"
)

func TestIDKeyedEndpointStateIsReadByIDAndKeepsItsSchema(t *testing.T) {
	const workID = "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"
	directory := filepath.Join(testkit.TempDir(t), "resource-endpoints")
	protectParent(t, directory)
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(directory, "state.json")
	// The frozen fixture is a state in the form the next release writes: a yard
	// with a stable ID by ID, a yard without one by name.
	fixture, err := os.ReadFile("testdata/r3-state.json")
	if err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, state, fixture, 0o600)
	if host, port, exists, err := ReadSaved(directory, "legacy", func() (string, error) { return "", nil }, "sample.relay"); err != nil || !exists || host != "10.0.0.2" || port != 17001 {
		t.Fatalf("saved by name = %q %d %t %v", host, port, exists, err)
	}
	if host, port, exists, err := ReadSaved(directory, "work", func() (string, error) { return workID, nil }, "sample.relay"); err != nil || !exists || host != "10.0.0.2" || port != 17000 {
		t.Fatalf("saved by ID = %q %d %t %v", host, port, exists, err)
	}
	if _, _, exists, err := ReadSaved(directory, "work", nil, "sample.relay"); err != nil || exists {
		t.Fatalf("saved without ID = %t %v", exists, err)
	}
	manager := Manager{Occupied: func(context.Context, string, int) (bool, error) { return false, nil }}
	commit := func(request Request) error {
		plan, err := manager.Preview(context.Background(), request)
		if err != nil {
			return err
		}
		return manager.Commit(context.Background(), request, plan)
	}
	// An override moves the ID-keyed allocation in place; another resource
	// of the same yard is added under the yard's name: only the release that
	// keys the state by ID adds ID keys.
	if err := commit(Request{Directory: directory, Yard: "work", YardID: workID, Resource: "sample.relay", Host: "10.0.0.3", PreferredPort: 17000}); err != nil {
		t.Fatal(err)
	}
	if err := commit(Request{Directory: directory, Yard: "work", YardID: workID, Resource: "sample.other", Host: "10.0.0.3", PreferredPort: 17002}); err != nil {
		t.Fatal(err)
	}
	// A yard without a stable ID is added under its name.
	if err := commit(Request{Directory: directory, Yard: "fresh", Resource: "sample.other", Host: "10.0.0.3", PreferredPort: 17003}); err != nil {
		t.Fatalf("new allocation without an ID = %v", err)
	}
	content, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), `"schema":2`) || !strings.Contains(string(content), `"yard":"work","resource":"sample.other"`) ||
		strings.Count(string(content), workID) != 1 || !strings.Contains(string(content), `"yard":"legacy"`) || !strings.Contains(string(content), `"yard":"fresh"`) {
		t.Fatalf("state = %s", content)
	}
	testkit.WriteFile(t, state, []byte(`{"schema":3,"allocations":[]}`), 0o600)
	if _, _, _, err := ReadSaved(directory, "work", func() (string, error) { return workID, nil }, "sample.relay"); err == nil {
		t.Fatal("an unknown endpoint state schema was accepted")
	}
}

// A commit for a yard with a stable ID keys its endpoints by ID and makes the
// state ID-keyed; other yards keep their names. Renaming a yard keys its
// endpoints by ID first. The result is the frozen fixture.
func TestCommitAndRenameKeyEndpointsByID(t *testing.T) {
	const workID = "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"
	ctx := context.Background()
	for _, path := range []string{"commit", "rename"} {
		t.Run(path, func(t *testing.T) {
			directory := filepath.Join(testkit.TempDir(t), "resource-endpoints")
			protectParent(t, directory)
			if changed, err := KeyYardByID(ctx, directory, "work", workID); err != nil || changed {
				t.Fatalf("absent state = %t, %v", changed, err)
			}
			if err := os.Mkdir(directory, 0o700); err != nil {
				t.Fatal(err)
			}
			state := filepath.Join(directory, "state.json")
			testkit.WriteFile(t, state, []byte(`{"schema":1,"allocations":[{"yard":"work","resource":"sample.relay","host":"10.0.0.2","port":17000},{"yard":"legacy","resource":"sample.relay","host":"10.0.0.2","port":17001}]}`), 0o600)
			if path == "commit" {
				manager := Manager{Occupied: func(context.Context, string, int) (bool, error) { return false, nil }}
				request := Request{Directory: directory, Yard: "work", YardID: workID, Resource: "sample.relay", Host: "10.0.0.2", Port: "17000", PreferredPort: 17000}
				plan, err := manager.Preview(ctx, request)
				if err != nil {
					t.Fatal(err)
				}
				// An unchanged endpoint is not rewritten.
				if err := manager.Commit(ctx, request, plan); err != nil {
					t.Fatal(err)
				}
				if content, _ := os.ReadFile(state); !strings.Contains(string(content), `"schema":1`) {
					t.Fatalf("unchanged endpoint rewrote the state: %s", content)
				}
				request.Host = "10.0.0.3"
				if plan, err = manager.Preview(ctx, request); err != nil {
					t.Fatal(err)
				}
				if err := manager.Commit(ctx, request, plan); err != nil {
					t.Fatal(err)
				}
				request.Host = "10.0.0.2"
				if plan, err = manager.Preview(ctx, request); err != nil {
					t.Fatal(err)
				}
				if err := manager.Commit(ctx, request, plan); err != nil {
					t.Fatal(err)
				}
			} else if changed, err := KeyYardByID(ctx, directory, "work", workID); err != nil || !changed {
				t.Fatalf("rename keyed = %t, %v", changed, err)
			}
			content, err := os.ReadFile(state)
			if err != nil {
				t.Fatal(err)
			}
			fixture, err := os.ReadFile("testdata/r3-state.json")
			if err != nil {
				t.Fatal(err)
			}
			if strings.TrimSpace(string(content)) != strings.TrimSpace(string(fixture)) {
				t.Fatalf("state = %s, want the fixture %s", content, fixture)
			}
			if changed, err := KeyYardByID(ctx, directory, "work", workID); err != nil || changed {
				t.Fatalf("repeated key = %t, %v", changed, err)
			}
		})
	}
}
