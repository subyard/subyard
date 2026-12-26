package cli

import (
	"errors"

	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/config"
)

// reportConfigRefusal prints a config refusal only through config.Diagnose.
func (cli *CLI) reportConfigRefusal(prefix, home string, err error) {
	diagnostic := config.Diagnose(home, err)
	cli.errorf("%s: %s", prefix, diagnostic.Message("an input is invalid or unavailable"))
	for _, next := range diagnostic.Next {
		cli.errorf("Next: %s", next)
	}
}

// reportConfigNext prints every fixed next step config.Diagnose finds. Callers
// pass only errors from a config command boundary.
func (cli *CLI) reportConfigNext(err error) {
	home, cause := "", err
	var prospective settings.ProspectiveError
	if errors.As(err, &prospective) {
		home, cause = prospective.Home, prospective.Cause
	} else {
		home, _ = config.ResolveConfigHome(firstNonempty(cli.env["SUBYARD_OPERATOR_HOME"], cli.env["HOME"]), cli.env)
	}
	for _, next := range config.Diagnose(home, cause).Next {
		cli.errorf("Next: %s", next)
	}
}
