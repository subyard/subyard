package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/Subyard/Subyard/internal/adapters/hostruntime"
	"github.com/Subyard/Subyard/internal/adapters/networkruntime"
	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerservice"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/releasegate"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

var (
	errNetworkUsage    = errors.New("invalid network arguments")
	errNoNetworkPolicy = errors.New("Incus network policy adapter is unavailable")
)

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
The first yard init on a new host, one without a saved network policy or any Incus
instance, enables isolation; elsewhere it stays as set. Saved links survive either mode.
Applying isolation or links while isolation is enabled briefly restarts affected running yards
and closes their active connections.
While isolation is enabled, yards on the bridge reach the internet, the gateway's DNS/DHCP
and the host and LAN services their environment profiles declare, but no other host, LAN
or special-use addresses; applying these host rules needs sudo.
`, cli.options.Program, cli.options.Program, cli.options.Program, cli.options.Program, cli.options.Program)
}

func networkYard(y domain.Context) yardnetwork.Yard {
	return yardnetwork.ContextYard(y)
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
		}, Egress: networkruntime.EgressFirewall{}, HostFirewallActive: networkruntime.UFWActive}
	}
	service.Warn = func(finding error) { fmt.Fprintf(cli.options.Stderr, "warning: %v\n", finding) }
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

// reportYardContexts returns the registered local yards for a report that
// goes on without those it cannot read, each with its reason and next step.
func (cli *CLI) reportYardContexts(current config.Loaded) ([]domain.Context, []yardnetwork.UnreadYard, error) {
	contexts, unread, err := cli.readYardContexts(current, false)
	for index, yard := range unread {
		unread[index] = unreadYard(current.Context.Paths.ConfigHome, yard.Name, yard.Err)
	}
	if err != nil {
		return nil, nil, domain.CollectOrderedRefusals(append(yardnetwork.UnreadRefusals(unread, yardnetwork.NotChecked), err)...)
	}
	return contexts, unread, nil
}

// unreadYard renders why a yard could not be read without setting values. A
// cause that may hold one stays out; yard check --host shows it.
func unreadYard(configHome, name string, cause error) yardnetwork.UnreadYard {
	diagnostic := config.Diagnose(configHome, cause)
	next := slices.Clone(diagnostic.Next)
	if diagnostic.Unclassified {
		next = append(next, "run yard check --host for the full reason")
	}
	message := diagnostic.Message("its registration is invalid or unavailable")
	if len(next) != 0 {
		message += " (next: " + strings.Join(next, "; ") + ")"
	}
	return yardnetwork.UnreadYard{Name: name, Err: errors.New(message), Cause: cause.Error()}
}

// reportNetworkService is networkService for a report: an unreadable or
// shared stable ID leaves out its yards instead of failing the policy read.
// Its writes still need every ID.
func (cli *CLI) reportNetworkService(yards []domain.Context) *yardnetwork.Service {
	service := cli.networkService(yards)
	if service == nil || len(yards) == 0 {
		return service
	}
	keyed, ok := service.Host.(yardnetwork.IDKeyedHost)
	if !ok {
		return service
	}
	configHome := yards[0].Paths.ConfigHome
	keyed.IDs = func() (map[string]string, error) {
		ids, _, err := config.ReportYardIDs(configHome)
		return ids, err
	}
	service.Host = keyed
	service.UnreadIDs = func() ([]yardnetwork.UnreadYard, error) {
		_, records, err := config.ReportYardIDs(configHome)
		var unread []yardnetwork.UnreadYard
		for _, record := range records {
			yard := unreadYard(configHome, record.Name, record.Err)
			yard.Cause += record.ID
			unread = append(unread, yard)
		}
		return unread, err
	}
	return service
}

// declarationSources lets the service resolve the pairs and services that
// profiles declare: network commands save them, and status and the security
// audit report those not saved yet.
func (cli *CLI) declarationSources(service *yardnetwork.Service, contexts []domain.Context) {
	if service.PairSource == nil {
		loadYard := cli.networkYardLoader(contexts)
		service.PairSource = func(yard yardnetwork.Yard) ([]yardnetwork.Pair, bool, error) {
			loaded, found, err := loadYard(yard)
			if err != nil || !found {
				return nil, false, err
			}
			pairs, err := cli.declaredPairs(yard.Name, loaded)
			return pairs, err == nil, err
		}
	}
	if service.ServiceSource == nil {
		loadYard := cli.networkYardLoader(contexts)
		service.ServiceSource = func(yard yardnetwork.Yard) ([]yardnetwork.HostService, bool, error) {
			loaded, found, err := loadYard(yard)
			if err != nil || !found {
				return nil, false, err
			}
			services, err := cli.declaredServices(yard.Name, loaded)
			return services, err == nil, err
		}
	}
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
		// A yard removed by registration, such as one teardown recovers from
		// its project alone, declares nothing.
		if errors.Is(err, config.ErrUnknownYard) {
			return config.Loaded{}, false, nil
		}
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
	var pairs []yardnetwork.Pair
	targets := map[string][]string{}
	for _, name := range strings.Fields(loaded.Environment["ENVIRONMENT_PROFILES"]) {
		peers, err := config.ProfilePeers(loaded.Context.Paths.ConfigDir, name)
		if err != nil {
			return nil, err
		}
		for _, peer := range peers {
			if _, resolved := targets[peer.Service]; !resolved {
				home, _, owner, err := cli.servicePaths()
				if err != nil {
					return nil, err
				}
				records, err := (ownerservice.Registry{Root: filepath.Join(home, "services")}).List(peer.Service)
				if err != nil {
					return nil, err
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
				}
			}
		}
	}
	return pairs, nil
}

// declaredServices resolves the host and LAN services that the profiles
// selected in yard from declare.
func (cli *CLI) declaredServices(from string, loaded config.Loaded) ([]yardnetwork.HostService, error) {
	var services []yardnetwork.HostService
	for _, name := range strings.Fields(loaded.Environment["ENVIRONMENT_PROFILES"]) {
		declared, err := config.ProfileEgressServices(loaded.Context.Paths.ConfigDir, name)
		if err != nil {
			return nil, err
		}
		for _, service := range declared {
			services = append(services, yardnetwork.HostService{From: from, Protocol: service.Protocol, Port: service.Port,
				Destination: service.Destination, Profile: name})
		}
	}
	return services, nil
}

// networkStatus observes the host network policy from the yard loaded, as yard
// network status and network.status report it: the yards it cannot read are
// left out, and the host egress rules count as part of the policy.
func (cli *CLI) networkStatus(ctx context.Context, loaded config.Loaded) (yardnetwork.Status, error) {
	contexts, unread, err := cli.reportYardContexts(loaded)
	if err != nil {
		return yardnetwork.Status{}, err
	}
	service := cli.reportNetworkService(contexts)
	if service == nil {
		return yardnetwork.Status{}, errNoNetworkPolicy
	}
	cli.declarationSources(service, contexts)
	status, err := service.Status(ctx, networkYards(contexts), unread...)
	if err != nil {
		return yardnetwork.Status{}, domain.CollectOrderedRefusals(append(yardnetwork.UnreadRefusals(unread, yardnetwork.NotChecked), err)...)
	}
	if service.Egress == nil {
		return status, nil
	}
	if driftErr := service.CheckEgress(ctx, loaded.Context.IncusBridge); driftErr != nil {
		// Without isolation a foreign bridge port is a finding, not drift.
		var finding *yardnetwork.BridgePortError
		var unread yardnetwork.ReadError
		if errors.As(driftErr, &unread) {
			status.Converged, status.Unchecked = false, domain.CollectOrderedRefusals(status.Unchecked, driftErr)
		} else if !errors.As(driftErr, &finding) || driftErr != error(finding) || status.Isolation || status.AppliedIsolation {
			status.Converged, status.Drifted = false, true
		}
		status.Diagnostic = strings.TrimPrefix(status.Diagnostic+"; "+driftErr.Error(), "; ")
	}
	return status, nil
}

func networkYards(contexts []domain.Context) []yardnetwork.Yard {
	yards := []yardnetwork.Yard{}
	for _, y := range contexts {
		yards = append(yards, networkYard(y))
	}
	return yards
}

func (prepared *preparedCommand) prepareNetwork(ctx context.Context, _ *setup.Draft) error {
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
	// Status checks the yards it can read; a change needs them all.
	if args[0] == "status" {
		status, err := prepared.CLI.networkStatus(ctx, prepared.Loaded)
		if err != nil {
			return err
		}
		converged := strconv.FormatBool(status.Converged)
		if status.OnlyUnread() {
			converged = "unknown"
		}
		if len(status.Unread) != 0 {
			notChecked := domain.CollectOrderedRefusals(yardnetwork.UnreadRefusals(status.Unread, yardnetwork.NotChecked)...).Error()
			status.Diagnostic = strings.TrimSuffix(notChecked+"; "+status.Diagnostic, "; ")
			prepared.displayErr = errors.New("status is incomplete: repair the yards that could not be checked")
		}
		prepared.displayOnly = func() {
			if jsonOutput {
				_ = json.NewEncoder(prepared.CLI.options.Stdout).Encode(status)
				return
			}
			p := status.Policy
			fmt.Fprintf(prepared.CLI.options.Stdout, "Isolation: desired=%t applied=%t; converged=%s (revision %d/%d)\n", p.Isolation, p.AppliedIsolation, converged, p.AppliedRevision, p.Revision)
			if status.Diagnostic != "" {
				fmt.Fprintln(prepared.CLI.options.Stdout, "Diagnostic: "+status.Diagnostic)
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
			for _, service := range p.Services {
				fmt.Fprintf(prepared.CLI.options.Stdout, "  %s (profile %s)\n", service, service.Profile)
			}
			if len(p.Links) == 0 && len(p.Pairs) == 0 && len(p.Services) == 0 {
				fmt.Fprintln(prepared.CLI.options.Stdout, "No explicit links.")
			}
			if len(status.HostFirewall) != 0 {
				fmt.Fprintln(prepared.CLI.options.Stdout, "UFW is enabled and Subyard adds no UFW rules for network services; unless already allowed, admit the gateway services as root:")
				for _, rule := range status.HostFirewall {
					fmt.Fprintln(prepared.CLI.options.Stdout, "  "+rule)
				}
			}
		}
		return nil
	}
	contexts, err := prepared.CLI.powerYardContexts(prepared.Loaded)
	if err != nil {
		return err
	}
	service := prepared.CLI.networkService(contexts)
	if service == nil {
		return errNoNetworkPolicy
	}
	// An apply converges the host egress rules through the root helper before
	// the yard restarts that wait for them.
	if service.ApplyEgressAsRoot == nil {
		service.ApplyEgressAsRoot = prepared.CLI.applyEgressAsRoot
	}
	prepared.CLI.declarationSources(service, contexts)
	yards := networkYards(contexts)
	// nft is needed for a table and to remove one that a record names or an
	// unreadable record may name, as the root helper decides.
	recordState := func() (unreadable, table bool) {
		if service.Egress == nil {
			return false, false
		}
		record, err := service.Egress.ReadEgress()
		return err != nil, record != nil && record.Bridge != ""
	}
	recordedTable := func() bool {
		unreadable, table := recordState()
		return unreadable || table
	}
	nftRefusal := func(needed bool) error {
		if _, found := prepared.CLI.findNFT(); needed && !found {
			return errors.New("yard isolation needs nft to apply host egress rules; install nftables")
		}
		return nil
	}
	plan, err := service.Prepare(ctx, yards, change)
	if err != nil {
		// Whatever the planner refuses, an unreadable record is drift that
		// every change replaces or removes, and disabling isolation removes
		// a recorded table, so a missing nft is reported with it.
		unreadable, table := recordState()
		disabling := change.Isolation != nil && !*change.Isolation
		// Nor does it hide a foreign port on the bridge isolation would cover.
		var bridgeErr error
		if change.Isolation != nil && *change.Isolation {
			_, bridgeErr = yardnetwork.PrepareEgress(yardnetwork.Policy{Isolation: true}, prepared.Loaded.Context.IncusBridge, plan.Snapshot.Networks)
		}
		if !errors.Is(bridgeErr, yardnetwork.ErrForeignBridgePort) {
			bridgeErr = nil
		}
		return domain.CollectRefusals(err, nftRefusal(unreadable || disabling && table), bridgeErr)
	}
	prepared.setGateSubject(networkGateSubject(plan, endpoints))
	// Only the root helper applies the host egress rules: the command runs
	// it when the applied rules differ from those of the policy it leaves.
	egressWork := func(p yardnetwork.Plan) bool {
		return service.Egress != nil && egressApplyNeeded(args[0], service.EgressDrift(p.FinalPolicy(), p.Snapshot.Networks))
	}
	egressPlanned := egressWork(plan)
	// yard network isolation off works before yard init created the host
	// lock, as after a new host refused to isolate: it creates the lock.
	lock, checked := service.Lock.(interface{ Ready() error })
	// A missing lock is itself work: the opt-out leaves the host lock in place.
	lockPlanned := change.Isolation != nil && !*change.Isolation &&
		checked && errors.Is(lock.Ready(), os.ErrNotExist)
	// Refuse before any yard restarts when the rules cannot be applied: to
	// the bound bridge, or else to the selected yard's.
	needsTable, prepareErr := yardnetwork.PrepareEgress(plan.FinalPolicy(), prepared.Loaded.Context.IncusBridge, plan.Snapshot.Networks)
	if err := domain.CollectRefusals(nftRefusal(egressPlanned && (needsTable || recordedTable())), prepareErr); err != nil {
		return err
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
		if !p.Changed {
			consequences = nil
		}
		if egress {
			action = "yard.network.apply"
			consequences = append(consequences, egressStep.Consequence)
		}
		if lockPlanned {
			action = "yard.network.apply"
			consequences = append([]string{networkLockStep.Consequence}, consequences...)
		}
		return action, domain.ActionDelta{Changed: p.Changed || egress || lockPlanned, Consequences: consequences}, nil
	}
	prepared.assess = func(context.Context) (domain.ActionID, domain.ActionDelta, error) {
		return actionDelta(plan, egressPlanned)
	}
	prepared.exactState = plan.StateBinding()
	prepared.stepsComplete = true
	current := plan
	prepared.steps = func() []domain.OperationStep {
		steps := plan.OperationSteps(current)
		if lockPlanned {
			steps = append([]domain.OperationStep{networkLockStep}, steps...)
		}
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
		if egressWork(fresh) && !egressPlanned {
			return "", domain.ActionDelta{}, fmt.Errorf("%w: host egress rules changed", domain.ErrPlanStale)
		}
		current = fresh
		return actionDelta(fresh, egressPlanned)
	}
	prepared.execute = func(ctx context.Context, orchestrator *application.Orchestrator, diagnostics io.Writer) (domain.AdapterResult, error) {
		if egressPlanned || lockPlanned || current.StartsWeightedVM() {
			if err := prepared.CLI.prepareSudoPrivileges(ctx, diagnostics, prepared.CLI.effectiveUID(), "network"); err != nil {
				return domain.AdapterResult{}, err
			}
		}
		if lockPlanned {
			if err := prepared.CLI.ensureNetworkLockAsRoot(ctx); err != nil {
				return domain.AdapterResult{}, err
			}
		}
		orchestrator.Runner = networkPolicyAdapter{service: service, plan: plan}
		result, _, err := orchestrator.RunAdapter(ctx, prepared.Plan, domain.AdapterRequest{Schema: domain.AdapterProtocolSchema, OperationID: prepared.Plan.OperationID, Adapter: "network", Action: "apply"}, nil)
		if !egressPlanned {
			return result, err
		}
		// The apply converged the rules it changed; the helper re-reads the
		// stored policy for what remains, such as changed host networks.
		egressErr := service.CheckEgress(ctx, prepared.Loaded.Context.IncusBridge)
		if egressApplyNeeded(args[0], egressErr) {
			if egressErr = prepared.CLI.applyEgressAsRoot(ctx); egressErr == nil {
				egressErr = service.CheckEgress(ctx, prepared.Loaded.Context.IncusBridge)
			}
		}
		return result, domain.CollectRefusals(err, egressErr)
	}
	prepared.printResult = func(domain.AdapterResult) {
		fmt.Fprintln(prepared.CLI.options.Stdout, "Network policy converged.")
		for _, binding := range current.Missing {
			service.Warn(yardnetwork.MissingProject(binding))
		}
	}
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
	return domain.AdapterResult{Schema: domain.AdapterProtocolSchema, OperationID: request.OperationID, Status: "ok"}, "", nil
}

// networkGateSubject is what a network policy plan acts on: the yards it
// stops or starts, its updated yards and every yard pending start, and the
// endpoints of a link or unlink. Each is a required action; a yard the plan
// restarts also refuses it while it has pending findings.
func networkGateSubject(plan yardnetwork.Plan, endpoints []string) releasegate.Subject {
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
	subject := releasegate.Subject{Declared: true, Host: true, Pending: true}
	for _, name := range order {
		subject.Acts = append(subject.Acts, releasegate.YardAction{Yard: name, RefusePending: restarted[name]})
	}
	return subject
}

var egressStep = domain.OperationStep{ID: "egress", Target: "nftables/inet/" + yardnetwork.EgressTable,
	Observed: "differs from policy", Desired: "matches policy", Decision: domain.StepApply,
	Preconditions: []string{"host network policy lock"}, Verify: "applied egress record matches the policy",
	Consequence: "replace host egress rules (nftables table inet " + yardnetwork.EgressTable +
		") as root without restarting yards: while isolation is enabled, yards on the bridge reach the internet, " +
		"the gateway's DNS/DHCP and the host and LAN services their profiles declare, but not the rest of the host or LAN and special-use addresses"}

var networkLockStep = domain.OperationStep{ID: "network-lock", Target: "host network policy lock",
	Observed: "absent", Desired: "present", Decision: domain.StepApply, Verify: "the lock has its required ownership and mode",
	Consequence: "create the host network policy lock as root, as yard init does"}

// ensureNetworkLockAsRoot creates the host network policy lock through the
// engine's root helper, granting it to the operator as yard init does.
func (cli *CLI) ensureNetworkLockAsRoot(ctx context.Context) error {
	engine := hostruntime.HelperEnginePath(cli.options.DispatcherPath)
	arguments := []string{"_network-lock", "ensure"}
	command := exec.CommandContext(ctx, engine, arguments...)
	if uid := cli.effectiveUID(); uid != 0 {
		arguments = append(arguments, strconv.Itoa(uid))
		command = exec.CommandContext(ctx, "sudo", append([]string{"-n", "--", engine}, arguments...)...)
	}
	output, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("create the host network policy lock as root: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

// egressApplyNeeded reports whether a network command applies the host egress
// rules as root: when they drifted from the policy it leaves. Changed host
// networks alone are drift only reconcile applies, so a link needs no sudo.
func egressApplyNeeded(command string, drift error) bool {
	return drift != nil && (command == "reconcile" || !errors.Is(drift, yardnetwork.ErrEgressHostNetworksChanged))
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

// yardRenameNetwork is the host network policy of the yard a rename keys by
// its stable ID; it holds the host network lock only for its write.
func (cli *CLI) yardRenameNetwork(yard domain.Context) *yardnetwork.Service {
	service := cli.networkService([]domain.Context{yard})
	if service == nil {
		return nil
	}
	if service.Lock == nil {
		service.Lock = networkruntime.HostLock{}
	}
	return service
}
