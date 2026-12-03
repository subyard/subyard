package cli

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/releasetransition"
)

// yardIdentityActivation backfills the stable ID of every owner-local yard
// once, when the first release with yard identities activates. It is an
// idempotent activation owner like deadSettingsActivation: identity files are
// inert for older releases, so it needs no rollback boundary. After the
// backfill marker exists it is converged for good; a yard registered later
// without an ID is expected state, minted at its first owner-local mutation.
type yardIdentityActivation struct {
	cli  *CLI
	home string
	// operatorHome holds the default yard's SSH snippet.
	operatorHome string
	missing      []string
	Cold         func() bool
}

func (*yardIdentityActivation) ID() string { return "yard-identity" }

// cold reports a cold installation, which owns no yard, so not even the
// implicit default yard is identified. Cold overrides the decision in tests.
func (owner *yardIdentityActivation) cold() bool {
	if owner.Cold != nil {
		return owner.Cold()
	}
	return owner.cli == nil || owner.cli.coldInstallation()
}

// includeDefault reports whether the backfill identifies the implicit default
// yard: only on an installation that is not cold, and only when that yard
// exists. A host that only defined named yards keeps no default yard.
func (owner *yardIdentityActivation) includeDefault() (bool, error) {
	if owner.cold() {
		return false, nil
	}
	return config.DefaultYardDefined(owner.home, owner.operatorHome)
}

func (owner *yardIdentityActivation) activationConfiguration() *CLI { return owner.cli }

func (owner *yardIdentityActivation) Observe(_ context.Context, releases releasetransition.ReleasePair, _ releasetransition.ReleaseLinks) (releasetransition.V2ActivationObservation, error) {
	binding, err := activationStageFingerprint(struct{ Home string }{owner.home})
	if err != nil {
		return releasetransition.V2ActivationObservation{}, err
	}
	desired := sha256.Sum256([]byte("yard-identity-v1"))
	done, err := config.YardIdentityBackfilled(owner.home)
	if err != nil {
		return releasetransition.V2ActivationObservation{}, domain.CollectRefusals(err)
	}
	includeDefault, err := owner.includeDefault()
	if err != nil {
		return releasetransition.V2ActivationObservation{}, domain.CollectRefusals(err)
	}
	missing, err := config.YardIdentityBackfill(owner.home, includeDefault)
	if err != nil {
		return releasetransition.V2ActivationObservation{}, domain.CollectRefusals(err)
	}
	// A finished backfill, or one with nothing to identify, is converged; a
	// cold installation is never written. The backfill belongs to an update
	// that activates this release over an earlier one. A fresh install has no
	// yard that predates identities, and outside an activation a yard without
	// an ID was defined since, even after an update of a still cold
	// installation: it gets its ID at init, its first owner-local mutation.
	updating := releases.From != "" && releases.From != releases.Target
	if done || len(missing) == 0 || !updating {
		owner.missing = nil
		return releasetransition.V2ActivationObservation{Actual: releasetransition.Fingerprint(fmt.Sprintf("%x", desired)),
			Desired: releasetransition.Fingerprint(fmt.Sprintf("%x", desired)), Binding: binding, Converged: true}, nil
	}
	owner.missing = missing
	actual := sha256.Sum256([]byte("pending\x00" + strings.Join(missing, "\x00")))
	observation := releasetransition.V2ActivationObservation{
		Actual: releasetransition.Fingerprint(fmt.Sprintf("%x", actual)), Desired: releasetransition.Fingerprint(fmt.Sprintf("%x", desired)),
		Binding: binding,
	}
	for _, name := range missing {
		observation.Consequences = append(observation.Consequences, "assign a stable yard ID to yard "+name)
	}
	return observation, nil
}

func (owner *yardIdentityActivation) Reconcile(context.Context, releasetransition.ReleaseLinks) error {
	owner.missing = nil
	includeDefault, err := owner.includeDefault()
	if err != nil {
		return err
	}
	return config.BackfillYardIdentities(owner.home, includeDefault)
}

func (owner *yardIdentityActivation) PrepareActivationRecovery(ctx context.Context, releases releasetransition.ReleasePair, links releasetransition.ReleaseLinks) (releasetransition.Fingerprint, error) {
	observation, err := owner.Observe(ctx, releases, links)
	return observation.Binding, err
}
