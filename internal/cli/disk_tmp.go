package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/application/yards"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/migration"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/releasetransition"
)

type pendingDiskTmp struct{ Power, UUID string }

// Pending state is read from the native marker, never from a saved exemption.
func (cli *CLI) pendingDiskTmpTargets(ctx context.Context, targets []settings.Target) (map[string]pendingDiskTmp, error) {
	found := map[string]pendingDiskTmp{}
	var refusals []error
	native, _ := cli.releaseActivationOperation().statusPorts()
	if ports.LocalInstallationAbsent(native) {
		return found, nil
	}
	for _, target := range targets {
		yard := target.Loaded.Context
		instance, err := native.Instance(ctx, yard.IncusProject, yard.YardInstanceName)
		if errors.Is(err, ports.ErrInstanceNotFound) {
			continue
		}
		if err != nil {
			refusals = append(refusals, err)
			continue
		}
		if instance.Config["user.subyard.disk_tmp"] == "v1" {
			continue
		}
		if instance.Config["user.subyard.disk_tmp"] != "" {
			refusals = append(refusals, fmt.Errorf("yard %s has foreign guest temporary policy metadata", target.Name))
			continue
		}
		if instance.Config["user.subyard.managed"] == "true" && domain.YardMarkerOwned(instance.Config, "user.subyard.name", target.Name, yards.LocalID(target.Loaded.Context)) {
			found[target.Name] = pendingDiskTmp{instance.Status, instance.Config["volatile.uuid"]}
		}
	}
	return found, domain.CollectRefusals(refusals...)
}

func diskTmpWarnings(found map[string]pendingDiskTmp, targets []settings.Target) []string {
	warnings := []string{}
	for _, target := range targets {
		if pending, ok := found[target.Name]; ok {
			warnings = append(warnings, fmt.Sprintf("disk-/tmp pending (%s): %s; run %s", strings.ToLower(pending.Power), migration.DiskTmpDisclosure(target.Name, strings.EqualFold(pending.Power, "running")), migration.DiskTmpRetry(target.Name, pending.Power)))
		}
	}
	slices.Sort(warnings)
	if len(warnings) > 32 {
		warnings = append(warnings[:32], fmt.Sprintf("disk-/tmp pending: %d additional yards require migration", len(warnings)-32))
	}
	return warnings
}

func (cli *CLI) deferredDiskTmpTargets(ctx context.Context, targets []settings.Target, enabled bool) (map[string]pendingDiskTmp, error) {
	if !enabled {
		return nil, nil
	}
	return cli.pendingDiskTmpTargets(ctx, targets)
}

// A current-release retry is an ordinary prepared update. Nothing runs during
// inspection or before its single confirmation; its own steps bind the yard set.
func (cli *CLI) prepareDiskTmpRetry(ctx context.Context, prepared *preparedCommand) error {
	release := prepared.release
	if cli.releaseRepairTarget != "" || release == nil || release.prepared.Action != "update.activate" || release.prepared.SourceRelease == "" || release.prepared.SourceRelease != release.prepared.TargetRelease {
		return nil
	}
	// An unfinished journal belongs entirely to its sealed owner. It may have
	// its own restart consent; never append foreground retry work to a resume.
	store, err := releasetransition.NewPOSIXV2Store(release.configHome)
	if err != nil {
		return err
	}
	journalSnapshot, err := store.ReadCurrentJournal()
	if err != nil || !journalSnapshot.Exists {
		return err
	}
	journal, err := releasetransition.ParseJournal(journalSnapshot.Payload)
	if err != nil {
		return err
	}
	if journal.Checkpoint != releasetransition.JournalComplete || string(journal.Goal.Target) != release.prepared.TargetRelease {
		return nil
	}
	targets, err := cli.settingsService().ReleaseTargets(ctx, prepared.Loaded, true)
	if err != nil {
		return err
	}
	captured, err := cli.pendingDiskTmpTargets(ctx, targets)
	if err != nil {
		return err
	}
	owners := []*migration.RegisteredYardMigration{}
	steps := []domain.OperationStep{}
	changed := false
	for _, target := range targets {
		value, pending := captured[target.Name]
		if !pending {
			continue
		}
		owner := cli.registeredYardMigration(releasetransition.ProcessRequest{ConfigHome: prepared.Loaded.Context.Paths.ConfigHome}, true, target.Name).(*migration.RegisteredYardMigration)
		_, err := owner.Observe(ctx, releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
		if err != nil {
			return err
		}
		running := strings.EqualFold(value.Power, "running")
		changed = changed || running
		owners = append(owners, owner)
		decision := domain.StepSkip
		if running {
			decision = domain.StepApply
		}
		steps = append(steps, domain.OperationStep{ID: fmt.Sprintf("release.disk-tmp.%d", len(steps)), Target: "yard " + target.Name, Observed: "disk-/tmp marker absent", Desired: migration.DiskTmpDisclosure(target.Name, running), Decision: decision, Verify: "observe the native disk-/tmp marker; preserve pending failures as warnings", Consequence: migration.DiskTmpDisclosure(target.Name, running)})
	}
	if len(owners) == 0 {
		return nil
	}
	oldSteps, oldAssess, execute := prepared.steps, prepared.assess, prepared.execute
	prepared.exactState = appoperation.StateDigest(struct {
		State   string
		Pending map[string]pendingDiskTmp
	}{prepared.exactState, captured})
	prepared.steps = func() []domain.OperationStep { return append(oldSteps(), domain.CloneOperationSteps(steps)...) }
	prepared.assess = func(ctx context.Context) (domain.ActionID, domain.ActionDelta, error) {
		action, delta, err := oldAssess(ctx)
		delta.Changed = delta.Changed || changed
		for _, step := range steps {
			delta.Consequences = append(delta.Consequences, step.Consequence)
		}
		return action, delta, err
	}
	prepared.execute = func(ctx context.Context, orchestrator *application.Orchestrator, output io.Writer) (domain.AdapterResult, error) {
		fresh, err := cli.pendingDiskTmpTargets(ctx, targets)
		if err != nil {
			return domain.AdapterResult{}, err
		}
		if !maps.Equal(fresh, captured) {
			return domain.AdapterResult{}, domain.ErrPlanStale
		}
		return execute(ctx, orchestrator, output)
	}
	release.retryDiskTmp = func(ctx context.Context) error {
		for _, owner := range owners {
			if err := owner.Reconcile(ctx, releasetransition.ReleaseLinks{}); err != nil {
				return err
			}
		}
		return nil
	}
	return nil
}

// completeDiskTmp completes the disk-backed /tmp of a started yard on a native
// platform; any other platform has none.
func (cli *CLI) completeDiskTmp(ctx context.Context, loaded config.Loaded, guard func() error) (supported bool, err error) {
	runtime, ok := cli.initPlatform(loaded, nil).(reconcileruntime.Runtime)
	if !ok {
		return false, nil
	}
	return true, migration.CompleteRegisteredDiskTmp(ctx, runtime, cli.askBeforeHostRestart, guard)
}
