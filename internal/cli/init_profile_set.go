package cli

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

// setupCredentials reads the consumer files of the owner's credentials.
type setupCredentials interface {
	ConsumerFileBinding(path string) (string, error)
	ValidateConsumerFile(consumer, zone, path string) error
	ConsumerSettings(consumer, zone, path string) (map[string]any, error)
}

// setupCredential is the credential that a profile's setup adds.
type setupCredential struct {
	Binding      string
	Consequences []string
	Execute      func(context.Context) error
}

type initProfileSetup struct {
	definition                profile.Definition
	configHome, path, keyPath string
	before                    config.PersistentFileSnapshot
	values                    map[string]any
	runtime                   setupCredentials
	key                       *setupCredential // nil: the stored one is kept
	keyBinding                string
}

type initProfileSet struct {
	root        string
	definitions []profile.Definition
	items       []*initProfileSetup
}

func (set *initProfileSet) check() error {
	if set == nil {
		return nil
	}
	current, err := profile.Load(set.root)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(current, set.definitions) {
		return fmt.Errorf("%w: profile declarations changed", domain.ErrPlanStale)
	}
	for _, setup := range set.items {
		if err := setup.check(); err != nil {
			return err
		}
	}
	return nil
}

func (setup *initProfileSetup) check() error {
	if setup.keyBinding != "" && setup.key == nil {
		binding, err := setup.runtime.ConsumerFileBinding(setup.keyPath)
		if err != nil || binding != setup.keyBinding {
			return fmt.Errorf("%w: synchronized profile connection changed", domain.ErrPlanStale)
		}
	}
	current, err := config.ReadOptionalFileSnapshot(setup.configHome, setup.path)
	if err != nil {
		return err
	}
	if !settings.SameSnapshot(current, setup.before) || current.Identity != setup.before.Identity {
		return fmt.Errorf("%w: profile settings changed; rerun setup", domain.ErrPlanStale)
	}
	return nil
}

func (set *initProfileSet) consequences() []string {
	if set == nil {
		return nil
	}
	result := []string{}
	for _, setup := range set.items {
		result = append(result, "configure "+setup.definition.Name+" on this owner host")
		for _, field := range setup.definition.Setup.Fields {
			if value, exists := setup.values[field.Name]; exists {
				result = append(result, fmt.Sprintf("%s: %v", field.Label, value))
			}
		}
		if setup.key != nil {
			result = append(result, setup.key.Consequences...)
		}
	}
	return result
}

func (set *initProfileSet) apply(ctx context.Context, execution *initExecution, output io.Writer) error {
	return set.applyWith(ctx, output, func(ctx context.Context) error {
		for _, stage := range application.InitStages(execution.loaded.Context) {
			if stage.ID == ports.ReconcileStageKeys {
				return (application.Reconciler{Stages: []application.ReconcileStage{stage}, Runner: execution.platform, Reporter: initReporter{output: output}}).Apply(ctx, execution.approvedStages(stage))
			}
		}
		return errors.New("credential initialization stage is unavailable")
	})
}

func (set *initProfileSet) applyWith(ctx context.Context, output io.Writer, initialize func(context.Context) error) error {
	if set == nil {
		return nil
	}
	if err := set.check(); err != nil {
		return err
	}
	for _, setup := range set.items {
		if setup.key != nil {
			// Initialize the approved credential owner before publishing its profile credential.
			if err := initialize(ctx); err != nil {
				return err
			}
			if err := setup.key.Execute(ctx); err != nil {
				return fmt.Errorf("set up profile credential: %w", err)
			}
		}
		schema := setup.definition.Setup
		if err := setup.runtime.ValidateConsumerFile(schema.Consumer, schema.Zone, setup.keyPath); err != nil {
			return fmt.Errorf("verify profile credential: %w", err)
		}
		if schema.SyncFields {
			fields, err := setup.runtime.ConsumerSettings(schema.Consumer, schema.Zone, setup.keyPath)
			if err != nil {
				return err
			}
			if fields == nil {
				return errors.New("legacy profile credential needs its setup identifiers before it can synchronize a complete connection")
			}
			if setup.before.Exists && len(setup.values) != 0 {
				want, err := schema.SharedSettings(setup.values)
				if err != nil || !reflect.DeepEqual(fields, want) {
					return fmt.Errorf("%w: synchronized profile fields changed before local adoption", domain.ErrPlanStale)
				}
				if err := setup.check(); err != nil {
					return err
				}
				if err := config.CompareAndSwapPersistentFile(setup.configHome, setup.path, setup.before, []byte("{\"use_credential_settings\":true}\n")); err != nil {
					return err
				}
			}
		}
		if !setup.before.Exists && !schema.SyncFields {
			payload, err := json.MarshalIndent(setup.values, "", "  ")
			if err != nil {
				return err
			}
			if err := config.CreatePersistentFile(setup.configHome, setup.path, append(payload, '\n')); err != nil {
				return err
			}
		} else if !schema.SyncFields {
			if err := setup.check(); err != nil {
				return err
			}
		}
		fmt.Fprintf(output, "  [ ok ] %s settings and credential are ready on this owner host.\n", setup.definition.Name)
		if schema.Followup != "" {
			fmt.Fprintln(output, "  [ .. ] "+schema.Followup)
		}
	}
	return nil
}
