package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
)

func (cli *CLI) runConfigSyncPath(
	ctx context.Context,
	loaded config.Loaded,
	arguments []string,
) int {
	if loaded.Context.AccessKind == domain.AccessRemote {
		return cli.forwardRemote(ctx, loaded.Context, "config", []string{"sync", "path"})
	}
	if len(arguments) != 0 {
		cli.errorf("config sync path accepts no arguments")
		return 2
	}
	record, exists, err := configsync.ReadSourceRecord(loaded.Context.Paths.ConfigHome)
	if err != nil {
		cli.errorf("config sync path: %v", err)
		return 1
	}
	if !exists {
		cli.errorf(
			"config sync path: no source is registered; run %s config sync connect <git-url>",
			cli.options.Program,
		)
		return 1
	}
	fmt.Fprintln(cli.options.Stdout, record.Checkout)
	return 0
}

func (cli *CLI) parseConfigSourceConnect(
	arguments []string,
) (settings.ConnectRequest, error) {
	var result settings.ConnectRequest
	for index := 0; index < len(arguments); index++ {
		argument := arguments[index]
		switch argument {
		case "--host-id", "--checkout":
			if index+1 >= len(arguments) {
				return result, fmt.Errorf("%s needs a value", argument)
			}
			index++
			if argument == "--host-id" {
				if result.HostID != "" {
					return result, errors.New("--host-id may be specified only once")
				}
				result.HostID = arguments[index]
			} else {
				if result.Checkout != "" {
					return result, errors.New("--checkout may be specified only once")
				}
				result.Checkout = arguments[index]
			}
		case "-y", "--yes":
		case "--init":
			result.Initialize = true
		case "--apply":
			result.Materialize = true
		default:
			if strings.HasPrefix(argument, "-") {
				return result, fmt.Errorf("unknown option %q", argument)
			}
			if result.Origin != "" {
				return result, errors.New("connect accepts exactly one Git URL")
			}
			result.Origin = argument
		}
	}
	if result.Origin == "" {
		return result, errors.New("a Git URL is required")
	}
	return result, nil
}
