package cli

import (
	"context"
	"io"
	"net/netip"
	"time"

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
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/resource"
)

// NativePorts builds the native adapters behind the ports that Options leaves
// unset. The command injects it, so the CLI depends on ports only. A factory
// is called when its port is needed: it receives the environment and paths of
// that moment.
type NativePorts interface {
	// Incus is one native Incus client serving as both the reader and the
	// executor. preserveReporting keeps the reporting values of VM configuration.
	Incus(socket string, preserveReporting bool) (ports.IncusReader, ports.InstanceExecutor)
	// AbsentIncus observes an absent Incus server.
	AbsentIncus() (ports.IncusReader, ports.InstanceExecutor)
	ProjectObserver(ports.Incus, ports.InstanceExecutor) ports.ProjectObserver
	// ProjectDataPlane runs project data commands in a yard, streaming when the
	// executor can.
	ProjectDataPlane(executor ports.InstanceExecutor, environment []string) ports.YardExecutor
	// ProjectHookPaths lists the project hook files installed in a yard.
	ProjectHookPaths(ctx context.Context, repositoryRoot string, yard domain.Context, data ports.YardExecutor) []string
	ProjectArchiver(environment []string) ports.DirectoryArchiver
	ProjectExportStore(directory string) ports.ProjectExportStore
	VSCode(program string, environment []string) ports.VSCode
	RemoteControl(home, configHome, dataHome, publicKey string, environment []string, timeout time.Duration) ports.RemoteControl
	OwnerSSH() ownerinventory.SSH
	// YardSSH runs its SSH clients with environment.
	YardSSH(environment []string) projects.YardSSH
	// OpenOwnerSession starts an RPC session with the yard engine at a
	// destination; its SSH process runs with environment from directory.
	OpenOwnerSession(ctx context.Context, destination, yard string, environment []string, directory string) (owners.Session, error)
	// SourceInspector verifies the published runtime at repositoryRoot;
	// diagnostics receives the output of its candidate processes.
	SourceInspector(repositoryRoot string, diagnostics io.Writer) hosts.SourceInspector
	// LockSSHAgent ends the SSH-agent grant of a yard name.
	LockSSHAgent(ctx context.Context, dataHome, yard string) error
	// SSHAgentGrants keeps the SSH-agent grant of a yard. dispatcher runs its
	// worker; an unlock reads the key passphrase from the given streams.
	SSHAgentGrants(yard domain.Context, dispatcher string, environment []string, stdin io.Reader, stdout, stderr io.Writer) sessions.SSHAgentGrants
	// Terminal runs host programs on the operator's streams.
	Terminal(environment []string, directory string, stdin io.Reader, stdout, stderr io.Writer) sessions.Terminal
	// StatusFacts reads the resource, integration, security and space facts of a yard.
	StatusFacts(resource.StatusContract) readiness.Facts
	// SpaceCache keeps the measured sizes of yards.
	SpaceCache(executor ports.InstanceExecutor, now func() time.Time) yardstatus.SpaceCache
	// HostRebootReminder is the reboot this host still needs; empty without one.
	HostRebootReminder() string
	// HostRebootRequired is HostRebootReminder without the notice that init resolves.
	HostRebootRequired() string
	// HostCheck checks this host for yard and its neighbours; a preflight writes to output.
	HostCheck(yard domain.Context, yards []domain.Context, environment map[string]string, incus ports.Incus, output io.Writer) installation.HostCheck
	// HostProcesses runs resource and service handlers and the host tools they need.
	HostProcesses() resources.Processes
	SecurityChecker(resource.SecurityContract) ports.SecurityChecker
	// Settings are the host programs that configuration commands run.
	Settings() settings.Native
	// YardStateWorker runs the detached yard state refresh with environment.
	YardStateWorker(environment []string) readiness.Worker
	LocalAddresses() ([]netip.Addr, error)
	CredentialMetadata(root string) ports.CredentialMetadataReader
	TeardownProvenance() teardown.Provenance
}

// defaultNativePorts serves an Options without Native. Only the package's
// tests set it; New refuses an invocation that has neither.
var defaultNativePorts NativePorts

func (cli *CLI) native() NativePorts {
	if cli.options.Native != nil {
		return cli.options.Native
	}
	return defaultNativePorts
}
