package application

import (
	"context"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
)

type identitySource struct{ ids map[string]string }

func (identitySource) HostID(context.Context) (string, error) { return "owner-a", nil }
func (source identitySource) Yards(context.Context) ([]domain.Context, error) {
	var yards []domain.Context
	for _, name := range []string{"a", "b", "c"} {
		yards = append(yards, domain.Context{YardName: name, AccessKind: domain.AccessLocal, YardKind: domain.YardContainer,
			YardInstanceName: "yard-" + name, SSHPort: 2222, DevUser: "dev"})
	}
	return yards, nil
}
func (identitySource) Projects(context.Context, domain.Context) ([]domain.ProjectRecord, error) {
	return nil, nil
}
func (source identitySource) Runtime(_ context.Context, yard domain.Context) (OwnerYardRuntime, error) {
	return OwnerYardRuntime{ID: source.ids[yard.YardName], FormerNames: []string{"old-" + yard.YardName}, State: "running"}, nil
}

// Copied yards share an ID; they are served without it and the inventory
// keeps serving every yard.
func TestOwnerInventoryServesYardsThatShareAnID(t *testing.T) {
	inventory, err := OwnerInventoryBuilder{Source: identitySource{ids: map[string]string{
		"a": "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b", "b": "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b", "c": "7d1c2b3a-4e5f-4a6b-8c7d-9e0f1a2b3c4d",
	}}}.Read(context.Background())
	if err != nil || len(inventory.Yards) != 3 {
		t.Fatalf("inventory = %+v, %v", inventory, err)
	}
	for _, yard := range inventory.Yards {
		shared := yard.Name != "c"
		if (yard.ID == "") != shared || (len(yard.FormerNames) == 0) != shared {
			t.Fatalf("yard %s served with ID %q and former names %v", yard.Name, yard.ID, yard.FormerNames)
		}
	}
}
