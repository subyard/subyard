package cli

import (
	"context"
	"errors"
	"fmt"

	"github.com/Subyard/Subyard/internal/application/installation"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

func (cli *CLI) runHostCheck(
	ctx context.Context,
	loaded config.Loaded,
	arguments []string,
) int {
	help, err := grammar.ParseHostCheck(arguments)
	if err != nil {
		cli.errorf("%v", err)
		return 2
	}
	if help {
		fmt.Fprintf(cli.options.Stdout, "Usage: %s check --host\n", cli.options.Program)
		return 0
	}
	yards, err := cli.powerYardContexts(loaded)
	if err != nil {
		cli.errorf("discover local yards: %v", err)
		return 1
	}
	if err := cli.hostCheck(loaded.Context, yards, loaded.Environment).Preflight(ctx); err != nil {
		if !errors.Is(err, domain.ErrHostNotReady) {
			cli.errorf("check host: %v", err)
		}
		return 1
	}
	return 0
}

func (cli *CLI) hostCheck(yard domain.Context, yards []domain.Context, environment map[string]string) installation.HostCheck {
	incusPort, _ := cli.statusPorts()
	return cli.native().HostCheck(yard, yards, environment, incusPort, cli.options.Stdout)
}
