package resources

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

var pendingResourceIngress = regexp.MustCompile(`^v1:pending:[0-9a-f]{64}$`)

// ErrOrphanIngressDeferred says that Incus access must be restored first.
var ErrOrphanIngressDeferred = errors.New("owner Incus socket access is not ready for ingress inspection")

func isOrphanIngressSocketPermission(err error) bool {
	var networkError *net.OpError
	return errors.Is(err, os.ErrPermission) && errors.As(err, &networkError) &&
		networkError.Op == "dial" && networkError.Net == "unix"
}

// OrphanEntry is one owned route of a resource that is no longer selected.
type OrphanEntry struct {
	Definition          resource.Definition
	Contract            resource.ProxyContract
	device              map[string]string
	marker              string
	shutdownEligible    bool
	shutdownUnavailable bool
	shutdown            *domain.ActionAssessment
}

// OrphanIngress closes the owned routes of deselected resources; nil without one.
type OrphanIngress struct {
	yard    yardnetwork.Yard
	Entries []OrphanEntry
}

// PrepareOrphanIngress inspects only the target yard and only public
// devices declared by the resource registry. A missing selection cannot keep
// a previously owned public route open through init.
func (service *Service) PrepareOrphanIngress(ctx context.Context, loaded config.Loaded) (*OrphanIngress, error) {
	if loaded.Context.AccessKind != domain.AccessLocal || loaded.Context.YardName == "default" {
		return nil, nil
	}
	selected := strings.Fields(loaded.Environment["ENVIRONMENT_PROFILES"])
	deselected := false
	definitions := service.Registry.Definitions()
	for _, definition := range definitions {
		if definition.Proxy != nil && definition.Proxy.IsOwnerIPv4Ingress() &&
			!slices.Contains(selected, definition.Profile) {
			deselected = true
			break
		}
	}
	if !deselected {
		return nil, nil
	}
	// A proven cold host cannot contain an Incus route. An installed but
	// unavailable daemon remains inconclusive and must fail closed.
	if ports.LocalInstallationAbsent(service.Incus) {
		return nil, nil
	}
	yard := yardnetwork.ContextYard(loaded.Context)
	instance, err := service.Incus.Instance(ctx, yard.Project, yard.Instance)
	if err != nil {
		if errors.Is(err, ports.ErrInstanceNotFound) {
			return nil, nil
		}
		if isOrphanIngressSocketPermission(err) {
			return nil, fmt.Errorf("%w: %w", ErrOrphanIngressDeferred, err)
		}
		return nil, err
	}
	plan, err := planOrphanIngress(yard, &instance, selected,
		loaded.Environment["EXCLUSIVE_ENVIRONMENT_PROFILE"], definitions)
	if err != nil || plan == nil {
		return plan, err
	}
	for i := range plan.Entries {
		entry := &plan.Entries[i]
		if !entry.shutdownEligible {
			continue
		}
		output, prepareErr := service.Prepare(ctx, loaded, entry.Definition, []string{entry.Definition.Shutdown})
		if prepareErr != nil {
			if len(entry.device) != 0 || entry.marker != "" {
				entry.shutdownUnavailable = true
				continue
			}
			return nil, fmt.Errorf("assess deselected resource shutdown: %w", prepareErr)
		}
		assessment, assessErr := service.Registry.AssessPrepareResult(service.Actions,
			entry.Definition.Command, entry.Definition.Shutdown, output)
		if assessErr != nil {
			return nil, assessErr
		}
		if err := CheckShutdown(entry.Definition, assessment); err != nil {
			return nil, err
		}
		entry.shutdown = &assessment
	}
	plan.Entries = slices.DeleteFunc(plan.Entries, func(entry OrphanEntry) bool {
		return len(entry.device) == 0 && entry.marker == "" && (entry.shutdown == nil || !entry.shutdown.Changed)
	})
	if len(plan.Entries) == 0 {
		return nil, nil
	}
	return plan, nil
}

func planOrphanIngress(yard yardnetwork.Yard, instance *ports.InstanceInfo, selected []string, role string, definitions []resource.Definition) (*OrphanIngress, error) {
	if instance == nil {
		return nil, nil
	}
	plan := &OrphanIngress{yard: yard}
	for _, definition := range definitions {
		contract := definition.Proxy
		if contract == nil || !contract.IsOwnerIPv4Ingress() ||
			slices.Contains(selected, definition.Profile) {
			continue
		}
		device := instance.LocalDevices[contract.Device]
		marker := instance.LocalConfig[contract.OwnershipKey()]
		if len(device) == 0 && marker == "" {
			if len(instance.Devices[contract.Device]) != 0 {
				return nil, fmt.Errorf("resource ingress device %q is inherited or unowned", contract.Device)
			}
			if role != definition.Profile || !strings.EqualFold(instance.Status, "running") {
				continue
			}
		}
		if instance.Type != domain.YardVM ||
			(len(device) != 0 || marker != "") && (len(device) == 0 && !pendingResourceIngress.MatchString(marker) ||
				len(device) != 0 && (!validOrphanPublicIngressDevice(device, *contract) ||
					!maps.Equal(device, instance.Devices[contract.Device]) ||
					(marker != contract.OwnershipValue(device) && marker != "v1:pending:"+strings.TrimPrefix(contract.OwnershipValue(device), "v1:")))) {
			return nil, fmt.Errorf("resource ingress device %q has ambiguous ownership", contract.Device)
		}
		plan.Entries = append(plan.Entries, OrphanEntry{Definition: definition, Contract: *contract,
			device: maps.Clone(device), marker: marker,
			shutdownEligible: role == definition.Profile && strings.EqualFold(instance.Status, "running")})
	}
	if len(plan.Entries) == 0 {
		return nil, nil
	}
	return plan, nil
}

// CheckShutdown refuses a declared shutdown that is not a plain reversible one.
func CheckShutdown(definition resource.Definition, assessment domain.ActionAssessment) error {
	if _, ok := LocalAction(definition, assessment.Action); !ok ||
		assessment.Effect == domain.ActionDestruction ||
		slices.Contains(assessment.Impacts, domain.ImpactPersistentData) ||
		slices.Contains(assessment.Impacts, domain.ImpactExternalSystem) ||
		(assessment.Effect == domain.ActionMutation && assessment.Recovery != domain.RecoveryReversible) ||
		(assessment.Changed && assessment.Effect != domain.ActionMutation) ||
		(!assessment.Changed && assessment.Effect != domain.ActionRead && assessment.Effect != domain.ActionMutation) {
		return fmt.Errorf("resource %s has an unsafe declared shutdown; run %s %s explicitly first",
			definition.Command, definition.Command, definition.Shutdown)
	}
	return nil
}

func validOrphanPublicIngressDevice(device map[string]string, contract resource.ProxyContract) bool {
	listenProtocol, endpointText, _ := strings.Cut(device["listen"], ":")
	endpoint, _ := netip.ParseAddrPort(endpointText)
	protocol, guestPort, valid := contract.GuestEndpoint(int(endpoint.Port()))
	valid = valid && listenProtocol == protocol
	if !valid || len(device) != 5 || device["type"] != "proxy" || device["bind"] != "host" || device["nat"] != "true" {
		return false
	}
	listenText, listenOK := strings.CutPrefix(device["listen"], protocol+":")
	connectText, connectOK := strings.CutPrefix(device["connect"], protocol+":")
	listen, listenErr := netip.ParseAddrPort(listenText)
	connect, connectErr := netip.ParseAddrPort(connectText)
	return listenOK && connectOK && listenErr == nil && connectErr == nil &&
		resource.ExplicitOwnerIPv4(listen.Addr()) && listen.Port() != 0 &&
		device["listen"] == protocol+":"+listen.String() && device["connect"] == protocol+":"+connect.String() && connect.Addr().Is4() && connect.Addr().IsPrivate() &&
		int(connect.Port()) == guestPort
}

func (plan *OrphanIngress) Consequences() []string {
	if plan == nil {
		return nil
	}
	result := make([]string, 0, len(plan.Entries)*2)
	for _, entry := range plan.Entries {
		if len(entry.device) != 0 || entry.marker != "" {
			result = append(result, fmt.Sprintf("close owned public ingress %s in yard %s; preserve guest state", entry.Contract.Device, plan.yard.Name))
		}
		if entry.shutdown != nil && entry.shutdown.Changed {
			result = append(result, entry.shutdown.Consequences...)
		} else if entry.shutdownUnavailable || entry.shutdown == nil {
			result = append(result, fmt.Sprintf("guest shutdown for resource %s is unverified; close its owned route and require recovery before continuing init", entry.Definition.Command))
		}
	}
	return result
}

func (plan *OrphanIngress) Refresh(ctx context.Context, service *Service, loaded config.Loaded) error {
	fresh, err := service.PrepareOrphanIngress(ctx, loaded)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(plan, fresh) {
		return fmt.Errorf("%w: owned public ingress changed after approval", domain.ErrPlanStale)
	}
	return nil
}

type orphanIngressCloser interface {
	RemoveOwnedResourceIngress(context.Context, yardnetwork.Yard, resource.ProxyContract, map[string]string, string, bool) error
}

func (plan *OrphanIngress) Apply(ctx context.Context, service *Service, loaded config.Loaded, operationID string) error {
	if plan == nil {
		return nil
	}
	if err := plan.Refresh(ctx, service, loaded); err != nil {
		return err
	}
	for _, entry := range plan.Entries {
		if entry.shutdown != nil && entry.shutdown.Changed && operationID == "" {
			return errors.New("init operation identity is required for resource shutdown")
		}
	}
	closer, _ := service.Incus.(orphanIngressCloser)
	for _, entry := range plan.Entries {
		if len(entry.device) != 0 || entry.marker != "" {
			if closer == nil {
				return errors.New("owner Incus adapter cannot close owned resource ingress")
			}
			retainPending := entry.shutdown == nil || entry.shutdown.Changed
			if err := closer.RemoveOwnedResourceIngress(ctx, plan.yard, entry.Contract, entry.device, entry.marker, retainPending); err != nil {
				return err
			}
		}
	}
	for _, entry := range plan.Entries {
		if entry.shutdown != nil && entry.shutdown.Changed {
			local, _ := LocalAction(entry.Definition, entry.shutdown.Action)
			call := service.Call(entry.Definition, []string{entry.Definition.Shutdown},
				service.ApplyEnvironment(loaded, entry.Definition, local, operationID, entry.shutdown.Effect))
			release := func() {}
			if entry.shutdown.Effect != domain.ActionSession {
				var err error
				call.OwnerLock, release, err = service.OwnerBarrier(ctx, loaded)
				if err != nil {
					return err
				}
			}
			err := service.Processes.Script(ctx, call)
			release()
			if err != nil {
				return fmt.Errorf("run deselected resource %s shutdown: %w", entry.Definition.Command, err)
			}
		}
		if entry.shutdown == nil {
			return fmt.Errorf("owned public ingress closed but guest shutdown for resource %s is unverified; start the dedicated yard, restore its profile selection if needed, run %s %s, then retry init",
				entry.Definition.Command, entry.Definition.Command, entry.Definition.Shutdown)
		}
	}
	instance, err := service.Incus.Instance(ctx, plan.yard.Project, plan.yard.Instance)
	if err != nil && !errors.Is(err, ports.ErrInstanceNotFound) {
		return err
	}
	var observed *ports.InstanceInfo
	if err == nil {
		observed = &instance
	}
	remaining, err := planOrphanIngress(plan.yard, observed,
		strings.Fields(loaded.Environment["ENVIRONMENT_PROFILES"]), "", service.Registry.Definitions())
	if err != nil {
		return err
	}
	if remaining != nil {
		return errors.New("owned public ingress removal did not converge")
	}
	for _, entry := range plan.Entries {
		if entry.shutdown == nil || !entry.shutdown.Changed {
			continue
		}
		output, err := service.Prepare(ctx, loaded, entry.Definition, []string{entry.Definition.Shutdown})
		if err != nil {
			return fmt.Errorf("verify deselected resource shutdown: %w", err)
		}
		assessment, err := service.Registry.AssessPrepareResult(service.Actions,
			entry.Definition.Command, entry.Definition.Shutdown, output)
		if err != nil || assessment.Changed {
			return fmt.Errorf("deselected resource shutdown did not converge: %v", err)
		}
	}
	return nil
}
