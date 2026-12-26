package setup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
)

// Credentials reads the consumer files of the owner's credentials.
type Credentials interface {
	ConsumerFileBinding(path string) (string, error)
	ValidateConsumerFile(consumer, zone, path string) error
	ConsumerSettings(consumer, zone, path string) (map[string]any, error)
}

// Credential is the credential that a profile's setup adds.
type Credential struct {
	Binding      string
	Consequences []string
	Execute      func(context.Context) error
}

type ProfileSetup struct {
	Definition                profile.Definition
	ConfigHome, Path, KeyPath string
	Before                    config.PersistentFileSnapshot
	Values                    map[string]any
	Runtime                   Credentials
	Key                       *Credential // nil: the stored one is kept
	KeyBinding                string
}

type ProfileSet struct {
	Root        string
	Definitions []profile.Definition
	Items       []*ProfileSetup
}

func (set *ProfileSet) Check() error {
	if set == nil {
		return nil
	}
	current, err := profile.Load(set.Root)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(current, set.Definitions) {
		return fmt.Errorf("%w: profile declarations changed", domain.ErrPlanStale)
	}
	for _, setup := range set.Items {
		if err := setup.check(); err != nil {
			return err
		}
	}
	return nil
}

func (setup *ProfileSetup) check() error {
	if setup.KeyBinding != "" && setup.Key == nil {
		binding, err := setup.Runtime.ConsumerFileBinding(setup.KeyPath)
		if err != nil || binding != setup.KeyBinding {
			return fmt.Errorf("%w: synchronized profile connection changed", domain.ErrPlanStale)
		}
	}
	current, err := config.ReadOptionalFileSnapshot(setup.ConfigHome, setup.Path)
	if err != nil {
		return err
	}
	if !settings.SameSnapshot(current, setup.Before) || current.Identity != setup.Before.Identity {
		return fmt.Errorf("%w: profile settings changed; rerun setup", domain.ErrPlanStale)
	}
	return nil
}

func (set *ProfileSet) Consequences() []string {
	if set == nil {
		return nil
	}
	result := []string{}
	for _, setup := range set.Items {
		result = append(result, "configure "+setup.Definition.Name+" on this owner host")
		for _, field := range setup.Definition.Setup.Fields {
			if value, exists := setup.Values[field.Name]; exists {
				result = append(result, fmt.Sprintf("%s: %v", field.Label, value))
			}
		}
		if setup.Key != nil {
			result = append(result, setup.Key.Consequences...)
		}
	}
	return result
}

func (set *ProfileSet) Apply(ctx context.Context, execution *Execution, output io.Writer) error {
	return set.ApplyWith(ctx, output, func(ctx context.Context) error {
		for _, stage := range application.InitStages(execution.Loaded.Context) {
			if stage.ID == ports.ReconcileStageKeys {
				return (application.Reconciler{Stages: []application.ReconcileStage{stage}, Runner: execution.Platform, Reporter: Reporter{Output: output}}).Apply(ctx, execution.approvedStages(stage))
			}
		}
		return errors.New("credential initialization stage is unavailable")
	})
}

func (set *ProfileSet) ApplyWith(ctx context.Context, output io.Writer, initialize func(context.Context) error) error {
	if set == nil {
		return nil
	}
	if err := set.Check(); err != nil {
		return err
	}
	for _, setup := range set.Items {
		if setup.Key != nil {
			// Initialize the approved credential owner before publishing its profile credential.
			if err := initialize(ctx); err != nil {
				return err
			}
			if err := setup.Key.Execute(ctx); err != nil {
				return fmt.Errorf("set up profile credential: %w", err)
			}
		}
		schema := setup.Definition.Setup
		if err := setup.Runtime.ValidateConsumerFile(schema.Consumer, schema.Zone, setup.KeyPath); err != nil {
			return fmt.Errorf("verify profile credential: %w", err)
		}
		if schema.SyncFields {
			fields, err := setup.Runtime.ConsumerSettings(schema.Consumer, schema.Zone, setup.KeyPath)
			if err != nil {
				return err
			}
			if fields == nil {
				return errors.New("legacy profile credential needs its setup identifiers before it can synchronize a complete connection")
			}
			if setup.Before.Exists && len(setup.Values) != 0 {
				want, err := schema.SharedSettings(setup.Values)
				if err != nil || !reflect.DeepEqual(fields, want) {
					return fmt.Errorf("%w: synchronized profile fields changed before local adoption", domain.ErrPlanStale)
				}
				if err := setup.check(); err != nil {
					return err
				}
				if err := config.CompareAndSwapPersistentFile(setup.ConfigHome, setup.Path, setup.Before, []byte("{\"use_credential_settings\":true}\n")); err != nil {
					return err
				}
			}
		}
		if !setup.Before.Exists && !schema.SyncFields {
			payload, err := json.MarshalIndent(setup.Values, "", "  ")
			if err != nil {
				return err
			}
			if err := config.CreatePersistentFile(setup.ConfigHome, setup.Path, append(payload, '\n')); err != nil {
				return err
			}
		} else if !schema.SyncFields {
			if err := setup.check(); err != nil {
				return err
			}
		}
		fmt.Fprintf(output, "  [ ok ] %s settings and credential are ready on this owner host.\n", setup.Definition.Name)
		if schema.Followup != "" {
			fmt.Fprintln(output, "  [ .. ] "+schema.Followup)
		}
	}
	return nil
}
