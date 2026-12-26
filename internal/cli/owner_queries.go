package cli

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/Subyard/Subyard/internal/application/projects"
	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerapi"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/yardstate"
)

const (
	profileListCapability    = rpc.CapabilityProfileListV1
	settingsListCapability   = rpc.CapabilitySettingsListV1
	hostSyncStatusCapability = rpc.CapabilityHostSyncStatusV1
	sessionPrepareCapability = rpc.CapabilitySessionPrepareV1
	yardBootstrapCapability  = rpc.CapabilityYardBootstrapV1
)

func (handler *rpcHandler) requireQueryOwner() error {
	if handler.loaded.Context.AccessKind != domain.AccessLocal {
		return &rpc.Error{Code: rpc.CodeRemoteOwnerRequired, Message: "request this query on the owner host"}
	}
	return nil
}

// localYardQuery answers for one other local yard, whose configuration it loads
// anew. Without a name it is the session's own yard.
func (handler *rpcHandler) localYardQuery(name *string) (*rpcHandler, error) {
	yard := handler.loaded.Context.YardName
	if name != nil {
		yard = *name
	}
	if yard == handler.loaded.Context.YardName {
		return handler.currentOwnerQuery()
	}
	if err := handler.requireQueryOwner(); err != nil {
		return nil, err
	}
	names, err := config.LocalBatchYardNames(handler.loaded.Context.Paths.ConfigHome)
	if !slices.Contains(names, yard) {
		if err != nil {
			return nil, &rpc.Error{Code: rpc.CodeOwnerConfigurationInvalid, Message: "the yards of this host cannot all be listed"}
		}
		return nil, &rpc.Error{Code: rpc.CodeInvalidParams, Message: "yard names no yard of this host"}
	}
	loaded, err := handler.cli.child(childRPCOperation).loadInventoryLoaded(yard, handler.loaded)
	if err != nil {
		return nil, &rpc.Error{Code: rpc.CodeOwnerConfigurationInvalid, Message: "the configuration of this yard is unavailable or invalid"}
	}
	query := &rpcHandler{cli: handler.cli, loaded: loaded}
	return query, query.requireQueryOwner()
}

func (handler *rpcHandler) currentOwnerQuery() (*rpcHandler, error) {
	if err := handler.requireQueryOwner(); err != nil {
		return nil, err
	}
	bound := handler.loaded.Context
	loaded, err := config.Load(config.LoadOptions{Catalog: &handler.cli.catalog,
		RepositoryRoot: handler.cli.options.RepositoryRoot, OperatorHome: bound.Paths.OperatorHome,
		YardName: bound.YardName, Environment: handler.cli.baseEnv})
	if err != nil {
		return nil, &rpc.Error{Code: rpc.CodeOwnerConfigurationInvalid, Message: "current owner configuration is unavailable or invalid"}
	}
	if loaded.Context.AccessKind != bound.AccessKind || loaded.Context.Paths.ConfigHome != bound.Paths.ConfigHome ||
		loaded.Context.IncusProject != bound.IncusProject || loaded.Context.YardInstanceName != bound.YardInstanceName {
		return nil, &rpc.Error{Code: rpc.CodeOwnerContextChanged, Message: "owner context changed; reconnect before querying this yard"}
	}
	return &rpcHandler{cli: handler.cli, loaded: loaded}, nil
}

func (handler *rpcHandler) ownerQueries() ownerapi.Service {
	incus, _ := handler.cli.statusPorts()
	return ownerapi.Service{
		Loaded: handler.loaded, RepositoryRoot: handler.cli.options.RepositoryRoot,
		Environment: handler.cli.baseEnv, Instances: incus, Resources: handler.cli.resources,
		ProjectsAllowed: projects.RequireRole(handler.loaded) == nil,
		OperationID:     handler.cli.operationID(), Credentials: handler.credentials(),
		ProfileCheck: func() ownerapi.ProfileCheck {
			definition, ok := handler.cli.manifest.Lookup("provision")
			if !ok {
				return ownerapi.ProfileCheck{}
			}
			return ownerapi.ProfileCheck{
				Runner:  handler.cli.operationOrchestrator(handler.cli.operationID(), handler.loaded, nil, &definition).Runner,
				Context: structuredCommandContext(handler.loaded),
			}
		},
		ConfigRefusals: func(err error) ([]ownerapi.SettingsRefusal, bool) {
			data := configRefusalData(err).Bounded()
			refusals := make([]ownerapi.SettingsRefusal, 0, len(data.Refusals))
			for _, refusal := range data.Refusals {
				refusals = append(refusals, ownerapi.SettingsRefusal{Code: refusal.Code, Text: refusal.Text, Next: refusal.Next, Names: refusal.Names})
			}
			return refusals, data.Incomplete || data.Omitted != 0
		},
		InspectGit: func(ctx context.Context, record configsync.SourceRecord) ownerapi.GitState {
			state := handler.cli.settingsService().InspectGit(ctx, record.Checkout)
			settings.VerifyGitRegistration(record, &state)
			paths := make([]ownerapi.SyncPath, 0, len(state.Paths))
			for _, path := range state.Paths {
				paths = append(paths, ownerapi.SyncPath(path))
			}
			return ownerapi.GitState{Branch: state.Branch, Upstream: state.Upstream, Head: state.Head,
				Relation: state.Relation, Worktree: state.Worktree, Remote: state.RemoteRaw,
				Staged: state.Staged, Unstaged: state.Unstaged, Untracked: state.Untracked,
				Conflicts: state.Conflicts, Ahead: state.Ahead, Behind: state.Behind,
				LastFetch: state.LastFetch, Paths: paths, Available: state.Problem == nil}
		},
		FetchGit: func(ctx context.Context, record configsync.SourceRecord) ownerapi.GitFetch {
			return ownerapi.GitFetch(handler.cli.settingsService().FetchGitHistory(ctx, record))
		},
	}
}

func (handler *rpcHandler) resourceList(ctx context.Context) (ownerapi.ResourceList, error) {
	service := handler.ownerQueries()
	facts, _ := handler.cli.statusFacts(handler.loaded, "").(interface {
		ReadResourceUp(ctx context.Context, command string) (up, answered bool)
	})
	service.Plannable = func(command, verb string) bool {
		_, _, fault := handler.admitPlanForm(command, []string{verb}, true)
		return fault == nil
	}
	service.ResourceState = func(ctx context.Context, definition resource.Definition, instance ports.InstanceInfo) string {
		if facts == nil {
			return "unknown"
		}
		up, answered := facts.ReadResourceUp(ctx, definition.Command)
		switch {
		case !answered:
			return "unknown"
		case up:
			return "up"
		case handler.recordedAbsent(definition, instance):
			return yardstate.StateAbsent
		}
		return "down"
	}
	result, err := service.ResourceList(ctx)
	if errors.Is(err, ownerapi.ErrInstanceUnreadable) {
		return result, &rpc.Error{Code: rpc.CodeIncusDisconnected, Message: err.Error()}
	}
	return result, ownerQueryError(err)
}

// recordedAbsent reports whether the last check of this same instance found the
// resource not installed. A record of an earlier instance says nothing here.
func (handler *rpcHandler) recordedAbsent(definition resource.Definition, instance ports.InstanceInfo) bool {
	snapshot, _, ok := handler.cli.readiness().Recorded(handler.loaded.Context, instance)
	id := instance.Config["volatile.uuid"]
	return ok && snapshot != nil && id != "" && snapshot.Inputs.Instance == id &&
		slices.ContainsFunc(snapshot.Records, func(record yardstate.Record) bool {
			return record.Source == yardstate.ResourcePrefix+definition.Profile+"."+definition.Name && record.State == yardstate.StateAbsent
		})
}

func ownerQueryError(err error) error {
	var query *ownerapi.Error
	if errors.As(err, &query) {
		return &rpc.Error{Code: rpc.ErrorCode(query.Code), Message: query.Message}
	}
	return err
}

func (handler *rpcHandler) profileList(ctx context.Context) (ownerapi.ProfileList, error) {
	if err := handler.requireQueryOwner(); err != nil {
		return ownerapi.ProfileList{}, err
	}
	result, err := handler.ownerQueries().ProfileList(ctx)
	return result, ownerQueryError(err)
}
func (handler *rpcHandler) settingsList() (ownerapi.SettingsList, error) {
	if err := handler.requireQueryOwner(); err != nil {
		return ownerapi.SettingsList{}, err
	}
	result, err := handler.ownerQueries().SettingsList()
	return result, ownerQueryError(err)
}

// settingsValidate reads the sources itself, so it also answers when the
// session's own configuration does not load.
func (handler *rpcHandler) settingsValidate() (ownerapi.SettingsValidation, error) {
	if err := handler.requireQueryOwner(); err != nil {
		return ownerapi.SettingsValidation{}, err
	}
	return handler.ownerQueries().SettingsValidate(handler.cli.settingsService().SourceEnvironment()), nil
}

// settingsApplied loads every yard itself, so it also answers when the session's
// own configuration does not load.
func (handler *rpcHandler) settingsApplied(ctx context.Context) (ownerapi.SettingsApplied, error) {
	if err := handler.requireQueryOwner(); err != nil {
		return ownerapi.SettingsApplied{}, err
	}
	// One comparison at a time bounds the guest commands of a session.
	handler.appliedOnce.Do(func() { handler.appliedSlot = make(chan struct{}, 1) })
	select {
	case handler.appliedSlot <- struct{}{}:
		defer func() { <-handler.appliedSlot }()
	case <-ctx.Done():
		return ownerapi.SettingsApplied{}, ctx.Err()
	}
	names, inventoryErr := config.LocalBatchYardNames(handler.loaded.Context.Paths.ConfigHome)
	result, err := handler.ownerQueries().SettingsApplied(ctx, names, settings.TrackedSettings(config.Loaded{Catalog: handler.cli.catalog}),
		func(ctx context.Context, yard string) ownerapi.YardComparison {
			// A read that outlived its time is never joined by a second one.
			if _, running := handler.appliedReads.LoadOrStore(yard, true); running {
				return ownerapi.YardComparison{State: ownerapi.AppliedUnreadable, Reason: ownerapi.AppliedTimedOut}
			}
			defer handler.appliedReads.Delete(yard)
			return handler.cli.child(childRPCOperation).compareYardSettings(ctx, yard, handler.loaded)
		})
	result.InventoryValid = inventoryErr == nil
	return result, err
}

func (cli *CLI) compareYardSettings(ctx context.Context, yard string, session config.Loaded) ownerapi.YardComparison {
	loaded, err := cli.loadInventoryLoaded(yard, session)
	if err != nil {
		return ownerapi.YardComparison{State: ownerapi.AppliedUnreadable, Reason: ownerapi.AppliedConfigurationInvalid}
	}
	result := ownerapi.YardComparison{State: ownerapi.AppliedUnreadable, Tracked: settings.TrackedSettings(loaded), Lookup: loaded.Catalog.LookupSetting}
	if loaded.Context.AccessKind != domain.AccessLocal {
		return ownerapi.YardComparison{Remote: true}
	}
	target := settings.Target{Name: yard, Loaded: loaded}
	assessment, stateErr, err := cli.settingsService().InspectTarget(ctx, target, true)
	var foreign *domain.NativeTargetRefusal
	if errors.As(err, &foreign) {
		result.Reason = ownerapi.AppliedForeignInstance
		return result
	}
	notRunning := func(state string, err error) bool {
		switch {
		case err != nil:
			result.Reason = ownerapi.AppliedIncusUnavailable
		case state == "absent":
			result.State, result.Reason = ownerapi.AppliedMissing, ""
		case state == "stopped":
			result.State, result.Reason = ownerapi.AppliedStopped, ""
		default:
			return false
		}
		result.Diagnostic = domain.YardConfigurationDiagnostic{}
		return true
	}
	if notRunning(assessment.State, stateErr) {
		return result
	}
	var installedErr error
	result.Diagnostic, installedErr = cli.settingsService().Diagnose(ctx, target, assessment)
	switch {
	case err != nil || installedErr != nil:
		result.Reason = ownerapi.AppliedReadFailed
	case result.Diagnostic.Unavailable != "":
		result.Reason = ownerapi.AppliedNoBaseline
	}
	// A yard that stopped during the reads also answers without a baseline.
	if result.Reason != "" && notRunning(cli.settingsService().TargetState(ctx, target)) {
		return result
	}
	if installedErr == nil || len(result.Diagnostic.Equal) != 0 || slices.ContainsFunc(result.Diagnostic.Differences, domain.ConfigurationDifference.Known) {
		result.State = ownerapi.AppliedCompared
	}
	return result
}

// hostList answers from the registry of the engine that runs the session,
// whatever yard the session is bound to.
func (handler *rpcHandler) hostList() (ownerapi.HostList, error) {
	result, err := handler.ownerQueries().HostList()
	if err != nil {
		return ownerapi.HostList{}, &rpc.Error{Code: rpc.CodeOwnerInventoryFailed, Message: "the host identity or the registry of connected hosts is unavailable or invalid"}
	}
	return result, nil
}
func (handler *rpcHandler) hostSyncStatus(ctx context.Context) (ownerapi.HostSyncStatus, error) {
	if err := handler.requireQueryOwner(); err != nil {
		return ownerapi.HostSyncStatus{}, err
	}
	result, err := handler.ownerQueries().HostSyncStatus(ctx)
	return result, ownerQueryError(err)
}
func (handler *rpcHandler) hostSyncHistory(ctx context.Context, params ownerapi.SyncHistoryParams) (ownerapi.SyncHistory, error) {
	if err := params.Validate(); err != nil {
		return ownerapi.SyncHistory{}, ownerQueryError(err)
	}
	if err := handler.requireQueryOwner(); err != nil {
		return ownerapi.SyncHistory{}, err
	}
	// One history read at a time bounds the Git processes of a session.
	handler.historyMu.Lock()
	defer handler.historyMu.Unlock()
	if err := ctx.Err(); err != nil {
		return ownerapi.SyncHistory{}, err
	}
	result, err := handler.ownerQueries().HostSyncHistory(ctx, params)
	return result, ownerQueryError(err)
}
func (handler *rpcHandler) prepareSession(ctx context.Context, params ownerapi.SessionParams) (ownerapi.SessionPreparation, error) {
	if err := ownerapi.ValidateSessionParams(params); err != nil {
		return ownerapi.SessionPreparation{}, ownerQueryError(err)
	}
	if err := handler.requireQueryOwner(); err != nil {
		return ownerapi.SessionPreparation{}, err
	}
	result, err := handler.ownerQueries().PrepareSession(ctx, params)
	return result, ownerQueryError(err)
}

// Reserve room for the response envelope within the protocol's 1 MiB frame.
func boundedOwnerQuery(value any, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(value)
	var decoded any
	if err != nil || len(encoded) > rpc.MaxFrameSize-4096 || json.Unmarshal(encoded, &decoded) != nil || !boundedQueryValue(decoded) {
		return nil, &rpc.Error{Code: rpc.CodeQueryTooLarge, Message: "owner query exceeds the protocol response bound"}
	}
	return value, nil
}

func boundedQueryValue(value any) bool {
	switch value := value.(type) {
	case string:
		return len(value) <= 8192
	case []any:
		if len(value) > 1024 {
			return false
		}
		for _, child := range value {
			if !boundedQueryValue(child) {
				return false
			}
		}
	case map[string]any:
		for _, child := range value {
			if !boundedQueryValue(child) {
				return false
			}
		}
	}
	return true
}
