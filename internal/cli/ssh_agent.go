package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/sessions"
	"github.com/Subyard/Subyard/internal/application/setup"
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

// sshAgentGrants inspects and revokes a yard's grant; it cannot unlock.
func (cli *CLI) sshAgentGrants(yard domain.Context) sessions.SSHAgentGrants {
	return cli.native().SSHAgentGrants(yard, "", nil, nil, nil, nil)
}

// sshAgentStatus is the key grant of a local yard; nil when it cannot be read.
func (cli *CLI) sshAgentStatus(ctx context.Context, yard domain.Context) *domain.SSHAgentStatus {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	status, err := cli.sshAgentGrants(yard).Status(ctx)
	if err != nil {
		return nil
	}
	return &status
}

// sshAgentLock reports the one form of ssh-agent that needs no key and no terminal.
func sshAgentLock(arguments []string) bool {
	invocation, err := grammar.ParseSSHAgent(arguments)
	return err == nil && !invocation.Help && invocation.Verb == "lock"
}

// prepareSSHAgentLock plans the revocation of the grant it captures: a grant
// that replaced it before execution makes the plan stale.
func (prepared *preparedCommand) prepareSSHAgentLock(ctx context.Context, _ *setup.Draft) error {
	if !sshAgentLock(prepared.Arguments) {
		return errors.New("only ssh-agent lock has an operation plan")
	}
	yard := prepared.Loaded.Context
	grant, err := prepared.CLI.sshAgentGrants(yard).CaptureLock(ctx)
	if err != nil {
		return err
	}
	step := domain.OperationStep{ID: "ssh-agent.grant", Target: "yard " + yard.YardName + " owner SSH access",
		Observed: grant.State, Desired: "locked", Decision: domain.StepSkip,
		Preconditions: []string{"the grant is the captured one or already locked"}, Verify: "native status reports no usable grant"}
	if grant.State != "locked" {
		step.Decision = domain.StepApply
		step.Consequence = "stop new authentication with the granted SSH key; open SSH connections stay"
	}
	prepared.exactState = grant.Binding
	prepared.stepsComplete = true
	prepared.steps = func() []domain.OperationStep { return []domain.OperationStep{step} }
	prepared.assess = func(context.Context) (domain.ActionID, domain.ActionDelta, error) {
		return "ssh-agent.lock", domain.ActionDelta{Changed: step.Decision == domain.StepApply}, nil
	}
	prepared.execute = func(ctx context.Context, _ *application.Orchestrator, _ io.Writer) (domain.AdapterResult, error) {
		if err := grant.Revoke(ctx); err != nil {
			return domain.AdapterResult{}, err
		}
		return domain.AdapterResult{Schema: domain.AdapterProtocolSchema, OperationID: prepared.Plan.OperationID, Status: "ok"}, nil
	}
	return nil
}
