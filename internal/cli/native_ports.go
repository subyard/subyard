package cli

import (
	"net/netip"
	"time"

	"github.com/Subyard/Subyard/internal/ports"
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
	ProjectArchiver(environment []string) ports.DirectoryArchiver
	ProjectExportStore(directory string) ports.ProjectExportStore
	VSCode(program string, environment []string) ports.VSCode
	RemoteControl(home, configHome, dataHome, publicKey string, environment []string, timeout time.Duration) ports.RemoteControl
	LocalAddresses() ([]netip.Addr, error)
	CredentialMetadata(root string) ports.CredentialMetadataReader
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
