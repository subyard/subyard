package ports

// InitApproval is what the operator approved in an init plan, for the platform
// that executes it. A platform built anew, as after the root request, gets it whole.
type InitApproval struct {
	// Runtimes and Hooks are the platform's own plans of profile runtimes and
	// project hooks; nil without one.
	Runtimes, Hooks InitPlan
	// Persist is the fingerprint of the disclosed persist transfer, "" when none
	// was disclosed; nil leaves execution unbound.
	Persist *string
	// LegacyIntegrations is the fingerprint of the first integration adoption; ""
	// permits none.
	LegacyIntegrations string
	// Profile and ProvisionProfile are the selected profile and the one that a
	// profile command provisions.
	Profile, ProvisionProfile string
	// ResourceCommand and ResourceArguments continue with a resource after init.
	ResourceCommand   string
	ResourceArguments []string
	Reset             ResetApproval
}

// InitPlan is a plan that its platform prepared and alone can read.
type InitPlan interface{ Binding() string }

// ResetApproval is the inventory that a reset may delete; nil Resources or
// Artifacts refuse one.
type ResetApproval struct {
	Resources []TeardownResource
	Artifacts []TeardownArtifact
	Services  []RecoveryService
}

// RecoveryService is a host service of removed yards with its unit files.
type RecoveryService struct {
	Scope     string   `json:"scope"`
	Units     []string `json:"units"`
	Artifacts []TeardownArtifact
}
