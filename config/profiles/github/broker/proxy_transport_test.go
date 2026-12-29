package githubbroker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func (fixture *sshForwardFixture) channel(t *testing.T) (ssh.Channel, error) {
	t.Helper()
	fixture.connectionMu.Lock()
	connection := fixture.connection
	fixture.connectionMu.Unlock()
	channel, requests, err := connection.OpenChannel("forwarded-streamlocal@openssh.com", ssh.Marshal(struct{ Path, Reserved string }{GuestSocket("dev"), ""}))
	if err == nil {
		go ssh.DiscardRequests(requests)
	}
	return channel, err
}

func TestRunServerProxyModeReportsItAndLimitsConnections(t *testing.T) {
	fixture := newSSHForwardFixture(t, false)
	defer fixture.Close()
	root := t.TempDir()
	knownHosts := filepath.Join(root, "known_hosts")
	line := fmt.Sprintf("[127.0.0.1]:%d %s", fixture.port, ssh.MarshalAuthorizedKey(fixture.hostSigner.PublicKey()))
	if err := os.WriteFile(knownHosts, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	config, _ := json.Marshal(RuntimeConfig{AppConfig: filepath.Join(root, "missing.json"), SSHPort: fixture.port, Developer: "dev",
		IdentityFile: writeSSHPrivateKey(t, root, fixture.userPrivate), KnownHostsFile: knownHosts, AccessMode: accessProxy})
	path := filepath.Join(root, "transport.json")
	if err := os.WriteFile(path, config, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- RunServer(ctx, path) }()
	defer func() { cancel(); <-done }()
	for _, result := range []chan error{fixture.forwarded, fixture.httpResult} {
		select {
		case err := <-result:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("broker did not serve the yard socket")
		}
	}
	ask := func(channel ssh.Channel) string {
		_, _ = io.WriteString(channel, "GET /status HTTP/1.1\r\nHost: github-broker\r\nConnection: close\r\n\r\n")
		answer, _ := io.ReadAll(channel)
		return string(answer)
	}
	var open []ssh.Channel
	for len(open) <= proxyConnections {
		channel, err := fixture.channel(t)
		if err != nil {
			break
		}
		open = append(open, channel)
	}
	if len(open) != proxyConnections {
		t.Fatalf("%d connections were accepted", len(open))
	}
	if answer := ask(open[0]); !strings.Contains(answer, `"mode":"proxy"`) || !strings.Contains(answer, `"configured":false`) {
		t.Fatalf("status = %q", answer)
	}
	// The slot of a finished connection serves the next one.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if channel, err := fixture.channel(t); err == nil {
			_ = channel.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a finished connection kept its slot")
		}
	}
}

func TestRunServerRejectsUnknownAccessMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transport.json")
	config, _ := json.Marshal(RuntimeConfig{AppConfig: "/x", SSHPort: 1, Developer: "dev", AccessMode: "both"})
	if err := os.WriteFile(path, config, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RunServer(t.Context(), path); err == nil || !strings.Contains(err.Error(), "invalid GitHub broker transport") {
		t.Fatalf("RunServer() = %v", err)
	}
}

// A yard process that stops reading must not keep its connection slot.
func TestStalledYardReaderFreesItsSlot(t *testing.T) {
	forward := newSSHForwardFixture(t, false)
	defer forward.Close()
	connection, err := ssh.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", forward.port), &ssh.ClientConfig{User: "dev",
		Auth: []ssh.AuthMethod{ssh.PublicKeys(forward.userSigner)}, HostKeyCallback: ssh.FixedHostKey(forward.hostSigner.PublicKey())})
	if err != nil {
		t.Fatal(err)
	}
	fixture := newProxyFixture(t)
	fixture.proxy.idle = 300 * time.Millisecond
	fixture.serve(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.Copy(w, zeros{}) })
	listener := transportListener{client: connection, incoming: connection.HandleChannelOpen("forwarded-streamlocal@openssh.com"), socket: GuestSocket("dev"), slots: make(chan struct{}, 1)}
	server := &http.Server{Handler: fixture.proxy}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()
	var stalled ssh.Channel
	for deadline := time.Now().Add(5 * time.Second); stalled == nil; {
		forward.connectionMu.Lock()
		ready := forward.connection != nil
		forward.connectionMu.Unlock()
		if ready {
			if stalled, err = forward.channel(t); err != nil {
				t.Fatal(err)
			}
		} else if time.Now().After(deadline) {
			t.Fatal("no SSH connection")
		}
	}
	fmt.Fprintf(stalled, "GET /flood HTTP/1.1\r\nHost: api.github.com\r\nAuthorization: %s\r\n\r\n", selectorFor("owner/repo"))
	for deadline := time.Now().Add(20 * time.Second); len(listener.slots) != 0 || len(fixture.requests()) == 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("a stalled reader kept its slot")
		}
	}
	if _, err := forward.channel(t); err != nil {
		t.Fatal(err)
	}
}
