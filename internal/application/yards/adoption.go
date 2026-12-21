package yards

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/ports"
)

// Credentials are the credential records of this host that name yards.
type Credentials interface {
	// AssignedToYard lists the exclusive credentials assigned to a yard.
	AssignedToYard(ctx context.Context, yard string) ([]domain.CredentialYardAssignment, error)
	KeyYardByID(ctx context.Context, yard, id string) error
	SSHPeerYards(destination string) ([]string, error)
	MoveSSHPeerYard(ctx context.Context, destination, old, renamed string) error
}

// AliasRegistrations exposes the controller registrations that name owner
// yards to owner yard rename adoption: alias registrations and SSH credential
// peers. An alias names its owner yard by OWNER_YARD_NAME; adoption rewrites
// that one assignment and keeps every other line of the file. An alias from
// the Git settings source stays as the source has it: Subyard never writes
// that source, so adoption reports the edit it needs.
type AliasRegistrations struct {
	Context     context.Context
	Loaded      config.Loaded
	Remotes     func() ports.RemoteControl
	Credentials func(config.Loaded) (Credentials, error)
}

var _ ownerinventory.AliasRegistrations = AliasRegistrations{}

func (aliases AliasRegistrations) records(destination string) ([]domain.RemoteRecord, error) {
	records, err := aliases.Remotes().List(aliases.Context)
	if err != nil {
		return nil, err
	}
	var result []domain.RemoteRecord
	for _, record := range records {
		if record.Remote && record.Spec.OwnerEndpoint == destination && record.Path != "" {
			result = append(result, record)
		}
	}
	return result, nil
}

func (aliases AliasRegistrations) Yards(destination string) ([]string, error) {
	records, err := aliases.records(destination)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(records))
	for _, record := range records {
		names = append(names, cmp.Or(record.Spec.OwnerYardName, "default"))
	}
	peers, err := aliases.peers()
	if err != nil {
		return names, err
	}
	yards, err := peers.SSHPeerYards(destination)
	return append(names, yards...), err
}

func (aliases AliasRegistrations) Move(destination, old, renamed string) ([]string, error) {
	records, err := aliases.records(destination)
	if err != nil {
		return nil, err
	}
	configHome := aliases.Loaded.Context.Paths.ConfigHome
	gitSettings := filepath.Join(configHome, config.GitSettingsRelativePath) + string(filepath.Separator)
	var notices []string
	for _, record := range records {
		if cmp.Or(record.Spec.OwnerYardName, "default") != old {
			continue
		}
		if strings.HasPrefix(record.Path, gitSettings) {
			alias := filepath.Base(filepath.Dir(record.Path))
			notices = append(notices, fmt.Sprintf("alias %s addresses yard %s, which its owner renamed to %s; set OWNER_YARD_NAME=%s in yards/%s/config.env in the Git settings source, then run yard config sync",
				alias, old, renamed, renamed, alias))
			continue
		}
		if err := ownerinventory.MoveAliasYard(configHome, record.Path, old, renamed); err != nil {
			return notices, err
		}
	}
	peers, err := aliases.peers()
	if err != nil {
		return notices, err
	}
	return notices, peers.MoveSSHPeerYard(aliases.Context, destination, old, renamed)
}

// peers is this host's credential runtime.
func (aliases AliasRegistrations) peers() (Credentials, error) {
	runtime, err := aliases.Credentials(aliases.Loaded)
	if err != nil {
		return nil, fmt.Errorf("read credential peers: %w", err)
	}
	return runtime, nil
}
