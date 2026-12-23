package cli

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Subyard/Subyard/internal/application/yardstatus"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"github.com/Subyard/Subyard/internal/config"
)

func (cli *CLI) runSpace(
	ctx context.Context,
	loaded config.Loaded,
	explicit bool,
	arguments []string,
) int {
	refresh, help, err := grammar.ParseSpace(arguments)
	if err != nil {
		cli.errorf("%v", err)
		return 2
	}
	if help {
		fmt.Fprintf(cli.options.Stdout, "Usage: %s space [--refresh]\n", cli.options.Program)
		return 0
	}
	yards, err := yardstatus.SpaceYards(ctx, cli.owners(), loaded, cli.yardSelectionExplicit(loaded, explicit))
	if errors.Is(err, yardstatus.ErrRemoteSpace) {
		cli.errorf("space: remote yards are not supported")
		return 1
	}
	if err != nil {
		cli.errorf("space: %v", err)
		return 1
	}
	incusPort, executor := cli.statusPorts()
	currentTime := time.Now
	if cli.options.Clock != nil {
		currentTime = cli.options.Clock.Now
	}
	cache := cli.native().SpaceCache(executor, currentTime)
	failed := false
	fmt.Fprintf(cli.options.Stdout, "%-16s %-12s %8s %s\n", "YARD", "STATE", "USED", "MEASURED")
	for _, yard := range yards {
		space := yardstatus.ReadSpace(ctx, incusPort, cache, yard, refresh)
		if space.StateErr != nil {
			cli.errorf("space: %s: state: %v", yard.YardName, space.StateErr)
			failed = true
		}
		if space.RefreshErr != nil {
			cli.errorf("space: %s: refresh: %v", yard.YardName, space.RefreshErr)
			failed = true
		}
		used, measured := "—", "never"
		if space.Used != "" {
			used = space.Used
			measured = ageHuman(currentTime().Sub(space.MeasuredAt)) + " ago"
		}
		fmt.Fprintf(cli.options.Stdout, "%-16s %-12s %8s %s\n",
			yard.YardName, space.State, used, measured)
	}
	if failed {
		return 1
	}
	return 0
}
