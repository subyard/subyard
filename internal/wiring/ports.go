// Package wiring constructs the native adapters behind the ports that the
// engine uses when its options leave a port unset. It is the place where
// adapter construction lives; the commands inject it into the CLI, which
// receives ports, not adapter types.
package wiring

import (
	"github.com/Subyard/Subyard/internal/adapters/configmaterial"
	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/domain"

	"context"
	"io"
	"net/netip"
	"path/filepath"
	"time"

	"github.com/Subyard/Subyard/internal/adapters/credentialmeta"
	"github.com/Subyard/Subyard/internal/adapters/hostruntime"
	"github.com/Subyard/Subyard/internal/adapters/incusclient"
	"github.com/Subyard/Subyard/internal/adapters/projectruntime"
	"github.com/Subyard/Subyard/internal/adapters/releaseruntime"
	"github.com/Subyard/Subyard/internal/adapters/remotecontrol"
	"github.com/Subyard/Subyard/internal/adapters/securityruntime"
	"github.com/Subyard/Subyard/internal/adapters/sshagentruntime"
	"github.com/Subyard/Subyard/internal/adapters/statusruntime"
	"github.com/Subyard/Subyard/internal/adapters/transport"
	"github.com/Subyard/Subyard/internal/application/hosts"
	"github.com/Subyard/Subyard/internal/application/installation"
	"github.com/Subyard/Subyard/internal/application/owners"
	"github.com/Subyard/Subyard/internal/application/projects"
	"github.com/Subyard/Subyard/internal/application/readiness"
	"github.com/Subyard/Subyard/internal/application/resources"
	"github.com/Subyard/Subyard/internal/application/sessions"
	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/application/teardown"
	"github.com/Subyard/Subyard/internal/application/yardstatus"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/uninstall"
)

// Native builds the native ports of the CLI.
type Native struct{}

// Incus is one native Incus client serving as both the reader and the
// executor. preserveReporting keeps the reporting values of VM configuration.
func (Native) Incus(socket string, preserveReporting bool) (ports.IncusReader, ports.InstanceExecutor) {
	client := incusclient.New(socket, "projects")
	client.PreserveReportingVMConfig = preserveReporting
	return client, client
}

// AbsentIncus observes an absent Incus server.
func (Native) AbsentIncus() (ports.IncusReader, ports.InstanceExecutor) {
	absent := incusclient.NewAbsent()
	return absent, absent
}

// ProjectObserver observes projects through Incus and the instance executor.
func (Native) ProjectObserver(incus ports.Incus, executor ports.InstanceExecutor) ports.ProjectObserver {
	return projectruntime.Runtime{Incus: incus, Executor: executor}
}

// ProjectDataPlane runs project data commands in a yard, streaming when the
// executor can.
func (Native) ProjectDataPlane(executor ports.InstanceExecutor, environment []string) ports.YardExecutor {
	streamer, _ := executor.(ports.InstanceStreamExecutor)
	return projectruntime.Runtime{
		Executor: executor, Streamer: streamer,
		Environment: environment, Timeout: 10 * time.Minute, MaxBytes: 64 << 20,
	}
}

// ProjectHookPaths lists the project hook files installed in a yard.
func (Native) ProjectHookPaths(ctx context.Context, repositoryRoot string, yard domain.Context, data ports.YardExecutor) []string {
	return reconcileruntime.CaptureProjectHookPaths(ctx, repositoryRoot, yard, data)
}

// ProjectArchiver archives project directories with the host tar.
func (Native) ProjectArchiver(environment []string) ports.DirectoryArchiver {
	return projectruntime.TarArchiver{Environment: environment}
}

// ProjectExportStore keeps project exports in directory.
func (Native) ProjectExportStore(directory string) ports.ProjectExportStore {
	return projectruntime.PatchStore{Directory: directory}
}

// VSCode opens projects with the VS Code program found on the host.
func (Native) VSCode(program string, environment []string) ports.VSCode {
	return transport.Process{Program: program, Env: environment, MaxBytes: 4 << 20}
}

// RemoteControl is the native remote yard control of one operator.
func (Native) RemoteControl(home, configHome, dataHome, publicKey string, environment []string, timeout time.Duration) ports.RemoteControl {
	return remotecontrol.Runtime{
		Home: home, ConfigHome: configHome,
		DataHome:    dataHome,
		PublicKey:   publicKey,
		Environment: environment,
		Timeout:     timeout,
	}
}

var _ ports.RemoteControl = remotecontrol.Runtime{}

// SourceInspector verifies the published runtime at repositoryRoot.
func (Native) SourceInspector(repositoryRoot string, diagnostics io.Writer) hosts.SourceInspector {
	return releaseruntime.NewSourceInspector(repositoryRoot, diagnostics)
}

// LockSSHAgent ends the SSH-agent grant of a yard name.
func (Native) LockSSHAgent(ctx context.Context, dataHome, yard string) error {
	return sshagentruntime.Manager{Config: sshagentruntime.Config{Directory: sshagentruntime.Directory(dataHome, yard)}}.Lock(ctx)
}

type sshAgentGrants struct{ sshagentruntime.Manager }

func (sshAgentGrants) ValidateKey(path string) error { return sshagentruntime.ValidateKey(path) }

func (grants sshAgentGrants) CaptureLock(ctx context.Context) (*ports.CapturedGrant, error) {
	return grants.PrepareLock(ctx)
}

// SSHAgentGrants keeps the SSH-agent grant of a yard.
func (Native) SSHAgentGrants(yard domain.Context, dispatcher string, environment []string, stdin io.Reader, stdout, stderr io.Writer) sessions.SSHAgentGrants {
	return sshAgentGrants{sshagentruntime.Manager{Config: sshagentruntime.Config{
		Directory:  sshagentruntime.Directory(yard.Paths.DataHome, yard.YardName),
		Executable: dispatcher,
		SSHPort:    yard.SSHPort, Developer: yard.DevUser,
		IdentityFile:   filepath.Join(yard.Paths.DataHome, "ssh", "id_ed25519"),
		KnownHostsFile: filepath.Join(yard.Paths.DataHome, "ssh", "known_hosts"),
	}, Stdin: stdin, Stdout: stdout, Stderr: stderr, Environment: environment}}
}

// Terminal runs host programs on the operator's streams.
func (Native) Terminal(environment []string, directory string, stdin io.Reader, stdout, stderr io.Writer) sessions.Terminal {
	return transport.Terminal{Env: environment, Directory: directory, Stdin: stdin, Stdout: stdout, Stderr: stderr}
}

// StatusFacts reads the status facts of a yard.
func (Native) StatusFacts(contract resource.StatusContract) readiness.Facts {
	return statusruntime.Runtime{StatusContract: contract}
}

// SpaceCache keeps the measured sizes of yards.
func (Native) SpaceCache(executor ports.InstanceExecutor, now func() time.Time) yardstatus.SpaceCache {
	return statusruntime.Runtime{StatusContract: resource.StatusContract{Executor: executor}, Now: now}
}

// HostRebootReminder is the reboot this host still needs.
func (Native) HostRebootReminder() string { return hostruntime.LocalNetworkManagerReminder() }

// HostRebootRequired is HostRebootReminder without the notice that init resolves.
func (Native) HostRebootRequired() string {
	return hostruntime.RebootRequired(hostruntime.LocalNetworkManagerReminder())
}

// HostCheck checks this host for yard and its neighbours.
func (Native) HostCheck(yard domain.Context, yards []domain.Context, environment map[string]string, incus ports.Incus, output io.Writer) installation.HostCheck {
	return hostCheck{hostruntime.HostCheck{Yard: yard, Yards: yards, Environment: environment, Incus: incus, Output: output}}
}

type hostCheck struct{ hostruntime.HostCheck }

func (check hostCheck) Preflight(ctx context.Context) error {
	return check.Run(ctx, hostruntime.CheckOptions{})
}

// SecurityChecker checks the security contract of a yard.
func (Native) SecurityChecker(contract resource.SecurityContract) ports.SecurityChecker {
	return securityruntime.Runtime{SecurityContract: contract}
}

// YardStateWorker runs the detached yard state refresh with environment.
func (Native) YardStateWorker(environment []string) readiness.Worker {
	return statusruntime.YardStateWorker{Environment: environment}
}

// HostProcesses runs resource and service handlers and the host tools they need.
func (Native) HostProcesses() resources.Processes { return hostruntime.Processes{} }

// Settings are the host programs that configuration commands run.
func (Native) Settings() settings.Native {
	return settings.Native{Git: hostruntime.ConfigGit{}, ObserveFiles: configmaterial.Observe}
}

// LocalAddresses are the addresses of the host's active interfaces.
func (Native) LocalAddresses() ([]netip.Addr, error) {
	return hostruntime.LocalAddresses()
}

// CredentialMetadata reads credential metadata under root.
func (Native) CredentialMetadata(root string) ports.CredentialMetadataReader {
	return credentialmeta.Reader{Root: root}
}

const ownerConnectTimeout = 3 * time.Second

// OwnerSSH opens SSH transports to owner hosts.
func (Native) OwnerSSH() ownerinventory.SSH {
	return transport.OwnerSSH{Program: "ssh", ConnectTimeout: ownerConnectTimeout}
}

// YardSSH reaches a yard through its existing SSH alias.
func (Native) YardSSH(environment []string) projects.YardSSH {
	return transport.YardSSH{Env: environment}
}

// OpenOwnerSession starts an RPC session with the yard engine at a destination.
func (Native) OpenOwnerSession(ctx context.Context, destination, yard string, environment []string, directory string) (owners.Session, error) {
	session, err := (transport.OwnerSSH{Program: "ssh", ConnectTimeout: ownerConnectTimeout}).OpenSession(ctx, destination, yard, environment, directory)
	if err != nil {
		return nil, err
	}
	return session, nil
}

// TeardownProvenance reads what a sealed earlier release created.
func (Native) TeardownProvenance() teardown.Provenance { return teardownProvenance{} }

type teardownProvenance struct{}

func (teardownProvenance) ProducerEvidence(ctx context.Context, runtimeRoot string) (uninstall.ProducerEvidence, error) {
	return releaseruntime.HistoricalUninstallProducerEvidence(ctx, runtimeRoot)
}

func (teardownProvenance) VerifyLegacySource(ctx context.Context, runtimeRoot string) error {
	return releaseruntime.VerifyLegacyUninstallSource(ctx, runtimeRoot)
}
