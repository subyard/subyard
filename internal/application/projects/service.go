// Package projects holds the use cases of the projects registered in yards:
// selection, preparation, admission, copy, export and removal.
package projects

import (
	"context"
	"os"

	"github.com/Subyard/Subyard/internal/application/owners"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
)

// Service resolves and changes the projects of the selected operator.
type Service struct {
	RepositoryRoot string
	// WorkingDir resolves a relative host path; empty leaves it to the process.
	WorkingDir string
	Owners     owners.Service
	// ExplicitYard reports whether the operator selected the yard by name.
	ExplicitYard func() bool
	OperationID  func() string
	// Activate makes a yard the one the command runs in; requireProjects
	// refuses a local yard whose role keeps projects out.
	Activate func(name string, loaded config.Loaded, requireProjects bool) (config.Loaded, error)

	Incus    func() ports.IncusReader
	Data     func() ports.YardExecutor
	Devices  func() ports.InstanceDeviceManager
	Archiver func() ports.DirectoryArchiver
	Exports  func(config.Loaded) ports.ProjectExportStore
	VSCode   func(config.Loaded) ports.VSCode
	// Extensions are the editor extensions to recommend in a workspace.
	Extensions func() []string
	// HookPaths lists the project hook files that a yard has installed.
	HookPaths func(context.Context, domain.Context) []string

	CaptureInputs func(config.Loaded) (Inputs, error)
	// FileIdentity is a comparable identity of a protected file.
	FileIdentity func(path string, info os.FileInfo) (any, error)

	// OwnerState asks the yard's owner about its project records and
	// ForwardOwnerState changes them, reporting to the operator.
	OwnerState        func(ctx context.Context, yard domain.Context, arguments []string) ([]byte, error)
	ForwardOwnerState func(ctx context.Context, yard domain.Context, arguments []string) int
}

func (service Service) loadYardContext(name string, base config.Loaded) (domain.Context, error) {
	loaded, err := service.Owners.LoadYard(name, base)
	return loaded.Context, err
}
