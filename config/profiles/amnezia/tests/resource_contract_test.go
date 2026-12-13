package amnezia_test

import (
	"path/filepath"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/testkit/profilecontract"
)

func TestShippedResourceContract(t *testing.T) {
	root := filepath.Clean(filepath.Join("..", "..", "..", ".."))
	profilecontract.CheckResourceProfileContract(t, root, "amnezia", []profilecontract.ResourceActionExpectation{
		{Resource: "awg", LocalID: "up", Verb: "up", Effect: domain.ActionMutation, Impacts: []domain.ActionImpact{domain.ImpactAccess, domain.ImpactHostIncus, domain.ImpactHostNetwork, domain.ImpactSecurity, domain.ImpactSharedWorkload, domain.ImpactTrust}, Recovery: domain.RecoveryReversible},
		{Resource: "awg", LocalID: "down", Verb: "down", Effect: domain.ActionMutation, Impacts: []domain.ActionImpact{domain.ImpactAccess, domain.ImpactHostIncus, domain.ImpactHostNetwork, domain.ImpactSecurity, domain.ImpactSharedWorkload, domain.ImpactTrust}, Recovery: domain.RecoveryReversible},
		{Resource: "awg", LocalID: "status", Verb: "status", Effect: domain.ActionRead, Recovery: domain.RecoveryNotNeeded},
		{Resource: "awg", LocalID: "is-up", Verb: "is-up", Effect: domain.ActionRead, Recovery: domain.RecoveryNotNeeded},

		{Resource: "xray", LocalID: "up", Verb: "up", Effect: domain.ActionMutation, Impacts: []domain.ActionImpact{domain.ImpactAccess, domain.ImpactHostIncus, domain.ImpactHostNetwork, domain.ImpactSecurity, domain.ImpactSharedWorkload, domain.ImpactTrust}, Recovery: domain.RecoveryReversible},
		{Resource: "xray", LocalID: "down", Verb: "down", Effect: domain.ActionMutation, Impacts: []domain.ActionImpact{domain.ImpactAccess, domain.ImpactHostIncus, domain.ImpactHostNetwork, domain.ImpactSecurity, domain.ImpactSharedWorkload, domain.ImpactTrust}, Recovery: domain.RecoveryReversible},
		{Resource: "xray", LocalID: "status", Verb: "status", Effect: domain.ActionRead, Recovery: domain.RecoveryNotNeeded},
		{Resource: "xray", LocalID: "is-up", Verb: "is-up", Effect: domain.ActionRead, Recovery: domain.RecoveryNotNeeded},

		{Resource: "vpn-admin", LocalID: "up", Verb: "up", Effect: domain.ActionMutation, Impacts: []domain.ActionImpact{domain.ImpactAccess, domain.ImpactHostIncus, domain.ImpactHostNetwork, domain.ImpactSecurity, domain.ImpactSharedWorkload, domain.ImpactTrust}, Recovery: domain.RecoveryReversible},
		{Resource: "vpn-admin", LocalID: "down", Verb: "down", Effect: domain.ActionMutation, Impacts: []domain.ActionImpact{domain.ImpactAccess, domain.ImpactHostIncus, domain.ImpactHostNetwork, domain.ImpactSecurity, domain.ImpactSharedWorkload, domain.ImpactTrust}, Recovery: domain.RecoveryReversible},
		{Resource: "vpn-admin", LocalID: "status", Verb: "status", Effect: domain.ActionRead, Recovery: domain.RecoveryNotNeeded},
		{Resource: "vpn-admin", LocalID: "is-up", Verb: "is-up", Effect: domain.ActionRead, Recovery: domain.RecoveryNotNeeded},
	}, map[string][]string{"awg": {"up", "down", "status", "is-up"}, "xray": {"up", "down", "status", "is-up"}, "vpn-admin": {"up", "down", "status", "is-up"}}, []string{"config/profiles/amnezia/resources/awg.res", "config/profiles/amnezia/resources/xray.res", "config/profiles/amnezia/resources/vpn-admin.res"}, nil, nil, nil)
}
