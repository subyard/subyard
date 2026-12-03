package incusclient

import (
	"context"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/testkit"
)

func TestRenameYardMarkersRelabelsOnceAndRefusesForeignOwners(t *testing.T) {
	server, err := testkit.NewIncusServer(testkit.SocketDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	server.SetProject("subyard-vpn", map[string]any{"name": "subyard-vpn", "config": map[string]string{
		"user.subyard.yard_name": "vpn",
		"user.subyard.context":   `{"yardName":"vpn","paths":{"configHome":"/home/dev/.config/subyard","stateDir":"/home/dev/.config/subyard/yards/vpn/projects"}}`,
	}})
	server.SetInstance("subyard-vpn", "yard-vpn", map[string]any{
		"name": "yard-vpn", "project": "subyard-vpn", "type": "container", "status": "Running",
		"config": map[string]string{"user.subyard.name": "vpn"}, "expanded_config": map[string]string{"user.subyard.name": "vpn"},
	})
	client := New(server.SocketPath, "projects")
	for range 2 {
		if err := client.RenameYardMarkers(context.Background(), "subyard-vpn", "yard-vpn", "vpn", "work"); err != nil {
			t.Fatal(err)
		}
	}
	projects, instances := server.ProjectUpdates(), server.ConfigUpdates()
	if len(projects) != 1 || len(instances) != 1 {
		t.Fatalf("updates: projects %d, instances %d; a resumed relabel must not write again", len(projects), len(instances))
	}
	if projects[0].Config["user.subyard.yard_name"] != "work" || !strings.Contains(projects[0].Config["user.subyard.context"], `"yardName":"work"`) ||
		!strings.Contains(projects[0].Config["user.subyard.context"], "/yards/work/projects") {
		t.Fatalf("project markers = %v", projects[0].Config)
	}
	if instances[0].Config["user.subyard.name"] != "work" {
		t.Fatalf("instance marker = %v", instances[0].Config)
	}
	if err := client.RenameYardMarkers(context.Background(), "subyard-vpn", "yard-vpn", "play", "other"); err == nil {
		t.Fatal("a foreign marker was relabeled")
	}
}
