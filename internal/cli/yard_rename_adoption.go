package cli

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Subyard/Subyard/internal/adapters/credentialruntime"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
)

// aliasRegistrations exposes the controller registrations that name owner
// yards to owner yard rename adoption: alias registrations and SSH credential
// peers. An alias names its owner yard by OWNER_YARD_NAME; adoption rewrites
// that one assignment and keeps every other line of the file. An alias from
// the Git settings source stays as the source has it: Subyard never writes
// that source, so adoption reports the edit it needs.
type aliasRegistrations struct {
	cli    *CLI
	loaded config.Loaded
	ctx    context.Context
}

func (cli *CLI) aliasRegistrations(ctx context.Context, loaded config.Loaded) ownerinventory.AliasRegistrations {
	return aliasRegistrations{cli: cli, loaded: loaded, ctx: ctx}
}

func (aliases aliasRegistrations) records(destination string) ([]domain.RemoteRecord, error) {
	records, err := aliases.cli.remoteControl(aliases.loaded, 0).List(aliases.ctx)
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

func (aliases aliasRegistrations) Yards(destination string) ([]string, error) {
	records, err := aliases.records(destination)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(records))
	for _, record := range records {
		names = append(names, firstNonempty(record.Spec.OwnerYardName, "default"))
	}
	peers, err := aliases.peers()
	if err != nil || peers == nil {
		return names, err
	}
	yards, err := peers.SSHPeerYards(destination)
	return append(names, yards...), err
}

func (aliases aliasRegistrations) Move(destination, old, renamed string) ([]string, error) {
	records, err := aliases.records(destination)
	if err != nil {
		return nil, err
	}
	configHome := aliases.loaded.Context.Paths.ConfigHome
	gitSettings := filepath.Join(configHome, config.GitSettingsRelativePath) + string(filepath.Separator)
	var notices []string
	for _, record := range records {
		if firstNonempty(record.Spec.OwnerYardName, "default") != old {
			continue
		}
		if strings.HasPrefix(record.Path, gitSettings) {
			notices = append(notices, fmt.Sprintf("alias %s addresses yard %s, which its owner renamed to %s; set OWNER_YARD_NAME=%s in %s in the Git settings source, then run yard config sync",
				filepath.Base(filepath.Dir(record.Path)), old, renamed, renamed, strings.TrimPrefix(record.Path, configHome+string(filepath.Separator))))
			continue
		}
		if err := ownerinventory.MoveAliasYard(configHome, record.Path, old, renamed); err != nil {
			return notices, err
		}
	}
	peers, err := aliases.peers()
	if err != nil || peers == nil {
		return notices, err
	}
	return notices, peers.MoveSSHPeerYard(aliases.ctx, destination, old, renamed)
}

// peers is this host's credential runtime, or nil when it has no peers.
func (aliases aliasRegistrations) peers() (*credentialruntime.Runtime, error) {
	runtime, err := aliases.cli.credentialRuntime(aliases.loaded)
	if err != nil {
		return nil, fmt.Errorf("read credential peers: %w", err)
	}
	return runtime, nil
}

var adoptionWarningMu sync.Mutex

// warnAdoption prints a conflict of a yard rename adoption; owner refreshes
// run concurrently.
func (cli *CLI) warnAdoption(message string) {
	adoptionWarningMu.Lock()
	defer adoptionWarningMu.Unlock()
	fmt.Fprintf(cli.options.Stderr, "warning: %s\n", message)
}
