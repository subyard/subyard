package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/adapters/hostruntime"
	"github.com/Subyard/Subyard/internal/adapters/networkruntime"
	"github.com/Subyard/Subyard/internal/adapters/shelladapter"
	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerservice"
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
       %s network link <yard> <yard> [--port tcp/PORT|udp/PORT] [--yes]
       %s network unlink <yard> <yard> [--port tcp/PORT|udp/PORT] [--yes]
       %s network isolation <on|off> [--yes]
       %s network reconcile [--yes]

Links are bidirectional and apply only to yards on this host.
With --port, the first yard may connect to that port of the second yard only;
environment profiles may declare such pairs, which reconcile saves.
Isolation requires all yards to share one managed Incus bridge.
Isolation is on unless opted out with network isolation off; saved links survive either mode.
A yard is isolated when it is created, at its next start or yard init, or by network reconcile.
Applying isolation or links while isolation is enabled briefly restarts affected running yards
and closes their active connections.
While isolation is enabled, yards on the bridge reach the internet and the gateway's DNS/DHCP,
but not host, LAN or special-use addresses; applying these host rules needs sudo.
`, cli.options.Program, cli.options.Program, cli.options.Program, cli.options.Program, cli.options.Program)
}

func networkYard(y domain.Context) yardnetwork.Yard {
	return yardnetwork.Yard{Name: y.YardName, Project: y.IncusProject, Instance: y.YardInstanceName, Network: y.IncusBridge}
}

// defaultIsolationPlanned names what an update does on a host that never
// chose yard isolation, which is on by default: it denies the host and LAN
// without restarting any yard, or records the opt-out on a host that cannot
// isolate yards. A host it cannot read plans nothing here.
func (cli *CLI) defaultIsolationPlanned() []string {
	// Only the host power helper applies the rules or the opt-out.
	if applicability, err := inspectPowerActivationApplicability(cli.env); err != nil || !applicability.applies {
		return nil
	}
	service := yardnetwork.Service{Egress: networkruntime.EgressFirewall{}}
	if cli.options.NetworkPolicy != nil {
		service = *cli.options.NetworkPolicy
	} else {
		incus, _ := cli.statusPorts()
		host, ok := incus.(yardnetwork.Host)
		if !ok {
			return nil
		}
		service.Host = host
		service.YardBridges = managedBridges(incus)
	}
	if service.Host == nil {
		return nil
	}
	if keyed, ok := service.Host.(yardnetwork.IDKeyedHost); ok {
		service.Host = keyed.Host
	}
	bridge := cli.env["INCUS_BRIDGE"]
	if bridge == "" {
		bridge = "incusbr0"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	byDefault, refusal, err := service.DefaultIsolationRefusal(ctx, bridge)
	switch {
	case err != nil || !byDefault:
		return nil
	case refusal != nil:
		return []string{yardnetwork.IsolationStaysOff(refusal)}
	}
	return []string{"turn on yard isolation, which this host never chose: deny the host and LAN to every instance on bridge " + bridge +
		" now without restarting it; each yard is isolated at its next start, yard init or yard network reconcile; opt out with yard network isolation off"}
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
		}, Egress: networkruntime.EgressFirewall{}, YardBridges: managedBridges(incus)}
	}
	if service.Notice == nil {
		service.Notice = func(text string) { fmt.Fprintln(cli.options.Stderr, text) }
	}
	service.Registered = nil
	for _, y := range yards {
		service.Registered = append(service.Registered, networkYard(y))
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
	loadYard := cli.networkYardLoader(yards)
	service.ContractSource = func(yard yardnetwork.Yard) ([]resource.ProxyContract, error) {
		loaded, found, err := loadYard(yard)
		if err != nil || !found {
			return nil, err
		}
		return cli.resources.ProxyContracts(strings.Fields(loaded.Environment["ENVIRONMENT_PROFILES"])), nil
	}
	return service
}

// networkYardLoader reads the settings of a network yard; false reports a
// saved binding that outlived the yard's registration.
func (cli *CLI) networkYardLoader(yards []domain.Context) func(yardnetwork.Yard) (config.Loaded, bool, error) {
	contexts := make(map[string]domain.Context, len(yards))
	for _, yard := range yards {
		contexts[yard.YardName] = yard
	}
	var inventoryRoot domain.Context
	if len(yards) != 0 {
		inventoryRoot = yards[0]
	}
	return func(yard yardnetwork.Yard) (config.Loaded, bool, error) {
		context, found := contexts[yard.Name]
		if !found {
			if inventoryRoot.Paths.ConfigDir == "" || inventoryRoot.Paths.ConfigHome == "" {
				return config.Loaded{}, false, errors.New("network yard inventory root is unavailable")
			}
			if yard.Name != "default" {
				if _, err := config.FindYardRegistrationFile(inventoryRoot.Paths.ConfigHome, yard.Name); err != nil {
					if errors.Is(err, config.ErrUnknownYard) {
						return config.Loaded{}, false, nil
					}
					return config.Loaded{}, false, err
				}
			}
			context = inventoryRoot
		}
		if found && networkYard(context) != yard {
			return config.Loaded{}, false, fmt.Errorf("network yard %q is not registered", yard.Name)
		}
		loaded, err := cli.loadInventoryLoaded(yard.Name, config.Loaded{Context: context})
		if err != nil {
			return config.Loaded{}, false, err
		}
		if loaded.Context.AccessKind != domain.AccessLocal || networkYard(loaded.Context) != yard ||
			loaded.Context.Paths.ConfigDir != context.Paths.ConfigDir ||
			loaded.Context.Paths.ConfigHome != context.Paths.ConfigHome ||
			loaded.Context.Paths.DataHome != context.Paths.DataHome {
			return config.Loaded{}, false, fmt.Errorf("network yard %q configuration changed", yard.Name)
		}
		return loaded, true, nil
	}
}

// declaredPairs resolves the pairs that the profiles selected in yard from
// declare, to each local yard registered for the named service.
func (cli *CLI) declaredPairs(from string, loaded config.Loaded) ([]yardnetwork.Pair, error) {
	pairs, _, err := cli.declaredPairServices(from, loaded)
	return pairs, err
}

// declaredPairServices also names the services each target yard serves.
func (cli *CLI) declaredPairServices(from string, loaded config.Loaded) ([]yardnetwork.Pair, map[string][]string, error) {
	var pairs []yardnetwork.Pair
	services := map[string][]string{}
	targets := map[string][]string{}
	for _, name := range strings.Fields(loaded.Environment["ENVIRONMENT_PROFILES"]) {
		peers, err := config.ProfilePeers(loaded.Context.Paths.ConfigDir, name)
		if err != nil {
			return nil, nil, err
		}
		for _, peer := range peers {
			if _, resolved := targets[peer.Service]; !resolved {
				home, _, owner, err := cli.servicePaths()
				if err != nil {
					return nil, nil, err
				}
				records, err := (ownerservice.Registry{Root: filepath.Join(home, "services")}).List(peer.Service)
				if err != nil {
					return nil, nil, err
				}
				targets[peer.Service] = []string{}
				for _, record := range records {
					if record.Owner == owner {
						targets[peer.Service] = append(targets[peer.Service], record.Yard)
					}
				}
			}
			for _, to := range targets[peer.Service] {
				if to != from {
					pairs = append(pairs, yardnetwork.Pair{From: from, To: to, Protocol: peer.Protocol, Port: peer.Port, Profile: name})
					if !slices.Contains(services[to], peer.Service) {
						services[to] = append(services[to], peer.Service)
					}
				}
			}
		}
	}
	return pairs, services, nil
}

func (prepared *preparedCommand) prepareNetwork(ctx context.Context, _ *initBootstrap) error {
	if prepared.Loaded.Context.AccessKind != domain.AccessLocal {
		return errors.New("network policy requires the local owner host")
	}
	args := []string{}
	jsonOutput := false
	port := ""
	for index := 0; index < len(prepared.Arguments); index++ {
		switch arg := prepared.Arguments[index]; arg {
		case "--yes", "-y":
		case "--json":
			jsonOutput = true
		case "--port":
			if index+1 == len(prepared.Arguments) || port != "" {
				return networkArgumentError("--port requires one tcp/PORT or udp/PORT value")
			}
			index++
			port = prepared.Arguments[index]
		default:
			args = append(args, arg)
		}
	}
	if port != "" && (len(args) == 0 || args[0] != "link" && args[0] != "unlink") {
		return networkArgumentError("--port is supported only by network link and unlink")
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
		// Reconcile also isolates the yards isolation has not bound yet.
		change.BindRunning = args[0] == "reconcile"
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
		if port != "" {
			protocol, number, err := yardnetwork.ParsePort(port)
			if err != nil {
				return networkArgumentError(err.Error())
			}
			pair := &yardnetwork.Pair{From: link.A, To: link.B, Protocol: protocol, Port: number}
			if args[0] == "link" {
				change.Pair = pair
			} else {
				change.Unpair = pair
			}
		} else if args[0] == "link" {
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
	// Network commands save the pairs that profiles declare; their plan
	// names the targets whose ACL changes and restarts.
	if service.PairSource == nil {
		loadYard := prepared.CLI.networkYardLoader(contexts)
		service.PairSource = func(yard yardnetwork.Yard) ([]yardnetwork.Pair, bool, error) {
			loaded, found, err := loadYard(yard)
			if err != nil || !found {
				return nil, false, err
			}
			pairs, err := prepared.CLI.declaredPairs(yard.Name, loaded)
			return pairs, err == nil, err
		}
	}
	yards := []yardnetwork.Yard{}
	bridges := []string{}
	for _, y := range contexts {
		yards = append(yards, networkYard(y))
		if !slices.Contains(bridges, y.IncusBridge) {
			bridges = append(bridges, y.IncusBridge)
		}
	}
	// Before isolation binds a yard, the yards' one bridge names the rules.
	bridge := ""
	if len(bridges) == 1 {
		bridge = bridges[0]
	}
	// Host egress rules need root; the command applies them through sudo
	// when isolation toggles or the rules differ from the policy.
	egressDrift := func(ctx context.Context) error {
		if service.Egress == nil {
			return nil
		}
		return service.CheckEgress(ctx, bridge)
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
		// A recorded opt-out on a host that cannot isolate its yards, as an
		// update or a boot records it, names the reason.
		notice, err := service.OptOutNotice(ctx, bridge)
		if err != nil {
			return err
		}
		if notice != "" {
			status.Diagnostic = strings.TrimPrefix(status.Diagnostic+"; "+notice, "; ")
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
			if len(status.Pending) != 0 {
				fmt.Fprintf(prepared.CLI.options.Stdout, "Not isolated yet: %s (isolated at their next start, yard init or yard network reconcile)\n", strings.Join(status.Pending, ", "))
			}
			for _, link := range p.Links {
				fmt.Fprintf(prepared.CLI.options.Stdout, "  %s <-> %s\n", link.A, link.B)
			}
			for _, pair := range p.Pairs {
				origin := ""
				if pair.Profile != "" {
					origin = " (profile " + pair.Profile + ")"
				}
				fmt.Fprintf(prepared.CLI.options.Stdout, "  %s%s\n", pair, origin)
			}
			if len(p.Links) == 0 && len(p.Pairs) == 0 {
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
		if service.Egress == nil {
			return false
		}
		toggled := p.Before.Policy.Isolation != p.Policy.Isolation
		if toggled && !p.Policy.Isolation {
			// Turning isolation off removes only rules a record says were
			// applied; a host that never applied them, as before its first
			// init, needs no root helper.
			record, err := service.Egress.ReadEgress()
			return err != nil || record != nil && record.Bridge != ""
		}
		return egressApplyNeeded(args[0], toggled, egressDrift(ctx))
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
		consequences := []string{"save explicit network links and pairs on this host; isolation remains disabled"}
		pendingRestart := slices.ContainsFunc(p.Snapshot.Yards, func(y yardnetwork.ObservedYard) bool {
			return slices.Contains(p.Policy.PendingStart, y.Name) && !strings.EqualFold(y.InstanceInfo.Status, "running")
		})
		if p.Physical || p.Before.Policy.Isolation || p.Policy.Isolation || pendingRestart {
			action = "yard.network.apply"
			mode := "disable host yard isolation and restore original network settings; retain saved links"
			if p.Policy.Isolation {
				mode = "enable host yard isolation; allow only explicitly linked peers and paired ports"
			}
			consequences = []string{mode, "briefly stop and restart affected running yards; active connections will close", "on failure, keep incomplete policy visible and affected yards stopped, or running if a guest does not stop within its clean-stop wait; retry with yard network reconcile"}
			names := []string{}
			for _, u := range p.Updates {
				names = append(names, u.Yard.Name)
			}
			consequences = append(consequences, "affected yards: "+strings.Join(names, ", "))
		}
		if p.Policy.Isolation && len(p.Pending) != 0 {
			consequences = append(consequences, "yards not isolated yet, each at its next start, yard init or yard network reconcile: "+strings.Join(p.Pending, ", "))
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
		egressErr := prepared.CLI.applyEgressAsRoot(ctx, bridge)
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
func (cli *CLI) applyEgressAsRoot(ctx context.Context, bridge string) error {
	engine := hostruntime.HelperEnginePath(cli.options.DispatcherPath)
	arguments := []string{"_network-egress", "apply"}
	if bridge != "" {
		arguments = append(arguments, bridge)
	}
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

// managedBridges reads the bridges of the host's managed yard instances.
func managedBridges(incus any) func(context.Context) ([]string, error) {
	inventory, ok := incus.(ports.InstanceInventory)
	if !ok {
		return nil
	}
	return func(ctx context.Context) ([]string, error) {
		instances, err := inventory.ListInstances(ctx)
		return yardnetwork.ManagedBridges(instances), err
	}
}
