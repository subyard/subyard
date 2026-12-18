package migration

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerpublication"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/releasetransition"
)

// RetiredLeftovers removes what removed components left in local yards: the
// exact owned listener of a removable retired route and, where that route is
// evidence of the component, the guest state its declared cleanup script
// recognizes. It runs on every update and changes no runtime format, so it
// needs no rollback boundary. A stopped yard is never booted: its listener
// goes now, and the route receipt stays as evidence until an update while the
// yard runs has cleaned the guest.
type RetiredLeftovers struct {
	RepositoryRoot string
	LoadTargets    func(context.Context) ([]RegisteredYardTarget, error)
	Stderr         io.Writer
	approved       []retiredYardPlan
	captured       bool
	converged      bool
	// guestFailed names the yard components whose guest cleanup failed in
	// this run; their guest work stays pending until the next update.
	guestFailed map[string]bool
}

type retiredYardPlan struct {
	Yard       string
	Project    string
	Instance   string
	Components []retiredComponentPlan
	runtime    RegisteredYardTarget
}

type retiredComponentPlan struct {
	Component string
	Route     profile.RetiredComponentRoute
	Removal   ownerpublication.RetiredRoute
	// KeepReceipt leaves the route receipt as evidence for pending guest work.
	KeepReceipt bool
	// Guest names the declared script while the running guest has leftovers.
	Guest string
}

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
			if keys, devices := component.entries(false); len(keys)+len(devices) != 0 {
				consequences = append(consequences, fmt.Sprintf("yard %s: remove the retired %s listener %s and its receipts", plan.Yard, component.Component, strings.TrimPrefix(component.Removal.Listen, "tcp:")))
			}
			if component.Guest != "" {
				consequences = append(consequences, fmt.Sprintf("yard %s: remove what %s left in the guest", plan.Yard, component.Component))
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
		plan := retiredYardPlan{Yard: yard.YardName, Project: yard.IncusProject, Instance: yard.YardInstanceName, runtime: target}
		running := strings.EqualFold(instance.Status, "running")
		for _, component := range components {
			route := component.Route
			if route == nil || !route.Remove {
				continue
			}
			removal, owned := ownerpublication.PlanRetiredRoute(instance, *route)
			if !owned {
				continue
			}
			item := retiredComponentPlan{Component: component.ID, Route: *route, Removal: removal}
			if component.GuestCleanup != "" {
				pending := false
				switch {
				case m.guestFailed[plan.Yard+"/"+component.ID]:
					warnings = append(warnings, fmt.Sprintf("yard %s: removing what %s left in the guest is pending; the next update retries", plan.Yard, component.ID))
					pending = true
				case !running:
					warnings = append(warnings, fmt.Sprintf("yard %s: what %s left in the guest is removed by an update while the yard runs", plan.Yard, component.ID))
					pending = true
				default:
					pending, err = runRetiredGuestCleanup(ctx, target.Runtime.Executor, m.RepositoryRoot, component.GuestCleanup, plan.Project, plan.Instance, "assess")
					if err != nil {
						warnings = append(warnings, fmt.Sprintf("yard %s: could not check what %s left in the guest; the next update checks again", plan.Yard, component.ID))
						pending = true
					} else if pending {
						item.Guest = component.GuestCleanup
					}
				}
				item.KeepReceipt = pending && item.Guest == ""
			}
			plan.Components = append(plan.Components, item)
		}
		if len(plan.Components) != 0 {
			plans = append(plans, plan)
		}
	}
	slices.Sort(warnings)
	return plans, warnings, domain.CollectRefusals(refusals...)
}

// entries is what this plan removes from the instance; keep retains the route
// receipt as evidence of guest work that is still pending.
func (component retiredComponentPlan) entries(keep bool) ([]string, []string) {
	keys := component.Removal.Keys
	if keep || component.KeepReceipt {
		keys = slices.DeleteFunc(slices.Clone(keys), func(key string) bool { return key == component.Route.MarkerKey })
	}
	var devices []string
	if component.Removal.Device != "" {
		devices = []string{component.Removal.Device}
	}
	return keys, devices
}

func (m *RetiredLeftovers) Reconcile(ctx context.Context, _ releasetransition.ReleaseLinks) error {
	if m.converged {
		return nil
	}
	if !m.captured {
		return domain.ErrPlanStale
	}
	for _, plan := range m.approved {
		remover, ok := plan.runtime.Runtime.Incus.(ports.InstanceEntryRemover)
		if !ok {
			return errors.New("instance entry removal is unavailable")
		}
		for _, component := range plan.Components {
			keep := false
			if component.Guest != "" {
				if _, err := runRetiredGuestCleanup(ctx, plan.runtime.Runtime.Executor, m.RepositoryRoot, component.Guest, plan.Project, plan.Instance, "apply"); err != nil {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					// Guest leftovers never block an update; the receipt lets the next one retry.
					keep = true
					if m.guestFailed == nil {
						m.guestFailed = map[string]bool{}
					}
					m.guestFailed[plan.Yard+"/"+component.Component] = true
					if m.Stderr != nil {
						fmt.Fprintf(m.Stderr, "warning: yard %s: removing what %s left in the guest is pending: %v; the next update retries\n", plan.Yard, component.Component, err)
					}
				}
			}
			keys, devices := component.entries(keep)
			if len(keys)+len(devices) == 0 {
				continue
			}
			err := remover.RemoveInstanceEntries(ctx, plan.Project, plan.Instance, func(fresh ports.InstanceInfo) ([]string, []string, error) {
				removal, owned := ownerpublication.PlanRetiredRoute(fresh, component.Route)
				switch {
				case owned && reflect.DeepEqual(removal, component.Removal):
					return keys, devices, nil
				case retiredRouteGone(fresh, keys, devices):
					return nil, nil, nil // A resumed update finds its own removal done.
				}
				return nil, nil, domain.ErrPlanStale
			})
			if err != nil {
				return fmt.Errorf("yard %s: %w", plan.Yard, err)
			}
		}
	}
	m.converged = true
	return nil
}

// retiredRouteGone reports that none of the planned entries remains.
func retiredRouteGone(instance ports.InstanceInfo, keys, devices []string) bool {
	for _, key := range keys {
		if instance.Config[key] != "" || instance.LocalConfig[key] != "" {
			return false
		}
	}
	for _, device := range devices {
		if len(instance.Devices[device]) != 0 || len(instance.LocalDevices[device]) != 0 {
			return false
		}
	}
	return true
}

// retiredPlanFacts lists each planned removal without runtime handles.
func retiredPlanFacts(plans []retiredYardPlan) []string {
	var facts []string
	for _, plan := range plans {
		for _, component := range plan.Components {
			keys, devices := component.entries(false)
			facts = append(facts, fmt.Sprintf("%s/%s/%s/%s keys=%q devices=%q listen=%s guest=%s", plan.Yard, plan.Project, plan.Instance, component.Component, keys, devices, component.Removal.Listen, component.Guest))
		}
	}
	return facts
}

func retiredFingerprint(values ...any) releasetransition.Fingerprint {
	return releasetransition.Fingerprint(fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprint(values...)))))
}
