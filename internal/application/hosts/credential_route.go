package hosts

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
)

// RegisteredHost returns the connected host hostID, if this controller has one.
func (service Service) RegisteredHost(loaded config.Loaded, hostID string) (ownerinventory.Connection, bool, error) {
	connection, _, err := registeredHost(loaded, func(connection ownerinventory.Connection) bool { return connection.HostID == hostID })
	return connection, connection.HostID != "", err
}

// registeredHost returns the first connected host that matches, and all of them.
func registeredHost(loaded config.Loaded, matches func(ownerinventory.Connection) bool) (ownerinventory.Connection, []ownerinventory.Connection, error) {
	store := ownerinventory.Connections{Root: filepath.Join(loaded.Context.Paths.DataHome, "owner-inventory")}
	connections, err := store.ListReadOnly()
	if err != nil {
		return ownerinventory.Connection{}, nil, fmt.Errorf("read connected hosts: %w", err)
	}
	for _, connection := range connections {
		if matches(connection) {
			return connection, connections, nil
		}
	}
	return ownerinventory.Connection{}, connections, nil
}

// VerifyCredentialHost proves over the pinned SSH key that the connected host
// hostID may take part in credential trust, and returns its connection. Its
// errors never repeat what the SSH client or the host printed.
func (service Service) VerifyCredentialHost(ctx context.Context, loaded config.Loaded, hostID string) (ownerinventory.Connection, error) {
	var refused ownerinventory.Connection
	connection, connections, err := registeredHost(loaded, func(connection ownerinventory.Connection) bool { return connection.HostID == hostID })
	if err != nil {
		return refused, err
	}
	if connection.HostID == "" {
		return refused, fmt.Errorf("host %q is not connected; run yard host add for it", hostID)
	}
	if connection.Trust == nil {
		return refused, unpinnedHost(connection)
	}
	var refusals []error
	for _, other := range connections {
		if other.HostID != hostID && other.Trust != nil && other.Trust.Fingerprint == connection.Trust.Fingerprint {
			refusals = append(refusals, fmt.Errorf("hosts %q and %q have the same SSH server key %s; give each host its own key and run yard host repair",
				hostID, other.HostID, other.Trust.Fingerprint))
		}
	}
	store := ownerinventory.Connections{Root: filepath.Join(loaded.Context.Paths.DataHome, "owner-inventory")}
	client, err := store.TrustedSSHClientReadOnly(connection, service.SSH())
	if err != nil {
		return refused, domain.CollectRefusals(append(refusals, err)...)
	}
	fetched, err := client.FetchForConnection(ctx, connection)
	switch {
	case ctx.Err() != nil:
		return refused, ctx.Err()
	case errors.Is(err, ownerinventory.ErrIntegrity):
		refusals = append(refusals, fmt.Errorf("the SSH server key of host %q is not the pinned %s, or its answer is invalid; check the host, then run yard host repair %s",
			hostID, connection.Trust.Fingerprint, hostID))
	case err != nil:
		refusals = append(refusals, fmt.Errorf("host %q at %s does not answer over its pinned SSH key; check that it is on and that yard works there", hostID, connection.Destination))
	case fetched.Rename != nil:
		refusals = append(refusals, fmt.Errorf("the host at %s now calls itself %q, not %q; run yard host repair %s", connection.Destination, fetched.Inventory.HostID, hostID, hostID))
	}
	if err := domain.CollectRefusals(refusals...); err != nil {
		return refused, err
	}
	return connection, nil
}

// CredentialSSH returns the ssh options that reach the connected host at
// destination over its currently pinned server key. A destination without a
// pinned host is refused: a pinned route never falls back to known_hosts.
func (service Service) CredentialSSH(ctx context.Context, loaded config.Loaded, destination string) ([]string, func(), error) {
	connection, _, err := registeredHost(loaded, func(connection ownerinventory.Connection) bool { return connection.Destination == destination })
	if err != nil {
		return nil, nil, err
	}
	if connection.HostID == "" {
		return nil, nil, fmt.Errorf("no connected host is registered at %s; run yard host add %s, or untrust the peer", destination, destination)
	}
	if connection.Trust == nil {
		return nil, nil, unpinnedHost(connection)
	}
	options, release, err := service.SSH().PinnedOptions(ctx, destination, *connection.Trust)
	if err != nil && ctx.Err() == nil && !errors.Is(err, domain.ErrOperationDeclined) {
		err = fmt.Errorf("the SSH route to host %q at %s cannot be prepared; check its jump hosts with ssh", connection.HostID, destination)
	}
	return options, release, err
}

func unpinnedHost(connection ownerinventory.Connection) error {
	return fmt.Errorf("host %q has no pinned SSH key; run yard host add %s", connection.HostID, connection.Destination)
}
