package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/profile"
)

// prepareProfileInput plans a new connection whose fields are arguments and
// whose credential follows the confirmation on protected input. Every other
// state of the connection has its own command, which the refusal names.
func (prepared *preparedCommand) prepareProfileInput(ctx context.Context, definition profile.Definition, fields []string, connected bool) (*setup.ProfileSetup, error) {
	loaded, schema := prepared.Loaded, definition.Setup
	if schema == nil {
		return nil, domain.UsageError{Cause: fmt.Errorf("profile %q has no connection to set up", definition.Name)}
	}
	values, fieldsErr := profileFieldValues(schema.Fields, fields)
	if fieldsErr != nil {
		fieldsErr = domain.UsageError{Cause: fieldsErr}
	}
	setup := &setup.ProfileSetup{Definition: definition, ConfigHome: loaded.Context.Paths.ConfigHome, Values: values}
	if err := domain.CollectRefusals(fieldsErr, prepared.inspectNewConnection(ctx, setup, connected)); err != nil {
		return nil, err
	}
	return setup, prepareInputKey(ctx, setup)
}

// inspectNewConnection reads the state of setup and refuses anything but a new
// connection.
func (prepared *preparedCommand) inspectNewConnection(ctx context.Context, setup *setup.ProfileSetup, connected bool) error {
	cli, loaded, definition, schema := prepared.CLI, prepared.Loaded, setup.Definition, setup.Definition.Setup
	runtime, err := cli.credentialRuntimeWithStreams(loaded, prepared.input, io.Discard, cli.options.Stderr)
	if err != nil {
		return err
	}
	yard := "yard -Y " + loaded.Context.YardName
	if !runtime.Initialized() {
		return fmt.Errorf("the credential ledger of this host is not initialized; run %s init first", yard)
	}
	existing, err := runtime.ConsumerCredentialID(ctx, schema.Consumer, schema.Zone)
	if err != nil {
		return err
	}
	setup.Runtime = runtime
	setup.Path = filepath.Join(setup.ConfigHome, schema.ConfigFile)
	if setup.Before, err = config.ReadOptionalFileSnapshot(setup.ConfigHome, setup.Path); err != nil {
		return err
	}
	if setup.KeyPath, err = runtime.ConsumerPath(schema.Consumer, schema.Zone); err != nil {
		return err
	}
	leftover := setup.Before.Exists
	for _, path := range []string{setup.KeyPath, runtime.LegacyConsumerPath(schema.Consumer)} {
		if _, err := os.Lstat(path); path != "" && !errors.Is(err, os.ErrNotExist) {
			leftover = true
		}
	}
	switch {
	case connected && existing != "":
		return fmt.Errorf("profile %s is already connected; replace its credential with %s keys rotate %s, which keeps the fields", definition.Name, yard, existing)
	case leftover:
		return fmt.Errorf("profile %s already has connection files on this host; run %s profile setup %s in a terminal of the owner host", definition.Name, yard, definition.Name)
	case existing != "":
		return fmt.Errorf("the credential of profile %s is stored but not in use on this host; run %s keys materialize %s", definition.Name, yard, schema.Zone)
	}
	return nil
}

// profileFieldValues parses NAME=VALUE assignments of every declared field.
// Its errors never quote a value.
func profileFieldValues(declared []profile.Field, assignments []string) (map[string]any, error) {
	given := map[string]string{}
	var refusals []error
	for _, assignment := range assignments {
		name, value, _ := strings.Cut(assignment, "=")
		if _, repeated := given[name]; repeated {
			refusals = append(refusals, errors.New("--field sets one field twice"))
		}
		given[name] = value
	}
	values := map[string]any{}
	for _, field := range declared {
		value, exists := given[field.Name]
		delete(given, field.Name)
		if !exists {
			refusals = append(refusals, fmt.Errorf("missing --field %s=VALUE (%s)", field.Name, field.Label))
			continue
		}
		parsed, err := field.Parse(value)
		if err != nil {
			refusals = append(refusals, fmt.Errorf("--field %s: %w", field.Name, err))
			continue
		}
		values[field.Name] = parsed
	}
	if len(given) != 0 {
		refusals = append(refusals, errors.New("--field names a field that the profile does not declare"))
	}
	return values, domain.CollectRefusals(refusals...)
}
