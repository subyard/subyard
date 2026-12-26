package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/adapters/hostruntime"
	"github.com/Subyard/Subyard/internal/adapters/incusclient"
	"github.com/Subyard/Subyard/internal/adapters/networkruntime"
	"github.com/Subyard/Subyard/internal/adapters/releaseruntime"
	"github.com/Subyard/Subyard/internal/adapters/sshagentruntime"
	"github.com/Subyard/Subyard/internal/adapters/testvmsruntime"
	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/childwork"
	"github.com/Subyard/Subyard/internal/cli"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/guestreset"
	"github.com/Subyard/Subyard/internal/ownerpublication"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/uninstall"
	"github.com/Subyard/Subyard/internal/wiring"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

// vmStartPolicyArguments accepts PROJECT INSTANCE [SOCKET]. An omitted or empty
// socket uses the inherited one; a given socket must be absolute.
func vmStartPolicyArguments(arguments []string, inherited string) (project, instance, socket string, err error) {
	if (len(arguments) != 2 && len(arguments) != 3) || !domain.SafeName(arguments[0]) || !domain.SafeName(arguments[1]) {
		return "", "", "", errors.New("usage: _vm-start-policy PROJECT INSTANCE [SOCKET]")
	}
	socket = inherited
	if len(arguments) == 3 && arguments[2] != "" {
		socket = arguments[2]
	}
	if socket != "" && !filepath.IsAbs(socket) {
		return "", "", "", errors.New("VM start policy requires an absolute Incus socket")
	}
	return arguments[0], arguments[1], socket, nil
}

// bootIncusClient preserves reporting values because boot restoration bypasses
// admission and an authorized rollback's retained reader may require that form.
func bootIncusClient(socket string) *incusclient.Client {
	client := incusclient.New(socket, "projects")
	client.PreserveReportingVMConfig = true
	return client
}

// bootPowerReconciler is the guarded boot start that the boot reconciler and the
// guest-reset watcher share.
func bootPowerReconciler(
	ctx context.Context, client *incusclient.Client, contracts []ownerpublication.Contract,
) application.BootPowerReconciler {
	// The boot host reads a policy keyed by yard ID through the instance markers.
	bootHost := yardnetwork.IDKeyedHost{Host: client, IDs: yardnetwork.InstanceYardIDs(ctx, client)}
	bootPolicy := &yardnetwork.Service{Host: bootHost, Lock: networkruntime.HostLock{},
		UseApprovedIngress: true, ClearStaleUDP: (hostruntime.ConntrackCleaner{}).Clear,
		Egress: networkruntime.EgressFirewall{}}
	return application.BootPowerReconciler{
		Inventory: client, Instances: client, Power: client,
		Network:       hostruntime.NetworkGuard{State: hostruntime.LocalNetworkManagerGuardState, AutomaticRetry: true},
		NetworkPolicy: bootPolicy,
		AfterStart:    bootPolicy.ClearBootStaleUDP,
		ReconcilePublications: func(ctx context.Context, yard yardnetwork.Yard) ([]string, error) {
			return reconcilePublications(ctx, client, contracts, yard.Project, yard.Instance)
		},
		ReconcileRunning: func(ctx context.Context, yard yardnetwork.Yard) error {
			ready, err := client.VMCPUConverged(ctx, yard.Project, yard.Instance, true)
			if err == nil && !ready {
				return errors.New("VM host CPU weight did not converge")
			}
			return err
		},
		EnsureNetworkLock: networkruntime.EnsureHostLock,
		ApplyEgress:       func(ctx context.Context) error { return bootPolicy.ApplyEgress(ctx, "") },
		PowerLock:         networkruntime.HostLock{},
		LocalAddresses:    hostruntime.LocalAddresses,
	}
}

func main() {
	cli.CloseConfigRefusalsOnExec()
	// Bootstrap runs this probe from an already verified engine before it has a repository.
	if len(os.Args) == 2 && os.Args[1] == "_bootstrap-draft-capability" {
		if _, err := fmt.Fprintln(os.Stdout, "private-release-draft-v1"); err != nil {
			os.Exit(1)
		}
		return
	}
	// Installers run this read-only verdict from a verified engine, also before it has a repository.
	if len(os.Args) > 1 && os.Args[1] == releaseruntime.HistoryCompatibilityVerb {
		os.Exit(releaseruntime.RunHistoryCompatibility(os.Args[2:], os.Stdout, os.Stderr))
	}
	// The CI broker state collector redacts its whole output with the broker's own rule.
	if len(os.Args) == 2 && os.Args[1] == "_test-vms-redact" {
		os.Exit(testvmsruntime.RunRedactStream(os.Stdin, os.Stdout))
	}
	// Teardown shell and profile adapters run the native guard without a repository.
	if len(os.Args) > 1 && os.Args[1] == "_teardown-guard" {
		os.Exit(uninstall.RunGuard(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	ctx, stop := childwork.NotifyContext(context.Background())
	defer stop()
	// The standalone installer asks the verified engine before consent and any write.
	if len(os.Args) > 1 && os.Args[1] == cli.SingleInstallationVerb {
		os.Exit(cli.RunSingleInstallationCheck(ctx, incusclient.New(os.Getenv("SUBYARD_INCUS_SOCKET"), "projects"), os.Args[2:], os.Stdout, os.Stderr))
	}
	// Shell adapters and the standalone installer use this before repository admission.
	if len(os.Args) > 1 && os.Args[1] == "_confirm" {
		os.Exit(cli.RunTerminalConfirmation(ctx, os.Args[2:], os.Stdin, os.Stdout))
	}
	if len(os.Args) > 1 && (os.Args[1] == "_test-vms-facade" || os.Args[1] == "_test-vms-worker") {
		if err := testvmsruntime.RestoreBrokerMemoryInputs(); err != nil {
			fmt.Fprintf(os.Stderr, "test-vms: %v\n", err)
			os.Exit(1)
		}
	}
	if len(os.Args) > 1 && os.Args[1] == "_vm-start-policy" {
		project, instance, socket, err := vmStartPolicyArguments(os.Args[2:], os.Getenv("SUBYARD_INCUS_SOCKET"))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		client := incusclient.New(socket, "projects")
		client.PreserveReportingVMConfig = os.Getenv("SUBYARD_PRESERVE_VM_REPORTING") == "1"
		if err := client.PrepareVMStart(ctx, project, instance); err != nil {
			fmt.Fprintf(os.Stderr, "VM start policy: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "_vm-cpu" {
		if (len(os.Args) != 5 && len(os.Args) != 6) || (os.Args[2] != "apply" && os.Args[2] != "check") ||
			!domain.SafeName(os.Args[3]) || !domain.SafeName(os.Args[4]) {
			fmt.Fprintln(os.Stderr, "usage: _vm-cpu <apply|check> PROJECT INSTANCE [SOCKET]")
			os.Exit(2)
		}
		socket := os.Getenv("SUBYARD_INCUS_SOCKET")
		if len(os.Args) == 6 {
			socket = os.Args[5]
		}
		if socket != "" && !filepath.IsAbs(socket) {
			fmt.Fprintln(os.Stderr, "VM CPU scheduling requires an absolute Incus socket")
			os.Exit(2)
		}
		client := incusclient.New(socket, "projects")
		ready, err := client.VMCPUConverged(ctx, os.Args[3], os.Args[4], os.Args[2] == "apply")
		if err != nil {
			fmt.Fprintf(os.Stderr, "VM CPU scheduling: %v\n", err)
			os.Exit(2)
		}
		if !ready {
			os.Exit(1)
		}
		return
	}
	hostruntime.RegisterConfigGitSSHWatchdog()
	if len(os.Args) > 1 && os.Args[1] == hostruntime.ConfigGitSSHWatchdogVerb {
		os.Exit(hostruntime.RunConfigGitSSHWatchdog(os.Args[2:], os.Stdin))
	}
	if len(os.Args) > 1 && os.Args[1] == "_incus-operator-access" {
		if len(os.Args) != 3 {
			fmt.Fprintln(os.Stderr, "invalid Incus operator access invocation")
			os.Exit(2)
		}
		if err := incusclient.GrantOperatorAccess(ctx, os.Args[2]); err != nil {
			fmt.Fprintf(os.Stderr, "Incus operator access: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "_incus-bridge-firewall" {
		if len(os.Args) != 4 {
			fmt.Fprintln(os.Stderr, "invalid Incus bridge firewall invocation")
			os.Exit(2)
		}
		owner := ports.InstallationResourceOwner{UID: os.Args[3], DataHome: os.Getenv("SUBYARD_HOME"), ConfigHome: os.Getenv("SUBYARD_CONFIG_HOME")}
		if err := incusclient.ReconcileLocalBridgeFirewall(ctx, os.Args[2], owner); err != nil {
			fmt.Fprintf(os.Stderr, "Incus bridge firewall: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "_profile-services" {
		if len(os.Args) < 4 {
			fmt.Fprintln(os.Stderr, "usage: _profile-services ROOT VERB [PAUSED_IDS]")
			os.Exit(2)
		}
		if err := profile.RunServices(ctx, os.Args[2], os.Args[3:], processEnvironment(), os.Stdout, os.Stderr); err != nil {
			if os.Args[3] == "--check" {
				var check *profile.ServiceCheckError
				if errors.As(err, &check) {
					fmt.Fprintln(os.Stderr, check)
					os.Exit(profile.ServiceCheckExit(check))
				}
				fmt.Fprintln(os.Stderr, "profile service check unavailable")
				os.Exit(profile.ServiceCheckExit(err))
			}
			fmt.Fprintln(os.Stderr, err)
			var exit *exec.ExitError
			if errors.As(err, &exit) && exit.ExitCode() == ports.TeardownPlanStaleExitCode {
				os.Exit(ports.TeardownPlanStaleExitCode)
			}
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "_nm-guard-file-id" {
		if len(os.Args) != 3 {
			fmt.Fprintln(os.Stderr, "usage: _nm-guard-file-id <path>")
			os.Exit(2)
		}
		identity := hostruntime.NetworkManagerFileID(os.Args[2])
		if identity == "" {
			os.Exit(1)
		}
		if _, err := fmt.Fprintln(os.Stdout, identity); err != nil {
			fmt.Fprintf(os.Stderr, "write NetworkManager guard identity: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "_nm-user-config" {
		if len(os.Args) != 3 {
			fmt.Fprintln(os.Stderr, "usage: _nm-user-config <NetworkManager binary>")
			os.Exit(2)
		}
		config, err := hostruntime.NetworkManagerUserReader{Binary: os.Args[2]}.Read(ctx)
		if err == nil {
			_, err = os.Stdout.Write(config)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	// The shell start pipes the error of `incus start` here and prints the hint it gets.
	if len(os.Args) == 2 && os.Args[1] == "_proxy-port-hint" {
		message, _ := io.ReadAll(os.Stdin)
		fmt.Fprint(os.Stdout, incusclient.ProxyPortHint(string(message)))
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "_nm-guard-violations" {
		config, err := io.ReadAll(os.Stdin)
		if err != nil {
			fmt.Fprintf(os.Stderr, "read NetworkManager configuration: %v\n", err)
			os.Exit(1)
		}
		for _, finding := range hostruntime.NetworkManagerConfigViolations(string(config), os.Args[2:]) {
			if _, err := fmt.Fprintln(os.Stdout, finding); err != nil {
				fmt.Fprintf(os.Stderr, "write NetworkManager guard finding: %v\n", err)
				os.Exit(1)
			}
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "_network-lock" {
		if len(os.Args) < 3 || (os.Args[2] != "ensure" && os.Args[2] != "check") || (len(os.Args) != 3 && (os.Args[2] != "ensure" || len(os.Args) != 4)) {
			fmt.Fprintln(os.Stderr, "usage: _network-lock <ensure [UID]|check>")
			os.Exit(2)
		}
		var err error
		if os.Args[2] == "ensure" && len(os.Args) == 4 {
			err = networkruntime.EnsureHostLockOperator(ctx, os.Args[3])
		} else if os.Args[2] == "ensure" {
			err = networkruntime.EnsureHostLock()
		} else {
			err = networkruntime.CheckHostLock()
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "network policy lock: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "_network-egress" {
		bridge := ""
		if len(os.Args) == 4 {
			bridge = os.Args[3]
		}
		if len(os.Args) < 3 || len(os.Args) > 4 || os.Args[2] != "apply" && os.Args[2] != "check" && os.Args[2] != "reapply" ||
			len(os.Args) == 4 && !domain.SafeName(bridge) {
			fmt.Fprintln(os.Stderr, "usage: _network-egress <apply|check> [BRIDGE] | reapply")
			os.Exit(2)
		}
		service := yardnetwork.Service{Host: incusclient.New(os.Getenv("SUBYARD_INCUS_SOCKET"), "projects"),
			Lock: networkruntime.HostLock{}, Egress: networkruntime.EgressFirewall{}}
		var err error
		switch {
		case os.Args[2] == "reapply" && bridge != "":
			fmt.Fprintln(os.Stderr, "usage: _network-egress reapply")
			os.Exit(2)
		case os.Args[2] == "reapply":
			// nftables.service runs this after it loads or flushes the ruleset;
			// its oneshot start has no timeout, so a hung Incus must not block it.
			err = service.ReapplyEgress(ctx, 30*time.Second)
		case os.Args[2] == "apply":
			// The lock lives in /run: a converge after a reboot, as a resumed
			// full uninstall runs, creates it again.
			if err = networkruntime.EnsureHostLock(); err == nil {
				err = service.ApplyEgress(ctx, bridge)
			}
		default:
			err = service.CheckEgress(ctx, bridge)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "yard egress rules: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "_ssh-agent-worker" {
		if len(os.Args) != 3 {
			fmt.Fprintln(os.Stderr, "invalid SSH-agent worker invocation")
			os.Exit(2)
		}
		if err := sshagentruntime.RunDaemon(ctx, os.Args[2]); err != nil {
			fmt.Fprintln(os.Stderr, "SSH-agent worker stopped")
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "_test-vms-facade" {
		configPath := os.Getenv("SUBYARD_TEST_VMS_CONFIG")
		if configPath == "" {
			configPath = testvmsruntime.DefaultConfigPath
		}
		// The broker's authorized-keys command names the granted yard; the
		// owner host's own key and an earlier command name none.
		grantee, err := testvmsruntime.FacadeGrantee(os.Args[2:])
		var cfg testvmsruntime.Config
		if err == nil {
			cfg, err = testvmsruntime.LoadConfig(configPath)
		}
		if err == nil && cfg.Enabled {
			err = testvmsruntime.EnterBrokerMemoryScope(configPath)
		}
		if err == nil {
			events := &testvmsruntime.EventRecorder{
				StateDir: cfg.StateDir,
				Source:   cfg.BrokerSource,
			}
			runtime := &testvmsruntime.Runtime{
				Config: cfg, ConfigPath: configPath, Stdout: os.Stderr, Stderr: os.Stderr,
				Events: events,
			}
			store := testvmsruntime.LeaseStore{
				Path: cfg.LeaseStatePath(), SlotCount: cfg.SlotCount,
			}
			err = (testvmsruntime.Facade{
				Context: ctx, Input: os.Stdin, Grantee: grantee,
				OnObserve: func(slots []testvmsruntime.LeaseSlot) []testvmsruntime.ResourceObservation {
					return runtime.Observe(ctx, slots)
				},
				OnStatus: func(pool testvmsruntime.LeasePool) testvmsruntime.ResourceStatus {
					return runtime.ResourceStatus(ctx, pool)
				},
				EnvironmentSpec: cfg.EnvironmentSpec,
				Shape:           cfg.WithShape,
				Store:           store,
				Output:          os.Stdout,
				Events:          events,
				OnAcquire: func(ctx context.Context, grant testvmsruntime.LeaseGrant, publicKey string) (
					testvmsruntime.LeaseGrant, error,
				) {
					return runtime.AcquireSlot(ctx, store, grant, publicKey)
				},
				OnRelease: func(ctx context.Context, grant testvmsruntime.LeaseGrant) error {
					return runtime.ReleaseSlot(ctx, store, grant)
				},
				OnQuarantine: func(ctx context.Context, grant testvmsruntime.LeaseGrant, cause error) error {
					return runtime.QuarantineSlot(ctx, store, grant, cause)
				},
			}).Run(os.Getenv("SSH_ORIGINAL_COMMAND"))
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "test-vms: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "_test-vms-host-memory-check" {
		if len(os.Args) != 2 {
			fmt.Fprintln(os.Stderr, "invalid physical memory check invocation")
			os.Exit(1)
		}
		if err := testvmsruntime.CheckHostMemory(); err != nil {
			fmt.Fprintf(os.Stderr, "test-vms: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "_test-vms-worker" {
		configPath := os.Getenv("SUBYARD_TEST_VMS_CONFIG")
		if configPath == "" {
			configPath = testvmsruntime.DefaultConfigPath
		}
		runtime, err := testvmsruntime.LoadRuntime(configPath, os.Stdout, os.Stderr)
		if err == nil && runtime.Config.Enabled {
			err = testvmsruntime.EnterBrokerMemoryScope(configPath)
		}
		if err == nil {
			runtime.Stdin = os.Stdin
			runtime.ExecutablePath, err = os.Executable()
		}
		if err == nil {
			err = runtime.Run(ctx, os.Args[2:], processEnvironment())
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "test-vms: %v\n", err)
			if errors.Is(err, testvmsruntime.ErrLeaseTargetStale) {
				os.Exit(testvmsruntime.LeaseTargetStaleExitCode)
			}
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "_test-vms-host-sink" {
		if os.Geteuid() != 0 {
			fmt.Fprintln(os.Stderr, "test-vms host sink requires root")
			os.Exit(1)
		}
		if len(os.Args) != 3 || os.Args[2] != "sync" {
			fmt.Fprintln(os.Stderr, "usage: _test-vms-host-sink sync")
			os.Exit(2)
		}
		operatorGID, err := testvmsruntime.ParseOperatorGID(
			os.Getenv("SUBYARD_OPERATOR_GID"),
		)
		if err == nil {
			err = (&testvmsruntime.HostSink{
				DataHome:    os.Getenv("SUBYARD_HOME"),
				ConfigHome:  os.Getenv("SUBYARD_CONFIG_HOME"),
				Incus:       os.Getenv("SUBYARD_INCUS"),
				Output:      os.Stdout,
				OperatorGID: operatorGID,
			}).Sync(ctx)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "test-vms host sink: %v\n", err)
			os.Exit(1)
		}
		return
	}
	// The test-vms-client owner hook delivers a changed grant list at once.
	if len(os.Args) > 1 && os.Args[1] == "_test-vms-grants" {
		if len(os.Args) != 3 || os.Args[2] != "deliver" {
			fmt.Fprintln(os.Stderr, "usage: _test-vms-grants deliver")
			os.Exit(2)
		}
		if err := testvmsruntime.DeliverGrants(ctx, testvmsruntime.ProcessRunner{}, "incus",
			os.Getenv("SUBYARD_CONFIG_HOME"), os.Getenv("SUBYARD_HOME"), os.Stderr); err != nil {
			fmt.Fprintf(os.Stderr, "test-vms grants: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "_publication-contracts" {
		root, err := repositoryRoot()
		if err == nil {
			err = ownerpublication.RequireReader(root, os.Getenv("SUBYARD_CONFIG_HOME"))
		}
		var contracts []ownerpublication.Contract
		if err == nil {
			contracts, err = ownerpublication.Load(root)
		}
		var encoded string
		if err == nil {
			encoded, err = ownerpublication.Encode(contracts)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Fprintln(os.Stdout, encoded)
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "_publications" {
		if len(os.Args) != 4 || !domain.SafeName(os.Args[2]) || !domain.SafeName(os.Args[3]) {
			fmt.Fprintln(os.Stderr, "usage: _publications PROJECT INSTANCE")
			os.Exit(2)
		}
		root, err := repositoryRoot()
		var contracts []ownerpublication.Contract
		if err == nil {
			contracts, err = ownerpublication.Load(root)
		}
		client := incusclient.New(os.Getenv("SUBYARD_INCUS_SOCKET"), "projects")
		var waiting []string
		if err == nil {
			waiting, err = reconcilePublications(ctx, client, contracts, os.Args[2], os.Args[3], func() error {
				return ownerpublication.RequireReader(root, os.Getenv("SUBYARD_CONFIG_HOME"))
			})
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		for _, endpoint := range waiting {
			fmt.Fprintln(os.Stdout, endpoint)
		}
		return
	}
	if len(os.Args) > 1 && (os.Args[1] == "_power-reconcile" || os.Args[1] == "_guest-reset-watch") {
		// The guest-reset watcher's unit runs this probe first: an engine from before the
		// watcher, left by a rollback, refuses it and the unit is skipped.
		if os.Args[1] == "_guest-reset-watch" && len(os.Args) == 3 && os.Args[2] == "probe" {
			return
		}
		client := bootIncusClient(os.Getenv("SUBYARD_INCUS_SOCKET"))
		var contracts []ownerpublication.Contract
		if encoded := os.Getenv("SUBYARD_PUBLICATION_CONTRACTS"); encoded != "" {
			var err error
			contracts, err = ownerpublication.Decode(encoded)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
		}
		reconciler := bootPowerReconciler(ctx, client, contracts)
		if os.Args[1] == "_power-reconcile" {
			os.Exit(cli.RunBootPower(ctx, os.Args[2:], os.Stdout, os.Stderr, reconciler))
		}
		if len(os.Args) != 2 {
			fmt.Fprintln(os.Stderr, "subyard-guest-reset: _guest-reset-watch accepts only probe")
			os.Exit(2)
		}
		// The unit's root-only runtime directory holds the restart counts.
		runtimeDirectory := os.Getenv("RUNTIME_DIRECTORY")
		if runtimeDirectory == "" {
			fmt.Fprintln(os.Stderr, "subyard-guest-reset: RUNTIME_DIRECTORY is required")
			os.Exit(2)
		}
		admission := &guestreset.Admission{
			Log: client.QMPLog, Store: guestreset.Store{Dir: runtimeDirectory}, Now: time.Now, Out: os.Stdout,
		}
		reconciler.GuestResetStart = admission.Admit
		watcher := guestreset.Watcher{
			Subscribe: client.GuestResetSignals, Now: time.Now, After: time.After, Out: os.Stderr,
			Scan: func(ctx context.Context) (time.Time, error) {
				ctx, cancel := context.WithTimeout(ctx, guestreset.PassTimeout)
				defer cancel()
				result, err := reconciler.Run(ctx)
				for _, reference := range result.Started {
					fmt.Fprintf(os.Stdout, "subyard-guest-reset: started %s\n", reference)
				}
				for _, waiting := range result.Waiting {
					fmt.Fprintf(os.Stdout, "subyard-guest-reset: waiting-for-address %s: %s\n",
						waiting.Instance, strings.Join(waiting.Addresses, ", "))
				}
				return admission.TakeNextCheck(), err
			},
		}
		if err := watcher.Run(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "subyard-guest-reset: %v\n", err)
			os.Exit(1)
		}
		return
	}
	root, err := repositoryRoot()
	if err != nil {
		fmt.Fprintf(os.Stderr, "yard: %v\n", err)
		os.Exit(2)
	}
	workingDirectory, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(os.Stderr, "yard: resolve working directory: %v\n", err)
		os.Exit(2)
	}
	dispatcherPath, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "yard: resolve executable: %v\n", err)
		os.Exit(2)
	}
	program, err := cli.New(cli.Options{
		RepositoryRoot: root,
		DispatcherPath: dispatcherPath,
		Program:        filepath.Base(os.Args[0]),
		Arguments:      os.Args[1:],
		Environment:    os.Environ(),
		WorkingDir:     workingDirectory,
		Stdin:          os.Stdin,
		Stdout:         os.Stdout,
		Stderr:         os.Stderr,
		// The engine itself runs the detached yard state refresh.
		YardStateWorker: dispatcherPath,
		Native:          wiring.Native{},
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "yard: initialize engine: %v\n", err)
		os.Exit(2)
	}
	// The engine holds the refusal report descriptor; no subprocess sees its name.
	_ = os.Unsetenv(cli.ConfigRefusalsFDVariable)
	os.Exit(program.Run(ctx))
}

func processEnvironment() map[string]string {
	result := map[string]string{}
	for _, assignment := range os.Environ() {
		for index := range assignment {
			if assignment[index] == '=' {
				result[assignment[:index]] = assignment[index+1:]
				break
			}
		}
	}
	return result
}

func repositoryRoot() (string, error) {
	if explicit := os.Getenv("SUBYARD_REPOSITORY_ROOT"); explicit != "" {
		return filepath.Abs(explicit)
	}
	executable, err := os.Executable()
	if err != nil {
		return "", err
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		return "", err
	}
	directory := filepath.Dir(executable)
	if filepath.Base(directory) == "bin" {
		return filepath.Dir(directory), nil
	}
	if filepath.Base(directory) == ".build" {
		return filepath.Dir(directory), nil
	}
	return "", fmt.Errorf("set SUBYARD_REPOSITORY_ROOT for executable %s", executable)
}

// Recheck once on an attach failure: the exact address can disappear between
// local observation and binding. Ownership/port conflicts still return errors.
func reconcilePublications(ctx context.Context, client *incusclient.Client, contracts []ownerpublication.Contract, project, name string, beforeWrite ...func() error) ([]string, error) {
	return ownerpublication.ReconcileAddresses(hostruntime.LocalAddresses, func(addresses []netip.Addr) ([]string, error) {
		return client.ReconcilePublications(ctx, project, name, contracts, addresses, beforeWrite...)
	})
}
