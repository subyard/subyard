package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/profile"
)

// finishDiskTmp completes a pending disk-backed /tmp after a physical start.
func (service Service) finishDiskTmp(ctx context.Context, execution *Execution, reporter Reporter) error {
	if execution.Action != "start" || !execution.Changed || !service.NativeAdapters {
		return nil
	}
	yard := service.Loaded.Context
	supported, err := service.CompleteDiskTmp(ctx, func() error {
		instance, err := service.Incus.Instance(ctx, yard.IncusProject, yard.YardInstanceName)
		if err != nil {
			return err
		}
		if instance.Config["volatile.uuid"] != execution.Observed.Config["volatile.uuid"] {
			return domain.ErrPlanStale
		}
		return nil
	})
	if !supported {
		return nil
	}
	if err == nil {
		// The completion restart follows the "started" line, so close it with its own result.
		if execution.Observed.Config["user.subyard.disk_tmp"] == "" {
			actual, readErr := service.Incus.Instance(ctx, yard.IncusProject, yard.YardInstanceName)
			if readErr == nil && actual.Config["user.subyard.disk_tmp"] == "v1" && strings.EqualFold(actual.Status, "running") {
				reporter.DiskTmpActive(yard)
			}
		}
		return nil
	}
	failure := fmt.Errorf("yard %s: disk-/tmp completion failed: %w", yard.YardName, err)
	if ctx.Err() != nil || errors.Is(err, domain.ErrPlanStale) {
		return failure
	}
	actual, readErr := service.Incus.Instance(ctx, yard.IncusProject, yard.YardInstanceName)
	if readErr == nil && actual.Config["volatile.uuid"] == execution.Observed.Config["volatile.uuid"] && strings.EqualFold(actual.Status, "running") {
		reporter.DiskTmpPending(yard, err)
		return nil
	}
	return failure
}

// Profiles are the installed profiles that start with a yard.
type Profiles struct {
	RepositoryRoot string
	// Environment is the command environment of the installed profiles of a yard.
	// ready is false without the recorded installation to take it from.
	Environment func(context.Context, config.Loaded) (environment map[string]string, ready bool, err error)
}

// WaitReady waits until the installed profiles of a started yard are ready.
// Explicit start waits only after physical power, desired intent and startup
// effects have completed. Temporary inspection boots and repair restarts do not
// pass here: their callers must still reach account/service reconciliation.
func (profiles Profiles) WaitReady(ctx context.Context, loaded config.Loaded, started time.Time, reporter Reporter) error {
	declared := false
	for _, definition := range loaded.Catalog.Profiles() {
		declared = declared || definition.StartupReadiness != ""
	}
	if !declared {
		return nil
	}
	readinessDeadline := time.Now().Add(profile.ReadinessTimeout)
	inspection, cancel := context.WithDeadline(ctx, readinessDeadline)
	defer cancel()
	marker, err := config.ReadPersistentFileSnapshot(loaded.Context.Paths.ConfigHome,
		config.DeveloperIdentityMarkerPath(loaded.Context.Paths.ConfigHome, loaded.Context.YardName))
	if err != nil {
		return fmt.Errorf("yard started (desired=running) but identity readiness is unavailable: %w", err)
	}
	if marker.Exists {
		return nil // Rename recovery owns the account and its quiesced services.
	}
	environment, ready, err := profiles.Environment(inspection, loaded)
	if err != nil {
		return fmt.Errorf("yard started (desired=running) but installed profile context is unavailable: %w", err)
	}
	if !ready {
		return nil
	}
	if !started.IsZero() {
		environment[profile.StartupRemainingEnvironment] = strconv.FormatInt(max(0, time.Until(readinessDeadline).Milliseconds()), 10)
	}
	reporter.WaitingForProfiles()
	if err := profile.RunServices(ctx, profiles.RepositoryRoot, []string{"--wait-ready"}, environment, io.Discard, io.Discard); err != nil {
		return fmt.Errorf("yard started (desired=running) but profile readiness is pending: %w", err)
	}
	return nil
}
