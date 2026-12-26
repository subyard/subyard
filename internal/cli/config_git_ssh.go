package cli

import (
	"context"

	"github.com/Subyard/Subyard/internal/application/settings"
)

// shareConfigGitSSH starts the command-scoped SSH sharing for the effective
// remotes. It returns an idempotent release that closes it.
func (cli *CLI) shareConfigGitSSH(ctx context.Context, directory string, remotes []settings.GitRemote) func() {
	if cli.configGitSSH != nil {
		return func() {}
	}
	connection := cli.native().Settings().Git.Share(ctx, directory, cli.env, cli.options.Stderr, remotes)
	if connection == nil {
		return func() {}
	}
	cli.configGitSSH = connection
	return func() {
		if cli.configGitSSH == connection {
			cli.configGitSSH = nil
		}
		connection.Close()
	}
}
