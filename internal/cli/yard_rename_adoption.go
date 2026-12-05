package cli

import (
	"context"
	"fmt"
	"sync"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
)

// aliasRegistrations exposes controller alias registrations to owner yard
// rename adoption. An alias names its owner yard by OWNER_YARD_NAME; adoption
// rewrites that one assignment and keeps every other line of the file.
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
	return names, nil
}

func (aliases aliasRegistrations) Move(destination, old, renamed string) error {
	records, err := aliases.records(destination)
	if err != nil {
		return err
	}
	for _, record := range records {
		if err := ownerinventory.MoveAliasYard(record.Path, old, renamed); err != nil {
			return err
		}
	}
	return nil
}

var adoptionWarningMu sync.Mutex

// warnAdoption prints a conflict of a yard rename adoption; owner refreshes
// run concurrently.
func (cli *CLI) warnAdoption(message string) {
	adoptionWarningMu.Lock()
	defer adoptionWarningMu.Unlock()
	fmt.Fprintf(cli.options.Stderr, "warning: %s\n", message)
}
