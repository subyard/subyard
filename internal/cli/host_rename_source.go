package cli

import (
	"context"
	"errors"
	"fmt"

	"github.com/Subyard/Subyard/internal/application/hosts"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
)

// Registered-source repair is assessed before loading possibly broken effective
// settings. Only the preserved explicit subtree contributes prospective settings.
func (cli *CLI) runRegisteredHostRename(ctx context.Context, yard string, args []string, yes bool) (int, bool) {
	yes = yes || grammar.ConsentToken(args)
	arguments := grammar.WithoutConsent(args)
	if len(arguments) == 0 || arguments[0] != "rename" || grammar.HelpRequested(arguments) {
		return 0, false
	}
	values := cli.settingsService().SourceEnvironment()
	home, err := config.ResolveConfigHome(values["SUBYARD_OPERATOR_HOME"], values)
	if err != nil {
		return 0, false
	}
	_, registered, err := configsync.ReadSourceRecord(home)
	if err != nil {
		cli.errorf("host rename: %v", err)
		return 1, true
	}
	if !registered {
		return 0, false
	}
	if !domain.SafeName(yard) || yard != "default" {
		cli.errorf("host rename must run on the local owner without a yard selector")
		return 2, true
	}
	request, err := grammar.ParseHost(arguments)
	if err != nil {
		cli.hostUsage()
		return 2, true
	}
	rename, err := cli.hosts().PrepareSourceRename(ctx, home, values, request.Target, request.SourceHostID)
	if err != nil {
		var failure *hosts.SourceRenameError
		switch {
		case !errors.As(err, &failure):
			cli.errorf("%v", err)
		case failure.Recovery:
			cli.errorf("host rename recovery: %v", failure.Cause)
		default:
			cli.errorf("host rename: %v", failure.Cause)
		}
		return 1, true
	}
	defer rename.Close()
	if rename.Recovered != "" {
		fmt.Fprintln(cli.options.Stdout, "Owner HostID rename recovered: "+rename.Recovered)
		return 0, true
	}
	if rename.Plan.AlreadyMigrated {
		fmt.Fprintln(cli.options.Stdout, "Owner settings are already migrated to "+rename.Plan.NewHostID)
		return 0, true
	}
	cli.ensureOperationID()
	_, err = cli.operationOrchestrator(cli.operationID(), rename.Loaded, nil, nil).PlanAction(ctx, rename.Loaded.Context, "host rename", domain.RemoteOnController, "host.rename", domain.ActionDelta{Changed: true, Consequences: rename.Consequences()}, yes || cli.env["ASSUME_YES"] == "1")
	if err != nil {
		cli.errorf("host rename: %v", err)
		return 1, true
	}
	if err := rename.Apply(ctx); err != nil {
		cli.errorf("host rename: %v", err)
		return 1, true
	}
	fmt.Fprintf(cli.options.Stdout, "Owner HostID renamed: %s -> %s\n", rename.Plan.OldHostID, rename.Plan.NewHostID)
	return 0, true
}
