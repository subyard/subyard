package cli

import (
	"context"

	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/ports"
)

// settingsService changes the configuration with the current call state of this
// invocation: its streams, environment and shared SSH connection.
func (cli *CLI) settingsService() *settings.Service {
	return &settings.Service{Catalog: cli.catalog, Environment: cli.baseEnv, GitEnvironment: cli.env,
		Program: cli.options.Program, RepositoryRoot: cli.options.RepositoryRoot, WorkingDirectory: cli.options.WorkingDir,
		Clock: cli.options.Clock, Stdout: cli.options.Stdout,
		Git:        cli.native().Settings().Git,
		Connection: func() ports.GitConnection { return cli.configGitSSH }, Share: cli.shareConfigGitSSH,
		Load: cli.loadInventoryLoaded, Guests: cli.statusPorts, Resources: cli.resourceService}
}

// shareConfigGitSSH starts the command-scoped SSH sharing for the effective
// remotes. It returns an idempotent release that closes it.
func (cli *CLI) shareConfigGitSSH(ctx context.Context, directory string, remotes []ports.GitRemote) func() {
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
