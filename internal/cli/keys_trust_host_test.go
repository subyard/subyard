package cli

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/adapters/credentialruntime"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
)

func TestKeysTrustFindsAConnectedHostByHostID(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig(), withYards("work", "same", "elsewhere"))
	remote := func(name, destination string) {
		fixture.Write(filepath.Join(fixture.ConfigHome, "yards", name, "config.env"),
			"ACCESS_KIND=remote\nREMOTE_DEST="+destination+"\nREMOTE_YARD=inner\nSSH_PORT=4444\n", 0o600)
	}
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards/work/config.env"), "SSH_PORT=2302\n", 0o600)
	remote("same", "same.example")
	remote("elsewhere", "old.example")
	inventory := inventoryResult("Remote.Owner", "default", "").Inventory
	_, trust := hostAddSSHFixture(t, inventory)
	program := fixture.New(Options{Stdout: io.Discard, Stderr: io.Discard})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	store := ownerinventory.Connections{Root: filepath.Join(loaded.Context.Paths.DataHome, "owner-inventory")}
	for hostID, destination := range map[string]string{
		"Remote.Owner": "owner-alias", "renamed": "renamed.example", "work": "work.example",
		"same": "same.example", "elsewhere": "new.example",
	} {
		pin := &trust
		if hostID != "Remote.Owner" {
			_, other := hostAddSSHFixture(t, inventory)
			pin = &other
		}
		if err := store.Write(ownerinventory.Connection{HostID: hostID, Destination: destination, Trust: pin}); err != nil {
			t.Fatal(err)
		}
	}

	for name, want := range map[string]credentialruntime.Target{
		"Remote.Owner": {Name: "remote-owner", Transport: "ssh", Destination: "owner-alias",
			HostID: "Remote.Owner", Fingerprint: trust.Fingerprint, Pinned: true},
		// A yard keeps its route, also when the host it lives on is connected.
		"default": {Name: "default", Transport: "local"},
		"same":    {Name: "same", Transport: "ssh", Destination: "same.example", OwnerYardName: "inner", HostID: "same"},
	} {
		if got, err := program.credentialTrustTarget(context.Background(), name, loaded); err != nil || got != want {
			t.Errorf("@%s = %+v, %v; want %+v", name, got, err, want)
		}
	}
	for name, want := range map[string]string{
		"work":      "both a yard on this host's list and the connected host at work.example",
		"elsewhere": "both a yard on this host's list and the connected host at new.example",
		"renamed":   `now calls itself "Remote.Owner"`,
		"absent":    "neither a yard nor a connected host",
		"No.Such":   "neither a yard nor a connected host",
	} {
		if got, err := program.credentialTrustTarget(context.Background(), name, loaded); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("@%s = %+v, %v; want a refusal with %q", name, got, err, want)
		}
	}

	program.options.Credentials = &ownerCredentialReader{status: domain.CredentialStatus{Peers: []domain.CredentialPeerTrust{
		{CredentialPeerStatus: domain.CredentialPeerStatus{Name: "remote-owner"}, Destination: "owner-alias"},
		{CredentialPeerStatus: domain.CredentialPeerStatus{Name: "unregistered"}, Destination: "gone.example"},
		{CredentialPeerStatus: domain.CredentialPeerStatus{Name: "passive"}},
	}}}
	status, err := (&rpcHandler{cli: program, loaded: loaded}).credentialStatus(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if hosts := []string{status.Peers[0].HostID, status.Peers[1].HostID, status.Peers[2].HostID}; hosts[0] != "Remote.Owner" || hosts[1]+hosts[2] != "" {
		t.Fatalf("peer hosts = %q", hosts)
	}

	// A damaged registry stops a HostID, never a yard.
	fixture.Write(filepath.Join(store.Root, "connections", "work.json"), "{", 0o600)
	if got, err := program.credentialTrustTarget(context.Background(), "same", loaded); err != nil || got.Destination != "same.example" {
		t.Errorf("yard with a damaged host registry = %+v, %v", got, err)
	}
	if got, err := program.credentialTrustTarget(context.Background(), "Remote.Owner", loaded); err == nil || !strings.Contains(err.Error(), "read connected hosts") {
		t.Errorf("HostID with a damaged host registry = %+v, %v", got, err)
	}
}

func TestCredentialPeerNameOfAHostID(t *testing.T) {
	for hostID, want := range map[string]string{"build": "build", "Build.One": "build-one", "_edge-": "edge-", "--": "host"} {
		if got := credentialPeerName(hostID); got != want || !domain.SafeName(got) {
			t.Errorf("credentialPeerName(%q) = %q, want %q", hostID, got, want)
		}
	}
}
