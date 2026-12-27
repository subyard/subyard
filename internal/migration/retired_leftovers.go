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
//
// Only the host route decides convergence. Guest work is a planned step: each
// yard's guest is assessed at most once per owner, before the plan is captured,
// and later observations reuse that sample, so a flaky guest can neither change
// the plan nor gate readiness. A guest found clean is recorded by instance UUID
// and never assessed again; one that failed, could not be checked or was stopped
// is recorded against the release and waits for the next release update.
type RetiredLeftovers struct {
	RepositoryRoot string
	LoadTargets    func(context.Context) ([]RegisteredYardTarget, error)
	Stderr         io.Writer
	approved       []retiredYardPlan
	captured       bool
	converged      bool
	release        string
	change         bool // the observed transition changes the release
	samples        map[string]*retiredGuestSample
}

// retiredGuestSample is what this owner learned about one yard's guest.
type retiredGuestSample struct {
	report   retiredGuestReport
	checked  bool     // assess ran and answered, or an approval of this release was resumed
	stopped  bool     // the yard was not running
	deferred bool     // an earlier update of this release left it pending
	skipped  bool     // no release change: guests are left for the next release update
	assess   error    // assess could not answer
	applied  bool     // apply removed every approved group
	left     []string // groups found after the approval, left for the next release update
	failed   error
}

func (sample *retiredGuestSample) pending() bool {
	return !sample.applied && sample.failed == nil && len(sample.report.Groups) != 0
}

func (sample *retiredGuestSample) clean() bool {
	return sample.applied && len(sample.left) == 0 || sample.checked && len(sample.report.Groups) == 0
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
	sample    *retiredGuestSample
}

// retiredRecords is the host record of guest cleanups: guests found clean,
// guests an update of a release left pending, and the groups an update approved
// while it applies them, so a resumed update removes nothing else.
type retiredRecords struct {
	Schema   int                                      `json:"schema"`
	Clean    map[string][]string                      `json:"clean"`
	Pending  map[string]map[string]string             `json:"pending,omitempty"`  // UUID → component → release
	Approved map[string]map[string]retiredApprovedRun `json:"approved,omitempty"` // UUID → component → run
}

type retiredApprovedRun struct {
	Release string   `json:"release"`
	Groups  []string `json:"groups"`
}

const retiredRecordsName = "retired-cleanup.json"

func (*RetiredLeftovers) ID() string { return "retired-leftovers" }

func (m *RetiredLeftovers) Observe(ctx context.Context, releases releasetransition.ReleasePair, _ releasetransition.ReleaseLinks) (releasetransition.V2ActivationObservation, error) {
	if !m.captured {
		m.release, m.change = string(releases.Target), releases.From != releases.Target
	}
	plans, warnings, err := m.plan(ctx)
	if err != nil {
		return releasetransition.V2ActivationObservation{}, err
	}
	// The first plan stays the removal authority until a recovery plan is prepared.
	if !m.captured {
		m.approved, m.captured = plans, true
	}
	var consequences, planned []string
	for _, plan := range plans {
		for _, component := range plan.Components {
			if component.Owned {
				listener := "route receipts"
				if component.Removal.Listen != "" {
					listener = "listener " + strings.TrimPrefix(component.Removal.Listen, "tcp:") + " and its receipts"
				}
				consequences = append(consequences, fmt.Sprintf("yard %s: remove the retired %s %s", plan.Yard, component.Component, listener))
			}
			if sample := component.sample; sample != nil && sample.pending() {
				for _, group := range sample.report.Groups {
					planned = append(planned, fmt.Sprintf("yard %s: "+retiredGuestGroups[group], plan.Yard, component.Component))
				}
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
	return releasetransition.V2ActivationObservation{Actual: actual, Desired: desired, Binding: binding, Converged: m.converged, Consequences: consequences, Planned: planned, Warnings: warnings}, nil
}

// PrepareActivationRecovery recaptures the host plan; guest samples stay.
func (m *RetiredLeftovers) PrepareActivationRecovery(ctx context.Context, releases releasetransition.ReleasePair, links releasetransition.ReleaseLinks) (releasetransition.Fingerprint, error) {
	m.captured = false
	observation, err := m.Observe(ctx, releases, links)
	return observation.Binding, err
}

// plan collects every yard's leftovers. A yard whose instance cannot be read is
// that yard's refusal; guest findings only warn.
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
		// Also without a release change: an update prints only its final inspection.
		warnings = append(warnings, target.Loaded.RemovedProfileNotices()...)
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
		records := readRetiredRecords(plan.records)
		for _, component := range components {
			route := component.Route
			if route == nil || !route.Remove {
				continue
			}
			item := retiredComponentPlan{Component: component.ID, Route: *route, Script: component.GuestCleanup}
			item.Removal, item.Owned = ownerpublication.PlanRetiredRoute(instance, *route)
			if component.GuestCleanup != "" && (plan.UUID == "" || !slices.Contains(records.Clean[plan.UUID], component.ID)) {
				item.sample = m.sample(ctx, plan, item, instance, records)
				warnings = append(warnings, item.sample.warnings(plan.Yard, component.ID, item.Owned)...)
			}
			if item.Owned || item.sample != nil {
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

// sample returns this owner's guest sample, assessing the guest only for the
// first plan and only when no update of this release has left it pending.
func (m *RetiredLeftovers) sample(ctx context.Context, plan retiredYardPlan, item retiredComponentPlan, instance ports.InstanceInfo, records retiredRecords) *retiredGuestSample {
	key := plan.Yard + "/" + plan.UUID + "/" + item.Component
	if sample, ok := m.samples[key]; ok {
		return sample
	}
	sample := &retiredGuestSample{}
	approved, resumed := records.Approved[plan.UUID][item.Component]
	switch {
	case !m.change:
		sample.skipped = true // Inspections and repairs never exec into guests.
	case plan.UUID != "" && resumed && approved.Release == m.release:
		// A resumed update removes only what its plan approved.
		sample.report.Groups, sample.checked = approved.Groups, true
	case m.captured:
		sample.deferred = true // A guest seen only after the plan waits for the next update.
	case !strings.EqualFold(instance.Status, "running"):
		sample.stopped = true
	case plan.UUID != "" && pendingIn(records, plan.UUID, item.Component, m.release):
		sample.deferred = true
	default:
		sample.report, sample.assess = runRetiredGuestCleanup(ctx, plan.runtime.Runtime.Executor, m.RepositoryRoot, item.Script, plan.Project, plan.Instance, plan.User, "assess")
		sample.checked = sample.assess == nil
	}
	if m.samples == nil {
		m.samples = map[string]*retiredGuestSample{}
	}
	m.samples[key] = sample
	return sample
}

// pendingIn reports that an update of this release left the guest pending.
func pendingIn(records retiredRecords, uuid, component, release string) bool {
	recorded, ok := records.Pending[uuid][component]
	return ok && recorded == release
}

func (sample *retiredGuestSample) warnings(yard, component string, owned bool) []string {
	var warnings []string
	for _, agent := range sample.report.Refused {
		warnings = append(warnings, fmt.Sprintf("yard %s: left the %s settings untouched: a home or agent directory is a symbolic link", yard, agent))
	}
	for _, setting := range sample.report.Kept {
		fields := strings.Fields(setting)
		warnings = append(warnings, fmt.Sprintf("yard %s: kept the %s telemetry setting %s that changed since %s set it", yard, fields[0], fields[1], component))
	}
	switch {
	case sample.failed != nil:
		warnings = append(warnings, fmt.Sprintf("yard %s: removing what %s left in the guest failed; the next release update retries", yard, component))
	case sample.assess != nil:
		warnings = append(warnings, fmt.Sprintf("yard %s: could not check what %s left in the guest; the next release update retries", yard, component))
	case len(sample.left) != 0:
		warnings = append(warnings, fmt.Sprintf("yard %s: %s left more in the guest than the plan named; the next release update removes it", yard, component))
	case sample.deferred, sample.stopped && owned:
		warnings = append(warnings, fmt.Sprintf("yard %s: what %s left in the guest is removed by the next release update while the yard runs", yard, component))
	}
	return warnings
}

func (m *RetiredLeftovers) Reconcile(ctx context.Context, _ releasetransition.ReleaseLinks) error {
	if !m.captured {
		if m.converged {
			return nil
		}
		return domain.ErrPlanStale
	}
	for _, plan := range m.approved {
		var clean, pending []string
		for _, component := range plan.Components {
			if sample := component.sample; sample != nil {
				if sample.pending() {
					if err := approveRetired(plan.records, plan.UUID, component.Component, retiredApprovedRun{Release: m.release, Groups: sample.report.Groups}); err != nil {
						m.warn("yard %s: could not record the approved guest cleanup: %v", plan.Yard, err)
					}
					report, err := runRetiredGuestCleanup(ctx, plan.runtime.Runtime.Executor, m.RepositoryRoot, component.Script, plan.Project, plan.Instance, plan.User, "apply", sample.report.Groups...)
					if err != nil {
						if ctx.Err() != nil {
							return ctx.Err()
						}
						// Guest leftovers never block an update.
						sample.failed = err
						m.warn("yard %s: removing what %s left in the guest failed: %v; the next release update retries", plan.Yard, component.Component, err)
					} else {
						sample.applied, sample.left = true, report.Groups
						if len(sample.left) != 0 {
							m.warn("yard %s: %s left more in the guest than the plan named; the next release update removes it", plan.Yard, component.Component)
						}
					}
				}
				switch {
				case sample.skipped:
				case sample.clean():
					clean = append(clean, component.Component)
				default:
					pending = append(pending, component.Component)
				}
			}
			if component.Owned {
				if err := m.removeRoute(ctx, plan, component); err != nil {
					return fmt.Errorf("yard %s: %w", plan.Yard, err)
				}
			}
		}
		if err := recordRetired(plan.records, plan.UUID, m.release, clean, pending); err != nil {
			m.warn("yard %s: could not record its guest cleanup; the next update checks it again: %v", plan.Yard, err)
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

func recordRetired(path, uuid, release string, clean, pending []string) error {
	if path == "" || uuid == "" || len(clean)+len(pending) == 0 {
		return nil
	}
	records := readRetiredRecords(path)
	records.Schema = 1
	if records.Clean == nil {
		records.Clean = map[string][]string{}
	}
	if records.Pending == nil {
		records.Pending = map[string]map[string]string{}
	}
	for _, component := range clean {
		if !slices.Contains(records.Clean[uuid], component) {
			records.Clean[uuid] = append(records.Clean[uuid], component)
		}
		delete(records.Pending[uuid], component)
	}
	for _, component := range append(slices.Clone(clean), pending...) {
		delete(records.Approved[uuid], component)
	}
	if len(records.Approved[uuid]) == 0 {
		delete(records.Approved, uuid)
	}
	for _, component := range pending {
		if records.Pending[uuid] == nil {
			records.Pending[uuid] = map[string]string{}
		}
		records.Pending[uuid][component] = release
	}
	if len(records.Pending[uuid]) == 0 {
		delete(records.Pending, uuid)
	}
	return writeRetiredRecords(path, records)
}

// approveRetired records the groups an update is about to apply.
func approveRetired(path, uuid, component string, run retiredApprovedRun) error {
	if path == "" || uuid == "" {
		return nil
	}
	records := readRetiredRecords(path)
	records.Schema = 1
	if records.Approved == nil {
		records.Approved = map[string]map[string]retiredApprovedRun{}
	}
	if records.Approved[uuid] == nil {
		records.Approved[uuid] = map[string]retiredApprovedRun{}
	}
	records.Approved[uuid][component] = run
	return writeRetiredRecords(path, records)
}

func writeRetiredRecords(path string, records retiredRecords) error {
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
			var groups []string
			if component.sample != nil && component.sample.pending() {
				groups = component.sample.report.Groups
			}
			facts = append(facts, fmt.Sprintf("%s/%s/%s/%s/%s owned=%v removal=%+v guest=%q", plan.Yard, plan.Project, plan.Instance, plan.UUID, component.Component, component.Owned, component.Removal, groups))
		}
	}
	return facts
}

func retiredFingerprint(values ...any) releasetransition.Fingerprint {
	return releasetransition.Fingerprint(fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprint(values...)))))
}
