package ownerapi

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

// States of a yard in SettingsApplied, and the reasons for unread settings.
const (
	AppliedCompared   = "compared"
	AppliedStopped    = "stopped"
	AppliedMissing    = "missing"
	AppliedUnreadable = "unreadable"

	AppliedConfigurationInvalid = "configuration-invalid"
	AppliedForeignInstance      = "foreign-instance"
	AppliedIncusUnavailable     = "incus-unavailable"
	AppliedReadFailed           = "read-failed"
	AppliedNoBaseline           = "no-baseline"
	AppliedTimedOut             = "timed-out"
)

const (
	appliedYardTimeout = 20 * time.Second
	maxAppliedYards    = 8
)

// AppliedDifference is one setting whose installed value differs from the
// desired one. An absent side of an available value is not set.
type AppliedDifference struct {
	Name           string  `json:"name"`
	ValueAvailable bool    `json:"valueAvailable"`
	Installed      *string `json:"installed,omitempty"`
	Desired        *string `json:"desired,omitempty"`
}

type AppliedYard struct {
	Yard        string              `json:"yard"`
	State       string              `json:"state"`
	Reason      string              `json:"reason,omitempty"`
	Differences []AppliedDifference `json:"differences"`
	// Unknown names the tracked settings that were not compared in this yard.
	Unknown []string `json:"unknown"`
}

type SettingsApplied struct {
	SchemaVersion int           `json:"schemaVersion"`
	Yards         []AppliedYard `json:"yards"`
	// InventoryValid is false when the local yards cannot all be listed.
	InventoryValid bool `json:"inventoryValid"`
	// Tracked names every setting that the comparison can cover on this host.
	Tracked []string `json:"tracked"`
}

// YardComparison is the engine's comparison of one yard. Remote yards have none.
type YardComparison struct {
	Remote        bool
	State, Reason string
	Diagnostic    domain.YardConfigurationDiagnostic
	Tracked       []string
	Lookup        func(name string) (config.SettingDefinition, bool)
}

// SettingsApplied compares the named yards independently: a yard that does not
// answer in time is reported so and delays no other yard.
func (service Service) SettingsApplied(ctx context.Context, names, tracked []string, compare func(ctx context.Context, yard string) YardComparison) (SettingsApplied, error) {
	comparisons := make([]YardComparison, len(names))
	slots := make(chan struct{}, maxAppliedYards)
	var wait sync.WaitGroup
	for index, name := range names {
		slots <- struct{}{}
		wait.Go(func() {
			defer func() { <-slots }()
			comparisons[index] = compareInTime(ctx, name, compare)
		})
	}
	wait.Wait()
	if err := ctx.Err(); err != nil {
		return SettingsApplied{}, err
	}
	for _, comparison := range comparisons {
		tracked = slices.Concat(tracked, comparison.Tracked)
		for _, difference := range comparison.Diagnostic.Differences {
			tracked = append(tracked, difference.Name)
		}
	}
	slices.Sort(tracked)
	result := SettingsApplied{SchemaVersion: 1, Yards: []AppliedYard{}, Tracked: slices.Compact(tracked)}
	for index, comparison := range comparisons {
		if !comparison.Remote {
			result.Yards = append(result.Yards, comparison.row(names[index], result.Tracked))
		}
	}
	return result, nil
}

// compareInTime does not wait for a read that ignores its end: a guest that
// hangs can also hang the end of a command in it.
func compareInTime(ctx context.Context, name string, compare func(context.Context, string) YardComparison) YardComparison {
	ctx, cancel := context.WithTimeout(ctx, appliedYardTimeout)
	defer cancel()
	done := make(chan YardComparison, 1)
	go func() { done <- compare(ctx, name) }()
	select {
	case comparison := <-done:
		if ctx.Err() == nil {
			return comparison
		}
	case <-ctx.Done():
	}
	return YardComparison{State: AppliedUnreadable, Reason: AppliedTimedOut}
}

func (comparison YardComparison) row(name string, tracked []string) AppliedYard {
	yard := AppliedYard{Yard: name, State: comparison.State, Reason: comparison.Reason, Differences: []AppliedDifference{}, Unknown: []string{}}
	unknown := map[string]bool{}
	for _, name := range tracked {
		unknown[name] = !slices.Contains(comparison.Diagnostic.Equal, name)
	}
	for _, difference := range comparison.Diagnostic.Differences {
		unknown[difference.Name] = !difference.Known()
		if !difference.Known() {
			continue
		}
		entry := AppliedDifference{Name: difference.Name}
		definition, ok := comparison.Lookup(difference.Name)
		if ok && difference.Kind == domain.ConfigurationValues &&
			publicSettingValue(definition, difference.Installed) && publicSettingValue(definition, difference.Desired) {
			entry.ValueAvailable = true
			if difference.InstalledSet {
				entry.Installed = &difference.Installed
			}
			if difference.DesiredSet {
				entry.Desired = &difference.Desired
			}
		}
		yard.Differences = append(yard.Differences, entry)
	}
	for _, name := range tracked {
		if unknown[name] {
			yard.Unknown = append(yard.Unknown, name)
		}
	}
	return yard
}
