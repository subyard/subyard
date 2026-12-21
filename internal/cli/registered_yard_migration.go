package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/migration"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/releasetransition"
)

func (cli *CLI) registeredYardMigration(request releasetransition.ProcessRequest, guestTmp bool, yard string) releasetransition.V2ActivationReconciler {
	return &migration.RegisteredYardMigration{Yard: yard, ConfigHome: request.ConfigHome, Resources: cli.resources, GuestTmp: guestTmp,
		LoadTargets: func(ctx context.Context, view releasetransition.V2SettingsSnapshotView) ([]migration.RegisteredYardTarget, error) {
			var files *config.ProspectiveFiles
			if view != nil {
				names, err := view.ListYards()
				if err != nil {
					return nil, err
				}
				for _, name := range names {
					if !domain.SafeName(name) {
						return nil, errors.New("invalid prospective yard name")
					}
				}
				files = &config.ProspectiveFiles{Root: request.ConfigHome, Yards: names, ReadSnapshot: view.ReadSnapshot}
			}
			if yard == legacyTestYardName {
				return nil, nil
			}
			// An older parent passes its own resolved settings; they are not overrides.
			operation := cli.releaseActivationOperation()
			loaded, err := operation.resolveReleaseTransitionContext(ctx, yard, request.ConfigHome, files)
			if err != nil {
				return nil, fmt.Errorf("yard %s: %w", yard, err)
			}
			// A yard left to its init is still migrated: this owner changes only
			// host-side Incus metadata, from the desired context, as outside repair.
			if loaded.Context.AccessKind == domain.AccessRemote {
				return nil, nil
			}
			runtime, ok := operation.initPlatform(loaded, nil).(reconcileruntime.Runtime)
			if !ok {
				return nil, fmt.Errorf("yard %s: registered yard native runtime is unavailable", yard)
			}
			return []migration.RegisteredYardTarget{{Loaded: loaded, Runtime: runtime}}, nil
		}}
}

// retiredLeftoversActivation removes removed components' leftovers from every
// installed local yard. A yard whose own configuration cannot load is reported
// by the yard-scoped owners and is left out here.
func (cli *CLI) retiredLeftoversActivation(request releasetransition.ProcessRequest) releasetransition.V2ActivationReconciler {
	return retiredLeftoversActivation{cli: cli, RetiredLeftovers: &migration.RetiredLeftovers{RepositoryRoot: cli.options.RepositoryRoot, Stderr: cli.options.Stderr,
		LoadTargets: func(ctx context.Context) ([]migration.RegisteredYardTarget, error) {
			operation := cli.releaseActivationOperation()
			_, targets, _, err := operation.tolerantActivationTargets(ctx, "default", request.ConfigHome, true, nil, false)
			if err != nil {
				return nil, err
			}
			incus, executor := operation.statusPorts()
			if ports.LocalInstallationAbsent(incus) {
				return nil, nil
			}
			result := []migration.RegisteredYardTarget{}
			for _, target := range targets {
				if target.Loaded.Context.AccessKind == domain.AccessRemote || target.Name == legacyTestYardName {
					continue
				}
				runtime := reconcileruntime.Runtime{Incus: incus, Executor: executor, Yard: target.Loaded.Context}
				result = append(result, migration.RegisteredYardTarget{Loaded: target.Loaded, Runtime: runtime})
			}
			return result, nil
		}}}
}

type retiredLeftoversActivation struct {
	*migration.RetiredLeftovers
	cli *CLI
}

func (owner retiredLeftoversActivation) activationConfiguration() *CLI { return owner.cli }

// Run the current transition before the strict release/ordinary-init gates.
// A missing yard or installation remains the normal fresh-init path.
func (cli *CLI) finishRegisteredInitMigrations(ctx context.Context, yard string, arguments []string, yes bool) (int, error) {
	request, err := parseInitArguments(arguments)
	if err != nil || request.mode != initReconcile || request.profile != "" || request.continueLegacy {
		return -1, err
	}
	options, available, err := cli.mutationGateReleaseOptions()
	if err != nil || !available {
		return -1, err
	}
	if _, err := os.Stat(filepath.Join(options.RuntimeRoot, "current", "bin", "yard-engine")); errors.Is(err, os.ErrNotExist) {
		return -1, nil
	} else if err != nil {
		return -1, err
	}
	// This only selects missing compatibility work. Completed-history runtime
	// drift belongs to ordinary init and its fresh strict admission below.
	store, err := releasetransition.NewPOSIXV2Store(options.ConfigHome)
	if err != nil {
		return -1, err
	}
	complete, err := releaseSourceMigrationsComplete(filepath.Join(options.RuntimeRoot, "current"), store)
	if err != nil {
		return -1, err
	}
	if complete {
		snapshot, err := store.ReadCurrentJournal()
		if err != nil {
			return -1, err
		}
		if !snapshot.Exists {
			return -1, nil
		}
		journal, err := releasetransition.ParseJournal(snapshot.Payload)
		if err != nil {
			return -1, err
		}
		if journal.Checkpoint == releasetransition.JournalComplete {
			return -1, nil
		}
	}
	loaded, err := cli.resolveReleaseTransitionContext(ctx, yard, options.ConfigHome)
	if errors.Is(err, config.ErrUnknownYard) {
		return -1, nil
	}
	if err != nil {
		return -1, err
	}
	// A cold installation has no yard to migrate, with or without socket access.
	native, _ := cli.releaseActivationOperation().statusPorts()
	if ports.LocalInstallationAbsent(native) {
		return -1, nil
	}
	_, err = native.Instance(ctx, loaded.Context.IncusProject, loaded.Context.YardInstanceName)
	if errors.Is(err, ports.ErrInstanceNotFound) {
		return -1, nil
	}
	if errors.Is(err, domain.ErrIncusAccessDenied) {
		return -1, cli.localYardAccessRefusals(ctx, options.ConfigHome, native, yard, err)
	}
	if err != nil {
		return -1, err
	}
	definition, _ := cli.manifest.Lookup("migrate")
	// Init keeps its own plan and names its own provision continuation.
	cli.profileOfferSuppressed = true
	defer func() { cli.profileOfferSuppressed = false }()
	// Like direct migrate, compatibility work owns its admission before the ordinary gate.
	previousAdmission := cli.gateAdmitted
	cli.gateAdmitted = &gateAdmission{kind: admissionExempt}
	defer func() { cli.gateAdmitted = previousAdmission }()
	return cli.runCurrentMigration(ctx, definition, nil, false, yes || grammar.ConsentToken(arguments)), nil
}

// localYardAccessRefusals reports every local yard whose native state this
// account cannot read, in YardNames order (default first, then by name). When
// no local yard reports a denial (for example a remote selected yard), the
// selected yard's own denial still fails closed.
func (cli *CLI) localYardAccessRefusals(ctx context.Context, configHome string, native interface {
	Instance(context.Context, string, string) (ports.InstanceInfo, error)
}, selected string, denied error) error {
	names, err := config.YardNames(configHome)
	if err != nil {
		return err
	}
	var refusals []error
	for _, name := range names {
		loaded, err := cli.resolveReleaseTransitionContext(ctx, name, configHome)
		if err != nil {
			refusals = append(refusals, fmt.Errorf("yard %s: %w", name, err))
			continue
		}
		if loaded.Context.AccessKind == domain.AccessRemote {
			continue
		}
		_, err = native.Instance(ctx, loaded.Context.IncusProject, loaded.Context.YardInstanceName)
		if errors.Is(err, domain.ErrIncusAccessDenied) {
			refusals = append(refusals, domain.IncusAccessRefusal(name, err))
		}
	}
	if !slices.ContainsFunc(refusals, func(err error) bool { return errors.Is(err, domain.ErrIncusAccessDenied) }) {
		refusals = append(refusals, domain.IncusAccessRefusal(selected, denied))
	}
	return domain.CollectOrderedRefusals(refusals...)
}
