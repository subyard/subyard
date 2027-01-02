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
	"github.com/Subyard/Subyard/internal/application/setup"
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
	// Omitted counts managed lines beyond those listed.
	Omitted int `json:"omitted,omitempty"`
	// Yards are the yards of the same host let in with --from-yard.
	Yards []yardaccess.YardEntry `json:"yards"`
}

// accessState is one observation of a running yard.
type accessState struct {
	file          yardaccess.File
	source, owner string
	// fault classifies the first failed check for RPC clients.
	fault rpc.ErrorCode
}

// observeAccess reads the yard and reports every reason it cannot be managed.
func (cli *CLI) observeAccess(ctx context.Context, loaded config.Loaded) (accessState, error) {
	var observed accessState
	yard := loaded.Context
	incus, executor := cli.statusPorts()
	var refusals []error
	refuse := func(code rpc.ErrorCode, err error) {
		if err != nil && observed.fault == "" {
			observed.fault = code
		}
		refusals = append(refusals, err)
	}
	native, err := incus.ReconcileState(ctx, yard.IncusProject, yard.YardInstanceName,
		loaded.Environment["SRV_POOL"], loaded.Environment["SRV_VOLUME"], yard.IncusBridge)
	if err != nil {
		refuse(rpc.CodeIncusDisconnected, fmt.Errorf("inspect yard %q: %w", yard.YardName, err))
	} else {
		observed.source, err = yardaccess.Source(yard.YardKind, native.HostBridgeConfig)
		refuse(rpc.CodeSessionYardUnavailable, err)
		switch {
		case !native.InstanceFound:
			refuse(rpc.CodeSessionYardUnavailable, fmt.Errorf("yard %q does not exist; run yard init", yard.YardName))
		case !strings.EqualFold(native.Instance.Status, "running"):
			refuse(rpc.CodeSessionYardUnavailable, fmt.Errorf("yard %q is not running; start it first", yard.YardName))
		default:
			observed.file, err = yardaccess.Read(ctx, executor, yard)
			refuse(rpc.CodeOperationFailed, err)
		}
	}
	owner, ok := sshidentity.CanonicalPublicKey(yard.Paths.DataHome)
	if key, err := yardaccess.ParseKey(owner); ok && err == nil {
		observed.owner = key.Fingerprint
	} else {
		refuse(rpc.CodeSessionSshUnavailable, errors.New("this host's own SSH key for its yards is missing or damaged; run yard init"))
	}
	return observed, domain.CollectRefusals(refusals...)
}

func (cli *CLI) queryAccess(ctx context.Context, loaded config.Loaded) (accessList, rpc.ErrorCode, error) {
	observed, err := cli.observeAccess(ctx, loaded)
	if err != nil {
		return accessList{}, observed.fault, err
	}
	computers, omitted, others := observed.file.Entries(observed.source, observed.owner)
	yards, err := cli.yardAccess(ctx, loaded, observed.file)
	if err != nil {
		return accessList{}, rpc.CodeOperationFailed, err
	}
	return accessList{SchemaVersion: 1, Yard: loaded.Context.YardName, Source: observed.source,
		Computers: computers, OtherKeys: others, Omitted: omitted, Yards: yards}, "", nil
}

func (handler *rpcHandler) accessList(ctx context.Context) (accessList, error) {
	query, err := handler.currentOwnerQuery()
	if err != nil {
		return accessList{}, err
	}
	list, fault, err := query.cli.queryAccess(ctx, query.loaded)
	if err != nil {
		return accessList{}, &rpc.Error{Code: fault, Message: err.Error()}
	}
	return list, nil
}

func (cli *CLI) printAccess(list accessList, machine bool) {
	if machine {
		_ = json.NewEncoder(cli.options.Stdout).Encode(list)
		return
	}
	out := cli.options.Stdout
	if len(list.Computers)+len(list.Yards) == 0 {
		fmt.Fprintf(out, "No computer was let into yard %s with %s access add.\n", list.Yard, cli.options.Program)
	}
	for _, entry := range list.Computers {
		fmt.Fprintf(out, "%-24s %-8s %s %s\n", entry.Label, entry.Status, entry.Fingerprint, entry.Type)
		switch entry.Status {
		case yardaccess.StatusStale:
			fmt.Fprintln(out, "  does not work: the address of this host on the yard's bridge changed; run yard init")
		case yardaccess.StatusChanged:
			fmt.Fprintln(out, "  the line was edited in the yard; revoke it, or add the key again to restore it")
		}
	}
	for _, entry := range list.Yards {
		// Another name than a yard's comes from the guest: it must not reach a
		// command that somebody pastes, and no yard of that name can be revoked.
		if !domain.SafeName(entry.Yard) {
			fmt.Fprintf(out, "%-24q %-8s %s %s\n", entry.Yard, entry.Status, entry.Fingerprint, entry.Type)
			fmt.Fprintln(out, "  the line names no yard; delete it from ~/.ssh/authorized_keys in the yard")
			continue
		}
		fmt.Fprintf(out, "%-24s %-8s %s %s from yard %s\n", entry.Yard, entry.Status, entry.Fingerprint, entry.Type, entry.Yard)
		again := fmt.Sprintf("%s -Y %s access add --from-yard %s", cli.options.Program, list.Yard, entry.Yard)
		switch entry.Status {
		case yardaccess.StatusStale:
			fmt.Fprintf(out, "  does not work: that yard is gone, or its address or network pair changed; repeat %s, or revoke it\n", again)
		case yardaccess.StatusChanged:
			fmt.Fprintf(out, "  the line was edited in the yard; revoke it, or restore it with %s\n", again)
		}
	}
	if list.Omitted != 0 {
		fmt.Fprintf(out, "%d more line(s) are not shown.\n", list.Omitted)
	}
	if list.OtherKeys != 0 {
		fmt.Fprintf(out, "%d other key(s) in the yard's authorized_keys are not managed here.\n", list.OtherKeys)
	}
}

func (prepared *preparedCommand) prepareAccess(ctx context.Context, _ *setup.Draft) error {
	cli, loaded := prepared.CLI, prepared.Loaded
	request, err := grammar.ParseAccess(prepared.Arguments)
	if err != nil {
		return domain.UsageError{Cause: err}
	}
	if request.Verb == "list" {
		list, _, err := cli.queryAccess(ctx, loaded)
		if err != nil {
			return err
		}
		prepared.displayOnly = func() { cli.printAccess(list, request.JSON) }
		return nil
	}
	if request.FromYard != "" {
		return prepared.prepareYardAccess(ctx, request)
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
			return errors.New("no computer with this fingerprint was let in with access add; see access list")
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
		if change.Unmarked {
			fmt.Fprintf(cli.options.Stdout, "  [warn] %s\n", unmanagedAccess[request.Verb])
		}
	}
	return nil
}

// unmanagedAccess is what a line added by hand for the same key means. The
// terminal shows it in the plan's desired state and, with --yes too, in the result.
var unmanagedAccess = map[string]string{
	"add":    "a line added by hand also admits this key, with its own limits",
	"revoke": "the computer KEEPS access through a line added by hand in ~/.ssh/authorized_keys in the yard",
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
		step.Consequence = fmt.Sprintf("let the computer with %s key %s into yard %s as %s, labelled %q, through this host's SSH relay (source %s) and without agent forwarding",
			key.Type, key.Fingerprint, yard.YardName, yard.DevUser, request.Label, source)
	} else {
		// Without a marked line there is no plan.
		if len(change.Marked) != 0 {
			key.Type = change.Marked[0].Type
		}
		step.Desired = fmt.Sprintf("no managed line for %s key %s", key.Type, key.Fingerprint)
		step.Consequence = fmt.Sprintf("take access to yard %s from %s key %s, labelled %s; SSH connections that are already open stay until they close",
			yard.YardName, key.Type, key.Fingerprint, yardaccess.Labels(change.Marked))
	}
	if change.Unmarked {
		step.Desired += "; " + unmanagedAccess[request.Verb]
		step.Consequence += "; " + unmanagedAccess[request.Verb]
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
	if request.FromYard != "" && !slices.Contains(session.Capabilities(), rpc.CapabilityYardAccessFromYardV1) {
		return false, errors.New("the owner host's Subyard cannot let one of its yards into another yet; update Subyard there")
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
	// Text from another owner is untrusted; the yard has a local name here.
	list.Yard, list.Source = prepared.Loaded.Context.YardName, yardaccess.Printable(list.Source)
	for index, entry := range list.Computers {
		list.Computers[index] = yardaccess.Entry{Fingerprint: yardaccess.Printable(entry.Fingerprint), Type: yardaccess.Printable(entry.Type),
			Label: yardaccess.Printable(entry.Label), Source: yardaccess.Printable(entry.Source), Status: yardaccess.Printable(entry.Status)}
	}
	if list.Yards == nil {
		list.Yards = []yardaccess.YardEntry{} // An older owner sends none.
	}
	for index, entry := range list.Yards {
		list.Yards[index] = yardaccess.YardEntry{Yard: yardaccess.Printable(entry.Yard), Fingerprint: yardaccess.Printable(entry.Fingerprint),
			Type: yardaccess.Printable(entry.Type), Source: yardaccess.Printable(entry.Source), Status: yardaccess.Printable(entry.Status)}
	}
	prepared.displayOnly = func() { prepared.CLI.printAccess(list, request.JSON) }
	return true, nil
}
