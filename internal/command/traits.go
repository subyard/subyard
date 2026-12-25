package command

// Traits is the dispatch policy of one handler family: what preparation it
// has, how admission treats it before the release gate, and what the gate
// decides when no prepare declared a subject. Verb- and option-level facts
// of an invocation come from the CLI grammar; Traits never read arguments.
type Traits struct {
	// Prepared families build a prepared command with an operation plan.
	Prepared bool
	// NonRPC says why the family has no RPC operation plan.
	NonRPC string
	// PrepareFailure is how a failed preparation exits and reports over RPC.
	PrepareFailure PrepareFailure
	// ReadOnlyOnly makes the verb classification the whole read-only
	// decision, ignoring help and the manifest effect.
	ReadOnlyOnly bool
	// OwnsRecovery skips generic owner recovery; the handler performs its own.
	OwnsRecovery bool
	// ReadOnlyRoute resolves remote canonical selectors without owner writes.
	ReadOnlyRoute bool
	// Gate is how a mutating invocation passes the release gate.
	Gate Gate
	// RPCGateExempt families own their release admission over RPC.
	RPCGateExempt bool
	// Subject is what the gate decides by family identity.
	Subject Subject
	// GateElsewhere names who decides the gate for SubjectElsewhere.
	GateElsewhere string
}

// PrepareFailure is the exit status and RPC code class of a failed prepare.
type PrepareFailure uint8

const (
	// PrepareInvalid exits 2 and reports invalid parameters.
	PrepareInvalid PrepareFailure = iota
	// PrepareRefused exits 1 and reports invalid parameters.
	PrepareRefused
	// PreparePlanFailed exits 1 and reports a failed plan.
	PreparePlanFailed
)

// Gate is the static release gate policy of a mutating family. Readers and
// invocation-specific owners are classified by admission.
type Gate uint8

const (
	// GateRequired consults the gate before dispatch.
	GateRequired Gate = iota
	// GateHandlerOwned admits a family that inspects and recovers the release itself.
	GateHandlerOwned
	// GateAfterScope defers the gate to teardown scope selection.
	GateAfterScope
)

// Subject is the gate subject a family declares by identity.
type Subject uint8

const (
	// SubjectUndeclared is no declared subject.
	SubjectUndeclared Subject = iota
	// SubjectHost writes host-wide state.
	SubjectHost
	// SubjectDeclared writes the selected yard.
	SubjectDeclared
	// SubjectPending writes the selected yard and refuses its pending transition.
	SubjectPending
	// SubjectShell opens a session in the selected yard.
	SubjectShell
	// SubjectVariant is decided by the invocation's own verb and options.
	SubjectVariant
	// SubjectElsewhere is a mutator whose admission another owner decides.
	SubjectElsewhere
)

const (
	nonRPCQuery    = "read-only query"
	nonRPCInternal = "dedicated internal protocol"
)

var familyTraits = [familyCount]Traits{
	FamilyAccess:            {Prepared: true, PrepareFailure: PreparePlanFailed, ReadOnlyRoute: true, Subject: SubjectPending},
	FamilyAuthorize:         {NonRPC: nonRPCInternal, Subject: SubjectPending},
	FamilyCheck:             {NonRPC: nonRPCQuery},
	FamilyCleanup:           {Prepared: true, PrepareFailure: PreparePlanFailed, OwnsRecovery: true, ReadOnlyRoute: true, Subject: SubjectPending},
	FamilyClientProjects:    {Prepared: true, NonRPC: "desktop integration requires the native controller", PrepareFailure: PreparePlanFailed, Subject: SubjectHost},
	FamilyConfig:            {Prepared: true, PrepareFailure: PreparePlanFailed, Subject: SubjectVariant},
	FamilyCurrentMigration:  {Prepared: true, PrepareFailure: PreparePlanFailed, RPCGateExempt: true, Subject: SubjectDeclared},
	FamilyHelp:              {NonRPC: nonRPCQuery},
	FamilyHost:              {Prepared: true, PrepareFailure: PreparePlanFailed, Subject: SubjectHost},
	FamilyInfo:              {NonRPC: nonRPCQuery},
	FamilyInit:              {Prepared: true, PrepareFailure: PreparePlanFailed, Subject: SubjectVariant},
	FamilyIntegration:       {Prepared: true, PrepareFailure: PreparePlanFailed, OwnsRecovery: true, ReadOnlyRoute: true, Subject: SubjectVariant},
	FamilyKeys:              {Prepared: true, PrepareFailure: PreparePlanFailed, Subject: SubjectHost},
	FamilyLifecycle:         {Prepared: true, PrepareFailure: PreparePlanFailed, Subject: SubjectVariant},
	FamilyList:              {NonRPC: nonRPCQuery},
	FamilyLogs:              {NonRPC: nonRPCQuery},
	FamilyMigrate:           {NonRPC: nonRPCInternal, Subject: SubjectElsewhere, GateElsewhere: "the release migration owns its release admission"},
	FamilyNetwork:           {Prepared: true, PrepareFailure: PreparePlanFailed, Subject: SubjectHost},
	FamilyProfile:           {Prepared: true, PrepareFailure: PreparePlanFailed, OwnsRecovery: true, ReadOnlyRoute: true, Subject: SubjectVariant},
	FamilyProject:           {Prepared: true, PrepareFailure: PreparePlanFailed, ReadOnlyRoute: true, Subject: SubjectPending},
	FamilyProjectEnv:        {Prepared: true, PrepareFailure: PreparePlanFailed, Subject: SubjectPending},
	FamilyProjectState:      {NonRPC: nonRPCInternal, Subject: SubjectHost},
	FamilyProvision:         {Prepared: true, PrepareFailure: PreparePlanFailed, Subject: SubjectDeclared},
	FamilyReleaseTransition: {NonRPC: nonRPCInternal, Subject: SubjectElsewhere, GateElsewhere: "the release transition engine owns its release admission"},
	FamilyRemote:            {Prepared: true, PrepareFailure: PrepareRefused, Subject: SubjectPending},
	FamilyResource:          {NonRPC: "resource selector resolves its dedicated invocation", Subject: SubjectElsewhere, GateElsewhere: "svc resolves to its resource invocation, which is admitted as that resource"},
	FamilyRPC:               {NonRPC: nonRPCInternal, Subject: SubjectElsewhere, GateElsewhere: "every operation passes its own operation admission"},
	FamilySecurity:          {NonRPC: nonRPCQuery},
	FamilyService:           {Prepared: true, PrepareFailure: PreparePlanFailed, Subject: SubjectPending},
	FamilyShell:             {NonRPC: "interactive terminal session", Subject: SubjectShell},
	FamilySpace:             {NonRPC: nonRPCQuery},
	FamilySSHAgent:          {Prepared: true, PrepareFailure: PreparePlanFailed, ReadOnlyOnly: true, RPCGateExempt: true, Subject: SubjectPending},
	FamilyState:             {NonRPC: nonRPCInternal, Subject: SubjectPending},
	FamilyStatus:            {NonRPC: nonRPCQuery},
	FamilyTeardown:          {Prepared: true, PrepareFailure: PreparePlanFailed, OwnsRecovery: true, ReadOnlyRoute: true, Gate: GateAfterScope, Subject: SubjectVariant},
	FamilyTestVMs:           {Prepared: true, PrepareFailure: PreparePlanFailed, Subject: SubjectHost},
	FamilyUpdate:            {Prepared: true, PrepareFailure: PreparePlanFailed, Gate: GateHandlerOwned, RPCGateExempt: true, Subject: SubjectDeclared},
	FamilyUsage:             {NonRPC: nonRPCQuery},
	FamilyVersion:           {NonRPC: nonRPCQuery},
	FamilyVMStartPolicy:     {NonRPC: nonRPCInternal, Subject: SubjectHost},
	FamilyYardRename:        {NonRPC: "owner-local rename runs before the yard configuration loads", Subject: SubjectElsewhere, GateElsewhere: "the rename runs before configuration load and refuses a pending release transition itself"},
	FamilyYards:             {NonRPC: nonRPCQuery},
	FamilyResourceVerb:      {Prepared: true, PrepareFailure: PreparePlanFailed},
}

// Traits returns the dispatch policy of the family.
func (family Family) Traits() Traits {
	if family >= familyCount {
		return Traits{}
	}
	return familyTraits[family]
}

// String is the family's registry token.
func (family Family) String() string {
	if family == FamilyResourceVerb {
		family = FamilyResource
	}
	for token, candidate := range familyTokens {
		if candidate == family {
			return token
		}
	}
	return ""
}
