// Package wiring constructs the native adapters behind the ports that the
// engine uses when its options leave a port unset. It is the place where
// adapter construction lives; callers receive ports, not adapter types.
package wiring

import (
	"net/netip"
	"time"

	"github.com/Subyard/Subyard/internal/adapters/credentialmeta"
	"github.com/Subyard/Subyard/internal/adapters/hostruntime"
	"github.com/Subyard/Subyard/internal/adapters/incusclient"
	"github.com/Subyard/Subyard/internal/adapters/projectruntime"
	"github.com/Subyard/Subyard/internal/adapters/remotecontrol"
	"github.com/Subyard/Subyard/internal/adapters/transport"
	"github.com/Subyard/Subyard/internal/ports"
)

// IncusPorts is one native Incus client serving as both the reader and the
// executor. preserveReporting keeps the reporting values of VM configuration.
func IncusPorts(socket string, preserveReporting bool) (ports.IncusReader, ports.InstanceExecutor) {
	client := incusclient.New(socket, "projects")
	client.PreserveReportingVMConfig = preserveReporting
	return client, client
}

// AbsentIncusPorts observe an absent Incus server.
func AbsentIncusPorts() (ports.IncusReader, ports.InstanceExecutor) {
	absent := incusclient.NewAbsent()
	return absent, absent
}

// ProjectObserver observes projects through Incus and the instance executor.
func ProjectObserver(incus ports.Incus, executor ports.InstanceExecutor) ports.ProjectObserver {
	return projectruntime.Runtime{Incus: incus, Executor: executor}
}

// ProjectDataPlane runs project data commands in a yard, streaming when the
// executor can.
func ProjectDataPlane(executor ports.InstanceExecutor, environment []string) ports.YardExecutor {
	streamer, _ := executor.(ports.InstanceStreamExecutor)
	return projectruntime.Runtime{
		Executor: executor, Streamer: streamer,
		Environment: environment, Timeout: 10 * time.Minute, MaxBytes: 64 << 20,
	}
}

// ProjectArchiver archives project directories with the host tar.
func ProjectArchiver(environment []string) ports.DirectoryArchiver {
	return projectruntime.TarArchiver{Environment: environment}
}

// ProjectExportStore keeps project exports in directory.
func ProjectExportStore(directory string) ports.ProjectExportStore {
	return projectruntime.PatchStore{Directory: directory}
}

// VSCode opens projects with the VS Code program found on the host.
func VSCode(program string, environment []string) ports.VSCode {
	return transport.Process{Program: program, Env: environment, MaxBytes: 4 << 20}
}

// RemoteControl is the native remote yard control of one operator.
func RemoteControl(home, configHome, dataHome, publicKey string, environment []string, timeout time.Duration) ports.RemoteControl {
	return remotecontrol.Runtime{
		Home: home, ConfigHome: configHome,
		DataHome:    dataHome,
		PublicKey:   publicKey,
		Environment: environment,
		Timeout:     timeout,
	}
}

var _ ports.RemoteControl = remotecontrol.Runtime{}

// LocalAddresses are the addresses of the host's active interfaces.
func LocalAddresses() ([]netip.Addr, error) {
	return hostruntime.LocalAddresses()
}

// CredentialMetadata reads credential metadata under root.
func CredentialMetadata(root string) ports.CredentialMetadataReader {
	return credentialmeta.Reader{Root: root}
}
