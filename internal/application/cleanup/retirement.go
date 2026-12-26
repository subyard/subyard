package cleanup

import (
	"errors"
	"path/filepath"

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/releasetransition"
)

type Retirement struct {
	Schema                                                          int
	Yard, Project, Instance, Bridge, Pool, Volume                   string
	OriginalUUID, NewUUID, Token                                    string
	SourceBinding, StateBinding, PreservationBinding, NativeBinding string
	Bindings                                                        []releasetransition.RegisteredYardJournalBinding
}

func RetirementPath(yard domain.Context) string {
	return filepath.Join(filepath.Dir(JournalPath(yard)), "retired.json")
}

func ReadRetirement(yard domain.Context) (*Retirement, error) {
	receipt := &Retirement{}
	if exists, err := readRecord(RetirementPath(yard), "retirement receipt", receipt); err != nil || !exists {
		return nil, err
	}
	if receipt.Schema != 1 || receipt.Yard != yard.YardName || receipt.Project != yard.IncusProject || receipt.Instance != yard.YardInstanceName || receipt.Bridge != yard.IncusBridge || !domain.SafeID(receipt.Token) || len(receipt.Token) != 32 || receipt.OriginalUUID == "" || receipt.NewUUID == "" || receipt.NewUUID == receipt.OriginalUUID || receipt.SourceBinding == "" || receipt.StateBinding == "" || receipt.PreservationBinding == "" || receipt.NativeBinding == "" || len(receipt.Bindings) > 32 {
		return nil, errors.New("invalid hard cleanup retirement receipt")
	}
	return receipt, nil
}

func captureHardRetirement(loaded config.Loaded, journal *Journal, store *releasetransition.POSIXV2Store) error {
	binding, err := store.CaptureRegisteredYardBinding("yard." + loaded.Context.YardName)
	if err != nil {
		return err
	}
	if journal.Retirement != nil {
		if appoperation.StateDigest(*journal.Retirement) != appoperation.StateDigest(binding) {
			return domain.ErrPlanStale
		}
		return nil
	}
	previous, err := ReadRetirement(loaded.Context)
	if err != nil {
		return err
	}
	if previous != nil {
		if previous.NewUUID != journal.Native.OriginalUUID {
			return domain.ErrPlanStale
		}
		journal.RetiredBindings = append(journal.RetiredBindings, previous.Bindings...)
	}
	if binding.Snapshot.Exists {
		found := false
		for _, old := range journal.RetiredBindings {
			found = found || appoperation.StateDigest(old) == appoperation.StateDigest(binding)
		}
		if !found {
			journal.RetiredBindings = append(journal.RetiredBindings, binding)
		}
	}
	if len(journal.RetiredBindings) > 32 {
		return errors.New("hard cleanup retirement chain requires release migration completion before another reset")
	}
	journal.Retirement = &binding
	return nil
}

func publishHardRetirement(loaded config.Loaded, journal *Journal) error {
	if journal.Retirement == nil || journal.ReplacementUUID == "" {
		return errors.New("hard cleanup has no bound retirement proof")
	}
	store, err := releasetransition.NewPOSIXV2Store(loaded.Context.Paths.ConfigHome)
	if err != nil {
		return err
	}
	release, err := store.Lock()
	if err != nil {
		return err
	}
	defer release()
	if err := captureHardRetirement(loaded, journal, store); err != nil {
		return err
	}
	receipt := Retirement{Schema: 1, Yard: loaded.Context.YardName, Project: journal.Native.Project, Instance: journal.Native.Instance, Bridge: loaded.Context.IncusBridge, Pool: journal.Native.Pool, Volume: journal.Native.Volume, OriginalUUID: journal.Native.OriginalUUID, NewUUID: journal.ReplacementUUID, Token: journal.Token, Bindings: journal.RetiredBindings, SourceBinding: journal.SourceBinding, StateBinding: journal.StateBinding, PreservationBinding: appoperation.StateDigest(journal.Preserved), NativeBinding: appoperation.StateDigest(journal.Native)}
	return SaveRecord(RetirementPath(loaded.Context), receipt)
}
