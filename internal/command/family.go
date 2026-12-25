package command

// Family is the typed handler family of a command. The registry's handler
// column names it; dispatch reads the family and its Traits, never the column.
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
	// command. No registry row names it; svc resolves to it.
	FamilyResourceVerb
	familyCount
)

// familyTokens are the registry handler tokens, the whole handler grammar.
var familyTokens = map[string]Family{
	"@access": FamilyAccess, "@authorize": FamilyAuthorize, "@check": FamilyCheck, "@cleanup": FamilyCleanup,
	"@client-projects": FamilyClientProjects, "@config": FamilyConfig,
	"@current-migration": FamilyCurrentMigration, "@help": FamilyHelp, "@host": FamilyHost,
	"@info": FamilyInfo, "@init": FamilyInit, "@integration": FamilyIntegration, "@keys": FamilyKeys,
	"@lifecycle": FamilyLifecycle, "@list": FamilyList, "@logs": FamilyLogs, "@migrate": FamilyMigrate,
	"@network": FamilyNetwork, "@profile": FamilyProfile, "@project": FamilyProject,
	"@project-env": FamilyProjectEnv, "@project-state": FamilyProjectState, "@provision": FamilyProvision,
	"@release-transition": FamilyReleaseTransition, "@remote": FamilyRemote, "@resource": FamilyResource,
	"@rpc": FamilyRPC, "@security": FamilySecurity, "@service": FamilyService, "@shell": FamilyShell,
	"@space": FamilySpace, "@ssh-agent": FamilySSHAgent, "@state": FamilyState, "@status": FamilyStatus,
	"@teardown": FamilyTeardown, "@test-vms": FamilyTestVMs, "@update": FamilyUpdate, "@usage": FamilyUsage,
	"@version": FamilyVersion, "@vm-start-policy": FamilyVMStartPolicy, "@yard-rename": FamilyYardRename,
	"@yards": FamilyYards,
}

// Families lists every core family in declaration order.
func Families() []Family {
	families := make([]Family, 0, familyCount-1)
	for family := FamilyNone + 1; family < familyCount; family++ {
		families = append(families, family)
	}
	return families
}
