package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/Subyard/Subyard/internal/adapters/credentialruntime"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/safefs"
)

func (cli *CLI) prepareInitProfiles(ctx context.Context, execution *setup.Execution, arguments []string) (*setup.ProfileSet, error) {
	if execution.Mode != setup.Reconcile || execution.Loaded.Context.AccessKind != domain.AccessLocal || cli.releaseTransitionChild {
		return nil, nil
	}
	definitions, err := profile.Load(cli.options.RepositoryRoot)
	if err != nil {
		return nil, err
	}
	set := &setup.ProfileSet{Root: cli.options.RepositoryRoot, Definitions: definitions}
	for _, definition := range definitions {
		if definition.Setup == nil || !definition.Selected(execution.Loaded.Context.YardName, execution.Loaded.Environment) {
			continue
		}
		setup, err := cli.prepareInitProfile(ctx, execution, arguments, definition)
		if err != nil {
			return nil, err
		}
		if setup != nil {
			set.Items = append(set.Items, setup)
		}
	}
	if len(set.Items) == 0 {
		return nil, nil
	}
	return set, nil
}

func (cli *CLI) prepareInitProfile(ctx context.Context, execution *setup.Execution, arguments []string, definition profile.Definition) (*setup.ProfileSetup, error) {
	loaded := execution.Loaded
	schema := definition.Setup
	setup := &setup.ProfileSetup{Definition: definition, ConfigHome: loaded.Context.Paths.ConfigHome, Values: map[string]any{}}
	setup.Path = filepath.Join(setup.ConfigHome, schema.ConfigFile)
	var err error
	// Narrow the operator's own profile settings before binding them.
	_ = safefs.RepairPath(setup.Path, 0o077)
	setup.Before, err = config.ReadOptionalFileSnapshot(setup.ConfigHome, setup.Path)
	if err != nil {
		return nil, err
	}
	runtime, err := cli.credentialRuntime(loaded)
	if err != nil {
		return nil, err
	}
	setup.Runtime = runtime
	defaultKey, err := runtime.ConsumerPath(schema.Consumer, schema.Zone)
	if err != nil {
		return nil, err
	}
	setup.KeyPath = defaultKey
	if schema.SyncFields {
		return cli.prepareSyncedInitProfile(ctx, execution, arguments, setup, runtime)
	}
	if setup.Before.Exists {
		setup.Values, err = schema.Decode(setup.Before.Content)
		if err != nil || setup.Before.Identity.Mode&0o077 != 0 {
			fmt.Fprintf(cli.options.Stdout, "  [ .. ] %s settings are invalid or unprotected; repair %s on the owner host. Existing settings were kept.\n", definition.Name, schema.ConfigFile)
			return nil, nil
		}
		if override, _ := setup.Values[schema.KeyOverrideField].(string); override != "" {
			setup.KeyPath = override
		}
		if protectedSetupKeyExists(setup.KeyPath) {
			if err := setup.Runtime.ValidateConsumerFile(schema.Consumer, schema.Zone, setup.KeyPath); err != nil {
				fmt.Fprintf(cli.options.Stdout, "  [ .. ] Existing %s credential is invalid; restore it or rotate it with yard keys rotate. Existing settings were kept.\n", definition.Name)
			}
			return nil, nil
		}
		if setup.KeyPath != defaultKey {
			fmt.Fprintf(cli.options.Stdout, "  [ .. ] %s credential is unavailable; restore the configured %s on the owner host.\n", definition.Name, schema.KeyOverrideField)
			return nil, nil
		}
	}
	if _, err := os.Lstat(defaultKey); err == nil && !protectedSetupKeyExists(defaultKey) {
		fmt.Fprintf(cli.options.Stdout, "  [ .. ] Existing %s credential has unsafe permissions or type; repair it on the owner host before setup. The file was kept.\n", definition.Name)
		return nil, nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if !cli.promptInputTerminal() || keysAssumeYes(arguments) || cli.env["ASSUME_YES"] == "1" {
		fmt.Fprintf(cli.options.Stdout, "  [ .. ] %s is not configured. Run yard -Y %s %s interactively on the owner host to set it up.\n", definition.Name, loaded.Context.YardName, profileSetupCommand(definition))
		return nil, nil
	}
	fmt.Fprintf(cli.options.Stdout, "\n%s (optional)\n", schema.Title)
	for _, instruction := range schema.Instructions {
		fmt.Fprintln(cli.options.Stdout, instruction)
	}
	if !setup.Before.Exists {
		for _, field := range schema.Fields {
			for {
				value, err := cli.readProfileSetupLine(ctx, field.Label+" (Enter to set up later): ")
				if err != nil || value == "" {
					return nil, err
				}
				parsed, err := field.Parse(value)
				if err == nil {
					setup.Values[field.Name] = parsed
					break
				}
				fmt.Fprintln(cli.options.Stdout, err)
			}
		}
	}
	if !protectedSetupKeyExists(defaultKey) {
		existing, err := runtime.ConsumerCredentialID(ctx, schema.Consumer, schema.Zone)
		if err != nil {
			return nil, err
		}
		source := ""
		for {
			if existing == "" {
				source, err = cli.readProfileSetupLine(ctx, "Credential file path on this host (Enter to set up later): ")
				if err != nil || source == "" {
					return nil, err
				}
				if strings.HasPrefix(source, "~/") {
					source = filepath.Join(loaded.Context.Paths.OperatorHome, source[2:])
				}
			}
			key, err := runtime.PrepareSetupCredential(ctx, credentialruntime.SetupCredentialOptions{Consumer: schema.Consumer, Zone: schema.Zone, Label: schema.Label, Source: source})
			if err == nil {
				setup.Key = newSetupCredential(key)
				break
			}
			if existing != "" {
				return nil, err
			}
			fmt.Fprintln(cli.options.Stdout, err)
		}
	} else {
		fmt.Fprintln(cli.options.Stdout, "Reusing the existing protected credential on this host.")
	}
	return setup, nil
}

func protectedSetupKeyExists(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid()) && info.Mode().Perm()&0o077 == 0
}

// Read one line without consuming the next central confirmation answer.
func (cli *CLI) readProfileSetupLine(ctx context.Context, label string) (string, error) {
	fmt.Fprint(cli.options.Stdout, label)
	var line strings.Builder
	var one [1]byte
	for line.Len() <= 4096 {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if _, err := io.ReadFull(cli.options.Stdin, one[:]); err != nil {
			return "", errors.New("profile setup input ended; no setup was applied, rerun setup to continue")
		}
		if one[0] == '\n' {
			return strings.TrimSpace(line.String()), nil
		}
		if one[0] != '\r' && (one[0] < 32 || one[0] == 127) {
			return "", errors.New("invalid control character in profile setup input")
		}
		line.WriteByte(one[0])
	}
	return "", errors.New("profile setup input is too long")
}

func profileSetupCommand(definition profile.Definition) string {
	if definition.OwnerService != "" {
		return "profile setup " + definition.Name
	}
	return "init"
}

func newSetupCredential(prepared credentialruntime.Prepared) *setup.Credential {
	return &setup.Credential{Binding: prepared.Binding, Consequences: prepared.Consequences, Execute: prepared.Execute}
}

// prepareInputKey plans the credential that follows on protected input.
func prepareInputKey(ctx context.Context, setup *setup.ProfileSetup) error {
	schema := setup.Definition.Setup
	options := credentialruntime.SetupCredentialOptions{Consumer: schema.Consumer, Zone: schema.Zone, Label: schema.Label, Input: true}
	if schema.SyncFields {
		options.Settings = setup.Values
	}
	key, err := setup.Runtime.(*credentialruntime.Runtime).PrepareSetupCredential(ctx, options)
	setup.Key = newSetupCredential(key)
	return err
}
