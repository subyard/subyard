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
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/safefs"
)

func (cli *CLI) prepareInitProfiles(ctx context.Context, execution *initExecution, arguments []string) (*initProfileSet, error) {
	if execution.mode != initReconcile || execution.loaded.Context.AccessKind != domain.AccessLocal || cli.releaseTransitionChild {
		return nil, nil
	}
	definitions, err := profile.Load(cli.options.RepositoryRoot)
	if err != nil {
		return nil, err
	}
	set := &initProfileSet{root: cli.options.RepositoryRoot, definitions: definitions}
	for _, definition := range definitions {
		if definition.Setup == nil || !definition.Selected(execution.loaded.Context.YardName, execution.loaded.Environment) {
			continue
		}
		setup, err := cli.prepareInitProfile(ctx, execution, arguments, definition)
		if err != nil {
			return nil, err
		}
		if setup != nil {
			set.items = append(set.items, setup)
		}
	}
	if len(set.items) == 0 {
		return nil, nil
	}
	return set, nil
}

func (cli *CLI) prepareInitProfile(ctx context.Context, execution *initExecution, arguments []string, definition profile.Definition) (*initProfileSetup, error) {
	loaded := execution.loaded
	schema := definition.Setup
	setup := &initProfileSetup{definition: definition, configHome: loaded.Context.Paths.ConfigHome, values: map[string]any{}}
	setup.path = filepath.Join(setup.configHome, schema.ConfigFile)
	var err error
	// Narrow the operator's own profile settings before binding them.
	_ = safefs.RepairPath(setup.path, 0o077)
	setup.before, err = config.ReadOptionalFileSnapshot(setup.configHome, setup.path)
	if err != nil {
		return nil, err
	}
	runtime, err := cli.credentialRuntime(loaded)
	if err != nil {
		return nil, err
	}
	setup.runtime = runtime
	defaultKey, err := runtime.ConsumerPath(schema.Consumer, schema.Zone)
	if err != nil {
		return nil, err
	}
	setup.keyPath = defaultKey
	if schema.SyncFields {
		return cli.prepareSyncedInitProfile(ctx, execution, arguments, setup, runtime)
	}
	if setup.before.Exists {
		setup.values, err = schema.Decode(setup.before.Content)
		if err != nil || setup.before.Identity.Mode&0o077 != 0 {
			fmt.Fprintf(cli.options.Stdout, "  [ .. ] %s settings are invalid or unprotected; repair %s on the owner host. Existing settings were kept.\n", definition.Name, schema.ConfigFile)
			return nil, nil
		}
		if override, _ := setup.values[schema.KeyOverrideField].(string); override != "" {
			setup.keyPath = override
		}
		if protectedSetupKeyExists(setup.keyPath) {
			if err := setup.runtime.ValidateConsumerFile(schema.Consumer, schema.Zone, setup.keyPath); err != nil {
				fmt.Fprintf(cli.options.Stdout, "  [ .. ] Existing %s credential is invalid; restore it or rotate it with yard keys rotate. Existing settings were kept.\n", definition.Name)
			}
			return nil, nil
		}
		if setup.keyPath != defaultKey {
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
	if !setup.before.Exists {
		for _, field := range schema.Fields {
			for {
				value, err := cli.readProfileSetupLine(ctx, field.Label+" (Enter to set up later): ")
				if err != nil || value == "" {
					return nil, err
				}
				parsed, err := field.Parse(value)
				if err == nil {
					setup.values[field.Name] = parsed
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
				setup.key = newSetupCredential(key)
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

func newSetupCredential(prepared credentialruntime.Prepared) *setupCredential {
	return &setupCredential{Binding: prepared.Binding, Consequences: prepared.Consequences, Execute: prepared.Execute}
}

// prepareInputKey plans the credential that follows on protected input.
func (setup *initProfileSetup) prepareInputKey(ctx context.Context) error {
	schema := setup.definition.Setup
	options := credentialruntime.SetupCredentialOptions{Consumer: schema.Consumer, Zone: schema.Zone, Label: schema.Label, Input: true}
	if schema.SyncFields {
		options.Settings = setup.values
	}
	key, err := setup.runtime.(*credentialruntime.Runtime).PrepareSetupCredential(ctx, options)
	setup.key = newSetupCredential(key)
	return err
}
