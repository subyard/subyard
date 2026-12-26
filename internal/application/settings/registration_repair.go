package settings

import (
	"context"
	"errors"
	"fmt"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/releasetransition"
)

// RegistrationRepair archives the flat registration that shadows a nested one.
type RegistrationRepair struct {
	*config.YardRegistrationRepair
	service *Service
	store   *releasetransition.POSIXV2Store
	yard    string
	before  releasetransition.ProtectedSnapshot
}

func (service *Service) PlanRegistrationRepair(ctx context.Context, loaded config.Loaded, name string) (*RegistrationRepair, error) {
	store, err := releasetransition.NewPOSIXV2Store(loaded.Context.Paths.ConfigHome)
	if err != nil {
		return nil, err
	}
	before, err := service.registrationGate(ctx, store, loaded.Context.YardName)
	if err != nil {
		return nil, err
	}
	plan, err := config.PlanYardRegistrationRepair(loaded.Context.Paths.ConfigHome, name)
	if err != nil {
		return nil, err
	}
	return &RegistrationRepair{plan, service, store, loaded.Context.YardName, before}, nil
}

func (repair *RegistrationRepair) Consequence() string {
	return fmt.Sprintf("Keep %s active; preserve %s at %s.", repair.NestedPath, repair.FlatPath, repair.ArchivePath)
}

// Apply repairs the registration while the release history is still the assessed one.
func (repair *RegistrationRepair) Apply(ctx context.Context) error {
	unlock, err := repair.store.Lock()
	if err != nil {
		return err
	}
	defer unlock()
	after, err := repair.service.registrationGate(ctx, repair.store, repair.yard)
	if err == nil && (repair.before.Exists != after.Exists || repair.before.Fingerprint != after.Fingerprint) {
		err = domain.ErrPlanStale
	}
	if err == nil {
		err = repair.YardRegistrationRepair.Apply()
	}
	if errors.Is(err, config.ErrPersistentTargetStale) {
		err = fmt.Errorf("%w: yard registration changed after confirmation", domain.ErrPlanStale)
	}
	return err
}

// Repair may resolve a precondition on completed history, but must never alter
// configuration bound to an unfinished release transition.
func (service *Service) registrationGate(
	ctx context.Context, store *releasetransition.POSIXV2Store, yard string,
) (releasetransition.ProtectedSnapshot, error) {
	snapshot, err := store.ReadCurrentJournal()
	if err != nil {
		return snapshot, err
	}
	if snapshot.Exists {
		journal, err := releasetransition.ParseJournal(snapshot.Payload)
		if err != nil {
			return snapshot, err
		}
		if journal.Checkpoint != releasetransition.JournalComplete {
			return snapshot, errors.New("finish the pending release transition before repairing yard registrations")
		}
	}
	outcome, err := service.InspectGate(ctx, yard)
	if err != nil {
		return snapshot, err
	}
	if outcome != nil && !(snapshot.Exists && outcome.Code == releasetransition.CodePreconditionBlocked) {
		return snapshot, fmt.Errorf("release transition %s: %s", outcome.Code, outcome.Message)
	}
	return snapshot, nil
}
