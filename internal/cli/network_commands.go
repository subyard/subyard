package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/adapters/hostruntime"
	"github.com/Subyard/Subyard/internal/adapters/networkruntime"
	"github.com/Subyard/Subyard/internal/adapters/shelladapter"
	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

var errNetworkUsage = errors.New("invalid network arguments")

func networkArgumentError(message string) error {
	return fmt.Errorf("%w: %s", errNetworkUsage, message)
}

func (cli *CLI) networkUsage() {
	fmt.Fprintf(cli.options.Stdout, `Usage: %s network status [--json]
       %s network link <yard> <yard> [--yes]
       %s network unlink <yard> <yard> [--yes]
       %s network isolation <on|off> [--yes]
       %s network reconcile [--yes]

Links are bidirectional and apply only to yards on this host.
Isolation requires all yards to share one managed Incus bridge.
Isolation is disabled until explicitly enabled; saved links survive either mode.
Applying isolation or links while isolation is enabled briefly restarts affected running yards
and closes their active connections.
While isolation is enabled, yards on the bridge reach the internet and the gateway's DNS/DHCP,
but not host, LAN or special-use addresses; applying these host rules needs sudo.
`, cli.options.Program, cli.options.Program, cli.options.Program, cli.options.Program, cli.options.Program)
}

func networkYard(y domain.Context) yardnetwork.Yard {
	return yardnetwork.Yard{Name: y.YardName, Project: y.IncusProject, Instance: y.YardInstanceName, Network: y.IncusBridge}
}

// networkService is the host network policy of yards, always through the
// stable-ID host: it reads a policy keyed by yard ID and keys the yards whose
// instances carry their ID.
func (cli *CLI) networkService(yards []domain.Context) *yardnetwork.Service {
	var service *yardnetwork.Service
	incus, _ := cli.statusPorts()
	if cli.options.NetworkPolicy != nil {
		copy := *cli.options.NetworkPolicy
		service = &copy
	} else {
		host, ok := incus.(yardnetwork.Host)
		if !ok {
			return nil
		}
		bridges := []string{}
		for _, y := range yards {
			if y.IncusBridge != "" && !slices.Contains(bridges, y.IncusBridge) {
				bridges = append(bridges, y.IncusBridge)
			}
		}
		service = &yardnetwork.Service{Host: host, Lock: networkruntime.HostLock{}, Guard: func(ctx context.Context) error {
			return (hostruntime.NetworkGuard{State: hostruntime.LocalNetworkManagerGuardState}).Check(ctx, bridges)
		}, Egress: networkruntime.EgressFirewall{}}
	}
	if _, keyed := service.Host.(yardnetwork.IDKeyedHost); !keyed {
		configHome := ""
		if len(yards) != 0 {
			configHome = yards[0].Paths.ConfigHome
		}
		localIDs := func() (map[string]string, error) {
			if configHome == "" {
				return nil, errors.New("the configuration root is unavailable")
			}
			return config.LocalYardIDs(configHome)
		}
		keyed := yardnetwork.IDKeyedHost{Host: service.Host, IDs: localIDs}
		if inventory, ok := incus.(ports.InstanceInventory); ok {
			keyed.Writable = yardnetwork.LocalWritableIDs(localIDs, inventory)
		}
		service.Host = keyed
	}
	if service.ContractSource != nil {
		return service
	}
	publicIngress := false
	for _, definition := range cli.resources.Definitions() {
		if definition.Proxy != nil && definition.Proxy.IsOwnerIPv4Ingress() {
			publicIngress = true
			break
		}
	}
	if !publicIngress {
		return service
	}
	contexts := make(map[string]domain.Context, len(yards))
	for _, yard := range yards {
		contexts[yard.YardName] = yard
	}
	var inventoryRoot domain.Context
	if len(yards) != 0 {
		inventoryRoot = yards[0]
	}
	service.ContractSource = func(yard yardnetwork.Yard) ([]resource.ProxyContract, error) {
		context, found := contexts[yard.Name]
		if !found {
			if inventoryRoot.Paths.ConfigDir == "" || inventoryRoot.Paths.ConfigHome == "" {
				return nil, errors.New("resource ingress inventory root is unavailable")
			}
			if yard.Name != "default" {
				if _, err := config.FindYardRegistrationFile(inventoryRoot.Paths.ConfigHome, yard.Name); err != nil {
					if errors.Is(err, config.ErrUnknownYard) {
						// A saved binding can outlive a removed yard registration.
						return nil, nil
					}
					return nil, err
				}
			}
			context = inventoryRoot
		}
		if found && networkYard(context) != yard {
			return nil, fmt.Errorf("resource ingress yard %q is not registered", yard.Name)
		}
		loaded, err := cli.loadInventoryLoaded(yard.Name, config.Loaded{Context: context})
		if err != nil {
			return nil, err
		}
		if loaded.Context.AccessKind != domain.AccessLocal || networkYard(loaded.Context) != yard ||
			loaded.Context.Paths.ConfigDir != context.Paths.ConfigDir ||
			loaded.Context.Paths.ConfigHome != context.Paths.ConfigHome ||
			loaded.Context.Paths.DataHome != context.Paths.DataHome {
			return nil, fmt.Errorf("resource ingress yard %q configuration changed", yard.Name)
		}
		return cli.resources.ProxyContracts(strings.Fields(loaded.Environment["ENVIRONMENT_PROFILES"])), nil
	}
	return service
}

func (prepared *preparedCommand) prepareNetwork(ctx context.Context, _ *initBootstrap) error {
	if prepared.Loaded.Context.AccessKind != domain.AccessLocal {
		return errors.New("network policy requires the local owner host")
	}
	args := []string{}
	jsonOutput := false
	for _, arg := range prepared.Arguments {
		switch arg {
		case "--yes", "-y":
		case "--json":
			jsonOutput = true
		default:
			args = append(args, arg)
		}
	}
	if len(args) == 0 {
		return networkArgumentError("network requires status, link, unlink, isolation, or reconcile")
	}
	change := yardnetwork.Change{}
	var endpoints []string
	switch args[0] {
	case "status", "reconcile":
		if len(args) != 1 {
			return networkArgumentError("unexpected network arguments")
		}
	case "isolation":
		if len(args) != 2 || (args[1] != "on" && args[1] != "off") {
			return networkArgumentError("usage: network isolation <on|off>")
		}
		enabled := args[1] == "on"
		change.Isolation = &enabled
	case "link", "unlink":
		if len(args) != 3 {
			return networkArgumentError("usage: network link|unlink <yard> <yard>")
		}
		hostID, _, err := configsync.ResolveHostID(prepared.Loaded.Context.Paths.ConfigHome, prepared.Loaded.Environment)
		if err != nil {
			return err
		}
		names := []string{}
		for _, arg := range args[1:] {
			selector, err := domain.ParseYardSelector(arg)
			if err != nil {
				return networkArgumentError(err.Error())
			}
			if selector.HostID != "" && selector.HostID != hostID {
				return networkArgumentError("network links require two yards on this host")
			}
			names = append(names, selector.YardName)
		}
		link := &yardnetwork.Link{A: names[0], B: names[1]}
		if link.A == link.B {
			return networkArgumentError("a link needs two distinct local yards")
		}
		endpoints = names
		if args[0] == "link" {
			change.Link = link
		} else {
			change.Unlink = link
		}
	default:
		return networkArgumentError(fmt.Sprintf("unknown network command %q", args[0]))
	}
	if jsonOutput && args[0] != "status" {
		return networkArgumentError("--json is supported only by network status")
	}
	contexts, err := prepared.CLI.powerYardContexts(prepared.Loaded)
	if err != nil {
		return err
	}
	service := prepared.CLI.networkService(contexts)
	if service == nil {
		return errors.New("Incus network policy adapter is unavailable")
	}
	yards := []yardnetwork.Yard{}
	for _, y := range contexts {
		yards = append(yards, networkYard(y))
	}
	// Host egress rules need root; the command applies them through sudo
	// when isolation toggles or the rules differ from the policy.
	egressDrift := func(ctx context.Context) error {
		if service.Egress == nil {
			return nil
		}
		return service.CheckEgress(ctx, "")
	}
	if args[0] == "status" {
		status, err := service.Status(ctx, yards)
		if err != nil {
			return err
		}
		if driftErr := egressDrift(ctx); driftErr != nil {
			status.Converged = false
			status.Diagnostic = strings.TrimPrefix(status.Diagnostic+"; "+driftErr.Error(), "; ")
		}
		prepared.displayOnly = func() {
			if jsonOutput {
				_ = json.NewEncoder(prepared.CLI.options.Stdout).Encode(status)
				return
			}
			p := status.Policy
			fmt.Fprintf(prepared.CLI.options.Stdout, "Isolation: desired=%t applied=%t; converged=%t (revision %d/%d)\n", p.Isolation, p.AppliedIsolation, status.Converged, p.AppliedRevision, p.Revision)
			if status.Diagnostic != "" {
				fmt.Fprintln(prepared.CLI.options.Stdout, "Diagnostic: "+status.Diagnostic)
			}
			for _, link := range p.Links {
				fmt.Fprintf(prepared.CLI.options.Stdout, "  %s <-> %s\n", link.A, link.B)
			}
			if len(p.Links) == 0 {
				fmt.Fprintln(prepared.CLI.options.Stdout, "No explicit links.")
			}
		}
		return nil
	}
	plan, err := service.Prepare(ctx, yards, change)
	if err != nil {
		return err
	}
	prepared.setGateSubject(networkGateSubject(plan, endpoints))
	egressWork := func(ctx context.Context, p yardnetwork.Plan) bool {
		return service.Egress != nil && egressApplyNeeded(args[0], p.Before.Policy.Isolation != p.Policy.Isolation, egressDrift(ctx))
	}
	egressPlanned := egressWork(ctx, plan)
	if egressPlanned && plan.Policy.Isolation {
		// Refuse before any yard restarts when the rules cannot be applied.
		var nftMissing error
		if _, found := hostruntime.FindNFT(); !found {
			nftMissing = errors.New("yard isolation needs nft to apply host egress rules; install nftables")
		}
		if err := domain.CollectRefusals(nftMissing,
			yardnetwork.PrepareEgress(plan.Policy, plan.Snapshot.Networks)); err != nil {
			return err
		}
	}
	actionDelta := func(p yardnetwork.Plan, egress bool) (domain.ActionID, domain.ActionDelta, error) {
		action := domain.ActionID("yard.network.save")
		consequences := []string{"save explicit network links on this host; isolation remains disabled"}
		pendingRestart := slices.ContainsFunc(p.Snapshot.Yards, func(y yardnetwork.ObservedYard) bool {
			return slices.Contains(p.Policy.PendingStart, y.Name) && !strings.EqualFold(y.InstanceInfo.Status, "running")
		})
		if p.Physical || p.Before.Policy.Isolation || p.Policy.Isolation || pendingRestart {
			action = "yard.network.apply"
			mode := "disable host yard isolation and restore original network settings; retain saved links"
			if p.Policy.Isolation {
				mode = "enable host yard isolation; allow only explicitly linked peers"
			}
			consequences = []string{mode, "briefly stop and restart affected running yards; active connections will close", "on failure, keep incomplete policy visible and affected yards stopped, or running if a guest does not stop within its clean-stop wait; retry with yard network reconcile"}
			names := []string{}
			for _, u := range p.Updates {
				names = append(names, u.Yard.Name)
			}
			consequences = append(consequences, "affected yards: "+strings.Join(names, ", "))
		}
		if !p.Changed {
			consequences = nil
		}
		if egress {
			action = "yard.network.apply"
			consequences = append(consequences, egressStep.Consequence)
		}
		return action, domain.ActionDelta{Changed: p.Changed || egress, Consequences: consequences}, nil
	}
	prepared.assess = func(context.Context) (domain.ActionID, domain.ActionDelta, error) {
		return actionDelta(plan, egressPlanned)
	}
	prepared.exactState = plan.StateBinding()
	prepared.stepsComplete = true
	current := plan
	prepared.steps = func() []domain.OperationStep {
		steps := plan.OperationSteps(current)
		if egressPlanned {
			steps = append(steps, egressStep)
		}
		return steps
	}
	prepared.executeNoOp = true
	prepared.refresh = func(ctx context.Context) (domain.ActionID, domain.ActionDelta, error) {
		fresh, err := service.Prepare(ctx, yards, change)
		if err != nil {
			return "", domain.ActionDelta{}, err
		}
		if err := yardnetwork.CheckApproved(plan, fresh); err != nil {
			return "", domain.ActionDelta{}, err
		}
		if egressWork(ctx, fresh) && !egressPlanned {
			return "", domain.ActionDelta{}, fmt.Errorf("%w: host egress rules changed", domain.ErrPlanStale)
		}
		current = fresh
		return actionDelta(fresh, egressPlanned)
	}
	prepared.execute = func(ctx context.Context, orchestrator *application.Orchestrator, diagnostics io.Writer) (domain.AdapterResult, error) {
		for _, y := range current.Snapshot.Yards {
			if !current.Changed || !y.InstanceFound || y.InstanceInfo.Type != domain.YardVM || y.InstanceInfo.Config["user.subyard.vm_cpu_weight"] == "" {
				continue
			}
			running := strings.EqualFold(y.InstanceInfo.Status, "running")
			willStart := slices.Contains(current.Policy.PendingStart, y.Name) && !running ||
				current.Physical && running && slices.ContainsFunc(current.Updates, func(u yardnetwork.Update) bool { return u.Yard.Yard == y.Yard })
			if willStart {
				if err := prepared.CLI.prepareSudoPrivileges(ctx, diagnostics, prepared.CLI.effectiveUID(), "network"); err != nil {
					return domain.AdapterResult{}, err
				}
				break
			}
		}
		if egressPlanned {
			if err := prepared.CLI.prepareSudoPrivileges(ctx, diagnostics, prepared.CLI.effectiveUID(), "network"); err != nil {
				return domain.AdapterResult{}, err
			}
		}
		orchestrator.Runner = networkPolicyAdapter{service: service, plan: plan}
		result, _, err := orchestrator.RunAdapter(ctx, prepared.Plan, domain.AdapterRequest{Schema: shelladapter.ProtocolSchema, OperationID: prepared.Plan.OperationID, Adapter: "network", Action: "apply"}, nil)
		if !egressPlanned {
			return result, err
		}
		// The helper re-reads the stored policy, so it also covers a partial apply.
		egressErr := prepared.CLI.applyEgressAsRoot(ctx)
		if egressErr == nil {
			egressErr = egressDrift(ctx)
		}
		return result, domain.CollectRefusals(err, egressErr)
	}
	prepared.printResult = func(domain.AdapterResult) { fmt.Fprintln(prepared.CLI.options.Stdout, "Network policy converged.") }
	return nil
}

type networkPolicyAdapter struct {
	service *yardnetwork.Service
	plan    yardnetwork.Plan
}

func (adapter networkPolicyAdapter) Run(ctx context.Context, request domain.AdapterRequest, _ io.Reader) (domain.AdapterResult, string, error) {
	if request.Adapter != "network" || request.Action != "apply" || adapter.service == nil {
		return domain.AdapterResult{}, "", errors.New("invalid network policy adapter request")
	}
	if err := adapter.service.Apply(ctx, adapter.plan); err != nil {
		return domain.AdapterResult{}, "", err
	}
	return domain.AdapterResult{Schema: shelladapter.ProtocolSchema, OperationID: request.OperationID, Status: "ok"}, "", nil
}

// networkGateSubject is what a network policy plan acts on: the yards it
// stops or starts, its updated yards and every yard pending start, and the
// endpoints of a link or unlink. Each is a required action; a yard the plan
// restarts also refuses it while it has pending findings.
func networkGateSubject(plan yardnetwork.Plan, endpoints []string) gateSubject {
	restarted := map[string]bool{}
	var order []string
	add := func(name string) {
		if _, seen := restarted[name]; !seen {
			restarted[name] = false
			order = append(order, name)
		}
	}
	for _, update := range plan.Updates {
		add(update.Yard.Name)
		restarted[update.Yard.Name] = true
	}
	for _, name := range plan.Policy.PendingStart {
		add(name)
		restarted[name] = true
	}
	for _, name := range endpoints {
		add(name)
	}
	subject := gateSubject{declared: true, host: true, pending: true}
	for _, name := range order {
		subject.acts = append(subject.acts, yardAction{yard: name, refusePending: restarted[name]})
	}
	return subject
}

var egressStep = domain.OperationStep{ID: "egress", Target: "nftables/inet/" + yardnetwork.EgressTable,
	Observed: "differs from policy", Desired: "matches policy", Decision: domain.StepApply,
	Preconditions: []string{"host network policy lock"}, Verify: "applied egress record matches the policy",
	Consequence: "replace host egress rules (nftables table inet " + yardnetwork.EgressTable +
		") as root without restarting yards: while isolation is enabled, yards on the bridge reach the internet " +
		"and the gateway's DNS/DHCP but not the host or LAN and special-use addresses"}

// egressApplyNeeded reports whether a network command applies the host egress
// rules as root: when isolation toggles or the rules drifted. Changed host
// networks alone are drift only reconcile applies, so a link needs no sudo.
func egressApplyNeeded(command string, toggled bool, drift error) bool {
	return toggled || drift != nil && (command == "reconcile" || !errors.Is(drift, yardnetwork.ErrEgressHostNetworksChanged))
}

// applyEgressAsRoot runs the engine's root egress helper, which re-reads
// Incus itself rather than trusting rules from this process.
func (cli *CLI) applyEgressAsRoot(ctx context.Context) error {
	engine := hostruntime.HelperEnginePath(cli.options.DispatcherPath)
	arguments := []string{"_network-egress", "apply"}
	command := exec.CommandContext(ctx, engine, arguments...)
	if cli.effectiveUID() != 0 {
		command = exec.CommandContext(ctx, "sudo", append([]string{"-n", "--", engine}, arguments...)...)
	}
	output, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("apply host egress rules as root: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}
