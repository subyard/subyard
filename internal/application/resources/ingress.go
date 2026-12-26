package resources

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

// Action is the resource action that an ingress change belongs to.
type Action struct {
	Loaded     config.Loaded
	Definition resource.Definition
	Local      string
	Effect     domain.ActionEffect
}

// Ingress is one planned change of an owned public ingress; nil without one.
type Ingress struct {
	Loaded   config.Loaded
	Network  *yardnetwork.Service
	Yards    []yardnetwork.Yard
	Preview  yardnetwork.IngressPreview
	Up       bool
	Contract resource.ProxyContract
	Address  string
	Port     int
}

// RootWork is what publishing the ingress uses root for.
func (ingress *Ingress) RootWork() []string {
	if ingress == nil || !ingress.Up {
		return nil
	}
	var whys []string
	if ingress.Preview.Protocol == "udp" {
		whys = append(whys, "clear stale UDP connections")
	}
	if ingress.Preview.After.StartsWeightedVM() {
		whys = append(whys, "apply the VM CPU weight")
	}
	return whys
}

// OwnsIngress reports whether the verb publishes or closes owned public ingress.
func OwnsIngress(definition resource.Definition, verb string) bool {
	return definition.Proxy != nil && definition.Proxy.IsOwnerIPv4Ingress() &&
		(verb == definition.BringUp || verb == definition.Shutdown)
}

func (service *Service) PrepareIngress(ctx context.Context, loaded config.Loaded, definition resource.Definition, verb string) (*Ingress, error) {
	if !OwnsIngress(definition, verb) {
		return nil, nil
	}
	if loaded.Context.AccessKind != domain.AccessLocal || loaded.Context.YardKind != domain.YardVM ||
		loaded.Context.YardName == "" || loaded.Context.YardName == "default" ||
		!slices.Contains(strings.Fields(loaded.Environment["ENVIRONMENT_PROFILES"]), definition.Profile) {
		return nil, errors.New("public ingress requires a selected resource in a local named VM yard")
	}
	contexts, err := service.YardContexts(loaded)
	if err != nil {
		return nil, err
	}
	network := service.Network(contexts)
	if network == nil {
		return nil, errors.New("owner network policy adapter is unavailable")
	}
	// Use the prepared selection for the target yard while resolving other
	// yards from their own persisted configuration.
	selectedSource := network.ContractSource
	network.ContractSource = func(yard yardnetwork.Yard) ([]resource.ProxyContract, error) {
		if yard == yardnetwork.ContextYard(loaded.Context) {
			return service.Registry.ProxyContracts(strings.Fields(loaded.Environment["ENVIRONMENT_PROFILES"])), nil
		}
		if selectedSource == nil {
			return nil, nil
		}
		return selectedSource(yard)
	}
	yards := make([]yardnetwork.Yard, 0, len(contexts))
	for _, selected := range contexts {
		yards = append(yards, yardnetwork.ContextYard(selected))
	}
	up := verb == definition.BringUp
	port := 0
	if up {
		port, err = strconv.Atoi(loaded.Environment[definition.Proxy.HostPortSetting])
		if err != nil {
			return nil, errors.New("resource owner ingress port is invalid")
		}
	}
	ingress := &Ingress{
		Loaded:  loaded,
		Network: network, Yards: yards, Up: up, Port: port, Contract: *definition.Proxy,
		Address: loaded.Environment[definition.Proxy.AdvertiseHostSetting],
	}
	ingress.Preview, err = network.PreviewResourceIngress(ctx, yards, yardnetwork.ContextYard(loaded.Context), ingress.Contract, ingress.Address, ingress.Port, up)
	if err != nil {
		return nil, err
	}
	return ingress, nil
}

// Augment adds what the ingress change does to the assessment.
func (ingress *Ingress) Augment(assessment domain.ActionAssessment) domain.ActionAssessment {
	if ingress == nil {
		return assessment
	}
	if ingress.Up && ingress.Preview.Protocol == "udp" && (assessment.Changed || ingress.Preview.After.Changed) {
		assessment.Consequences = append(assessment.Consequences,
			"clear stale UDP connection state for the exact approved owner endpoint")
	}
	if !ingress.Preview.After.Changed {
		return assessment
	}
	verb := "remove"
	if ingress.Up {
		verb = "allow"
	}
	assessment.Changed = true
	guestPort := ingress.Preview.GuestPort
	interruption := "update the stopped yard"
	for _, update := range ingress.Preview.After.Updates {
		if strings.EqualFold(update.Yard.InstanceInfo.Status, "running") {
			interruption = "briefly restart the running yard"
		}
	}
	assessment.Consequences = append(assessment.Consequences,
		fmt.Sprintf("%s owned %s/%d ingress in yard %s's isolation ACL; %s %s; network fingerprint:%s",
			verb, strings.ToUpper(ingress.Preview.Protocol), guestPort, ingress.Preview.Target.Name, interruption, ingress.Preview.Target.Name, ingress.Preview.After.Fingerprint))
	return assessment
}

// Refresh refuses an ingress whose configuration or network changed.
func (ingress *Ingress) Refresh(ctx context.Context, service *Service) error {
	if ingress == nil {
		return nil
	}
	freshLoaded, err := config.Load(config.LoadOptions{
		Catalog: &service.Catalog, RepositoryRoot: service.RepositoryRoot,
		OperatorHome: ingress.Loaded.Context.Paths.OperatorHome,
		YardName:     ingress.Loaded.Context.YardName,
		Environment:  service.BaseEnvironment,
	})
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(freshLoaded.Context, ingress.Loaded.Context) ||
		len(freshLoaded.Settings) != len(ingress.Loaded.Settings) {
		return fmt.Errorf("%w: resource yard configuration changed after confirmation", domain.ErrPlanStale)
	}
	for name, original := range ingress.Loaded.Settings {
		if freshLoaded.Settings[name].EffectiveValue != original.EffectiveValue {
			return fmt.Errorf("%w: resource yard setting %s changed after confirmation", domain.ErrPlanStale, name)
		}
	}
	if freshLoaded.Environment["ENVIRONMENT_PROFILES"] != ingress.Loaded.Environment["ENVIRONMENT_PROFILES"] ||
		freshLoaded.Environment["YARD_TEMPLATE"] != ingress.Loaded.Environment["YARD_TEMPLATE"] ||
		freshLoaded.Environment[ingress.Contract.AdvertiseHostSetting] != ingress.Address ||
		freshLoaded.Environment[ingress.Contract.HostPortSetting] != ingress.Loaded.Environment[ingress.Contract.HostPortSetting] ||
		freshLoaded.Environment[ingress.Contract.OwnerInterfaceSetting] != ingress.Loaded.Environment[ingress.Contract.OwnerInterfaceSetting] {
		return fmt.Errorf("%w: resource ingress selection or endpoint changed after confirmation", domain.ErrPlanStale)
	}
	fresh, err := ingress.Network.PreviewResourceIngress(ctx, ingress.Yards, ingress.Preview.Target, ingress.Contract, ingress.Address, ingress.Port, ingress.Up)
	if err != nil {
		return err
	}
	if fresh.Before.Fingerprint != ingress.Preview.Before.Fingerprint ||
		fresh.After.Fingerprint != ingress.Preview.After.Fingerprint {
		return domain.ErrPlanStale
	}
	return nil
}

// Apply converges the isolation policy and proves the resource behind it.
func (ingress *Ingress) Apply(ctx context.Context, service *Service, action Action, operationID string) error {
	if ingress == nil {
		return nil
	}
	actual, err := ingress.Network.Prepare(ctx, ingress.Yards, yardnetwork.Change{})
	if err == nil {
		err = ingress.Preview.ValidateAfter(actual)
	}
	if err == nil && actual.Changed {
		err = ingress.Network.Apply(ctx, actual)
	}
	if err == nil {
		var verified yardnetwork.Plan
		verified, err = ingress.Network.Prepare(ctx, ingress.Yards, yardnetwork.Change{})
		if err == nil && verified.Changed {
			err = errors.New("resource ingress network policy did not converge")
		}
	}
	if err == nil && ingress.Up {
		err = ingress.probeReady(ctx, service, action)
	}
	if err == nil && ingress.Up && ingress.Preview.Protocol == "udp" {
		err = ingress.clearStaleUDP(ctx)
	}
	if err == nil && !ingress.Up {
		for _, update := range actual.Updates {
			if update.Yard.Yard == ingress.Preview.Target && strings.EqualFold(update.Yard.InstanceInfo.Status, "running") {
				err = ingress.probeShutdown(ctx, service, action)
				break
			}
		}
	}
	if err == nil {
		return nil
	}
	if !ingress.Up {
		return fmt.Errorf("coordinate resource ingress isolation: %w", err)
	}
	if rollbackErr := ingress.Rollback(service, action, operationID); rollbackErr != nil {
		return fmt.Errorf("coordinate resource ingress isolation: %w; rollback ingress failed: %v", err, rollbackErr)
	}
	return fmt.Errorf("coordinate resource ingress isolation: %w; owned public ingress rolled back", err)
}

func (ingress *Ingress) clearStaleUDP(ctx context.Context) error {
	if ingress.Preview.Protocol != "udp" {
		return nil
	}
	if ingress.Network.ClearStaleUDP == nil {
		return errors.New("public UDP conntrack cleaner is unavailable")
	}
	owner, err := netip.ParseAddr(ingress.Address)
	if err != nil || !resource.ExplicitOwnerIPv4(owner) || ingress.Port < 1 || ingress.Port > 65535 {
		return errors.New("public UDP resource endpoint is invalid")
	}
	expected := netip.AddrPortFrom(owner, uint16(ingress.Port))
	verified := *ingress.Network
	verified.UseApprovedIngress = true
	verified.ContractSource = nil
	seen := false
	verified.ClearStaleUDP = func(ctx context.Context, endpoint netip.AddrPort) error {
		if endpoint != expected {
			return nil
		}
		seen = true
		return ingress.Network.ClearStaleUDP(ctx, endpoint)
	}
	if verified.Lock == nil {
		return errors.New("host network policy lock is required for UDP recovery")
	}
	release, err := verified.Lock.Acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	if err := verified.ClearBootStaleUDP(ctx, ingress.Preview.Target); err != nil {
		return err
	}
	if !seen {
		return errors.New("approved public UDP resource endpoint was not found")
	}
	return nil
}

// Keep the native cause available to errors.Is/As without rendering handler
// output as retry history. All diagnostic text below consists of closed classes.
type shutdownProbeFailure struct {
	message string
	cause   error
}

func (failure *shutdownProbeFailure) Error() string { return failure.message }
func (failure *shutdownProbeFailure) Unwrap() error { return failure.cause }

func shutdownProbeOutcome(err error) string {
	switch {
	case err == nil:
		return "converged"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, resource.ErrResourceUsageInvalid):
		return "usage_invalid"
	case errors.Is(err, resource.ErrResourcePlanInvalid):
		// prepareResourceModeTimeout retains its context in a closed diagnostic,
		// rather than wrapping it. Match only that complete engine-owned form;
		// arbitrary handler stderr remains classified as plan_invalid.
		prefix := resource.ErrResourcePlanInvalid.Error() + ": prepare timed out or was cancelled: "
		switch err.Error() {
		case prefix + context.DeadlineExceeded.Error():
			return "prepare_timeout"
		case prefix + context.Canceled.Error():
			return "prepare_cancelled"
		}
		return "plan_invalid"
	case errors.Is(err, domain.ErrPlanStale):
		return "plan_stale"
	default:
		return "other_error"
	}
}

// Removing an ingress ACL can restart a running VM. Wait for its agent and
// verify the resource's own read-only shutdown assessment before recording a
// disabled startup intent. Retrying preparation never retries the mutation.
func (ingress *Ingress) probeShutdown(ctx context.Context, service *Service, action Action) error {
	const budget = 5 * time.Minute
	started := time.Now()
	bounded, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	var lastErr error
	var attempts int
	var firstAttempt, lastAttempt time.Duration
	firstFailure, lastOutcome := "none", "none"
	failure := func(reason, stop string, cause error) error {
		if firstFailure == "none" {
			firstFailure = lastOutcome
		}
		return &shutdownProbeFailure{cause: cause, message: fmt.Sprintf(
			"%s: attempts=%d budget_ms=%d elapsed_ms=%d first_attempt_ms=%d last_attempt_ms=%d first_failure=%s last_outcome=%s stop=%s",
			reason, attempts, budget.Milliseconds(), time.Since(started).Milliseconds(), firstAttempt.Milliseconds(),
			lastAttempt.Milliseconds(), firstFailure, lastOutcome, stop)}
	}
	for {
		attempts++
		attemptStarted := time.Now()
		output, err := service.Prepare(bounded, action.Loaded, action.Definition, []string{action.Definition.Shutdown})
		lastAttempt = time.Since(attemptStarted)
		if attempts == 1 {
			firstAttempt = lastAttempt
		}
		lastOutcome = shutdownProbeOutcome(err)
		if err != nil && firstFailure == "none" {
			firstFailure = lastOutcome
		}
		if err == nil {
			assessment, assessErr := service.Registry.AssessPrepareResult(
				service.Actions, action.Definition.Command, action.Definition.Shutdown, output)
			if assessErr != nil {
				lastOutcome = "assessment_invalid"
				return failure("resource shutdown assessment failed", "refused", assessErr)
			}
			local, ok := LocalAction(action.Definition, assessment.Action)
			if !ok || local != action.Local {
				lastOutcome = "action_changed"
				return failure("resource shutdown assessment changed action", "refused", domain.ErrPlanStale)
			}
			if assessment.Changed {
				lastOutcome = "runtime_remaining"
				return failure("resource shutdown did not converge after ingress reconciliation", "refused",
					errors.New("resource shutdown did not converge after ingress reconciliation"))
			}
			return nil
		}
		if errors.Is(err, resource.ErrResourceUsageInvalid) {
			return failure("resource shutdown assessment rejected request", "refused", err)
		}
		lastErr = err
		if bounded.Err() != nil {
			if ctx.Err() != nil {
				return failure("resource shutdown remains unverified after network restart", "parent_"+shutdownProbeOutcome(ctx.Err()), ctx.Err())
			}
			return failure("resource shutdown remains unverified after network restart", "verification_deadline", lastErr)
		}
		select {
		case <-bounded.Done():
			if ctx.Err() != nil {
				return failure("resource shutdown remains unverified after network restart", "parent_"+shutdownProbeOutcome(ctx.Err()), ctx.Err())
			}
			return failure("resource shutdown remains unverified after network restart", "verification_deadline", lastErr)
		case <-time.After(2 * time.Second):
		}
	}
}

func (ingress *Ingress) probeReady(ctx context.Context, service *Service, action Action) error {
	// Ingress ACL reconciliation may restart the VM. Match the normal VM
	// agent boot allowance before requiring the guest resource to be ready.
	deadline := time.Now().Add(5 * time.Minute)
	for {
		probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		probe := service.Call(action.Definition, []string{"is-up"}, service.environment(action.Loaded, action.Definition, "", "", ""))
		probe.Stdout, probe.Stderr = nil, nil
		release := func() {}
		if action.Effect != domain.ActionSession {
			var err error
			probe.OwnerLock, release, err = service.OwnerBarrier(probeCtx, action.Loaded)
			if err != nil {
				cancel()
				return err
			}
		}
		probeErr := service.Processes.Probe(probeCtx, probe)
		release()
		cancel()
		if probeErr == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("public resource is not ready after network reconciliation")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// ingressCleanupBudget bounds the isolation ACL cleanup after a
// rollback. It can stop and restart the yard: one clean network stop and one
// start, each with its caller margin, must fit with time left for observation.
const ingressCleanupBudget = 5 * time.Minute

// Rollback closes the route that a failed activation published.
func (ingress *Ingress) Rollback(service *Service, action Action, operationID string) error {
	if ingress == nil || !ingress.Up {
		return nil
	}
	if err := ingress.rollbackRoute(service, action, operationID); err != nil {
		return fmt.Errorf("%w; %s", err, ingress.rollbackResidue(service, action))
	}
	return nil
}

// rollbackResidue reads what a failed rollback left. While a timed-out clean
// stop is still pending, Incus refuses instance changes and the route stays
// published; only an observed stopping yard names that cause. A closed route
// can still leave resource cleanup incomplete.
func (ingress *Ingress) rollbackResidue(service *Service, action Action) string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	shutdown := fmt.Sprintf("yard -Y %s %s %s", action.Loaded.Context.YardName,
		action.Definition.Command, action.Definition.Shutdown)
	snapshot, err := ingress.Network.Host.InspectNetwork(ctx, []yardnetwork.Yard{ingress.Preview.Target})
	if err != nil {
		return fmt.Sprintf("owned public ingress state is unknown (%v); close it with %s", err, shutdown)
	}
	for _, observed := range snapshot.Yards {
		if observed.Yard != ingress.Preview.Target {
			continue
		}
		pending := ""
		if strings.EqualFold(observed.InstanceInfo.Status, "stopping") {
			pending = "; Incus refuses it until the pending clean stop of the yard has ended"
		}
		if len(observed.InstanceInfo.LocalDevices[ingress.Contract.Device]) != 0 {
			return "owned public ingress remains published; close it with " + shutdown + pending
		}
		return "owned public ingress is closed; resource cleanup is incomplete; finish it with " + shutdown + pending
	}
	return "owned public ingress state is unknown; close it with " + shutdown
}

func (ingress *Ingress) rollbackRoute(service *Service, action Action, operationID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	call := service.Call(action.Definition, []string{"rollback-ingress"}, service.ApplyEnvironment(
		action.Loaded, action.Definition, action.Local, operationID, action.Effect))
	if action.Effect != domain.ActionSession {
		owner, release, err := service.OwnerBarrier(ctx, action.Loaded)
		if err != nil {
			return err
		}
		defer release()
		call.OwnerLock = owner
	}
	if err := service.Processes.Script(ctx, call); err != nil {
		return fmt.Errorf("run owned ingress rollback: %w", err)
	}
	cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), ingressCleanupBudget)
	defer cleanupCancel()
	if err := ingress.cleanupRollbackACL(cleanupCtx); err != nil {
		return fmt.Errorf("verify owned public ingress rollback and clean isolation ACL: %w", err)
	}
	return nil
}

func (ingress *Ingress) cleanupRollbackACL(ctx context.Context) error {
	closure, err := ingress.Network.PreviewResourceIngress(ctx, ingress.Yards,
		ingress.Preview.Target, ingress.Contract, "", 0, false)
	if err != nil {
		return err
	}
	if err := ingress.Preview.ValidateRollback(closure, ingress.Contract); err != nil {
		return err
	}
	actual := closure.Before
	if !actual.Changed {
		return nil
	}
	if err := ingress.Network.Apply(ctx, actual); err != nil {
		return err
	}
	verified, err := ingress.Network.PreviewResourceIngress(ctx, ingress.Yards,
		ingress.Preview.Target, ingress.Contract, "", 0, false)
	if err != nil {
		return err
	}
	if err := ingress.Preview.ValidateRollback(verified, ingress.Contract); err != nil {
		return err
	}
	if verified.Before.Changed {
		return errors.New("resource ingress isolation ACL did not converge after rollback")
	}
	return nil
}
