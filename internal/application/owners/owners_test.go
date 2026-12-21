package owners

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/testkit"
)

func inventoryResult(hostID, yard, project string) Result {
	projects := []domain.OwnerProject{}
	if project != "" {
		projects = append(projects, domain.OwnerProject{
			ProjectID: strings.ToLower(project) + "-id", Name: project, Mode: "sync", Target: "yard",
		})
	}
	return Result{Inventory: domain.OwnerInventory{
		Schema: domain.OwnerInventorySchema, HostID: hostID, ObservedAt: time.Now(),
		Yards: []domain.OwnerYard{{
			Name: yard, Kind: "container", Instance: "subyard-" + yard, State: "RUNNING",
			SSHPort: 2222, DevUser: "dev", Projects: projects,
		}},
	}}
}

func TestCanonicalYardIdentity(t *testing.T) {
	root := testkit.TempDir(t)
	configHome := filepath.Join(root, "config")
	dataHome := filepath.Join(root, "data")
	if err := os.MkdirAll(configHome, 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(configHome, "host-id"), []byte("local-owner\n"), 0o600)
	if err := (ownerinventory.Connections{Root: filepath.Join(dataHome, "owner-inventory")}).Write(
		ownerinventory.Connection{
			HostID: "remote-owner", Destination: "dev@remote.example",
			Yards: map[string]ownerinventory.YardRoute{
				"default":      {SSHHost: "yard-remote"},
				"sample-build": {SSHHost: "yard-remote-sample-build"},
			},
		},
	); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		yard domain.Context
		want string
	}{
		{
			name: "local default",
			yard: domain.Context{YardName: "default", AccessKind: domain.AccessLocal},
			want: "local-owner/default",
		},
		{
			name: "local named",
			yard: domain.Context{YardName: "sample-build", AccessKind: domain.AccessLocal},
			want: "local-owner/sample-build",
		},
		{
			name: "remote default explicit",
			yard: domain.Context{
				YardName: "default", AccessKind: domain.AccessRemote,
				OwnerEndpoint: "dev@remote.example", OwnerYardName: "default",
			},
			want: "remote-owner/default",
		},
		{
			name: "remote default implicit",
			yard: domain.Context{
				YardName: "local-route-name", AccessKind: domain.AccessRemote,
				OwnerEndpoint: "dev@remote.example",
			},
			want: "remote-owner/default",
		},
		{
			name: "remote named",
			yard: domain.Context{
				YardName: "sample-build", AccessKind: domain.AccessRemote,
				OwnerEndpoint: "dev@remote.example", OwnerYardName: "sample-build",
			},
			want: "remote-owner/sample-build",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.yard.Paths.ConfigHome = configHome
			test.yard.Paths.DataHome = dataHome
			got, err := CanonicalYardIdentity(config.Loaded{Context: test.yard})
			if err != nil || got != test.want {
				t.Fatalf("canonicalYardIdentity() = %q, %v; want %q", got, err, test.want)
			}
		})
	}
}

func TestCanonicalYardIdentityRejectsUnknownRemoteOwner(t *testing.T) {
	root := testkit.TempDir(t)
	_, err := CanonicalYardIdentity(config.Loaded{Context: domain.Context{
		YardName: "default", AccessKind: domain.AccessRemote, OwnerEndpoint: "dev@missing.example",
		Paths: domain.RuntimePaths{
			ConfigHome: filepath.Join(root, "config"),
			DataHome:   filepath.Join(root, "data"),
		},
	}})
	if err == nil || !strings.Contains(err.Error(), "canonical owner") {
		t.Fatalf("unknown remote owner was accepted: %v", err)
	}
}

func TestOwnerYardSelectorRequiresCanonicalPathWhenAmbiguous(t *testing.T) {
	results := []Result{
		inventoryResult("owner-a", "dev", "Demo"),
		inventoryResult("owner-b", "dev", "Other"),
	}
	if _, _, err := SelectYards(results, "dev"); err == nil ||
		!strings.Contains(err.Error(), "owner-a/dev") ||
		!strings.Contains(err.Error(), "owner-b/dev") {
		t.Fatalf("ambiguous short selector diagnostic drifted: %v", err)
	}
	selected, _, err := SelectYards(results, "owner-b/dev")
	if err != nil || len(selected) != 1 || selected[0].Inventory.HostID != "owner-b" {
		t.Fatalf("canonical selector failed: selected=%#v err=%v", selected, err)
	}
}

func TestCanonicalProjectSelectorKeepsProjectPrefix(t *testing.T) {
	if got := ProjectSelector("Demo", "default", "owner-a"); got != "Demo/owner-a" {
		t.Fatalf("default selector = %q", got)
	}
	if got := ProjectSelector("Demo", "dev", "owner-a"); got != "Demo/dev/owner-a" {
		t.Fatalf("named-yard selector = %q", got)
	}
	for _, selector := range []string{
		"Demo/dev/owner-a", "dev/Demo", "owner-a/dev/Demo",
	} {
		if !ProjectSelectorMatches(selector, "Demo", "dev", "owner-a", true) {
			t.Fatalf("compatible selector %q did not match", selector)
		}
	}
}
