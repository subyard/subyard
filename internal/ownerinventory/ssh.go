package ownerinventory

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"github.com/Subyard/Subyard/internal/ports"
)

// SSH opens the controller's SSH transports to owner hosts.
type SSH interface {
	// Owner reaches the yard engine at a destination through the operator's SSH
	// configuration and the caller's SSH trust gate. An empty yard is the
	// owner's own; a timeout of 0 leaves the bound to the context.
	Owner(destination, yard string, timeout time.Duration) (ports.RemoteTransport, error)
	// AssessHostKey reads the server key OpenSSH negotiates with a destination,
	// without authenticating. It keeps its temporary files below root.
	AssessHostKey(ctx context.Context, root, destination string) (SSHHostTrust, error)
	// Pinned accepts only the server key in trust and reports another one as
	// ErrIntegrity. An empty root uses the system's temporary directory;
	// checkProxyTrust also applies the caller's trust gate to proxy hops.
	Pinned(root, destination string, trust SSHHostTrust, checkProxyTrust bool) ports.RemoteTransport
	// PinnedOptions returns ssh options that accept only the server key in
	// trust, whatever the operator's SSH configuration and known_hosts say, and
	// that apply the caller's trust gate to proxy hops. release removes the
	// file the options name.
	PinnedOptions(ctx context.Context, destination string, trust SSHHostTrust) (options []string, release func(), err error)
}

func (store Connections) TrustedSSHClient(
	connection Connection, ssh SSH,
) (Client, error) {
	return store.trustedSSHClient(connection, ssh, false)
}

// TrustedSSHClientReadOnly uses the registered pin without recovery or persistent
// transport files. Its caller supplies a read-only SSH trust gate for proxy hops.
func (store Connections) TrustedSSHClientReadOnly(
	connection Connection, ssh SSH,
) (Client, error) {
	return store.trustedSSHClient(connection, ssh, true)
}

func (store Connections) trustedSSHClient(
	connection Connection, ssh SSH, readOnly bool,
) (Client, error) {
	trust, err := connection.RequireTrust()
	if err != nil {
		return Client{}, err
	}
	var registered []Connection
	if readOnly {
		registered, err = store.ListReadOnly()
	} else {
		registered, err = store.List()
	}
	if err != nil {
		return Client{}, err
	}
	matched := false
	for _, current := range registered {
		if current.HostID != connection.HostID {
			continue
		}
		currentTrust, trustErr := current.RequireTrust()
		if trustErr != nil || current.Destination != connection.Destination ||
			currentTrust.Fingerprint != trust.Fingerprint ||
			currentTrust.KnownHostsLine != trust.KnownHostsLine {
			return Client{}, errors.New("owner connection changed before trusted SSH client creation")
		}
		matched = true
		break
	}
	if !matched {
		return Client{}, errors.New("owner connection is not registered")
	}
	root := filepath.Join(store.Root, "tmp")
	if readOnly {
		root = ""
	}
	return Client{
		Transport:           ssh.Pinned(root, connection.Destination, trust, true),
		verifiedFingerprint: trust.Fingerprint,
	}, nil
}

func CandidateSSHClient(
	root, target string, trust SSHHostTrust, ssh SSH,
) (Client, error) {
	if err := trust.Validate(); err != nil {
		return Client{}, err
	}
	return Client{
		Transport:           ssh.Pinned(filepath.Join(root, "tmp"), target, trust, false),
		verifiedFingerprint: trust.Fingerprint,
	}, nil
}
