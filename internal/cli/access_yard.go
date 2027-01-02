package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/yardaccess"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

const (
	// accessPairKey, with the source yard's ID, marks on the target's Incus
	// project that access add created the pair, so a revoke may remove it. The
	// pair and the project both outlive a recreated instance, and teardown
	// removes both.
	accessPairKey = "user.subyard.access_pair."
	// yardLoginLimit covers the boot of a VM yard that the pair restarted.
	yardLoginLimit = 3 * time.Minute
)

// yardGrant is the access of the agents of one local yard to another one.
type yardGrant struct {
	cli      *CLI
	to, from config.Loaded
	fromName string
	// fromID is empty when the source yard is not registered here any more.
	toID, fromID string
	names        map[string]string // yard names by stable ID
	service      *yardnetwork.Service
	yards        []yardnetwork.Yard
	// left are what a revoke cannot take back now, failed whether an error is a
	// reason for it and not only a source yard that is stopped or gone.
	left         []string
	failed       bool
	unregistered bool // no yard here has the source's name
	yardGrantState
}

// yardGrantState is one observation of both yards and the network policy.
type yardGrantState struct {
	toPower, fromPower yardPower
	policy             yardnetwork.Policy
	policyUnknown      bool
	pairOrigin         string // what admits the connection already
	change             yardnetwork.Change
	network            *yardnetwork.Plan // nil without network work
	marked, unmark     bool
	strayPair          string // the ID of a yard that is not registered, but has a marked pair
	fromIP, toIP       string
	key                yardaccess.Key
	keyFound           bool
	file               yardaccess.File
	fileUnread         bool // a revoke could not read it and does the rest
	lines              yardaccess.YardChange
	hostKey            yardaccess.Key
	client             yardaccess.Client
	targets            []yardaccess.Target
}

type yardPower struct {
	running bool
	// pending is a yard that an interrupted network change left stopped.
	pending bool
}

func (grant *yardGrant) pair() yardnetwork.Pair {
	return yardnetwork.Pair{From: grant.fromName, To: grant.to.Context.YardName, Protocol: "tcp", Port: 22}
}

// owns reports whether a line of the target admits the source yard: by its ID,
// or by the name it had when its ID belongs to no yard here.
func (grant *yardGrant) owns(entry yardaccess.YardEntry) bool {
	if entry.ID != "" && entry.ID == grant.fromID {
		return true
	}
	return entry.Yard == grant.fromName && grant.names[entry.ID] == ""
}

// resolve finds both yards and the network policy. Access is added only with
// everything known; a revoke goes on and says what it must leave.
func (grant *yardGrant) resolve(selector string, revoke bool) error {
	cli, home := grant.cli, grant.to.Context.Paths.ConfigHome
	var refusals []error
	parsed, err := domain.ParseYardSelector(selector)
	if err != nil {
		return domain.UsageError{Cause: err}
	}
	grant.fromName = parsed.YardName
	otherHost := false
	if parsed.HostID != "" {
		hostID, _, err := configsync.ResolveHostID(home, grant.to.Environment)
		if otherHost = err != nil || parsed.HostID != hostID; otherHost && err == nil {
			err = anotherHost(selector)
		}
		refusals = append(refusals, err)
	}
	ids, _, idErr := config.ReportYardIDs(home)
	grant.names = map[string]string{}
	for name, id := range ids {
		grant.names[id] = name
	}
	if grant.toID = ids[grant.to.Context.YardName]; grant.toID == "" {
		refusals = append(refusals, idErr, missingYardID(grant.to.Context.YardName))
	}
	if grant.fromName == grant.to.Context.YardName && !otherHost {
		refusals = append(refusals, errors.New("a yard cannot be let into itself; name another yard of this host"))
	}
	if !otherHost {
		grant.from, err = cli.loadInventoryLoaded(grant.fromName, grant.to)
	}
	switch {
	case otherHost:
	case errors.Is(err, config.ErrUnknownYard):
		grant.unregistered, err = true, fmt.Errorf("yard %s is not registered on this host", grant.fromName)
	case err != nil:
		grant.failed, err = true, fmt.Errorf("read yard %s: %w", grant.fromName, err)
	case grant.from.Context.AccessKind != domain.AccessLocal:
		refusals, err = append(refusals, anotherHost(grant.fromName)), nil
		grant.from = config.Loaded{}
	default:
		if grant.fromID = ids[grant.fromName]; grant.fromID == "" {
			grant.failed, err = true, missingYardID(grant.fromName)
		}
	}
	if err != nil {
		grant.from = config.Loaded{}
		refusals = append(refusals, grant.orLeave(revoke, err, "its key and alias for this yard, if it still exists, stay there"))
	}
	contexts, err := cli.powerYardContexts(grant.to)
	if err == nil {
		if grant.service = cli.networkService(contexts); grant.service == nil {
			err = errNoNetworkPolicy
		}
	}
	if err != nil {
		grant.service, grant.failed = nil, true
		refusals = append(refusals, grant.orLeave(revoke, err, "a pair that access add created stays; see yard network status"))
		return domain.CollectRefusals(refusals...)
	}
	if grant.service.ApplyEgressAsRoot == nil {
		grant.service.ApplyEgressAsRoot = cli.applyEgressAsRoot
	}
	cli.declarationSources(grant.service, contexts)
	grant.yards = networkYards(contexts)
	return domain.CollectRefusals(refusals...)
}

func anotherHost(yard string) error {
	return fmt.Errorf("yard %s is on another host; --from-yard takes a yard of the host that has both", yard)
}

func missingYardID(name string) error {
	return fmt.Errorf("yard %s has no stable ID; run yard -Y %s init", name, name)
}

// orLeave is the error for an add; a revoke records what stays instead.
func (grant *yardGrant) orLeave(revoke bool, err error, stays string) error {
	if !revoke || err == nil {
		return err
	}
	text := strings.Join(strings.Fields(err.Error()), " ")
	if len(text) > 160 {
		end := 160
		for !utf8.RuneStart(text[end]) {
			end--
		}
		text = text[:end] + "..."
	}
	if text += "; " + stays; !slices.Contains(grant.left, text) {
		grant.left = append(grant.left, text)
	}
	return nil
}

func (grant *yardGrant) power(ctx context.Context, yard domain.Context, policy yardnetwork.Policy) (yardPower, error) {
	incus, _ := grant.cli.statusPorts()
	instance, err := incus.Instance(ctx, yard.IncusProject, yard.YardInstanceName)
	if errors.Is(err, ports.ErrInstanceNotFound) {
		return yardPower{}, fmt.Errorf("yard %s does not exist; run yard -Y %s init", yard.YardName, yard.YardName)
	}
	if err != nil {
		return yardPower{}, fmt.Errorf("inspect yard %s: %w", yard.YardName, err)
	}
	power := yardPower{running: strings.EqualFold(instance.Status, "running")}
	power.pending = !power.running && slices.Contains(policy.PendingStart, yard.YardName)
	if !power.running && !power.pending {
		return power, fmt.Errorf("yard %s is not running; start it first: yard -Y %s start", yard.YardName, yard.YardName)
	}
	return power, nil
}

// readMark reads whether an earlier add created the pair.
func (grant *yardGrant) readMark(ctx context.Context) error {
	incus, _ := grant.cli.statusPorts()
	to := grant.to.Context
	state, err := incus.ReconcileState(ctx, to.IncusProject, to.YardInstanceName,
		grant.to.Environment["SRV_POOL"], grant.to.Environment["SRV_VOLUME"], to.IncusBridge)
	if err != nil {
		return fmt.Errorf("inspect yard %s: %w", to.YardName, err)
	}
	grant.marked = grant.fromID != "" && state.ProjectConfig[accessPairKey+grant.fromID] != ""
	for key := range state.ProjectConfig {
		id, marked := strings.CutPrefix(key, accessPairKey)
		pair := yardnetwork.Pair{From: id, To: to.YardName, Protocol: "tcp", Port: 22}
		if marked && domain.YardIDShape(id) && grant.names[id] == "" && slices.Contains(grant.policy.Pairs, pair) {
			grant.strayPair = max(grant.strayPair, id)
		}
	}
	return nil
}

// mark records or, with an empty value, forgets that an add created the pair.
func (grant *yardGrant) mark(ctx context.Context, value string) error {
	incus, _ := grant.cli.statusPorts()
	writer, ok := incus.(ports.ProjectConfigWriter)
	if !ok {
		return errors.New("Incus project config writer is unavailable")
	}
	return writer.SetProjectConfig(ctx, grant.to.Context.IncusProject, map[string]string{accessPairKey + grant.fromID: value})
}

// admission names what lets the source yard connect to the target's SSH port.
func admission(policy yardnetwork.Policy, want yardnetwork.Pair) string {
	if all := admissions(policy, want); len(all) != 0 {
		return all[0]
	}
	return ""
}

func admissions(policy yardnetwork.Policy, want yardnetwork.Pair) []string {
	var found []string
	if slices.Contains(policy.Peers(want.To), want.From) {
		found = append(found, "link")
	}
	for _, pair := range policy.Pairs {
		if profile := pair.Profile; pair.From == want.From && pair.To == want.To && pair.Protocol == want.Protocol && pair.Port == want.Port {
			if profile != "" {
				found = append(found, "pair of profile "+profile)
			} else {
				found = append(found, "pair")
			}
		}
	}
	return found
}

func converging(policy yardnetwork.Policy) bool {
	return policy.Revision != policy.AppliedRevision || len(policy.PendingStart) != 0
}

func (grant *yardGrant) readPolicy(ctx context.Context) error {
	grant.policyUnknown = true
	if grant.service == nil {
		return nil
	}
	stored, err := grant.service.Host.ReadPolicy(ctx)
	if err != nil {
		return fmt.Errorf("read the network policy: %w", err)
	}
	grant.policy, grant.policyUnknown = stored.Policy, false
	return nil
}

func (grant *yardGrant) readGuests(ctx context.Context) error {
	_, executor := grant.cli.statusPorts()
	var refusals []error
	if grant.toPower.running {
		var fileErr, hostErr error
		grant.file, fileErr = yardaccess.Read(ctx, executor, grant.to.Context)
		grant.hostKey, hostErr = yardaccess.ReadHostKey(ctx, executor, grant.to.Context)
		refusals = append(refusals, fileErr, hostErr)
	}
	if grant.fromPower.running {
		refusals = append(refusals, grant.readSource(ctx))
	}
	return domain.CollectRefusals(refusals...)
}

func (grant *yardGrant) readSource(ctx context.Context) error {
	_, executor := grant.cli.statusPorts()
	var keyErr, clientErr error
	grant.key, grant.keyFound, keyErr = yardaccess.ReadYardKey(ctx, executor, grant.from.Context, grant.toID)
	grant.client, clientErr = yardaccess.ReadClient(ctx, executor, grant.from.Context)
	return domain.CollectRefusals(keyErr, clientErr)
}

// observeAdd reads both yards and the policy and reports every reason that
// the source yard cannot be let in.
func (grant *yardGrant) observeAdd(ctx context.Context) error {
	grant.yardGrantState = yardGrantState{}
	to, from := grant.to.Context, grant.from.Context
	policyErr := grant.readPolicy(ctx)
	refusals := []error{policyErr, yardaccess.CheckAlias(to.SSHHost)}
	if to.NestedE2EVMs {
		refusals = append(refusals, errors.New("this yard runs the test VM service and admits only its owner's key"))
	}
	for _, loaded := range []config.Loaded{grant.to, grant.from} {
		if loaded.Environment["ALLOWS_HOST_ACCESS"] == "false" {
			refusals = append(refusals, fmt.Errorf("the role of yard %s excludes access between yards", loaded.Context.YardName))
		}
	}
	var err error
	grant.toPower, err = grant.power(ctx, to, grant.policy)
	refusals = append(refusals, err)
	known := from.YardName != "" && from.YardName != to.YardName
	if known {
		grant.fromPower, err = grant.power(ctx, from, grant.policy)
		refusals = append(refusals, err)
	}
	refusals = append(refusals, grant.readGuests(ctx))
	if policyErr == nil && grant.service != nil {
		isolation := grant.checkIsolation()
		if refusals = append(refusals, isolation); isolation == nil && known {
			refusals = append(refusals, grant.observePair(ctx))
		}
	}
	refusals = append(refusals, grant.readMark(ctx), grant.chooseTargets())
	if err := domain.CollectRefusals(refusals...); err != nil {
		return err
	}
	if grant.keyFound {
		grant.lines = grant.file.WithYard(grant.fromID, grant.fromName, grant.fromIP, grant.key, grant.owns)
	} else {
		grant.lines = grant.file.WithoutYard(grant.owns, "")
		grant.lines.Changed = true
	}
	return nil
}

func (grant *yardGrant) address(name string) string {
	for _, binding := range grant.policy.Bindings {
		if binding.Yard.Name == name {
			return binding.IPv4
		}
	}
	return ""
}

func (grant *yardGrant) checkIsolation() error {
	name := grant.to.Context.YardName
	if !grant.policy.Isolation {
		return fmt.Errorf("yard isolation is off, so yard %s could connect to other yards; switch it on with yard network isolation on, which restarts running yards", name)
	}
	if !grant.policy.AppliedIsolation {
		return fmt.Errorf("yard isolation is not applied yet, so yard %s could connect to other yards; run yard network reconcile", name)
	}
	return nil
}

func (grant *yardGrant) observePair(ctx context.Context) error {
	to, from := grant.to.Context.YardName, grant.fromName
	var refusals []error
	grant.toIP, grant.fromIP = grant.address(to), grant.address(from)
	for name, address := range map[string]string{to: grant.toIP, from: grant.fromIP} {
		if address == "" {
			refusals = append(refusals, fmt.Errorf("yard %s has no fixed network address; run yard -Y %s init", name, name))
		}
	}
	if err := domain.CollectRefusals(refusals...); err != nil {
		return err
	}
	plan, err := grant.service.Prepare(ctx, grant.yards, yardnetwork.Change{})
	if err != nil {
		return err
	}
	want := grant.pair()
	grant.pairOrigin = admission(plan.Policy, want)
	if grant.pairOrigin == "" {
		grant.change.Pair = &want
		if plan, err = grant.service.Prepare(ctx, grant.yards, grant.change); err != nil {
			return err
		}
	}
	saved := admission(grant.policy, want) != ""
	if saved && !updates(plan, to) && !converging(grant.policy) {
		return nil
	}
	grant.network = &plan
	return grant.egressRefusal(plan)
}

// updates reports whether the plan changes the yard, which restarts it.
func updates(plan yardnetwork.Plan, yard string) bool {
	return slices.ContainsFunc(plan.Updates, func(update yardnetwork.Update) bool { return update.Yard.Name == yard })
}

// egressRefusal keeps a change that needs root on the host out of this command.
func (grant *yardGrant) egressRefusal(plan yardnetwork.Plan) error {
	if grant.service.Egress == nil || !egressApplyNeeded("link", grant.service.EgressDrift(plan.FinalPolicy(), plan.Snapshot.Networks)) {
		return nil
	}
	return errors.New("the host egress rules do not match the network policy; run yard network reconcile")
}

// chooseTargets plans the yards in the source's client configuration: the new
// one and those that this host still has.
func (grant *yardGrant) chooseTargets() error {
	grant.targets = nil
	var refusal error
	for _, target := range grant.client.Targets {
		if target.ID == grant.toID || grant.names[target.ID] == "" {
			continue
		}
		if target.Alias == grant.to.Context.SSHHost {
			refusal = fmt.Errorf("yard %s already uses the SSH alias %s in yard %s; give one of them another SSH_HOST",
				grant.names[target.ID], target.Alias, grant.fromName)
		}
		grant.targets = append(grant.targets, target)
	}
	if grant.hostKey.Type == "" || grant.toIP == "" {
		return refusal
	}
	target := yardaccess.Target{ID: grant.toID, Alias: grant.to.Context.SSHHost, Address: grant.toIP, User: grant.to.Context.DevUser, HostKey: grant.hostKey}
	grant.targets = append(grant.targets, target)
	return domain.CollectRefusals(refusal, target.Check())
}

func (grant *yardGrant) addChanged() (line, alias bool) {
	return grant.lines.Changed || !grant.toPower.running,
		!grant.client.Holds(grant.targets) || !grant.fromPower.running || !grant.toPower.running
}

func (grant *yardGrant) addSteps(approved *yardnetwork.Plan) []domain.OperationStep {
	to, from := grant.to.Context, grant.from.Context
	line, alias := grant.addChanged()
	decide := func(changed bool, yards ...yardPower) domain.StepDecision {
		switch {
		case slices.ContainsFunc(yards, func(yard yardPower) bool { return !yard.running }):
			return domain.StepConditional
		case changed:
			return domain.StepApply
		}
		return domain.StepSkip
	}
	observed := func(text string, yards ...yardPower) string {
		if decide(false, yards...) == domain.StepConditional {
			return "unknown until the yard runs again"
		}
		return text
	}
	pair := fmt.Sprintf("%s -> %s tcp/22", grant.fromName, to.YardName)
	desired := "pair " + pair + " saved and applied"
	if grant.change.Pair == nil {
		desired = "the existing " + grant.pairOrigin + " for " + pair + " stays and is not claimed"
		if grant.marked {
			desired = "the pair " + pair + " of an earlier access add stays"
		}
	}
	consequence := ""
	if grant.change.Pair != nil {
		desired += ", which restarts yard " + to.YardName
		consequence = fmt.Sprintf("open TCP port 22 of yard %s to yard %s, but nothing in the other direction; this restarts yard %s, so its connections close and its services stop for that time", to.YardName, grant.fromName, to.YardName)
	}
	if grant.pairOrigin == "link" {
		desired += "; the link also lets yard " + to.YardName + " connect to yard " + grant.fromName
	}
	steps := grant.networkSteps(approved, desired, consequence)
	key := "new ed25519 key pair; the private key never leaves yard " + grant.fromName
	keyObserved := "no usable key"
	if grant.keyFound {
		key, keyObserved = "the existing key pair", grant.key.Fingerprint
	}
	hostKey := "read through Incus after the start"
	if grant.hostKey.Type != "" {
		hostKey = grant.hostKey.Fingerprint
	}
	aliasObserved := "no alias for this yard"
	if slices.ContainsFunc(grant.client.Targets, func(target yardaccess.Target) bool { return target.ID == grant.toID }) {
		aliasObserved = "another or incomplete alias for this yard"
	}
	if !alias {
		aliasObserved = "current"
	}
	aliasDesired := fmt.Sprintf("Host %s at %s as %s, host key %s, strict checking, no agent", to.SSHHost, grant.toIP, to.DevUser, hostKey)
	lineDesired := fmt.Sprintf("one line for yard %s from %s, without agent, port and X11 forwarding", grant.fromName, grant.fromIP)
	lineConsequence := fmt.Sprintf("let every process of %s in yard %s into yard %s as %s", from.DevUser, grant.fromName, to.YardName, to.DevUser)
	if grant.lines.Unmarked {
		lineDesired += "; " + unmanagedAccess["add"]
		lineConsequence += "; " + unmanagedAccess["add"]
	}
	login := domain.StepSkip
	if grant.network != nil || !grant.keyFound || line || alias {
		login = domain.StepConditional
	}
	return append(steps,
		domain.OperationStep{ID: "access.key", Target: yardPath(from, "~"+from.DevUser+"/.ssh/"+yardaccess.YardKey(grant.toID)),
			Observed: observed(keyObserved, grant.fromPower), Desired: key, Decision: decide(!grant.keyFound, grant.fromPower),
			Verify: "read the public key back", Consequence: fmt.Sprintf("create an SSH key in yard %s that every process of its account %s can use", grant.fromName, from.DevUser)},
		domain.OperationStep{ID: "access.add", Target: yardPath(to, "~"+to.DevUser+"/.ssh/authorized_keys"), DependsOn: []string{"access.key"},
			Observed: observed(describeYards(grant.lines.Yards), grant.toPower), Desired: lineDesired, Decision: decide(line, grant.toPower),
			Verify: "read the file back and find exactly this line", Consequence: lineConsequence},
		domain.OperationStep{ID: "access.alias", Target: yardPath(from, yardaccess.ClientConfig), DependsOn: []string{"access.key"},
			Observed: observed(aliasObserved, grant.fromPower, grant.toPower), Desired: aliasDesired, Decision: decide(alias, grant.fromPower, grant.toPower),
			Verify: "read both files back", Consequence: fmt.Sprintf("make ssh %s work in yard %s", to.SSHHost, grant.fromName)},
		domain.OperationStep{ID: "access.login", Target: yardPath(from, "ssh "+to.SSHHost), DependsOn: []string{"network.policy", "access.add", "access.alias"},
			Observed: "not tried", Desired: "the login works", Decision: login, Verify: "log in from yard " + grant.fromName + " with the alias"})
}

func yardPath(yard domain.Context, path string) string {
	return yard.IncusProject + "/" + yard.YardInstanceName + ":" + path
}

func describeYards(entries []yardaccess.YardEntry) string {
	if len(entries) == 0 {
		return "no line for this yard"
	}
	first := entries[0]
	text := fmt.Sprintf("yard %q, %s, key %s", first.Yard, first.Status, first.Fingerprint)
	if first.Source != "" {
		text += ", source " + first.Source
	}
	if len(entries) > 1 {
		text += fmt.Sprintf("; and %d more", len(entries)-1)
	}
	return text
}

// networkSteps are the planner's steps with the pair named in the first one.
func (grant *yardGrant) networkSteps(approved *yardnetwork.Plan, desired, consequence string) []domain.OperationStep {
	if approved == nil {
		step := domain.OperationStep{ID: "network.policy", Target: "owner host registered yard network policy",
			Observed: desired, Desired: desired, Decision: domain.StepSkip, Verify: "none"}
		if grant.unmark {
			step.Observed, step.Desired = "a mark of an earlier access add whose pair is gone", "no mark; no yard restarts"
			step.Decision, step.Verify = domain.StepApply, "read the mark back"
			step.Consequence = "forget that access add created a pair that is gone"
		}
		return []domain.OperationStep{step}
	}
	steps := approved.OperationSteps(*grant.network)
	steps[0].Desired = desired + "; policy " + steps[0].Desired
	if consequence != "" {
		steps[0].Consequence = consequence
	}
	return steps
}

// replan repeats the approved network plan after the mark of the pair changed
// the project, which the plan binds.
func (grant *yardGrant) replan(ctx context.Context) (yardnetwork.Plan, error) {
	fresh, err := grant.service.Prepare(ctx, grant.yards, grant.change)
	if err != nil {
		return fresh, err
	}
	approved, key := *grant.network, accessPairKey+grant.fromID
	approved.Snapshot.Yards = slices.Clone(approved.Snapshot.Yards)
	for index := range approved.Snapshot.Yards {
		before := &approved.Snapshot.Yards[index]
		for _, after := range fresh.Snapshot.Yards {
			if value := after.ProjectConfig[key]; before.Yard == after.Yard && before.ProjectConfig[key] != value {
				before.ProjectConfig = maps.Clone(before.ProjectConfig)
				before.ProjectConfig[key], before.ProjectETag = value, after.ProjectETag
			}
		}
	}
	return fresh, yardnetwork.CheckApproved(approved, fresh)
}

func (grant *yardGrant) applyNetwork(ctx context.Context, diagnostics io.Writer) error {
	plan, err := grant.replan(ctx)
	if err != nil {
		return err
	}
	if plan.StartsWeightedVM() {
		if err := grant.cli.prepareSudoPrivileges(ctx, diagnostics, grant.cli.effectiveUID(), "access"); err != nil {
			return err
		}
	}
	return grant.service.Apply(ctx, plan)
}

func (grant *yardGrant) waitGuests(ctx context.Context, yards ...domain.Context) error {
	_, executor := grant.cli.statusPorts()
	for _, yard := range yards {
		if err := yardaccess.WaitGuest(ctx, executor, yard, yardLoginLimit); err != nil {
			return err
		}
	}
	return nil
}

// add applies the plan. Each step leaves a state that a repeated command
// completes: the mark stands before the pair, and the alias comes last.
func (grant *yardGrant) add(ctx context.Context, diagnostics io.Writer) error {
	to, from := grant.to.Context, grant.from.Context
	_, executor := grant.cli.statusPorts()
	if grant.network != nil {
		if grant.change.Pair != nil {
			if err := grant.mark(ctx, "true"); err != nil {
				return err
			}
		}
		if err := grant.applyNetwork(ctx, diagnostics); err != nil {
			return err
		}
		if err := grant.waitGuests(ctx, to, from); err != nil {
			return err
		}
		confirmed := grant.hostKey
		if err := grant.observeAdd(ctx); err != nil {
			return err
		}
		if confirmed.Type != "" && confirmed != grant.hostKey {
			return fmt.Errorf("%w: the SSH host key of yard %s changed", domain.ErrPlanStale, to.YardName)
		}
	}
	if !grant.keyFound {
		key, err := yardaccess.CreateYardKey(ctx, executor, from, grant.toID)
		if err != nil {
			return err
		}
		grant.lines = grant.file.WithYard(grant.fromID, grant.fromName, grant.fromIP, key, grant.owns)
	}
	if err := grant.file.Write(ctx, executor, to, grant.lines.Change); err != nil {
		return err
	}
	if err := grant.client.Write(ctx, executor, from, grant.targets); err != nil {
		return err
	}
	if err := grant.observeAdd(ctx); err != nil {
		return err
	}
	if line, alias := grant.addChanged(); grant.network != nil || !grant.keyFound || line || alias {
		return errors.New("the yards do not hold the change; something rewrote it")
	}
	if err := yardaccess.Login(ctx, executor, from, to.SSHHost, yardLoginLimit); err != nil {
		return fmt.Errorf("access is set up, but the login does not work: %w", err)
	}
	return nil
}

// observeRevoke reads what an earlier add left. Only the target must run; what
// cannot be read or removed elsewhere is recorded as left.
func (grant *yardGrant) observeRevoke(ctx context.Context) error {
	left := grant.left
	grant.yardGrantState = yardGrantState{}
	policyErr := grant.readPolicy(ctx)
	if policyErr != nil {
		grant.failed = true
		_ = grant.orLeave(true, policyErr, "a pair that access add created stays; see yard network status")
	}
	to := grant.to.Context
	var err error
	if grant.toPower, err = grant.power(ctx, to, grant.policy); err != nil {
		return err
	}
	_, executor := grant.cli.statusPorts()
	if grant.toPower.running {
		if grant.file, err = yardaccess.Read(ctx, executor, to); err != nil {
			grant.fileUnread, grant.failed = true, true
			_ = grant.orLeave(true, err, "a line for yard "+grant.fromName+" stays; repeat the revoke after that is repaired")
		}
	}
	if lines := grant.file.WithoutYard(grant.owns, "").Yards; grant.fromID == "" && len(lines) != 0 {
		grant.fromID = lines[0].ID
	}
	if grant.from.Context.YardName != "" {
		stays := "its key and alias for yard " + to.YardName + ", if any, stay there; repeat the revoke when it runs"
		grant.fromPower, err = grant.power(ctx, grant.from.Context, grant.policy)
		switch {
		case grant.fromPower.running:
			err = grant.readSource(ctx)
			grant.failed = grant.failed || err != nil
		case grant.fromPower.pending:
			err = fmt.Errorf("yard %s is stopped by an unfinished network change", grant.fromName)
		case errors.Unwrap(err) != nil: // not merely stopped or gone
			grant.failed = true
		}
		if err != nil {
			grant.fromPower = yardPower{}
			grant.client, grant.keyFound = yardaccess.Client{}, false
			_ = grant.orLeave(true, err, stays)
		}
	}
	grant.lines = grant.file.WithoutYard(grant.owns, grant.key.Fingerprint)
	for _, target := range grant.client.Targets {
		if target.ID != grant.toID {
			grant.targets = append(grant.targets, target)
		}
	}
	if err := grant.readMark(ctx); err != nil {
		return err
	}
	if grant.marked && policyErr == nil && grant.service != nil {
		if err := grant.observeUnpair(ctx); err != nil {
			grant.failed = true
			_ = grant.orLeave(true, err, unpairedText(grant.fromName, to.YardName, grant.unregistered))
		}
	}
	if !grant.toPower.running && grant.network == nil {
		return fmt.Errorf("yard %s is stopped by an unfinished network change; run yard network reconcile", to.YardName)
	}
	if len(grant.lines.Yards) == 0 && !grant.aliasLeft() && !grant.unmark {
		if grant.failed {
			return fmt.Errorf("nothing more can be taken back now: %w", domain.CollectOrderedRefusals(grant.remains(grant.finalPolicy())...))
		}
		if grant.unregistered && grant.strayPair != "" {
			return fmt.Errorf("no line in yard %s names yard %s, but the pair %s -> %s tcp/22 of an earlier access add stays; if that is yard %s, %s",
				to.YardName, grant.fromName, grant.strayPair, to.YardName, grant.fromName, registerAgain(grant.fromName))
		}
		grant.left = left
		return fmt.Errorf("yard %s was not let into yard %s with access add; see yard -Y %s access list", grant.fromName, to.YardName, to.YardName)
	}
	return nil
}

// registerAgain is the way to a pair of an instance without a registration,
// which the network planner does not change: yard migrate gives a registered
// yard its ID back.
func registerAgain(name string) string {
	return "put yards/" + name + "/config.env back in the Subyard configuration directory, run yard migrate and repeat the revoke"
}

// unpairedText says that the pair stays and how to get rid of it.
func unpairedText(from, to string, unregistered bool) string {
	repair := "repeat the revoke after that is repaired"
	if unregistered {
		repair = registerAgain(from)
	}
	return "the pair " + from + " -> " + to + " tcp/22 stays; " + repair
}

func (grant *yardGrant) observeUnpair(ctx context.Context) error {
	pair := grant.pair()
	// The policy names a yard without a registration by its ID.
	if !slices.Contains(grant.policy.Pairs, pair) && grant.from.Context.YardName == "" {
		pair.From = grant.fromID
	}
	if slices.Contains(grant.policy.Pairs, pair) {
		grant.change.Unpair = &pair
	} else if !converging(grant.policy) {
		grant.unmark = true
		return nil
	}
	plan, err := grant.service.Prepare(ctx, grant.yards, grant.change)
	if err == nil {
		err = grant.egressRefusal(plan)
	}
	if err != nil {
		return err
	}
	grant.network, grant.unmark = &plan, true
	return nil
}

// aliasLeft reports whether the source yard still has its part of the access.
func (grant *yardGrant) aliasLeft() bool {
	return grant.fromPower.running && (grant.keyFound || len(grant.targets) != len(grant.client.Targets))
}

// finalPolicy is the applied network policy after the planned revoke.
func (grant *yardGrant) finalPolicy() yardnetwork.Policy {
	if grant.network == nil {
		return grant.policy
	}
	return grant.network.FinalPolicy()
}

// openPort says why the policy lets the source yard connect to the target's
// SSH port, and with which commands the operator closes it. Whoever was logged
// in to the target may have left any other way in, so only a closed port
// proves that the source yard is locked out.
func (grant *yardGrant) openPort(policy yardnetwork.Policy) (reasons, commands []string) {
	if grant.policyUnknown {
		return []string{"the network policy cannot be read"}, nil
	}
	if !policy.Isolation {
		reasons, commands = append(reasons, "yard isolation is off"), append(commands, "yard network isolation on")
	} else if !policy.AppliedIsolation || converging(policy) {
		reasons, commands = append(reasons, "the network policy is not applied yet"), append(commands, "yard network reconcile")
	}
	// The policy names a yard without a registration by its ID. Without the ID
	// any such yard may be the source.
	sources := []string{grant.fromName, grant.fromID}
	if grant.unregistered && grant.fromID == "" {
		for _, binding := range policy.Bindings {
			if domain.YardIDShape(binding.Yard.Name) {
				sources = append(sources, binding.Yard.Name)
			}
		}
	}
	for _, from := range sources {
		pair := grant.pair()
		pair.From = from
		for _, origin := range admissions(policy, pair) {
			reasons = append(reasons, "a "+origin+" admits it")
			switch unlink := "yard network unlink " + from + " " + pair.To; {
			case grant.unregistered:
			case origin == "link":
				commands = append(commands, unlink)
			case origin == "pair":
				commands = append(commands, unlink+" --port tcp/22")
			}
		}
	}
	return reasons, commands
}

func (grant *yardGrant) openPortText(reasons []string) string {
	stays := "stays"
	if grant.policyUnknown {
		stays = "may stay"
	}
	return fmt.Sprintf("TCP port 22 of yard %s %s open to yard %s: %s", grant.to.Context.YardName, stays, grant.fromName, strings.Join(reasons, ", "))
}

func (grant *yardGrant) sameKeyText() string {
	return "another line in ~/.ssh/authorized_keys of yard " + grant.to.Context.YardName + " has the same key"
}

// remains names everything that a revoke leaves under the policy.
func (grant *yardGrant) remains(policy yardnetwork.Policy) []error {
	var remains []error
	for _, text := range grant.left {
		remains = append(remains, errors.New(text))
	}
	if grant.lines.Unmarked {
		remains = append(remains, errors.New(grant.sameKeyText()))
	}
	if reasons, commands := grant.openPort(policy); len(reasons) != 0 {
		text := grant.openPortText(reasons) + "; agents that were in yard " + grant.to.Context.YardName + " may have added another key there"
		if len(commands) != 0 {
			text += "; close the port with " + strings.Join(commands, " and ")
		}
		remains = append(remains, errors.New(text))
	}
	return remains
}

func (grant *yardGrant) revokeSteps(approved *yardnetwork.Plan) []domain.OperationStep {
	to, from := grant.to.Context, grant.from.Context
	name := to.YardName
	consequence := fmt.Sprintf("remove the line that lets yard %[2]s into yard %[1]s; SSH connections that are already open stay until they close or yard %[1]s restarts", name, grant.fromName)
	lineDesired := "no managed line for yard " + grant.fromName
	if grant.lines.Unmarked {
		lineDesired += "; " + grant.sameKeyText()
		consequence += "; " + grant.sameKeyText()
	}
	steps := []domain.OperationStep{{ID: "access.revoke", Target: yardPath(to, "~"+to.DevUser+"/.ssh/authorized_keys"),
		Observed: describeYards(grant.lines.Yards), Desired: lineDesired,
		Decision: domain.StepSkip, Verify: "read the file back and find no such line", Consequence: consequence}}
	switch {
	case grant.fileUnread:
		steps[0].Observed = "the file cannot be read"
		steps[0].Desired = steps[0].Observed
	case !grant.toPower.running:
		steps[0].Decision, steps[0].Observed = domain.StepConditional, "unknown until the yard runs again"
	case grant.lines.Changed:
		steps[0].Decision = domain.StepApply
	}
	if grant.aliasLeft() {
		steps = append(steps, domain.OperationStep{ID: "access.alias", Target: yardPath(from, yardaccess.ClientConfig), Decision: domain.StepApply,
			Observed: "alias, host key or key pair for yard " + name, Desired: "none of them, also no ~/.ssh/" + yardaccess.YardKey(grant.toID),
			Verify: "read them back", Consequence: fmt.Sprintf("delete the alias %s, its host key and the key pair in yard %s", to.SSHHost, grant.fromName)})
	}
	open, _ := grant.openPort(grant.finalPolicy())
	if grant.marked {
		pair := fmt.Sprintf("%s -> %s tcp/22", grant.fromName, name)
		desired, consequence := "no pair "+pair, fmt.Sprintf("close TCP port 22 of yard %s to yard %s", name, grant.fromName)
		if len(open) != 0 {
			consequence = "remove the pair " + pair
		}
		if grant.network != nil && updates(*grant.network, name) {
			desired += "; this restarts yard " + name
			consequence += "; this restarts yard " + name + ", so its connections close and its services stop for that time"
		}
		network := grant.networkSteps(approved, desired, consequence)
		if network[0].Decision == domain.StepSkip {
			network[0].Observed = "the pair " + pair + " stays"
			network[0].Desired = network[0].Observed
		}
		steps = append(steps, network...)
	}
	if len(open) != 0 {
		text := grant.openPortText(open)
		steps = append(steps, domain.OperationStep{ID: "access.port", Target: "left in place",
			Observed: text, Desired: text, Decision: domain.StepSkip, Verify: "none"})
	}
	for index, left := range grant.left {
		steps = append(steps, domain.OperationStep{ID: fmt.Sprintf("access.left.%d", index), Target: "left in place",
			Observed: left, Desired: left, Decision: domain.StepSkip, Verify: "none"})
	}
	return steps
}

// revoke closes the login first, so an interruption later leaves no access. A
// failed step keeps no other one from its work, above all not the network pair:
// both yards can make the commands in them fail.
func (grant *yardGrant) revoke(ctx context.Context, diagnostics io.Writer) error {
	to, from := grant.to.Context, grant.from.Context
	_, executor := grant.cli.statusPorts()
	var failures []error
	failed := func(what string, err error) {
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", what, err))
		}
	}
	lineErr := grant.file.Write(ctx, executor, to, grant.lines.Change)
	if grant.aliasLeft() {
		failed("the alias in yard "+grant.fromName+" may stay", grant.client.Write(ctx, executor, from, grant.targets))
		failed("the key in yard "+grant.fromName+" may stay", yardaccess.RemoveYardKey(ctx, executor, from, grant.toID))
	}
	var networkErr error
	if grant.network != nil {
		networkErr = grant.applyNetwork(ctx, diagnostics)
		failed("the network pair may stay", networkErr)
	}
	// The mark stays with a pair that stays, for the repeated command.
	if networkErr == nil && grant.unmark {
		failed("the mark of the network pair stays", grant.mark(ctx, ""))
	}
	if networkErr == nil && grant.network != nil {
		failures = append(failures, grant.waitGuests(ctx, to))
	}
	// This also covers a yard that did not run when the revoke started.
	if !grant.fileUnread {
		failures = append(failures, grant.checkLine(ctx, lineErr))
	}
	failed("whether the port is closed is unknown", grant.readPolicy(ctx))
	failure := domain.CollectOrderedRefusals(failures...)
	if failure == nil && !grant.failed {
		return nil
	}
	return fmt.Errorf("the access was not taken back completely: %w",
		domain.CollectOrderedRefusals(append([]error{failure}, grant.remains(grant.policy)...)...))
}

// checkLine reads the target's file again and removes a line that is still
// there; lineErr is why the first try failed.
func (grant *yardGrant) checkLine(ctx context.Context, lineErr error) error {
	_, executor := grant.cli.statusPorts()
	for try := 0; ; try++ {
		file, err := yardaccess.Read(ctx, executor, grant.to.Context)
		if err != nil {
			return fmt.Errorf("the line in yard %s may stay: %w", grant.to.Context.YardName, errors.Join(lineErr, err))
		}
		lines := file.WithoutYard(grant.owns, grant.key.Fingerprint)
		grant.lines.Unmarked = grant.lines.Unmarked || lines.Unmarked
		if !lines.Changed {
			return nil
		}
		if try > 0 {
			return fmt.Errorf("the line in yard %s stays: %w", grant.to.Context.YardName,
				cmp.Or(lineErr, errors.New("something in the yard rewrote its authorized_keys")))
		}
		if err := file.Write(ctx, executor, grant.to.Context, lines.Change); err != nil {
			lineErr = err
		}
	}
}

func (prepared *preparedCommand) prepareYardAccess(ctx context.Context, request grammar.Access) error {
	cli, revoke := prepared.CLI, request.Verb == "revoke"
	grant := &yardGrant{cli: cli, to: prepared.Loaded}
	observe := grant.observeAdd
	if revoke {
		observe = grant.observeRevoke
	}
	resolveErr := grant.resolve(request.FromYard, revoke)
	var usage domain.UsageError
	if errors.As(resolveErr, &usage) {
		return resolveErr
	}
	if err := domain.CollectRefusals(resolveErr, observe(ctx)); err != nil {
		return err
	}
	approved, left := grant.network, slices.Clone(grant.left)
	steps := func() []domain.OperationStep {
		if revoke {
			return grant.revokeSteps(approved)
		}
		return grant.addSteps(approved)
	}
	subject := yardnetwork.Plan{}
	if approved != nil {
		subject = *approved
	}
	endpoints := []string{grant.to.Context.YardName}
	if grant.from.Context.YardName != "" {
		endpoints = append(endpoints, grant.fromName)
	}
	prepared.setGateSubject(networkGateSubject(subject, endpoints))
	prepared.stepsComplete = true
	prepared.steps = steps
	binding := ""
	if approved != nil {
		binding = approved.StateBinding()
	}
	prepared.exactState = appoperation.StateDigest(struct{ Network, File, Client, FromID, ToID string }{
		binding, grant.file.Digest(), grant.client.Digest(), grant.fromID, grant.toID})
	prepared.assess = func(context.Context) (domain.ActionID, domain.ActionDelta, error) {
		changed := slices.ContainsFunc(steps(), func(step domain.OperationStep) bool { return step.Decision != domain.StepSkip })
		return domain.ActionID("access." + request.Verb + "-yard"), domain.ActionDelta{Changed: changed}, nil
	}
	refresh := func(ctx context.Context) (domain.ActionID, domain.ActionDelta, error) {
		if err := observe(ctx); err != nil {
			return "", domain.ActionDelta{}, err
		}
		if (approved == nil) != (grant.network == nil) || !slices.Equal(left, grant.left) {
			return "", domain.ActionDelta{}, fmt.Errorf("%w: the network policy or a yard changed", domain.ErrPlanStale)
		}
		if approved != nil {
			if err := yardnetwork.CheckApproved(*approved, *grant.network); err != nil {
				return "", domain.ActionDelta{}, err
			}
		}
		if err := domain.CheckOperationSteps(prepared.Plan.Steps, steps()); err != nil {
			return "", domain.ActionDelta{}, err
		}
		return prepared.assess(ctx)
	}
	prepared.refresh = func(ctx context.Context) (domain.ActionID, domain.ActionDelta, error) {
		action, delta, err := refresh(ctx)
		if revoke && errors.Is(err, domain.ErrPlanStale) && grant.from.Context.YardName != "" {
			// A process there can change what each observation finds.
			err = fmt.Errorf("%w; if this repeats, stop yard %s with yard -Y %s stop and repeat the revoke", err, grant.fromName, grant.fromName)
		}
		return action, delta, err
	}
	prepared.execute = func(ctx context.Context, _ *application.Orchestrator, diagnostics io.Writer) (domain.AdapterResult, error) {
		result := domain.AdapterResult{Schema: domain.AdapterProtocolSchema, OperationID: prepared.Plan.OperationID, Status: "ok"}
		if revoke {
			return result, grant.revoke(ctx, diagnostics)
		}
		return result, grant.add(ctx, diagnostics)
	}
	prepared.printResult = func(domain.AdapterResult) {
		out, to := cli.options.Stdout, grant.to.Context
		if !revoke {
			fmt.Fprintf(out, "  [ ok ] yard %s can enter yard %s; in yard %s run: ssh %s\n", grant.fromName, to.YardName, grant.fromName, to.SSHHost)
			if grant.lines.Unmarked {
				fmt.Fprintf(out, "  [warn] %s\n", unmanagedAccess["add"])
			}
			return
		}
		if open, _ := grant.openPort(grant.policy); len(open) == 0 {
			fmt.Fprintf(out, "  [ ok ] yard %s can no longer enter yard %s\n", grant.fromName, to.YardName)
		} else if grant.fromPower.running {
			fmt.Fprintf(out, "  [ ok ] the line and the key of yard %s for yard %s are removed\n", grant.fromName, to.YardName)
		} else {
			fmt.Fprintf(out, "  [ ok ] the line of yard %s in yard %s is removed\n", grant.fromName, to.YardName)
		}
		for _, text := range grant.remains(grant.policy) {
			fmt.Fprintf(out, "  [warn] %s\n", text)
		}
	}
	return nil
}

// yardAccess lists the yards let in, with whether the host still admits them.
func (cli *CLI) yardAccess(ctx context.Context, loaded config.Loaded, file yardaccess.File) ([]yardaccess.YardEntry, error) {
	entries := file.Yards()
	if len(entries) == 0 {
		return entries, nil
	}
	ids, _, err := config.ReportYardIDs(loaded.Context.Paths.ConfigHome)
	if err != nil {
		return nil, err
	}
	contexts, _, err := cli.reportYardContexts(loaded)
	if err != nil {
		return nil, err
	}
	grant := yardGrant{cli: cli, to: loaded, service: cli.reportNetworkService(contexts)}
	if err := grant.readPolicy(ctx); err != nil {
		return nil, err
	}
	for index := range entries {
		entry := &entries[index]
		name := ""
		for candidate, id := range ids {
			if id == entry.ID {
				name = candidate
			}
		}
		grant.fromName = name
		if name != "" {
			entry.Yard = name
		}
		if entry.Status == yardaccess.StatusActive && (name == "" ||
			grant.policy.Isolation && (entry.Source != grant.address(name) || admission(grant.policy, grant.pair()) == "")) {
			entry.Status = yardaccess.StatusStale
		}
	}
	return entries, nil
}
