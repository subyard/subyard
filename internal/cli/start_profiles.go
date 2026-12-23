package cli

import (
	"context"

	"github.com/Subyard/Subyard/internal/application/lifecycle"
	"github.com/Subyard/Subyard/internal/config"
)

// startedProfiles reads the installed profiles that start with a yard.
func (cli *CLI) startedProfiles() lifecycle.Profiles {
	return lifecycle.Profiles{
		RepositoryRoot: cli.options.RepositoryRoot,
		Environment: func(ctx context.Context, loaded config.Loaded) (map[string]string, bool, error) {
			target, _, err := cli.appliedIntegrationTargetBaseline(ctx, configTarget{Name: loaded.Context.YardName, Loaded: loaded})
			if err != nil || target.installed == nil {
				return nil, false, err
			}
			identity, settings := target.installed.applied.Identity, target.installed.applied.Settings
			if (identity["DEV_USER"] == "" || identity["DEV_UID"] == "") && (settings["DEV_USER"] == "" || settings["DEV_UID"] == "") {
				return nil, false, nil // Missing applied account evidence is stable init repair work.
			}
			return environmentMap(environmentList(cli.env, structuredCommandContext(target.Loaded))), true, nil
		},
	}
}
