package tests

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/testkit/profilecontract"
)

func TestShippedResourceContract(t *testing.T) {
	root := filepath.Clean(filepath.Join("..", "..", "..", ".."))
	registry, err := resource.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if definition, _ := registry.Lookup("orca"); !slices.Equal(definition.PlanVerbs, []string{"up", "pair", "restart", "sync", "down", "remove"}) ||
		definition.Client == nil || *definition.Client != (resource.ClientContract{Kind: resource.ClientPairingLink, Verb: "pair"}) {
		t.Fatalf("Orca plan verbs %v, client %+v", definition.PlanVerbs, definition.Client)
	}
	profilecontract.CheckResourceProfileContract(t, root, "orca", []profilecontract.ResourceActionExpectation{
		{Resource: "orca", LocalID: "up", Verb: "up", Effect: domain.ActionMutation, Impacts: []domain.ActionImpact{domain.ImpactAccess, domain.ImpactHostIncus, domain.ImpactHostNetwork, domain.ImpactHostOS, domain.ImpactLocalMetadata, domain.ImpactPersistentData, domain.ImpactSecurity, domain.ImpactTrust, domain.ImpactYardRuntime}, Recovery: domain.RecoveryRecreatable},
		{Resource: "orca", LocalID: "is-up", Verb: "is-up", Effect: domain.ActionRead, Recovery: domain.RecoveryNotNeeded},
		{Resource: "orca", LocalID: "status", Verb: "status", Effect: domain.ActionRead, Recovery: domain.RecoveryNotNeeded},
		{Resource: "orca", LocalID: "pair", Verb: "pair", Effect: domain.ActionMutation, Impacts: []domain.ActionImpact{domain.ImpactExternalSystem}, Recovery: domain.RecoveryReversible},
		{Resource: "orca", LocalID: "restart", Verb: "restart", Effect: domain.ActionMutation, Impacts: []domain.ActionImpact{domain.ImpactYardRuntime}, Recovery: domain.RecoveryReversible},
		{Resource: "orca", LocalID: "sync", Verb: "sync", Effect: domain.ActionBoundedWrite, Recovery: domain.RecoveryNotNeeded},
		{Resource: "orca", LocalID: "logs", Verb: "logs", Effect: domain.ActionRead, Recovery: domain.RecoveryNotNeeded},
		{Resource: "orca", LocalID: "down", Verb: "down", Effect: domain.ActionMutation, Impacts: []domain.ActionImpact{domain.ImpactHostOS}, Recovery: domain.RecoveryReversible},
		{Resource: "orca", LocalID: "remove", Verb: "remove", Effect: domain.ActionDestruction, Impacts: []domain.ActionImpact{domain.ImpactYardRuntime}, Recovery: domain.RecoveryRecreatable},
	}, map[string][]string{"orca": {"up", "is-up", "status", "pair", "restart", "sync", "logs", "down", "remove"}}, []string{"config/profiles/orca/resources/orca.res"}, nil, nil, nil)
}
