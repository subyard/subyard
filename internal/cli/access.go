package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/owners"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/sshidentity"
	"github.com/Subyard/Subyard/internal/yardaccess"
)

// accessList is the result of access list and of the access.list query.
type accessList struct {
	SchemaVersion int    `json:"schemaVersion"`
	Yard          string `json:"yard"`
	// Source is where the yard's sshd sees a computer that uses the relay.
	Source    string             `json:"source"`
	Computers []yardaccess.Entry `json:"computers"`
	// OtherKeys counts keys that access does not manage, without the owner's own.
	OtherKeys int `json:"otherKeys"`
}

// accessState is one observation of a running yard.
type accessState struct {
	file          yardaccess.File
	source, owner string
}

// observeAccess reads the yard and reports every reason it cannot be managed.
func (cli *CLI) observeAccess(ctx context.Context, loaded config.Loaded) (accessState, error) {
	var observed accessState
	yard := loaded.Context
	incus, executor := cli.statusPorts()
	native, err := incus.ReconcileState(ctx, yard.IncusProject, yard.YardInstanceName,
		loaded.Environment["SRV_POOL"], loaded.Environment["SRV_VOLUME"], yard.IncusBridge)
	if err != nil {
		return observed, fmt.Errorf("inspect yard %q: %w", yard.YardName, err)
	}
	var refusals []error
	owner, ok := sshidentity.CanonicalPublicKey(yard.Paths.DataHome)
	if key, err := yardaccess.ParseKey(owner); ok && err == nil {
		observed.owner = key.Fingerprint
	} else {
		refusals = append(refusals, errors.New("this host's own SSH key for its yards is missing or damaged; run yard init"))
	}
	observed.source, err = yardaccess.Source(yard.YardKind, native.HostBridgeConfig)
	refusals = append(refusals, err)
	switch {
	case !native.InstanceFound:
		refusals = append(refusals, fmt.Errorf("yard %q does not exist; run yard init", yard.YardName))
	case !strings.EqualFold(native.Instance.Status, "running"):
		refusals = append(refusals, fmt.Errorf("yard %q is not running; start it first", yard.YardName))
	default:
		observed.file, err = yardaccess.Read(ctx, executor, yard)
		refusals = append(refusals, err)
	}
	return observed, domain.CollectRefusals(refusals...)
}

func (cli *CLI) queryAccess(ctx context.Context, loaded config.Loaded) (accessList, error) {
	observed, err := cli.observeAccess(ctx, loaded)
	if err != nil {
		return accessList{}, err
	}
	computers, others := observed.file.Entries(observed.source, observed.owner)
	return accessList{SchemaVersion: 1, Yard: loaded.Context.YardName, Source: observed.source, Computers: computers, OtherKeys: others}, nil
}

func (handler *rpcHandler) accessList(ctx context.Context) (accessList, error) {
	query, err := handler.currentOwnerQuery()
	if err != nil {
		return accessList{}, err
	}
	list, err := query.cli.queryAccess(ctx, query.loaded)
	if err != nil {
		return accessList{}, &rpc.Error{Code: rpc.CodeSessionYardUnavailable, Message: err.Error()}
	}
	return list, nil
}

func (cli *CLI) printAccess(list accessList, machine bool) {
	if machine {
		_ = json.NewEncoder(cli.options.Stdout).Encode(list)
		return
	}
	out := cli.options.Stdout
	if len(list.Computers) == 0 {
		fmt.Fprintf(out, "No computer was let into yard %s with %s access add.\n", list.Yard, cli.options.Program)
	}
	// The list can come from another owner; print its text as untrusted.
	for _, entry := range list.Computers {
		fmt.Fprintf(out, "%-24s %-8s %s %s\n", yardaccess.Printable(entry.Label), yardaccess.Printable(entry.Status),
			yardaccess.Printable(entry.Fingerprint), yardaccess.Printable(entry.Type))
		switch entry.Status {
		case yardaccess.StatusStale:
			fmt.Fprintln(out, "  does not work: the address of this host on the yard's bridge changed; run yard init")
		case yardaccess.StatusChanged:
			fmt.Fprintln(out, "  the line was edited in the yard; revoke it, or add the key again to restore it")
		}
	}
	if list.OtherKeys != 0 {
		fmt.Fprintf(out, "%d other key(s) in the yard's authorized_keys are not managed here.\n", list.OtherKeys)
	}
}

func (prepared *preparedCommand) prepareAccess(ctx context.Context, _ *initBootstrap) error {
	cli, loaded := prepared.CLI, prepared.Loaded
	request, err := grammar.ParseAccess(prepared.Arguments)
	if err != nil {
		return domain.UsageError{Cause: err}
	}
	if loaded.Context.AccessKind == domain.AccessRemote {
		return errors.New("remote access requires an owner-built operation plan")
	}
	if request.Verb == "list" {
		list, err := cli.queryAccess(ctx, loaded)
		if err != nil {
			return err
		}
		prepared.displayOnly = func() { cli.printAccess(list, request.JSON) }
		return nil
	}
	var key yardaccess.Key
	var refusals []error
	if request.Verb == "add" {
		key, err = yardaccess.ParseKey(request.Key)
		refusals = append(refusals, err, yardaccess.CheckLabel(request.Label))
		if loaded.Context.NestedE2EVMs {
			refusals = append(refusals, errors.New("this yard runs the test VM service and admits only its owner's key"))
		}
	} else {
		key.Fingerprint = request.Fingerprint
		refusals = append(refusals, yardaccess.CheckFingerprint(request.Fingerprint))
	}
	var observed accessState
	var change yardaccess.Change
	observe := func(ctx context.Context) error {
		observed, err = cli.observeAccess(ctx, loaded)
		if err != nil {
			return err
		}
		if key.Fingerprint == observed.owner {
			return errors.New("this is the key this host itself uses to enter its yards; it cannot be added or revoked")
		}
		if request.Verb == "add" {
			change = observed.file.With(key, request.Label, observed.source)
		} else {
			change = observed.file.Without(key.Fingerprint, observed.source)
		}
		return nil
	}
	planned := func(ctx context.Context) error {
		if err := observe(ctx); err != nil {
			return err
		}
		if request.Verb == "revoke" && !change.Changed {
			if change.Unmarked {
				return errors.New("this key was not added with access add; remove it from ~/.ssh/authorized_keys in the yard")
			}
			return errors.New("no computer with this fingerprint has access; see access list")
		}
		return nil
	}
	check := planned
	if domain.CollectRefusals(refusals...) != nil {
		check = observe // A malformed fingerprint is not also an unknown one.
	}
	if err := domain.CollectRefusals(append(refusals, check(ctx))...); err != nil {
		return err
	}
	prepared.stepsComplete = true
	prepared.steps = func() []domain.OperationStep {
		return []domain.OperationStep{accessStep(loaded.Context, request, key, observed.source, change)}
	}
	assess := func(context.Context) (domain.ActionID, domain.ActionDelta, error) {
		return domain.ActionID("access." + request.Verb), domain.ActionDelta{Changed: change.Changed}, nil
	}
	prepared.assess = assess
	prepared.refresh = func(ctx context.Context) (domain.ActionID, domain.ActionDelta, error) {
		if err := planned(ctx); err != nil {
			return "", domain.ActionDelta{}, err
		}
		return assess(ctx)
	}
	prepared.execute = func(ctx context.Context, _ *application.Orchestrator, _ io.Writer) (domain.AdapterResult, error) {
		result := domain.AdapterResult{Schema: domain.AdapterProtocolSchema, OperationID: prepared.Plan.OperationID, Status: "ok"}
		_, executor := cli.statusPorts()
		if err := observed.file.Write(ctx, executor, loaded.Context, change); err != nil {
			return result, err
		}
		if err := observe(ctx); err != nil {
			return result, err
		}
		if change.Changed {
			return result, errors.New("the yard's authorized_keys does not hold the change; something in the yard rewrote it")
		}
		return result, nil
	}
	prepared.printResult = func(domain.AdapterResult) {
		if request.Verb == "add" {
			fmt.Fprintf(cli.options.Stdout, "  [ ok ] %s can enter yard %s\n", request.Label, loaded.Context.YardName)
		} else {
			fmt.Fprintf(cli.options.Stdout, "  [ ok ] %s no longer opens yard %s through access\n", key.Fingerprint, loaded.Context.YardName)
		}
	}
	return nil
}

func accessStep(yard domain.Context, request grammar.Access, key yardaccess.Key, source string, change yardaccess.Change) domain.OperationStep {
	step := domain.OperationStep{
		ID: "access." + request.Verb, Target: yard.IncusProject + "/" + yard.YardInstanceName + ":~" + yard.DevUser + "/.ssh/authorized_keys",
		Observed: yardaccess.Describe(change.Marked), Decision: domain.StepApply,
		Preconditions: []string{"the yard is running and its authorized_keys does not change during the write"},
		Verify:        "read the file back and find exactly the planned lines for this key",
	}
	if request.Verb == "add" {
		step.Desired = fmt.Sprintf("%s key %s, label %q, source %s, no agent forwarding", key.Type, key.Fingerprint, request.Label, source)
		step.Consequence = fmt.Sprintf("let the computer with %s key %s into yard %s as %s, labelled %q; only through this host's SSH relay (source %s) and without agent forwarding",
			key.Type, key.Fingerprint, yard.YardName, yard.DevUser, request.Label, source)
		if change.Unmarked {
			step.Consequence += "; another line for this key, not managed here, stays with its own limits"
		}
	} else {
		step.Desired = "no managed line for key " + key.Fingerprint
		step.Consequence = fmt.Sprintf("take access to yard %s from key %s (%s); SSH connections that are already open stay until they close",
			yard.YardName, key.Fingerprint, yardaccess.Describe(change.Marked))
		if change.Unmarked {
			step.Consequence += "; the computer KEEPS access through another line for this key, not managed here: remove it from ~/.ssh/authorized_keys in the yard"
		}
	}
	if !change.Changed {
		step.Decision = domain.StepSkip
	}
	return step
}

// prepareRemoteAccess answers list from the owner and leaves add and revoke to
// the owner's exact plan. An owner without the capability knows no access command.
func (prepared *preparedCommand) prepareRemoteAccess(ctx context.Context, session owners.Session) (bool, error) {
	request, err := grammar.ParseAccess(prepared.Arguments)
	if err != nil {
		return false, domain.UsageError{Cause: err}
	}
	if !slices.Contains(session.Capabilities(), rpc.CapabilityYardAccessV1) {
		return false, errors.New("the owner host's Subyard cannot manage access yet; update Subyard there")
	}
	if request.Verb != "list" {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var list accessList
	if err := session.Call(ctx, rpc.MethodAccessList, prepared.CLI.ensureOperationID(), struct{}{}, &list); err != nil {
		return false, err
	}
	prepared.displayOnly = func() { prepared.CLI.printAccess(list, request.JSON) }
	return true, nil
}
