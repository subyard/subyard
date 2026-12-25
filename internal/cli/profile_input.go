package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Subyard/Subyard/internal/adapters/credentialruntime"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/profile"
)

// prepareProfileInput plans a new connection whose fields are arguments and
// whose credential follows the confirmation on protected input. Every other
// state of the connection has its own command, which the refusal names.
func (prepared *preparedCommand) prepareProfileInput(ctx context.Context, definition profile.Definition, fields []string, connected bool) (*initProfileSetup, error) {
	cli, loaded, schema := prepared.CLI, prepared.Loaded, definition.Setup
	if schema == nil {
		return nil, domain.UsageError{Cause: fmt.Errorf("profile %q has no connection to set up", definition.Name)}
	}
	values, err := profileFieldValues(schema.Fields, fields)
	if err != nil {
		return nil, domain.UsageError{Cause: err}
	}
	runtime, err := cli.credentialRuntimeWithStreams(loaded, prepared.input, io.Discard, cli.options.Stderr)
	if err != nil {
		return nil, err
	}
	yard := "yard -Y " + loaded.Context.YardName
	if !runtime.Initialized() {
		return nil, fmt.Errorf("the credential ledger of this host is not initialized; run %s init first", yard)
	}
	existing, err := runtime.ConsumerCredentialID(ctx, schema.Consumer, schema.Zone)
	if err != nil {
		return nil, err
	}
	setup := &initProfileSetup{definition: definition, configHome: loaded.Context.Paths.ConfigHome, values: values, runtime: runtime}
	setup.path = filepath.Join(setup.configHome, schema.ConfigFile)
	if setup.before, err = readInitSelectionSnapshot(setup.configHome, setup.path); err != nil {
		return nil, err
	}
	if setup.keyPath, err = runtime.ConsumerPath(schema.Consumer, schema.Zone); err != nil {
		return nil, err
	}
	leftover := setup.before.Exists
	for _, path := range []string{setup.keyPath, runtime.LegacyConsumerPath(schema.Consumer)} {
		if _, err := os.Lstat(path); path != "" && !errors.Is(err, os.ErrNotExist) {
			leftover = true
		}
	}
	switch {
	case connected && existing != "":
		return nil, fmt.Errorf("profile %s is already connected; replace its credential with %s keys rotate %s, which keeps the fields", definition.Name, yard, existing)
	case leftover:
		return nil, fmt.Errorf("profile %s already has connection files on this host; run %s profile setup %s in a terminal of the owner host", definition.Name, yard, definition.Name)
	case existing != "":
		return nil, fmt.Errorf("the credential of profile %s is stored but not in use on this host; run %s keys materialize %s", definition.Name, yard, schema.Zone)
	}
	options := credentialruntime.SetupCredentialOptions{Consumer: schema.Consumer, Zone: schema.Zone, Label: schema.Label, Input: true}
	if schema.SyncFields {
		options.Settings = values
	}
	key, err := runtime.PrepareSetupCredential(ctx, options)
	if err != nil {
		return nil, err
	}
	setup.key = &key
	return setup, nil
}

// profileFieldValues parses NAME=VALUE assignments of every declared field.
// Its errors never quote a value.
func profileFieldValues(declared []profile.Field, assignments []string) (map[string]any, error) {
	given := map[string]string{}
	for _, assignment := range assignments {
		name, value, _ := strings.Cut(assignment, "=")
		if _, repeated := given[name]; repeated {
			return nil, errors.New("--field sets one field twice")
		}
		given[name] = value
	}
	values := map[string]any{}
	var refusals []error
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
