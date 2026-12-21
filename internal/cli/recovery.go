package cli

import (
	"context"

	"github.com/Subyard/Subyard/internal/cli/grammar"
	"github.com/Subyard/Subyard/internal/releasegate"

	"github.com/Subyard/Subyard/internal/domain"
)

// The gate's recovery advice: the yard gate and the installed-source
// prerequisite are the observation, yardFindings types it, domain.NextStep
// selects one action that the gate admits and that is not the attempted
// command, and step renders it. No caller composes a command string.

// withSource records the installed-source prerequisite of release repair on a
// gate with a yard that only a repair can fix, so every entry point advises on
// the same observation.
func (cli *CLI) withSource(ctx context.Context, gate releasegate.Gate) releasegate.Gate {
	for _, name := range gate.Order {
		if gate.State(name).RepairOnly() {
			if _, err := cli.repairSources(ctx); err != nil {
				refusal, _ := err.(releasegate.SourceRefusal)
				gate.Source = &refusal
			}
			break
		}
	}
	return gate
}

// attempted is the recovery action an admitted invocation performs.
func (admission *gateAdmission) attempted() domain.Action {
	verb := grammar.Attempt(admission.request.family, admission.request.name, admission.request.arguments)
	switch verb {
	case domain.VerbNone:
		return domain.Action{}
	case domain.VerbMigrate, domain.VerbMigrateCheck:
		return domain.Action{Verb: verb}
	}
	return domain.Action{Verb: verb, Yard: admission.request.yard}
}
