package hosts

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
)

type routeSSH struct {
	ownerinventory.SSH
	transport ports.RemoteTransport
	pinned    []string
}

func (fake *routeSSH) Pinned(string, string, ownerinventory.SSHHostTrust, bool) ports.RemoteTransport {
	return fake.transport
}

func (fake *routeSSH) PinnedOptions(_ context.Context, destination string, trust ownerinventory.SSHHostTrust) ([]string, func(), error) {
	fake.pinned = append(fake.pinned, destination+" "+trust.Fingerprint)
	return []string{"-o", "Pinned"}, func() {}, nil
}

type failingTransport struct{ err error }

func (transport failingTransport) Call(context.Context, string, []byte) ([]byte, error) {
	return nil, transport.err
}

func routeTrust(t *testing.T) *ownerinventory.SSHHostTrust {
	t.Helper()
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	trust, err := ownerinventory.NewSSHHostTrust("host " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))))
	if err != nil {
		t.Fatal(err)
	}
	return &trust
}

func TestCredentialHostRefusals(t *testing.T) {
	loaded := config.Loaded{}
	loaded.Context.Paths.DataHome = testkit.TempDir(t)
	store := ownerinventory.Connections{Root: filepath.Join(loaded.Context.Paths.DataHome, "owner-inventory")}
	shared, own := routeTrust(t), routeTrust(t)
	for _, connection := range []ownerinventory.Connection{
		{HostID: "alpha", Destination: "alpha.example", Trust: shared},
		{HostID: "beta", Destination: "beta.example", Trust: shared},
		{HostID: "gamma", Destination: "gamma.example", Trust: own},
	} {
		if err := store.Write(connection); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.RegisterLegacy(ownerinventory.Connection{HostID: "legacy", Destination: "legacy.example"},
		ownerinventory.Snapshot{FetchedAt: time.Now(), Inventory: domain.OwnerInventory{
			Schema: domain.OwnerInventorySchema, HostID: "legacy", ObservedAt: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	fake := &routeSSH{}
	service := Service{SSH: func() ownerinventory.SSH { return fake }}
	offline := errors.New("ssh: must-not-escape")
	for _, tt := range []struct {
		name, host string
		err        error
		want       []string
	}{
		{"unknown", "delta", offline, []string{`host "delta" is not connected`}},
		{"unpinned", "legacy", offline, []string{"yard host add legacy.example"}},
		{"offline", "gamma", offline, []string{"gamma.example does not answer"}},
		{"changed key", "gamma", ownerinventory.ErrIntegrity, []string{"is not the pinned " + own.Fingerprint, "yard host repair gamma"}},
		// Both reasons are reported at once.
		{"same key as another host", "alpha", offline, []string{`hosts "alpha" and "beta"`, "alpha.example does not answer"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fake.transport = failingTransport{tt.err}
			_, err := service.VerifyCredentialHost(t.Context(), loaded, tt.host)
			if err == nil {
				t.Fatal("the host was accepted")
			}
			for _, want := range tt.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("refusal %q lacks %q", err, want)
				}
			}
			if strings.Contains(err.Error(), "must-not-escape") {
				t.Errorf("refusal repeats the SSH client: %v", err)
			}
		})
	}

	if options, _, err := service.CredentialSSH(t.Context(), loaded, "gamma.example"); err != nil || len(options) == 0 ||
		len(fake.pinned) != 1 || fake.pinned[0] != "gamma.example "+own.Fingerprint {
		t.Fatalf("pinned options = %v, %v; asked for %v", options, err, fake.pinned)
	}
	for _, destination := range []string{"delta.example", "legacy.example"} {
		if _, _, err := service.CredentialSSH(t.Context(), loaded, destination); err == nil {
			t.Errorf("%s has ssh options without a pinned key", destination)
		}
	}
}
