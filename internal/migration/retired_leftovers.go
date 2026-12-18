package migration

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerpublication"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/safefs"
)

// RetiredLeftovers removes what removed components left in local yards: the
// local entries of a removable retired route and, through the component's
// declared guest cleanup, everything in its namespace inside a running guest.
// A guest found clean is recorded by instance UUID and not assessed again; a
// stopped yard is never booted and is assessed by an update while it runs.
// Guest failures warn and never block the update; the next update retries.
type RetiredLeftovers struct {
	RepositoryRoot string
	LoadTargets    func(context.Context) ([]RegisteredYardTarget, error)
	Stderr         io.Writer
	approved       []retiredYardPlan
	captured       bool
	converged      bool
	// guestFailed names the yard components whose guest cleanup failed in this run.
	guestFailed map[string]bool
}

type retiredYardPlan struct {
	Yard       string
	Project    string
	Instance   string
	UUID       string
	User       string
	Components []retiredComponentPlan
	records    string
	runtime    RegisteredYardTarget
}

type retiredComponentPlan struct {
	Component string
	Route     profile.RetiredComponentRoute
	Removal   ownerpublication.RetiredRoute
	Owned     bool
	Script    string
	// Guest lists the pending guest groups; Record marks a guest found clean.
	Guest  []string
	Record bool
}

// retiredRecords is the host record of guests already found clean.
type retiredRecords struct {
	Schema int                 `json:"schema"`
	Clean  map[string][]string `json:"clean"`
}

const retiredRecordsName = "retired-cleanup.json"

func (*RetiredLeftovers) ID() string { return "retired-leftovers" }

func (m *RetiredLeftovers) Observe(ctx context.Context, _ releasetransition.ReleasePair, _ releasetransition.ReleaseLinks) (releasetransition.V2ActivationObservation, error) {
	plans, warnings, err := m.plan(ctx)
	if err != nil {
		return releasetransition.V2ActivationObservation{}, err
	}
	// The first plan stays the removal authority until a recovery plan is prepared.
	if !m.captured {
		m.approved, m.captured = plans, true
	}
	var consequences []string
	for _, plan := range plans {
		for _, component := range plan.Components {
			if component.Owned {
				listener := "route receipts"
				if component.Removal.Listen != "" {
					listener = "listener " + strings.TrimPrefix(component.Removal.Listen, "tcp:") + " and its receipts"
				}
				consequences = append(consequences, fmt.Sprintf("yard %s: remove the retired %s %s", plan.Yard, component.Component, listener))
			}
			for _, group := range component.Guest {
				consequences = append(consequences, fmt.Sprintf("yard %s: "+retiredGuestGroups[group], plan.Yard, component.Component))
			}
		}
	}
	m.converged = len(consequences) == 0
	desired := retiredFingerprint(m.ID(), "clean")
	actual := desired
	if !m.converged {
		actual = retiredFingerprint(m.ID(), consequences)
	}
	// The binding names exactly what a recovery would remove.
	binding := retiredFingerprint(m.ID(), "plan", retiredPlanFacts(plans))
	return releasetransition.V2ActivationObservation{Actual: actual, Desired: desired, Binding: binding, Converged: m.converged, Consequences: consequences, Warnings: warnings}, nil
}

func (m *RetiredLeftovers) PrepareActivationRecovery(ctx context.Context, releases releasetransition.ReleasePair, links releasetransition.ReleaseLinks) (releasetransition.Fingerprint, error) {
	m.captured = false
	observation, err := m.Observe(ctx, releases, links)
	return observation.Binding, err
}

// plan collects every yard's leftovers. A yard whose instance cannot be read is
// that yard's refusal; a guest that cannot be checked only warns.
func (m *RetiredLeftovers) plan(ctx context.Context) ([]retiredYardPlan, []string, error) {
	components, err := profile.LoadRetired(m.RepositoryRoot)
	if err != nil {
		return nil, nil, err
	}
	targets, err := m.LoadTargets(ctx)
	if err != nil {
		return nil, nil, err
	}
	var plans []retiredYardPlan
	var warnings []string
	var refusals []error
	for _, target := range targets {
		yard := target.Loaded.Context
		instance, err := target.Runtime.Incus.Instance(ctx, yard.IncusProject, yard.YardInstanceName)
		if errors.Is(err, ports.ErrInstanceNotFound) {
			continue
		}
		if err != nil {
			refusals = append(refusals, fmt.Errorf("yard %s: %w", yard.YardName, err))
			continue
		}
		plan := retiredYardPlan{Yard: yard.YardName, Project: yard.IncusProject, Instance: yard.YardInstanceName, UUID: instance.Config["volatile.uuid"], User: yard.DevUser, runtime: target}
		if yard.Paths.DataHome != "" {
			plan.records = filepath.Join(yard.Paths.DataHome, retiredRecordsName)
		}
		clean := readRetiredRecords(plan.records).Clean[plan.UUID]
		running := strings.EqualFold(instance.Status, "running")
		for _, component := range components {
			route := component.Route
			if route == nil || !route.Remove {
				continue
			}
			item := retiredComponentPlan{Component: component.ID, Route: *route, Script: component.GuestCleanup}
			item.Removal, item.Owned = ownerpublication.PlanRetiredRoute(instance, *route)
			if component.GuestCleanup != "" && (plan.UUID == "" || !slices.Contains(clean, component.ID)) {
				switch {
				case m.guestFailed[plan.Yard+"/"+component.ID]:
					warnings = append(warnings, fmt.Sprintf("yard %s: removing what %s left in the guest is pending; the next update retries", plan.Yard, component.ID))
				case !running:
					if item.Owned {
						warnings = append(warnings, fmt.Sprintf("yard %s: what %s left in the guest is removed by an update while the yard runs", plan.Yard, component.ID))
					}
				default:
					var report retiredGuestReport
					report, err = runRetiredGuestCleanup(ctx, target.Runtime.Executor, m.RepositoryRoot, component.GuestCleanup, plan.Project, plan.Instance, plan.User, "assess")
					if err != nil {
						warnings = append(warnings, fmt.Sprintf("yard %s: could not check what %s left in the guest; the next update checks again", plan.Yard, component.ID))
					}
					item.Guest = report.Groups
					for _, agent := range report.Refused {
						warnings = append(warnings, fmt.Sprintf("yard %s: left the %s settings untouched: a home or agent directory is a symbolic link", plan.Yard, agent))
					}
					for _, setting := range report.Kept {
						warnings = append(warnings, fmt.Sprintf("yard %s: kept the %s telemetry setting %s that changed since %s set it", plan.Yard, strings.Fields(setting)[0], strings.Fields(setting)[1], component.ID))
					}
					item.Record = err == nil && len(item.Guest) == 0 && plan.UUID != ""
				}
			}
			if item.Owned || len(item.Guest) != 0 || item.Record {
				plan.Components = append(plan.Components, item)
			}
		}
		if len(plan.Components) != 0 {
			plans = append(plans, plan)
		}
	}
	slices.Sort(warnings)
	return plans, warnings, domain.CollectRefusals(refusals...)
}

func (m *RetiredLeftovers) Reconcile(ctx context.Context, _ releasetransition.ReleaseLinks) error {
	if !m.captured {
		if m.converged {
			return nil
		}
		return domain.ErrPlanStale
	}
	for _, plan := range m.approved {
		var clean []string
		for _, component := range plan.Components {
			if len(component.Guest) != 0 {
				if _, err := runRetiredGuestCleanup(ctx, plan.runtime.Runtime.Executor, m.RepositoryRoot, component.Script, plan.Project, plan.Instance, plan.User, "apply"); err != nil {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					// Guest leftovers never block an update; the next one retries.
					if m.guestFailed == nil {
						m.guestFailed = map[string]bool{}
					}
					m.guestFailed[plan.Yard+"/"+component.Component] = true
					m.warn("yard %s: removing what %s left in the guest is pending: %v; the next update retries", plan.Yard, component.Component, err)
				} else if plan.UUID != "" {
					clean = append(clean, component.Component)
				}
			} else if component.Record {
				clean = append(clean, component.Component)
			}
			if component.Owned {
				if err := m.removeRoute(ctx, plan, component); err != nil {
					return fmt.Errorf("yard %s: %w", plan.Yard, err)
				}
			}
		}
		if err := recordRetiredClean(plan.records, plan.UUID, clean); err != nil {
			m.warn("yard %s: could not record its clean guest; the next update checks it again: %v", plan.Yard, err)
		}
	}
	m.converged = true
	return nil
}

// removeRoute removes the approved local route entries under the instance ETag.
func (m *RetiredLeftovers) removeRoute(ctx context.Context, plan retiredYardPlan, component retiredComponentPlan) error {
	remover, ok := plan.runtime.Runtime.Incus.(ports.InstanceEntryRemover)
	if !ok {
		return errors.New("instance entry removal is unavailable")
	}
	var devices []string
	if component.Removal.Device != "" {
		devices = []string{component.Removal.Device}
	}
	return remover.RemoveInstanceEntries(ctx, plan.Project, plan.Instance, func(fresh ports.InstanceInfo) ([]string, []string, error) {
		removal, owned := ownerpublication.PlanRetiredRoute(fresh, component.Route)
		switch {
		case owned && reflect.DeepEqual(removal, component.Removal):
			return component.Removal.Keys, devices, nil
		case !owned:
			return nil, nil, nil // A resumed update finds its own removal done.
		}
		return nil, nil, domain.ErrPlanStale
	})
}

func (m *RetiredLeftovers) warn(format string, values ...any) {
	if m.Stderr != nil {
		fmt.Fprintf(m.Stderr, "warning: "+format+"\n", values...)
	}
}

// readRetiredRecords treats a missing or unreadable record as empty: the
// guests are then assessed again, which is always safe.
func readRetiredRecords(path string) retiredRecords {
	var records retiredRecords
	if path == "" {
		return records
	}
	content, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(content, &records) != nil || records.Schema != 1 {
		return retiredRecords{}
	}
	return records
}

func recordRetiredClean(path, uuid string, components []string) error {
	if path == "" || uuid == "" || len(components) == 0 {
		return nil
	}
	records := readRetiredRecords(path)
	if records.Clean == nil {
		records = retiredRecords{Schema: 1, Clean: map[string][]string{}}
	}
	for _, component := range components {
		if !slices.Contains(records.Clean[uuid], component) {
			records.Clean[uuid] = append(records.Clean[uuid], component)
		}
	}
	content, err := json.Marshal(records)
	if err != nil {
		return err
	}
	return safefs.WriteFile(path, append(content, '\n'), safefs.Options{Mode: 0o600})
}

// retiredPlanFacts lists each planned removal without runtime handles.
func retiredPlanFacts(plans []retiredYardPlan) []string {
	var facts []string
	for _, plan := range plans {
		for _, component := range plan.Components {
			facts = append(facts, fmt.Sprintf("%s/%s/%s/%s/%s owned=%v removal=%+v guest=%q record=%v", plan.Yard, plan.Project, plan.Instance, plan.UUID, component.Component, component.Owned, component.Removal, component.Guest, component.Record))
		}
	}
	return facts
}

func retiredFingerprint(values ...any) releasetransition.Fingerprint {
	return releasetransition.Fingerprint(fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprint(values...)))))
}
