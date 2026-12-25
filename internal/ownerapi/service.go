// Package ownerapi projects read-only owner facts for typed callers. The caller
// supplies a validated local owner context and retains routing/context binding.
package ownerapi

import (
	"context"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/resource"
)

// Error is a safe query failure; transport boundaries choose its wire representation.
type Error struct {
	Code    string
	Message string
}

func (err *Error) Error() string { return err.Message }

// ProfileCheck retains the existing adapter's command context and read-only runner.
type ProfileCheck struct {
	Runner  ports.AdapterRunner
	Context map[string]string
}

// Service uses existing owner readers. Lazy bridges preserve the CLI's shared
// catalog/adapter and registered Git authority without exposing transport state.
type Service struct {
	Loaded          config.Loaded
	RepositoryRoot  string
	Environment     map[string]string
	Instances       ports.Incus
	Resources       resource.Registry
	ProjectsAllowed bool
	OperationID     string
	ProfileCheck    func() ProfileCheck
	InspectGit      func(context.Context, configsync.SourceRecord) GitState
	// FetchGit reads the registered upstream without changing the checkout.
	FetchGit    func(context.Context, configsync.SourceRecord) GitFetch
	Credentials ports.CredentialMetadataReader
	// ConfigRefusals renders the typed refusals of a configuration error within
	// the bounds of RPC error data and reports whether a cause is left out.
	ConfigRefusals func(error) (refusals []SettingsRefusal, incomplete bool)
	// Plannable reports whether operation.plan accepts this form in the session.
	Plannable func(command, verb string) bool
	// ResourceState is up, down, absent or unknown for a resource in a running yard.
	ResourceState func(ctx context.Context, definition resource.Definition, instance ports.InstanceInfo) string
}

// GitState contains inspected registration facts before the public remote redaction.
type GitState struct {
	Branch, Upstream, Head, Relation, Worktree, Remote    string
	Staged, Unstaged, Untracked, Conflicts, Ahead, Behind int
	LastFetch                                             string
	Paths                                                 []SyncPath
	Available                                             bool
}

// GitFetch is one fetch of the registered upstream: fresh, failed with a
// class of failure, or unavailable. A fresh one names a private checkout that
// holds the commits of State until Release.
type GitFetch struct {
	Result, Failure, Checkout string
	State                     configsync.HistoryState
	Release                   func()
}

// Native query failures stay independent of the wire transport. The RPC
// contract test compares this registry with the manifest's owner-query group.
const (
	codeHostSyncStatusFailed      = "host_sync_status_failed"
	codeInvalidParams             = "invalid_params"
	codeProfileCatalogInvalid     = "profile_catalog_invalid"
	codeSessionHostKeyUnavailable = "session_host_key_unavailable"
	codeSessionProjectForbidden   = "session_project_forbidden"
	codeSessionProjectUnavailable = "session_project_unavailable"
	codeSessionSshUnavailable     = "session_ssh_unavailable"
	codeSessionToolUnavailable    = "session_tool_unavailable"
	codeSessionYardUnavailable    = "session_yard_unavailable"
)
