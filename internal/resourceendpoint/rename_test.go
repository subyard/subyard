package resourceendpoint

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Subyard/Subyard/internal/testkit"
)

// A renamed yard finds its endpoints by its stable ID under the new name.
func TestRenamedYardKeepsEndpointsKeyedByID(t *testing.T) {
	const id = "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"
	directory := filepath.Join(testkit.TempDir(t), "resource-endpoints")
	protectParent(t, directory)
	manager := Manager{
		Discover: func(context.Context) (string, error) { return "owner.example.ts.net", nil },
		Occupied: func(context.Context, string, int) (bool, error) { return false, nil },
	}
	request := Request{Directory: directory, Yard: "vpn", Resource: "sample-runtime.sample-runtime", PreferredPort: 6768}
	plan, err := manager.Preview(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Commit(context.Background(), request, plan); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := KeyYardByID(context.Background(), directory, "vpn", id); err != nil {
			t.Fatal(err)
		}
	}
	host, port, exists, err := ReadSaved(directory, "work", func() (string, error) { return id, nil }, request.Resource)
	if err != nil || !exists || host != plan.Host || port != plan.Port {
		t.Fatalf("renamed endpoint = %q %d %v, %v", host, port, exists, err)
	}
	if old, err := YardAllocations(directory, "vpn"); err != nil || len(old) != 0 {
		t.Fatalf("old allocations = %v, %v", old, err)
	}
}
