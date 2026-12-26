package command

// Family is the typed handler family of a command; dispatch reads it and its
// Traits.
type Family uint8

const (
	// FamilyNone is no core family: a profile resource command.
	FamilyNone Family = iota
	FamilyAccess
	FamilyAuthorize
	FamilyCheck
	FamilyCleanup
	FamilyClientProjects
	FamilyConfig
	FamilyCurrentMigration
	FamilyHelp
	FamilyHost
	FamilyInfo
	FamilyInit
	FamilyIntegration
	FamilyKeys
	FamilyLifecycle
	FamilyList
	FamilyLogs
	FamilyMigrate
	FamilyNetwork
	FamilyProfile
	FamilyProject
	FamilyProjectEnv
	FamilyProjectState
	FamilyProvision
	FamilyReleaseTransition
	FamilyRemote
	FamilyResource
	FamilyRPC
	FamilySecurity
	FamilyService
	FamilyShell
	FamilySpace
	FamilySSHAgent
	FamilyState
	FamilyStatus
	FamilyTeardown
	FamilyTestVMs
	FamilyUpdate
	FamilyUsage
	FamilyVersion
	FamilyVMStartPolicy
	FamilyYardRename
	FamilyYards
	// FamilyResourceVerb is one profile resource invocation as a prepared
	// command. No command names it; svc resolves to it.
	FamilyResourceVerb
	familyCount
)

// familyTokens name each family in the registry and in diagnostics.
var familyTokens = [familyCount]string{
	FamilyAccess: "@access", FamilyAuthorize: "@authorize", FamilyCheck: "@check", FamilyCleanup: "@cleanup",
	FamilyClientProjects: "@client-projects", FamilyConfig: "@config",
	FamilyCurrentMigration: "@current-migration", FamilyHelp: "@help", FamilyHost: "@host",
	FamilyInfo: "@info", FamilyInit: "@init", FamilyIntegration: "@integration", FamilyKeys: "@keys",
	FamilyLifecycle: "@lifecycle", FamilyList: "@list", FamilyLogs: "@logs", FamilyMigrate: "@migrate",
	FamilyNetwork: "@network", FamilyProfile: "@profile", FamilyProject: "@project",
	FamilyProjectEnv: "@project-env", FamilyProjectState: "@project-state", FamilyProvision: "@provision",
	FamilyReleaseTransition: "@release-transition", FamilyRemote: "@remote", FamilyResource: "@resource",
	FamilyRPC: "@rpc", FamilySecurity: "@security", FamilyService: "@service", FamilyShell: "@shell",
	FamilySpace: "@space", FamilySSHAgent: "@ssh-agent", FamilyState: "@state", FamilyStatus: "@status",
	FamilyTeardown: "@teardown", FamilyTestVMs: "@test-vms", FamilyUpdate: "@update", FamilyUsage: "@usage",
	FamilyVersion: "@version", FamilyVMStartPolicy: "@vm-start-policy", FamilyYardRename: "@yard-rename",
	FamilyYards: "@yards", FamilyResourceVerb: "@resource",
}

// Families lists every core family in declaration order.
func Families() []Family {
	families := make([]Family, 0, familyCount-1)
	for family := FamilyNone + 1; family < familyCount; family++ {
		families = append(families, family)
	}
	return families
}
