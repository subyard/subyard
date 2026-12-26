package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"slices"
	"sync"
	"time"

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/audit"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerapi"
	"github.com/Subyard/Subyard/internal/rpc"
	"golang.org/x/term"
)

func (cli *CLI) serveRPC(ctx context.Context, yard string, arguments []string) int {
	if len(arguments) != 1 || !slices.Contains([]string{"--stdio", "--protected-input", rootPasswordForm}, arguments[0]) {
		cli.errorf("rpc requires exactly --stdio, --protected-input or %s", rootPasswordForm)
		return 2
	}
	protected, rootPassword := arguments[0] != "--stdio", arguments[0] == rootPasswordForm
	if file, ok := cli.options.Stdin.(*os.File); protected && ok && term.IsTerminal(int(file.Fd())) {
		cli.errorf("rpc %s is for programs and does not read a terminal; run the yard command itself", arguments[0])
		return 2
	}
	if !protected || rootPassword { // What --protected-input runs needs no root.
		if cli.askpassWanted(rootPassword) {
			return cli.serveInRootSession(ctx, yard, arguments[0])
		}
		if cli.rootSession != nil {
			if !cli.leadsRootSession(rootPassword) {
				cli.errorf("%s is set by Subyard itself; start rpc without it", envRootTerminal)
				return 2
			}
			leave, err := cli.rootSession.enter(cli.baseEnv[envRootTerminal])
			if err != nil {
				cli.errorf("take over the private terminal for root steps: %v", err)
				return 1
			}
			defer leave()
			if rootPassword {
				if cli.rootSession.askpass, err = os.Executable(); err != nil {
					cli.errorf("find this engine: %v", err)
					return 1
				}
				cli.rootSession.takesPassword = true
			}
		}
	}
	loaded, err := cli.loadContext(yard)
	ownerServicesOnly := false
	if err != nil {
		loaded, err = cli.ownerServiceContext()
		if err != nil {
			cli.errorf("RPC owner configuration is unavailable or invalid")
			return 2
		}
		ownerServicesOnly = true
	}
	// The session context remains immutable. Exact named-yard bootstrap retains
	// its own native context without switching the query session.
	cli.setYardExplicit()
	handler := &rpcHandler{cli: cli, loaded: loaded, ownerServicesOnly: ownerServicesOnly, plans: make(map[string]*preparedCommand)}
	defer handler.closePlans()
	home := cli.hostDataHome()
	// Owner-services sessions serve no yard: a request records the yard its
	// handler resolves, and none otherwise.
	session := domain.Context{}
	if !ownerServicesOnly {
		session = loaded.Context
	}
	recorder, closeRecorder := startRPCErrorRecorder(handler,
		audit.RPCErrorLog{Home: home, BeforeWrite: cli.sessionLogAdmission(home)}, session, cli.hostErrorsPublisher())
	// Runs after Serve has joined the handlers and session writer.
	defer closeRecorder()
	if protected {
		return cli.serveProtectedInput(ctx, handler, recorder, rootPassword)
	}
	served := rpc.Session{Handler: recorder,
		EngineVersion: Version, Capabilities: rpc.CapabilitiesForSession("workspace"), DrainOnEOF: true}
	if ownerServicesOnly {
		served.Capabilities = rpc.CapabilitiesForSession("owner-services")
	}
	if err := served.Serve(ctx, cli.options.Stdin, cli.options.Stdout); err != nil {
		if !errors.Is(err, io.EOF) && !errors.Is(err, context.Canceled) {
			cli.errorf("RPC session: %v", err)
			return 1
		}
	}
	return 0
}

// rpcErrorBacklog bounds the failed requests waiting for their record.
const rpcErrorBacklog = 64

// rpcErrorRecorder keeps one owner-local record per failed request, with the
// full error text that the session sends only in part. A failed request only
// queues its record; one writer appends it after the response, so recording
// never delays or changes a response. Records beyond the backlog, and records
// still blocked by the owner barrier when the session ends, are lost.
// Each record names the yard of the request (see rpcRecordTarget), and a
// separate publisher refreshes that yard's host-errors snapshot after failures
// and executed operations, at most once per rpcHostErrorsInterval and once
// more when the session ends.
type rpcErrorRecorder struct {
	handler rpc.Handler
	session domain.Context
	records chan rpcRecorderEvent
}

// rpcRecorderEvent is a failure to append, if any, and the yard to refresh.
type rpcRecorderEvent struct {
	record *audit.RPCError
	yard   domain.Context
}

// rpcHostErrorsInterval bounds how often a session refreshes snapshots.
const rpcHostErrorsInterval = time.Minute

// startRPCErrorRecorder starts the writer and the snapshot publisher; the
// returned function stops them after one last attempt to write the queued
// records and to refresh the yards changed since the last refresh.
// Publication runs apart from the writer, so a slow yard never holds records.
func startRPCErrorRecorder(handler rpc.Handler, log audit.RPCErrorLog, session domain.Context, publish func(context.Context, domain.Context)) (rpcErrorRecorder, func()) {
	records := make(chan rpcRecorderEvent, rpcErrorBacklog)
	var pendingMu sync.Mutex
	pending := map[string]domain.Context{}
	changed := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	written, published := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(written)
		defer close(changed)
		for event := range records {
			if event.record != nil {
				_ = log.Append(ctx, *event.record)
			}
			if event.yard.YardName == "" {
				continue
			}
			pendingMu.Lock()
			// A name noted before its context loaded never hides a known target.
			if known, ok := pending[event.yard.YardName]; !ok || known.IncusProject == "" || event.yard.IncusProject != "" {
				pending[event.yard.YardName] = event.yard
			}
			pendingMu.Unlock()
			select {
			case changed <- struct{}{}:
			default:
			}
		}
	}()
	flush := func() {
		pendingMu.Lock()
		yards := pending
		pending = map[string]domain.Context{}
		pendingMu.Unlock()
		names := slices.Sorted(maps.Keys(yards))
		for _, name := range names {
			publish(ctx, yards[name])
		}
	}
	go func() {
		defer close(published)
		var last time.Time
		var wait <-chan time.Time
		dirty := false
		for {
			select {
			case _, open := <-changed:
				if !open {
					flush()
					return
				}
				dirty = true
			case <-wait:
				wait = nil
			}
			if !dirty || wait != nil {
				continue
			}
			if since := time.Since(last); since < rpcHostErrorsInterval {
				wait = time.After(rpcHostErrorsInterval - since)
				continue
			}
			flush()
			last, dirty = time.Now(), false
		}
	}()
	return rpcErrorRecorder{handler: handler, session: session, records: records}, func() {
		close(records)
		cancel()
		<-written
		<-published
	}
}

func (recorder rpcErrorRecorder) Handle(ctx context.Context, call rpc.Call, emit rpc.Emit) (any, error) {
	target := &rpcRecordTarget{yard: recorder.session}
	result, err := recorder.handler.Handle(context.WithValue(ctx, rpcRecordTargetKey{}, target), call, emit)
	yard := target.get()
	if err == nil {
		call.OnResponseRefusal(func(fault *rpc.Error) {
			recorder.recordOutcome(call, yard, fault.Code, fault.Error())
		})
	}
	var code rpc.ErrorCode
	var message string
	if err != nil {
		code, message = rpc.FaultOf(ctx, err).Code, err.Error()
	}
	recorder.recordOutcome(call, yard, code, message)
	return result, withHostRefusals(ctx, err)
}

func (recorder rpcErrorRecorder) recordOutcome(call rpc.Call, yard domain.Context, code rpc.ErrorCode, message string) {
	var record *audit.RPCError
	if code != "" && code != rpc.CodeCancelled {
		record = &audit.RPCError{At: time.Now(), Yard: yard.YardName, Request: call.ID, Operation: call.OperationID,
			Method: call.Method, Code: string(code), Error: message}
	}
	// An executed operation may have changed the setup or update history.
	if record != nil || call.Method == rpc.MethodOperationExecute {
		select {
		case recorder.records <- rpcRecorderEvent{record: record, yard: yard}:
		default:
		}
	}
}

type rpcHandler struct {
	ownerServicesOnly   bool
	cli                 *CLI
	loaded              config.Loaded
	plansMu             sync.Mutex
	historyMu           sync.Mutex
	appliedOnce         sync.Once
	appliedSlot         chan struct{}
	appliedReads        sync.Map // yards whose comparison has not returned
	plans               map[string]*preparedCommand
	exactPlans          map[string]appoperation.ExactPlan
	activeProjectCopies map[string]activeProjectCopy
	executingPlans      map[string]struct{}
	clock               func() time.Time
	// input is the value of the one operation of rpc --protected-input.
	input *protectedInput
	// stream is the one-operation stream of --protected-input or --root-password.
	stream *protectedInput
}

type activeProjectCopy struct {
	prepared *preparedCommand
	exact    appoperation.ExactPlan
}

func (handler *rpcHandler) now() time.Time {
	if handler.clock != nil {
		return handler.clock()
	}
	return time.Now()
}

func (handler *rpcHandler) pruneExpiredPlans() {
	var expired []*preparedCommand
	handler.plansMu.Lock()
	for id, exact := range handler.exactPlans {
		if !handler.now().Before(exact.ExpiresAt) {
			expired = append(expired, handler.plans[id])
			delete(handler.plans, id)
			delete(handler.exactPlans, id)
		}
	}
	for id, copy := range handler.activeProjectCopies {
		if !handler.now().Before(copy.exact.ExpiresAt) {
			expired = append(expired, copy.prepared)
			delete(handler.activeProjectCopies, id)
		}
	}
	handler.plansMu.Unlock()
	for _, prepared := range expired {
		_ = prepared.Close()
	}
}

func (handler *rpcHandler) closePlans() {
	handler.plansMu.Lock()
	plans := handler.plans
	copies := handler.activeProjectCopies
	handler.plans = nil
	handler.exactPlans = nil
	handler.activeProjectCopies = nil
	handler.plansMu.Unlock()
	for _, prepared := range plans {
		_ = prepared.Close()
	}
	for _, copy := range copies {
		_ = copy.prepared.Close()
	}
}

func operationRPCError(fallback rpc.ErrorCode, err error) *rpc.Error {
	code := fallback
	if errors.Is(err, domain.ErrPlanStale) {
		code = rpc.CodePlanStale
	} else if errors.Is(err, domain.ErrActionPolicyInvalid) ||
		domain.ActionPolicyErrorClass(err) == domain.ActionPolicyInvalid {
		code = rpc.CodeActionPolicyInvalid
	}
	data := configRefusalData(err)
	data.Refusals = append(data.Refusals, hostRefusals(err)...)
	return rpc.RefusalError(code, err.Error(), data)
}

func (handler *rpcHandler) Handle(ctx context.Context, call rpc.Call, emit rpc.Emit) (any, error) {
	switch call.Method {
	case rpc.MethodIntegrationStatus:
		return handler.integrationStatus(ctx, call)
	case rpc.MethodCommandList:
		if err := decodeRPCParams(call.Params, &struct{}{}); err != nil {
			return nil, err
		}
		return handler.commands(), nil
	case rpc.MethodContextGet:
		if err := decodeRPCParams(call.Params, &struct{}{}); err != nil {
			return nil, err
		}
		return handler.loaded.Context, nil
	case rpc.MethodKeysPrepare:
		return handler.prepareKeys(ctx, call)
	case rpc.MethodOperationPlan:
		return handler.planOperation(ctx, call)
	case rpc.MethodOperationExecute:
		result, err := handler.executeOperation(ctx, call, emit)
		var fault *rpc.Error
		if err != nil && !errors.As(err, &fault) && rpc.FaultOf(ctx, err).Code == rpc.CodeInternal {
			err = operationRPCError(rpc.CodeOperationFailed, err)
		}
		return result, err
	case rpc.MethodProjectCopyFinalize:
		return handler.finalizeProjectCopy(ctx, call)
	case rpc.MethodOperationDiscard, rpc.MethodProjectCopyAbort:
		return handler.discardOperation(ctx, call)
	case rpc.MethodOperationRoute:
		return handler.routeOperation(call)
	case rpc.MethodProjectList:
		var params struct {
			Live bool `json:"live"`
		}
		if err := decodeRPCParams(call.Params, &params); err != nil {
			return nil, err
		}
		return handler.projects(ctx, params.Live)
	case rpc.MethodProfileList:
		if err := decodeRPCParams(call.Params, &struct{}{}); err != nil {
			return nil, err
		}
		query, err := handler.currentOwnerQuery()
		if err != nil {
			return nil, err
		}
		query.cli = query.cli.rpcOperation(call.OperationID)
		return boundedOwnerQuery(query.profileList(ctx))
	case rpc.MethodResourceList:
		if err := decodeRPCParams(call.Params, &struct{}{}); err != nil {
			return nil, err
		}
		query, err := handler.currentOwnerQuery()
		if err != nil {
			return nil, err
		}
		return boundedOwnerQuery(query.resourceList(ctx))
	case rpc.MethodSessionPrepare:
		var params ownerapi.SessionParams
		if err := decodeRPCParams(call.Params, &params); err != nil {
			return nil, err
		}
		return boundedOwnerQuery(handler.prepareSession(ctx, params))
	case rpc.MethodSettingsList:
		var params struct {
			Yard *string `json:"yard"`
		}
		if err := decodeRPCParams(call.Params, &params); err != nil {
			return nil, err
		}
		query, err := handler.localYardQuery(params.Yard)
		if err != nil {
			return nil, err
		}
		return boundedOwnerQuery(query.settingsList())
	case rpc.MethodSettingsValidate:
		if err := decodeRPCParams(call.Params, &struct{}{}); err != nil {
			return nil, err
		}
		return boundedOwnerQuery(handler.settingsValidate())
	case rpc.MethodSettingsApplied:
		if err := decodeRPCParams(call.Params, &struct{}{}); err != nil {
			return nil, err
		}
		return boundedOwnerQuery(handler.settingsApplied(ctx))
	case rpc.MethodAccessList:
		if err := decodeRPCParams(call.Params, &struct{}{}); err != nil {
			return nil, err
		}
		return boundedOwnerQuery(handler.accessList(ctx))
	case rpc.MethodHostList:
		if err := decodeRPCParams(call.Params, &struct{}{}); err != nil {
			return nil, err
		}
		return boundedOwnerQuery(handler.hostList())
	case rpc.MethodHostCheck:
		if err := decodeRPCParams(call.Params, &struct{}{}); err != nil {
			return nil, err
		}
		return boundedOwnerQuery(handler.hostCheck(ctx))
	case rpc.MethodNetworkStatus:
		if err := decodeRPCParams(call.Params, &struct{}{}); err != nil {
			return nil, err
		}
		return boundedOwnerQuery(handler.networkStatus(ctx))
	case rpc.MethodHostSyncStatus:
		if err := decodeRPCParams(call.Params, &struct{}{}); err != nil {
			return nil, err
		}
		return boundedOwnerQuery(handler.hostSyncStatus(ctx))
	case rpc.MethodHostSyncHistory:
		var params ownerapi.SyncHistoryParams
		if err := decodeRPCParams(call.Params, &params); err != nil {
			return nil, err
		}
		return boundedOwnerQuery(handler.hostSyncHistory(ctx, params))
	case rpc.MethodReleaseReadiness:
		if err := decodeRPCParams(call.Params, &struct{}{}); err != nil {
			return nil, err
		}
		return handler.cli.releaseReadiness(ctx), nil
	case rpc.MethodOwnerInventory:
		return handler.ownerInventory(ctx, call)
	case rpc.MethodYardStatus, rpc.MethodYardStatusProfileDashboards:
		return handler.yardStatus(ctx, call)
	case rpc.MethodYardReadiness:
		if err := decodeRPCParams(call.Params, &struct{}{}); err != nil {
			return nil, err
		}
		query, err := handler.currentOwnerQuery()
		if err != nil {
			return nil, err
		}
		return boundedOwnerQuery(query.yardReadiness(ctx))
	case rpc.MethodCredentialList:
		if err := decodeRPCParams(call.Params, &struct{}{}); err != nil {
			return nil, err
		}
		return handler.credentials().ListMetadata(ctx)
	case rpc.MethodCredentialStatus:
		if err := decodeRPCParams(call.Params, &struct{}{}); err != nil {
			return nil, err
		}
		return handler.credentialStatus(ctx)
	case rpc.MethodIncusEvents:
		return handler.incusEvents(ctx, call, emit)
	case rpc.MethodSystemSnapshot, rpc.MethodSystemResync:
		return handler.systemSnapshot(ctx, call, emit)
	case rpc.MethodSystemPing:
		return handler.systemPing(call, emit)
	default:
		return nil, &rpc.Error{Code: rpc.CodeMethodNotFound, Message: call.Method}
	}
}

func decodeRPCParams(raw json.RawMessage, target any) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return &rpc.Error{Code: rpc.CodeInvalidParams, Message: err.Error()}
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return &rpc.Error{Code: rpc.CodeInvalidParams, Message: "params have trailing data"}
	}
	return nil
}
