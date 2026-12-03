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

// yardIdentityActivation mints the stable ID of every owner-local yard that
// predates yard identities. It is an idempotent activation owner like
// deadSettingsActivation: the record is inert for older releases, so it needs
// no rollback boundary, and a minted ID is never replaced.
type yardIdentityActivation struct {
	cli     *CLI
	home    string
	missing []string
}

func (*yardIdentityActivation) ID() string { return "yard-identity" }

func (owner *yardIdentityActivation) activationConfiguration() *CLI { return owner.cli }

func (owner *yardIdentityActivation) Observe(context.Context, releasetransition.ReleasePair, releasetransition.ReleaseLinks) (releasetransition.V2ActivationObservation, error) {
	missing, err := config.MissingYardIdentities(owner.home)
	if err != nil {
		return releasetransition.V2ActivationObservation{}, domain.CollectRefusals(err)
	}
	owner.missing = missing
	// Minting is monotonic, so the binding is the root, not the missing list.
	binding, err := activationStageFingerprint(struct{ Home string }{owner.home})
	if err != nil {
		return releasetransition.V2ActivationObservation{}, err
	}
	actual := sha256.Sum256([]byte(strings.Join(missing, "\x00")))
	desired := sha256.Sum256(nil)
	observation := releasetransition.V2ActivationObservation{
		Actual: releasetransition.Fingerprint(fmt.Sprintf("%x", actual)), Desired: releasetransition.Fingerprint(fmt.Sprintf("%x", desired)),
		Binding: binding, Converged: len(missing) == 0,
	}
	for _, name := range missing {
		observation.Consequences = append(observation.Consequences, "assign a stable yard ID to yard "+name)
	}
	return observation, nil
}

func (owner *yardIdentityActivation) Reconcile(context.Context, releasetransition.ReleaseLinks) error {
	for _, name := range owner.missing {
		if _, _, err := config.EnsureYardIdentity(owner.home, name); err != nil {
			return fmt.Errorf("assign yard %s identity: %w", name, err)
		}
	}
	owner.missing = nil
	return nil
}

func (owner *yardIdentityActivation) PrepareActivationRecovery(ctx context.Context, releases releasetransition.ReleasePair, links releasetransition.ReleaseLinks) (releasetransition.Fingerprint, error) {
	observation, err := owner.Observe(ctx, releases, links)
	return observation.Binding, err
}
