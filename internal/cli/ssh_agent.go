package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/sessions"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

// sshAgentGrant changes the SSH-agent grant of a yard with this invocation's ports.
func (cli *CLI) sshAgentGrant(loaded config.Loaded, definition command.Definition) sessions.SSHAgent {
	return sessions.SSHAgent{
		Yard: loaded.Context, Remote: domain.RemotePolicy(definition.Remote),
		Grants: cli.native().SSHAgentGrants(loaded.Context, cli.options.DispatcherPath,
			environmentList(cli.env, map[string]string{"SSH_ASKPASS_REQUIRE": "never"}), cli.options.Stdin, cli.options.Stdout, cli.options.Stderr),
		Interactive: cli.operatorTerminal,
		Incus:       cli.statusPorts,
		Orchestrator: func() *application.Orchestrator {
			return cli.operationOrchestrator(cli.ensureOperationID(), loaded, nil, &definition)
		},
		CheckOwner: func() error {
			_, err := cli.originalOwnerWrite(loaded)
			return err
		},
		AdmitWrite: func(ctx context.Context) (func(), error) { return cli.admitOwnerWrite(ctx, loaded) },
		CaptureInputs: func() (func(context.Context) error, error) {
			inputs, err := cli.captureOwnerInputs(loaded, "", nil)
			return func(ctx context.Context) error { return inputs.check(ctx, cli) }, err
		},
		FileIdentity: func(path string, info os.FileInfo) (any, error) { return ownerInputIdentity(path, info) },
		EnvironmentScripts: func() ([][]byte, error) {
			return sessions.SSHAgentEnvironmentScripts(cli.options.RepositoryRoot, loaded.Catalog.Profiles())
		},
	}
}

func (cli *CLI) runSSHAgent(ctx context.Context, loaded config.Loaded, definition command.Definition, arguments []string) int {
	invocation, err := grammar.ParseSSHAgent(arguments)
	if err != nil {
		cli.errorf("ssh-agent: %v", err)
		return 2
	}
	if invocation.Help {
		fmt.Fprintf(cli.options.Stdout, "Usage: %s ssh-agent unlock --key PATH --ttl DURATION [--yes]\n       %s ssh-agent status [--json]\n       %s ssh-agent lock\n\nTTL examples: 30m, 2h, 14d, 365d (one day is 24 hours).\nRun on the yard owner host. Unlock asks for the key passphrase in the terminal.\nExpiry and lock prevent new authentication; existing SSH connections are not disconnected.\n", cli.options.Program, cli.options.Program, cli.options.Program)
		return 0
	}
	grant := cli.sshAgentGrant(loaded, definition)
	if invocation.Verb == "status" {
		status, err := grant.Grants.Status(ctx)
		if err != nil {
			cli.errorf("ssh-agent status: %v", err)
			return 1
		}
		return cli.writeSSHAgentStatus(status, invocation.JSON)
	}
	change := grant.PrepareLock()
	if invocation.Verb == "unlock" {
		key := invocation.Key
		if !filepath.IsAbs(key) {
			key = filepath.Join(cli.options.WorkingDir, key)
		}
		change, err = grant.PrepareUnlock(ctx, key, invocation.TTL)
		var unavailable sessions.Unavailable
		if errors.As(err, &unavailable) {
			cli.errorf("%s", string(unavailable))
			return 1
		}
		if err != nil {
			cli.errorf("ssh-agent unlock: %v", err)
			return 1
		}
	}
	if err := change.Confirm(ctx, invocation.Yes || cli.env["ASSUME_YES"] == "1"); err != nil {
		cli.errorf("ssh-agent: %v", err)
		return 1
	}
	status, err := change.Run(ctx)
	if err != nil {
		cli.errorf("ssh-agent %s: %v", invocation.Verb, err)
		return 1
	}
	if invocation.Verb == "lock" {
		fmt.Fprintln(cli.options.Stdout, "SSH key access: locked. Existing authenticated SSH connections are unchanged.")
		return 0
	}
	return cli.writeSSHAgentStatus(status, false)
}

func (cli *CLI) writeSSHAgentStatus(status domain.SSHAgentStatus, machine bool) int {
	if machine {
		if err := json.NewEncoder(cli.options.Stdout).Encode(status); err != nil {
			cli.errorf("write SSH-agent status: %v", err)
			return 1
		}
		return 0
	}
	fmt.Fprintf(cli.options.Stdout, "SSH key access: %s", status.State)
	if status.RemainingSeconds > 0 {
		fmt.Fprintf(cli.options.Stdout, " (%s remaining; expires %s)", time.Duration(status.RemainingSeconds)*time.Second, status.ExpiresAt.UTC().Format(time.RFC3339))
	}
	fmt.Fprintln(cli.options.Stdout)
	return 0
}
