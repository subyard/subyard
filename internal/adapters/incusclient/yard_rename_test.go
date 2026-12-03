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

func TestInspectYardMarkersCollectsEveryRefusalAndRenameToleratesAbsence(t *testing.T) {
	server, err := testkit.NewIncusServer(testkit.SocketDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	client := New(server.SocketPath, "projects")
	// A project whose instance is gone still has markers to relabel.
	server.SetProject("subyard-vpn", map[string]any{"name": "subyard-vpn", "config": map[string]string{"user.subyard.yard_name": "vpn"}})
	found, err := client.InspectYardMarkers(context.Background(), "subyard-vpn", "yard-vpn", "vpn", "work")
	if err != nil || !found {
		t.Fatalf("project without instance = %v, %v", found, err)
	}
	if err := client.RenameYardMarkers(context.Background(), "subyard-vpn", "yard-vpn", "vpn", "work"); err != nil {
		t.Fatal(err)
	}
	if updates := server.ProjectUpdates(); len(updates) != 1 || updates[0].Config["user.subyard.yard_name"] != "work" {
		t.Fatalf("project updates = %+v", updates)
	}
	if found, err := client.InspectYardMarkers(context.Background(), "subyard-gone", "yard-gone", "gone", "next"); err != nil || found {
		t.Fatalf("absent yard = %v, %v", found, err)
	}
	if err := client.RenameYardMarkers(context.Background(), "subyard-gone", "yard-gone", "gone", "next"); err != nil {
		t.Fatalf("relabel of a vanished yard = %v", err)
	}
	server.SetProject("subyard-lab", map[string]any{"name": "subyard-lab", "config": map[string]string{
		"user.subyard.yard_name": "other", "user.subyard.context": "{not json",
	}})
	server.SetInstance("subyard-lab", "yard-lab", map[string]any{
		"name": "yard-lab", "project": "subyard-lab", "type": "container", "status": "Running",
		"config": map[string]string{"user.subyard.name": "third"}, "expanded_config": map[string]string{"user.subyard.name": "third"},
	})
	_, err = client.InspectYardMarkers(context.Background(), "subyard-lab", "yard-lab", "lab", "work")
	if err == nil || !strings.Contains(err.Error(), "user.subyard.yard_name") || !strings.Contains(err.Error(), "invalid installation context") || !strings.Contains(err.Error(), "user.subyard.name") {
		t.Fatalf("preflight = %v, want the project, context and instance refusals", err)
	}
	server.SetProject("subyard-ctx", map[string]any{"name": "subyard-ctx", "config": map[string]string{"user.subyard.context": "{not json"}})
	if _, err := client.InspectYardMarkers(context.Background(), "subyard-ctx", "yard-ctx", "ctx", "work"); err == nil || !strings.Contains(err.Error(), "invalid installation context") {
		t.Fatalf("invalid context preflight = %v", err)
	}
}

func TestRelabelNetworkACLOwnerMovesOnlyTheRenamedYardsLabel(t *testing.T) {
	fake := newNetworkIncusServer(t)
	rules := []map[string]any{{"action": "allow", "state": "enabled"}}
	fake.acls["subyard-yard-vpn"] = fakeACL{ETag: "acl-v1", Config: map[string]string{"user.subyard.managed": "true", "user.subyard.yard": "vpn"}, Egress: rules}
	fake.acls["subyard-yard-lab"] = fakeACL{ETag: "acl-v1", Config: map[string]string{"user.subyard.managed": "true", "user.subyard.yard": "other"}}
	client := New(fake.socket, "projects")
	ctx := context.Background()
	if err := client.InspectNetworkACLOwner(ctx, "subyard-yard-vpn", "vpn", "work"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := client.RelabelNetworkACLOwner(ctx, "subyard-yard-vpn", "vpn", "work"); err != nil {
			t.Fatal(err)
		}
	}
	acl := fake.acls["subyard-yard-vpn"]
	if acl.Config["user.subyard.yard"] != "work" || acl.Config["user.subyard.managed"] != "true" || len(acl.Egress) != 1 || acl.ETag != "acl-v2" || fake.aclIfMatch != "acl-v1" {
		t.Fatalf("relabeled ACL = %+v (If-Match %q)", acl, fake.aclIfMatch)
	}
	if err := client.InspectNetworkACLOwner(ctx, "subyard-yard-lab", "lab", "work"); err == nil || !strings.Contains(err.Error(), "user.subyard.yard") {
		t.Fatalf("foreign ACL preflight = %v", err)
	}
	if err := client.RelabelNetworkACLOwner(ctx, "subyard-yard-lab", "lab", "work"); err == nil || fake.acls["subyard-yard-lab"].Config["user.subyard.yard"] != "other" {
		t.Fatalf("foreign ACL relabel = %v", err)
	}
	if err := client.RelabelNetworkACLOwner(ctx, "subyard-yard-gone", "gone", "work"); err != nil {
		t.Fatalf("absent ACL = %v", err)
	}
}
