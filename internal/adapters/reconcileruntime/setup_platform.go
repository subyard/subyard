package reconcileruntime

import (
	"context"
	"io"

	"github.com/Subyard/Subyard/internal/adapters/incusclient"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

// SetupPlatform is Runtime as the platform of a yard's init.
type SetupPlatform struct{ Runtime }

var _ setup.Platform = SetupPlatform{}

func (platform SetupPlatform) WithInitApproval(approval ports.InitApproval) setup.Platform {
	return SetupPlatform{platform.Runtime.WithInitApproval(approval)}
}

func (platform SetupPlatform) WithRootAuthorization(authorize func(context.Context, string) error) setup.Platform {
	return SetupPlatform{platform.Runtime.WithRootAuthorization(authorize)}
}

func (platform SetupPlatform) WithRuntimePlan(plan setup.RuntimePlan) setup.Platform {
	platform.RuntimePlan, _ = plan.(*ProfileRuntimePlan)
	return platform
}

func (platform SetupPlatform) WithHookPlan(plan setup.HookPlan) setup.Platform {
	platform.HookPlan, _ = plan.(*ProjectHookPlan)
	return platform
}

func (platform SetupPlatform) WithProbeOutput(output io.Writer) setup.Platform {
	platform.Stdin, platform.Stdout, platform.Stderr = nil, output, output
	return platform
}

func (platform SetupPlatform) WithSudoPreauthorized() setup.Platform {
	environment := runtimeEnvironment(platform.Environment)
	environment["SUBYARD_SUDO_PREAUTHORIZED"] = "1"
	platform.Environment = resource.EnvironmentList(environment)
	return platform
}

func (platform SetupPlatform) Instances() ports.IncusReader { return platform.Incus }

func (platform SetupPlatform) ReconcileState(ctx context.Context) (ports.ReconcileState, error) {
	yard := platform.Yard
	return platform.Incus.ReconcileState(ctx, yard.IncusProject, yard.YardInstanceName, platform.SRVPool, platform.SRVVolume, yard.IncusBridge)
}

func (platform SetupPlatform) Network() *yardnetwork.Service {
	service, _ := platform.NetworkPolicy.(*yardnetwork.Service)
	return service
}

func (platform SetupPlatform) HasNetworkPolicy() bool { return platform.NetworkPolicy != nil }

func (platform SetupPlatform) ParallelReads() bool {
	_, reader := platform.Incus.(*incusclient.Client)
	_, executor := platform.Executor.(*incusclient.Client)
	return reader && executor && !platform.AdoptLegacyIntegrations &&
		platform.SourceReader == nil && platform.PreparedSources == nil && platform.ACLToolsAvailable == nil
}

func (platform SetupPlatform) PrepareProfileRuntimes(ctx context.Context, unavailable, reconstruct bool, dependent ...bool) (setup.RuntimePlan, error) {
	plan, err := platform.Runtime.PrepareProfileRuntimes(ctx, unavailable, reconstruct, dependent...)
	if plan == nil {
		return nil, err
	}
	return plan, err
}

func (platform SetupPlatform) DeferredIdentityRuntimes() (setup.RuntimePlan, error) {
	plan, err := platform.Runtime.DeferredIdentityRuntimes()
	if plan == nil {
		return nil, err
	}
	return plan, err
}

func (platform SetupPlatform) PreparedProfileRuntimesConverged(plan setup.RuntimePlan) bool {
	return platform.Runtime.PreparedProfileRuntimesConverged(plan.(*ProfileRuntimePlan))
}

func (platform SetupPlatform) CheckedProfileRuntimesConverged(plan setup.RuntimePlan) bool {
	return platform.Runtime.CheckedProfileRuntimesConverged(plan.(*ProfileRuntimePlan))
}

func (platform SetupPlatform) PrepareProjectHooks(ctx context.Context, unavailable bool, temporaryPower ...bool) (setup.HookPlan, error) {
	plan, err := platform.Runtime.PrepareProjectHooks(ctx, unavailable, temporaryPower...)
	if plan == nil {
		return nil, err
	}
	return plan, err
}

func (platform SetupPlatform) LegacyIntegrations(ctx context.Context) (setup.IntegrationAdoption, error) {
	plan, err := platform.IntegrationPlan(ctx)
	return integrationAdoption(plan), err
}

func (platform SetupPlatform) PrepareLegacyIntegrationAdoption(ctx context.Context) (setup.Platform, setup.IntegrationAdoption, error) {
	runtime, plan, err := platform.Runtime.PrepareLegacyIntegrationAdoption(ctx)
	return SetupPlatform{runtime}, integrationAdoption(plan), err
}

func integrationAdoption(plan IntegrationPlan) setup.IntegrationAdoption {
	return setup.IntegrationAdoption{Paths: plan.Adoption, Fingerprint: plan.AdoptionFingerprint, Binding: installedRuntimeDigest(plan)}
}

func (platform SetupPlatform) InspectYardAdoption(ctx context.Context, initProven bool) (ports.ReconcileState, []ports.TeardownResource, map[string]string, map[string]string, error) {
	platform.InitProven = initProven
	return platform.Runtime.InspectYardAdoption(ctx)
}

func (platform SetupPlatform) PrepareDeveloperIdentity(ctx context.Context, recovery ...bool) (setup.IdentityPlan, error) {
	plan, err := platform.Runtime.PrepareDeveloperIdentity(ctx, recovery...)
	if plan == nil {
		return nil, err
	}
	return plan, err
}

func (platform SetupPlatform) PrepareDeveloperIdentityProof(ctx context.Context, proof, binding string) (setup.IdentityPlan, error) {
	plan, err := platform.Runtime.PrepareDeveloperIdentityProof(ctx, proof, binding)
	if plan == nil {
		return nil, err
	}
	return plan, err
}

func (platform SetupPlatform) AdvanceDeveloperIdentity(ctx context.Context, plan setup.IdentityPlan) error {
	return platform.Runtime.AdvanceDeveloperIdentity(ctx, plan.(*DeveloperIdentityPlan))
}

func (platform SetupPlatform) FinishDeveloperIdentity(ctx context.Context, plan setup.IdentityPlan) error {
	return platform.Runtime.FinishDeveloperIdentity(ctx, plan.(*DeveloperIdentityPlan))
}
