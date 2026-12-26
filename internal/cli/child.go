package cli

import (
	"context"
	"maps"
	"strings"
)

// childRole is why an invocation runs part of its work as another CLI value.
// Every child carries its parent's engine. The role decides what else it shares with
// its parent and what it gets of its own; the caller then sets only the
// role's parameters (streams, executor, roots).
type childRole uint8

const (
	// childOutput writes to other streams. It shares the environment and every
	// piece of call state with its parent.
	childOutput childRole = iota
	// childConfigRefresh is the in-process init --configs of a release
	// configuration activation, which writes with its caller's consent.
	childConfigRefresh
	// childProbe observes through another executor; it shares the rest.
	childProbe
	// childDesiredView reads desired configuration without the parent's
	// release activation.
	childDesiredView
	// childReleaseActivation is a release activation owner; its caller decides
	// the activation and environment it runs with.
	childReleaseActivation
	// childRetainedRuntime runs a full uninstall from the retained runtime
	// copy, which its caller selects.
	childRetainedRuntime
	// childRPCOperation is one RPC operation: it owns its environment, owner
	// routes and output state, reads no framed stdin and writes no framed stdout.
	childRPCOperation
	// childHardCleanup preserves reporting-only values through hard cleanup
	// recovery, and recreates the yard as its init does.
	childHardCleanup
	// childFreshEnvironment loads configuration from the persisted settings of
	// a fresh migration environment, never the caller's resolved overrides.
	childFreshEnvironment
	// childServiceReader reads a prepared service operation's context from the
	// original command inputs, keeping only the operation ID.
	childServiceReader
	// childQueryFetch contacts a Git remote during a query or plan, which must never open
	// a prompt: neither SSH nor Git may ask for a passphrase or a password.
	childQueryFetch
)

// child is the only copy of a CLI value.
func (cli *CLI) child(role childRole) *CLI {
	child := *cli
	switch role {
	case childRPCOperation:
		child.updateProgress = nil
		child.localMetadataDiagnostics = false
		child.configResources, child.configResourcesRoot = nil, ""
		// The session owns framed stdin; native children must see EOF, not RPC frames.
		child.options.Stdin = strings.NewReader("")
		// It owns framed stdout too: what a command prints is owner diagnostics.
		child.options.Stdout = cli.options.Stderr
		child.env = maps.Clone(cli.env)
		child.ownerRoutes = cli.ownerRoutes.Clone()
	case childHardCleanup:
		child.env = maps.Clone(cli.env)
		child.setPreserveVMReporting()
		// The recreation is the yard's init, from its first stage on.
		child.initDefaultIsolation = true
	case childFreshEnvironment:
		child.baseEnv = cli.freshMigrationEnvironment(cli.baseEnv, cli.options.RepositoryRoot)
		child.env = maps.Clone(child.baseEnv)
	case childServiceReader:
		child.env = maps.Clone(cli.baseEnv)
		if operation := cli.operationID(); operation != "" {
			child.setOperationID(operation)
		}
	case childQueryFetch:
		child.env = maps.Clone(cli.env)
		child.env["SSH_ASKPASS_REQUIRE"], child.env["GIT_ASKPASS"] = "never", ""
		child.configGitDetached = true
	case childDesiredView:
		child.activation = nil
	}
	return &child
}

type rpcPlanContextKey struct{}

func (cli *CLI) configGitForPlan(ctx context.Context) *CLI {
	if ctx.Value(rpcPlanContextKey{}) == true {
		return cli.child(childQueryFetch)
	}
	return cli
}
