package transport

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/testkit"
)

func testSSHHostTrust(t *testing.T, host string) ownerinventory.SSHHostTrust {
	t.Helper()
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	line := host + " " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
	trust, err := ownerinventory.NewSSHHostTrust(line)
	if err != nil {
		t.Fatal(err)
	}
	return trust
}

func fixtureInventory(hostID string, observed time.Time, projects ...string) domain.OwnerInventory {
	result := domain.OwnerInventory{
		Schema: domain.OwnerInventorySchema, HostID: hostID, ObservedAt: observed,
		Yards: []domain.OwnerYard{{
			Name: "default", Kind: "container", Instance: "subyard", State: "RUNNING",
			SSHPort: 2222, DevUser: "dev",
		}},
	}
	for _, name := range projects {
		result.Yards[0].Projects = append(result.Yards[0].Projects, domain.OwnerProject{
			ProjectID: name + "-id", Name: name, Mode: "sync", Target: "yard",
		})
	}
	return result
}

func TestConnectionsBuildTrustedSSHClientFromPersistedTrust(t *testing.T) {
	root := testkit.TempDir(t)
	store := ownerinventory.Connections{Root: root}
	trust := testSSHHostTrust(t, "owner.example")
	connection := ownerinventory.Connection{
		HostID: "owner-a", Destination: "owner-alias", Trust: &trust,
	}
	if err := store.Write(connection); err != nil {
		t.Fatal(err)
	}
	program := filepath.Join(testkit.TempDir(t), "ssh")
	arguments := filepath.Join(testkit.TempDir(t), "arguments")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$SSH_ARGUMENT_LOG\"\nexit 17\n"
	testkit.WriteFile(t, program, []byte(script), 0o700)
	client, err := store.TrustedSSHClient(connection, OwnerSSH{Program: program, ConnectTimeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	client.Transport.(*managedTrustTransport).environment = append(
		os.Environ(), "SSH_ARGUMENT_LOG="+arguments,
	)
	if _, err := client.Transport.Call(context.Background(), "", nil); err == nil {
		t.Fatal("fake SSH failure was hidden")
	}
	payload, err := os.ReadFile(arguments)
	if err != nil {
		t.Fatal(err)
	}
	text := string(payload)
	for _, required := range []string{
		"StrictHostKeyChecking=yes", "GlobalKnownHostsFile=/dev/null", "UpdateHostKeys=no",
	} {
		if !strings.Contains(text, required+"\n") {
			t.Fatalf("trusted client omitted %q: %q", required, text)
		}
	}
	if matches, err := filepath.Glob(filepath.Join(root, "tmp", ".ssh-trust-*")); err != nil || len(matches) != 0 {
		t.Fatalf("temporary trust state leaked: %v, %v", matches, err)
	}
}

func TestManagedSSHTransportClassifiesChangedHostKeyAsIntegrityFailure(t *testing.T) {
	root := testkit.TempDir(t)
	store := ownerinventory.Connections{Root: root}
	trust := testSSHHostTrust(t, "owner.example")
	connection := ownerinventory.Connection{HostID: "owner-a", Destination: "owner-alias", Trust: &trust}
	if err := store.Write(connection); err != nil {
		t.Fatal(err)
	}
	program := filepath.Join(testkit.TempDir(t), "ssh")
	testkit.WriteFile(t, program, []byte(
		"#!/bin/sh\nprintf '%s\\n' 'REMOTE HOST IDENTIFICATION HAS CHANGED' >&2\nexit 255\n",
	), 0o700)
	client, err := store.TrustedSSHClient(connection, OwnerSSH{Program: program, ConnectTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Transport.Call(context.Background(), "", nil); !errors.Is(err, ownerinventory.ErrIntegrity) ||
		!strings.Contains(err.Error(), trust.Fingerprint) || !strings.Contains(err.Error(), "yard host repair") {
		t.Fatalf("changed SSH key was not classified as integrity failure: %v", err)
	}
}

func TestChangedSSHKeyRefreshDoesNotMutateConnectionCacheOrRouting(t *testing.T) {
	root := testkit.TempDir(t)
	store := ownerinventory.Connections{Root: root}
	trust := testSSHHostTrust(t, "owner.example")
	connection := ownerinventory.Connection{HostID: "owner-a", Destination: "owner-alias", Trust: &trust}
	snapshot := ownerinventory.Snapshot{FetchedAt: time.Now(), Inventory: fixtureInventory("owner-a", time.Now())}
	if err := store.Register(connection, snapshot); err != nil {
		t.Fatal(err)
	}
	routing := filepath.Join(root, "routing", "owner-a")
	if err := os.MkdirAll(routing, 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(routing, "state"), []byte("kept\n"), 0o600)
	connectionBefore, err := os.ReadFile(filepath.Join(root, "connections", "owner-a.json"))
	if err != nil {
		t.Fatal(err)
	}
	cacheBefore, err := os.ReadFile(filepath.Join(root, "owners", "owner-a.json"))
	if err != nil {
		t.Fatal(err)
	}
	program := filepath.Join(testkit.TempDir(t), "ssh")
	testkit.WriteFile(t, program, []byte(
		"#!/bin/sh\nprintf '%s\\n' 'REMOTE HOST IDENTIFICATION HAS CHANGED' >&2\nexit 255\n",
	), 0o700)
	client, err := store.TrustedSSHClient(connection, OwnerSSH{Program: program, ConnectTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ownerinventory.RefreshConnectionWithAliases(context.Background(), client, store, connection, time.Now(), nil, nil); !errors.Is(err, ownerinventory.ErrIntegrity) || !strings.Contains(err.Error(), trust.Fingerprint) ||
		!strings.Contains(err.Error(), "yard host repair") {
		t.Fatalf("changed key refresh = %v", err)
	}
	connectionAfter, err := os.ReadFile(filepath.Join(root, "connections", "owner-a.json"))
	if err != nil {
		t.Fatal(err)
	}
	cacheAfter, err := os.ReadFile(filepath.Join(root, "owners", "owner-a.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(connectionBefore, connectionAfter) || !bytes.Equal(cacheBefore, cacheAfter) {
		t.Fatal("changed SSH key mutated connection or cache")
	}
	if payload, err := os.ReadFile(filepath.Join(routing, "state")); err != nil || string(payload) != "kept\n" {
		t.Fatalf("changed SSH key mutated routing: %q, %v", payload, err)
	}
}

func TestAssessSSHHostKeyReadsTheKeyCapturedByOpenSSH(t *testing.T) {
	trust := testSSHHostTrust(t, "owner-alias")
	program := filepath.Join(testkit.TempDir(t), "ssh")
	script := `#!/bin/sh
known_hosts=
previous=
for argument do
  if [ "$previous" = -o ]; then
    case "$argument" in UserKnownHostsFile=*) known_hosts=${argument#*=} ;; esac
  fi
  previous=$argument
done
[ -n "$known_hosts" ] || exit 99
printf '%s\n' "$ASSESS_LINE" > "$known_hosts"
[ "$(stat -c %a "$known_hosts")" = 600 ] || exit 98
exit 255
`
	testkit.WriteFile(t, program, []byte(script), 0o700)
	t.Setenv("ASSESS_LINE", trust.KnownHostsLine)
	assessed, err := (OwnerSSH{Program: program, ConnectTimeout: time.Second}).AssessHostKey(
		context.Background(), testkit.TempDir(t), "owner-alias",
	)
	if err != nil || assessed.Fingerprint != trust.Fingerprint {
		t.Fatalf("assessment = %#v, %v", assessed, err)
	}
}

func TestPinnedOptionsOverrideTheOperatorConfiguration(t *testing.T) {
	trust := testSSHHostTrust(t, "owner.example")
	gate := func(context.Context, string, string) ([]string, error) {
		return []string{"-o", "UserKnownHostsFile=/gate", "-o", "ProxyCommand=proxy"}, nil
	}
	options, release, err := OwnerSSH{Program: "ssh"}.PinnedOptions(WithSSHTrust(t.Context(), gate), "owner-alias", trust)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(options, " ")
	for _, required := range []string{
		"StrictHostKeyChecking=yes", "GlobalKnownHostsFile=/dev/null", "KnownHostsCommand=none",
		"VerifyHostKeyDNS=no", "NoHostAuthenticationForLocalhost=no", "ControlPath=none", "ProxyCommand=proxy",
	} {
		if !strings.Contains(joined, "-o "+required) {
			t.Errorf("pinned options lack %s: %s", required, joined)
		}
	}
	// OpenSSH keeps the first value of an option.
	_, first, _ := strings.Cut(joined, "UserKnownHostsFile=")
	path, _, _ := strings.Cut(first, " ")
	if payload, err := os.ReadFile(path); err != nil || string(payload) != trust.KnownHostsLine+"\n" {
		t.Fatalf("pinned known_hosts = %q, %v", payload, err)
	}
	release()
	if _, err := os.Lstat(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("release kept the known_hosts file: %v", err)
	}
	if _, _, err := (OwnerSSH{}).PinnedOptions(t.Context(), "owner-alias", ownerinventory.SSHHostTrust{}); err == nil {
		t.Fatal("options without a pinned key")
	}
}
