package transport

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/safefs"
)

// OwnerSSH opens the controller's SSH transports to owner hosts.
type OwnerSSH struct {
	Program        string
	ConnectTimeout time.Duration
}

var _ ownerinventory.SSH = OwnerSSH{}

func (ssh OwnerSSH) Owner(destination, yard string, timeout time.Duration) (ports.RemoteTransport, error) {
	process, err := SSHYard(ssh.Program, destination, yard, ssh.ConnectTimeout)
	if err != nil {
		return nil, err
	}
	process.Timeout = timeout
	return process, nil
}

func (ssh OwnerSSH) Pinned(root, destination string, trust ownerinventory.SSHHostTrust, checkProxyTrust bool) ports.RemoteTransport {
	return &managedTrustTransport{
		root: root, program: ssh.Program,
		target: destination, knownHostsLine: trust.KnownHostsLine,
		timeout: ssh.ConnectTimeout, checkProxyTrust: checkProxyTrust,
	}
}

func (ssh OwnerSSH) PinnedOptions(
	ctx context.Context, destination string, trust ownerinventory.SSHHostTrust,
) ([]string, func(), error) {
	if err := trust.Validate(); err != nil {
		return nil, nil, err
	}
	proxy, err := SSHOptions(ctx, ssh.Program, destination)
	if err != nil {
		return nil, nil, err
	}
	knownHostsPath, release, err := pinnedKnownHosts("", trust.KnownHostsLine)
	if err != nil {
		return nil, nil, err
	}
	var options []string
	// OpenSSH keeps the first value of an option: these precede the gate's and
	// the operator's. The last three close the other sources of accepted keys.
	for _, option := range append(pinnedKeyOptions(knownHostsPath),
		"KnownHostsCommand=none", "VerifyHostKeyDNS=no", "NoHostAuthenticationForLocalhost=no") {
		options = append(options, "-o", option)
	}
	return append(options, proxy...), release, nil
}

// pinnedKnownHosts writes line as the only entry of a private known_hosts file
// below root, or below the system's temporary directory.
func pinnedKnownHosts(root, line string) (string, func(), error) {
	if root != "" {
		if err := os.MkdirAll(root, 0o700); err != nil {
			return "", nil, err
		}
	}
	temporary, err := os.MkdirTemp(root, ".ssh-trust-*")
	if err != nil {
		return "", nil, err
	}
	release := func() { _ = os.RemoveAll(temporary) }
	path := filepath.Join(temporary, "known_hosts")
	err = os.Chmod(temporary, 0o700)
	if err == nil {
		err = safefs.WriteFile(path, []byte(line+"\n"), safefs.Options{Durability: safefs.BestEffort})
	}
	if err != nil {
		release()
		return "", nil, err
	}
	return path, release, nil
}

func (ssh OwnerSSH) AssessHostKey(
	ctx context.Context, root, target string,
) (ownerinventory.SSHHostTrust, error) {
	temporaryRoot := filepath.Join(root, "tmp")
	if err := os.MkdirAll(temporaryRoot, 0o700); err != nil {
		return ownerinventory.SSHHostTrust{}, err
	}
	temporary, err := os.MkdirTemp(temporaryRoot, ".ssh-assessment-*")
	if err != nil {
		return ownerinventory.SSHHostTrust{}, err
	}
	defer os.RemoveAll(temporary)
	if err := os.Chmod(temporary, 0o700); err != nil {
		return ownerinventory.SSHHostTrust{}, err
	}
	knownHostsPath := filepath.Join(temporary, "known_hosts")
	knownHosts, err := os.OpenFile(knownHostsPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return ownerinventory.SSHHostTrust{}, err
	}
	if err := knownHosts.Close(); err != nil {
		return ownerinventory.SSHHostTrust{}, err
	}
	process, err := SSHHostKeyAssessment(ssh.Program, target, knownHostsPath, ssh.ConnectTimeout)
	if err != nil {
		return ownerinventory.SSHHostTrust{}, err
	}
	_, processErr := process.Call(ctx, "", nil)
	trust, trustErr := ownerinventory.ReadSSHHostTrust(knownHostsPath)
	if trustErr != nil {
		if processErr != nil {
			return ownerinventory.SSHHostTrust{}, fmt.Errorf("SSH host-key assessment failed: %w", processErr)
		}
		return ownerinventory.SSHHostTrust{}, trustErr
	}
	return trust, nil
}

type managedTrustTransport struct {
	root            string
	program         string
	target          string
	knownHostsLine  string
	timeout         time.Duration
	environment     []string
	checkProxyTrust bool
}

func (transport *managedTrustTransport) Call(
	ctx context.Context, _ string, request []byte,
) ([]byte, error) {
	knownHostsPath, release, err := pinnedKnownHosts(transport.root, transport.knownHostsLine)
	if err != nil {
		return nil, err
	}
	defer release()
	process, err := SSHPinned(
		transport.program, transport.target, knownHostsPath, transport.timeout,
	)
	if err != nil {
		return nil, err
	}
	process.Env = transport.environment
	if transport.checkProxyTrust {
		options, err := SSHOptions(ctx, transport.program, transport.target)
		if err != nil {
			return nil, err
		}
		// Preserve this client's exact identity proof even if a concurrent host
		// repair replaces the connection while proxy trust is being confirmed.
		prefix := []string{"-o", "UserKnownHostsFile=" + knownHostsPath, "-o", "GlobalKnownHostsFile=/dev/null"}
		process.Arguments = append(prefix, append(options, process.Arguments...)...)
		// Bound the RPC after any interactive proxy-key confirmation.
		process.Timeout = 8 * time.Second
	}
	response, err := process.Call(ctx, "", request)
	if err != nil && HostKeyChanged(err.Error()) {
		return response, fmt.Errorf(
			"%w: OwnerHost SSH server key changed (expected %s); run yard host repair",
			ownerinventory.ErrIntegrity, fingerprintFromKnownHostsLine(transport.knownHostsLine),
		)
	}
	return response, err
}

func fingerprintFromKnownHostsLine(line string) string {
	trust, err := ownerinventory.NewSSHHostTrust(line)
	if err != nil {
		return "unknown"
	}
	return trust.Fingerprint
}

// HostKeyChanged reports that OpenSSH refused the server key with message.
func HostKeyChanged(message string) bool {
	message = strings.ToLower(message)
	return strings.Contains(message, "remote host identification has changed") ||
		strings.Contains(message, "host key verification failed") ||
		strings.Contains(message, "offending ") && strings.Contains(message, "key")
}
