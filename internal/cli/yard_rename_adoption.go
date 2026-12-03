package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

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

func (aliases aliasRegistrations) Rewrites(destination string, renames []ownerinventory.YardRename) ([]ownerinventory.AliasRewrite, error) {
	records, err := aliases.records(destination)
	if err != nil {
		return nil, err
	}
	target := make(map[string]string, len(renames))
	for _, rename := range renames {
		target[rename.Old] = rename.New
	}
	var result []ownerinventory.AliasRewrite
	for _, record := range records {
		renamed, ok := target[firstNonempty(record.Spec.OwnerYardName, "default")]
		if !ok {
			continue
		}
		// Alias settings are local-only; a registration below the Git cache would
		// be restored by the next config sync, so it is never rewritten there.
		if strings.HasPrefix(record.Path, filepath.Join(aliases.loaded.Context.Paths.ConfigHome, config.GitSettingsRelativePath)+string(filepath.Separator)) {
			return nil, fmt.Errorf("alias %s is registered in the Git configuration cache; register it locally", record.Spec.LegacyAlias)
		}
		info, err := os.Lstat(record.Path)
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("alias registration %s is not a regular file", record.Path)
		}
		content, err := os.ReadFile(record.Path)
		if err != nil {
			return nil, err
		}
		after, err := aliases.cli.catalog.EditPersistentAssignmentsContent(record.Path, content, []config.PersistentAssignment{{Name: "OWNER_YARD_NAME", Value: renamed}})
		if err != nil {
			return nil, fmt.Errorf("rewrite alias %s: %w", record.Spec.LegacyAlias, err)
		}
		sum := sha256.Sum256(content)
		result = append(result, ownerinventory.AliasRewrite{
			Path: record.Path, BeforeDigest: hex.EncodeToString(sum[:]), After: after, Mode: uint32(info.Mode().Perm()),
		})
	}
	return result, nil
}

// refusePendingYardRenameAdoption keeps an update or rollback from activating
// a release while a controller yard rename adoption is unfinished: an older
// release would not recognize the journal.
func (cli *CLI) refusePendingYardRenameAdoption(dataHome, handler string, readOnly bool) (int, bool) {
	if readOnly || dataHome == "" || !slices.Contains([]string{"@update", "@current-migration"}, handler) {
		return 0, false
	}
	pending, err := (ownerinventory.Connections{Root: filepath.Join(dataHome, "owner-inventory")}).InspectPendingRecovery()
	if err != nil {
		cli.errorf("inspect owner inventory journals: %v", err)
		return 1, true
	}
	if slices.Contains(pending, ownerinventory.YardAdoptionJournalName) {
		cli.errorf("a yard rename adoption is pending; finish it with yard host list before update, migration or rollback")
		return 1, true
	}
	return 0, false
}

// inspectYardAdoptionConflicts reports owner yard renames a controller cannot
// follow automatically. Each conflict keeps controller state under the old
// name until the operator resolves the ambiguity on the owner.
func inspectYardAdoptionConflicts(data string) []domain.Inspected {
	store := ownerinventory.Connections{Root: filepath.Join(data, "owner-inventory")}
	connections, err := store.ListReadOnly()
	result := domain.InspectionRead("owners.yard-rename.read", "owner-inventory", err)
	problems, err := store.YardAdoptionProblems()
	result = append(result, domain.InspectionRead("owners.yard-rename.problems.read", "owner-inventory", err)...)
	for _, hostID := range slices.Sorted(maps.Keys(problems)) {
		result = append(result, domain.Inspected{Key: "owners." + domain.InspectionName(hostID) + ".yard-rename.adoption", State: domain.InspectedBlocked, Resource: hostID,
			Message: problems[hostID], Next: "fix the reported problem; the next yard host list retries the adoption"})
	}
	for _, connection := range connections {
		snapshot, err := (ownerinventory.Cache{Root: store.Root}).Read(connection.HostID)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		routed, routedErr := store.RoutedYardNames(connection.HostID)
		key := "owners." + domain.InspectionName(connection.HostID) + ".yard-rename"
		result = append(result, domain.InspectionRead(key+".read", connection.HostID, errors.Join(err, routedErr))...)
		if err != nil || routedErr != nil {
			continue
		}
		known := append(slices.Collect(maps.Keys(connection.Yards)), routed...)
		plan := ownerinventory.PlanYardAdoption(connection, known, nil, snapshot.Inventory)
		for index, conflict := range plan.Conflicts {
			result = append(result, domain.Inspected{Key: fmt.Sprintf("%s.%d", key, index+1), State: domain.InspectedBlocked, Resource: connection.HostID,
				Message: conflict.Error(), Next: "give the renamed yard a name no other yard uses on the owner, then refresh with yard host list"})
		}
	}
	return result
}
