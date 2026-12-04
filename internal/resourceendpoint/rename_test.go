package resourceendpoint

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Subyard/Subyard/internal/testkit"
)

func TestRenameYardKeepsEndpointsAndIsIdempotent(t *testing.T) {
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
		if err := RenameYard(context.Background(), directory, "vpn", "work"); err != nil {
			t.Fatal(err)
		}
	}
	host, port, exists, err := ReadSaved(directory, "work", request.Resource)
	if err != nil || !exists || host != plan.Host || port != plan.Port {
		t.Fatalf("renamed endpoint = %q %d %v, %v", host, port, exists, err)
	}
	if old, err := YardAllocations(directory, "vpn"); err != nil || len(old) != 0 {
		t.Fatalf("old allocations = %v, %v", old, err)
	}
}
