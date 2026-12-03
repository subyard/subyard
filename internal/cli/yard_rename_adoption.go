package cli

import (
	"context"
	"errors"
	"fmt"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/yardnetwork"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/blang/semver/v4"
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
		result = append(result, ownerinventory.AliasRewrite{Path: record.Path, Old: firstNonempty(record.Spec.OwnerYardName, "default"), New: renamed})
	}
	return result, nil
}

// refusePendingYardRenameAdoption keeps an update or rollback from activating
// a release while a controller yard rename adoption is unfinished: an older
// release would not recognize the journal. The current engine refuses before
// any release takes over, with a downgrade's network refusals; without this
// refusal those join the release preparation's own.
func (cli *CLI) refusePendingYardRenameAdoption(ctx context.Context, dataHome, handler string, arguments []string, readOnly bool) (int, bool) {
	if readOnly || dataHome == "" || !slices.Contains([]string{"@update", "@current-migration"}, handler) {
		return 0, false
	}
	var refusal error
	pending, err := (ownerinventory.Connections{Root: filepath.Join(dataHome, "owner-inventory")}).InspectPendingRecovery()
	if err != nil {
		refusal = fmt.Errorf("inspect owner inventory journals: %w", err)
	} else if slices.Contains(pending, ownerinventory.YardAdoptionJournalName) {
		refusal = errors.New("a yard rename adoption is pending; finish it with yard host list before update, migration or rollback")
	}
	if refusal == nil {
		return 0, false
	}
	var network error
	if handler == "@update" {
		network = cli.downgradeNetworkRefusals(ctx, arguments)
	}
	cli.errorf("%v", domain.CollectRefusals(refusal, network))
	return 1, true
}

// downgradeNetworkRefusals holds a rollback or an older --version until every
// renamed yard's isolation ACL carries its current name. The release
// preparation collects them with its own refusals.
func (cli *CLI) downgradeNetworkRefusals(ctx context.Context, arguments []string) error {
	if !slices.Contains(arguments, "--rollback") && !olderVersionSelected(arguments, Version) {
		return nil
	}
	return cli.formerACLLabelRefusals(ctx)
}

// olderVersionSelected reports an update --version that selects a release
// older than the running one: a downgrade like a rollback. An unparsable
// version is not a downgrade this check can name.
func olderVersionSelected(arguments []string, current string) bool {
	selected := ""
	for index, argument := range arguments {
		if value, ok := strings.CutPrefix(argument, "--version="); ok {
			selected = value
		} else if argument == "--version" && index+1 < len(arguments) {
			selected = arguments[index+1]
		}
	}
	target, targetErr := semver.Parse(strings.TrimPrefix(selected, "v"))
	running, runningErr := semver.Parse(strings.TrimPrefix(current, "v"))
	return selected != "" && targetErr == nil && runningErr == nil && target.LT(running)
}

// formerACLLabelRefusals names each renamed yard whose isolation ACL still
// carries its former name: an older release reads neither the recorded label
// nor a policy that holds one.
func (cli *CLI) formerACLLabelRefusals(ctx context.Context) error {
	service := cli.yardRenameNetwork()
	if service == nil {
		return nil
	}
	// A host without an Incus installation holds no network policy. One whose
	// policy cannot be read might hold a label an older release cannot read.
	if ports.LocalInstallationAbsent(service.Host) {
		return nil
	}
	stored, err := service.Host.ReadPolicy(ctx)
	if errors.Is(err, yardnetwork.ErrPolicyStoreAbsent) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("network policy could not be read (%v); retry when Incus is available", err)
	}
	var refusals []error
	for _, binding := range stored.Policy.Bindings {
		if binding.ACLLabel != "" {
			refusals = append(refusals, fmt.Errorf("yard %s: its isolation network ACL still carries its former name %s, which an older release cannot read; run yard network reconcile, which briefly restarts yard %s and rewrites the ACL, then retry the move to the older release",
				binding.Yard.Name, binding.ACLLabel, binding.Yard.Name))
		}
	}
	return domain.CollectRefusals(refusals...)
}

// inspectYardAdoptionConflicts reports what the last refresh of each owner
// decided it could not adopt: a problem or an ambiguity keeps controller
// state under the old name until the next refresh resolves it.
func inspectYardAdoptionConflicts(data string) []domain.Inspected {
	store := ownerinventory.Connections{Root: filepath.Join(data, "owner-inventory")}
	problems, err := store.YardAdoptionProblems()
	result := domain.InspectionRead("owners.yard-rename.problems.read", "owner-inventory", err)
	for _, hostID := range slices.Sorted(maps.Keys(problems)) {
		for index, line := range strings.Split(problems[hostID], "\n") {
			result = append(result, domain.Inspected{Key: fmt.Sprintf("owners.%s.yard-rename.%d", domain.InspectionName(hostID), index+1), State: domain.InspectedBlocked, Resource: hostID,
				Message: line, Next: "resolve it on the owner or in the named controller state; the next yard host list retries the adoption"})
		}
	}
	return result
}
