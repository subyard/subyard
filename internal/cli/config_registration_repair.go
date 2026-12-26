package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

func (cli *CLI) runConfigRegistrationRepair(
	ctx context.Context, loaded config.Loaded, arguments []string, assumeYes bool,
) int {
	if loaded.Context.AccessKind == domain.AccessRemote {
		cli.errorf("config repair-registration must run on the registration owner")
		return 2
	}
	name, check := "", false
	for _, argument := range arguments {
		switch argument {
		case "--check":
			check = true
		case "--yes", "-y":
			assumeYes = true
		default:
			if name != "" || strings.HasPrefix(argument, "-") {
				cli.errorf("config repair-registration expects one yard name, --check or --yes")
				return 2
			}
			name = argument
		}
	}
	repair, err := cli.settingsService().PlanRegistrationRepair(ctx, loaded, name)
	if err != nil {
		cli.errorf("config repair-registration: %v", err)
		return 1
	}
	if !repair.Changed() {
		fmt.Fprintln(cli.options.Stdout, "Yard registration is already unambiguous.")
		return 0
	}
	consequence := repair.Consequence()
	fmt.Fprintln(cli.options.Stdout, consequence)
	if check {
		return 0
	}
	if !cli.planConfigAction(ctx, loaded, "repair-registration", assumeYes, false, consequence) {
		return 1
	}
	if err := repair.Apply(ctx); err != nil {
		cli.errorf("config repair-registration: %v", err)
		return 1
	}
	fmt.Fprintln(cli.options.Stdout, "Yard registration repaired; run yard update --check again.")
	return 0
}
