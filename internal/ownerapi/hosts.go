package ownerapi

import (
	"path/filepath"
	"time"

	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
)

// Host is one registered connection to another owner host.
type Host struct {
	HostID      string `json:"hostId"`
	Endpoint    string `json:"endpoint"`
	Key         string `json:"key"`
	Fingerprint string `json:"fingerprint,omitempty"`
	// CachedAt is absent when no inventory is cached or the cache is invalidated.
	CachedAt  *time.Time `json:"cachedAt,omitempty"`
	YardCount int        `json:"yardCount"`
}

type HostList struct {
	SchemaVersion int `json:"schemaVersion"`
	// HostID is the host whose registry this is.
	HostID string `json:"hostId"`
	Hosts  []Host `json:"hosts"`
}

// HostList reads the registry and the cached inventories. It contacts no host.
func (service Service) HostList() (HostList, error) {
	paths := service.Loaded.Context.Paths
	hostID, _, err := configsync.ResolveHostID(paths.ConfigHome, service.Environment)
	if err != nil {
		return HostList{}, err
	}
	root := filepath.Join(paths.DataHome, "owner-inventory")
	connections, err := ownerinventory.Connections{Root: root}.ListReadOnly()
	if err != nil {
		return HostList{}, err
	}
	result := HostList{SchemaVersion: 1, HostID: hostID, Hosts: make([]Host, 0, len(connections))}
	for _, connection := range connections {
		host := Host{HostID: connection.HostID, Endpoint: connection.Destination, Key: "unpinned"}
		if connection.Trust != nil {
			host.Key, host.Fingerprint = "pinned", connection.Trust.Fingerprint
		}
		if snapshot, err := (ownerinventory.Cache{Root: root}).Read(connection.HostID); err == nil {
			host.YardCount = len(snapshot.Inventory.Yards)
			if !snapshot.Invalidated() {
				fetched := snapshot.FetchedAt.UTC()
				host.CachedAt = &fetched
			}
		}
		result.Hosts = append(result.Hosts, host)
	}
	return result, nil
}

// NamePeerHosts sets the HostID of every active SSH peer whose destination is
// a connected host. An unreadable registry leaves the peers unnamed.
func (service Service) NamePeerHosts(peers []domain.CredentialPeerTrust) {
	root := filepath.Join(service.Loaded.Context.Paths.DataHome, "owner-inventory")
	connections, err := ownerinventory.Connections{Root: root}.ListReadOnly()
	if err != nil {
		return
	}
	for index, peer := range peers {
		for _, connection := range connections {
			if peer.Destination != "" && connection.Destination == peer.Destination {
				peers[index].HostID = connection.HostID
			}
		}
	}
}
