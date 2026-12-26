package settings

import (
	"context"
	"io"
	"maps"
	"time"

	"github.com/Subyard/Subyard/internal/application/hosts"
	"github.com/Subyard/Subyard/internal/application/resources"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/resource"
)

// Service changes the configuration of this host for one invocation.
type Service struct {
	Catalog                                   config.Catalog
	Environment                               map[string]string // settings of the caller
	GitEnvironment                            map[string]string // processes of Git
	Program, RepositoryRoot, WorkingDirectory string
	Clock                                     ports.Clock
	Stdout                                    io.Writer

	Native
	// Detached runs every Git command without the terminal.
	Detached bool
	// Connection is the SSH connection that Share opened for this invocation.
	Connection func() ports.GitConnection
	Share      func(ctx context.Context, directory string, remotes []ports.GitRemote) (release func())

	// Load reads another yard of the same host.
	Load func(yard string, loaded config.Loaded) (config.Loaded, error)
	// LoadTarget reads one yard of a target list, or its prospective files.
	LoadTarget func(ctx context.Context, yard string, loaded config.Loaded) (config.Loaded, error)
	// LoadAddresses reads only where the native yard is, when its settings do not load.
	LoadAddresses func(yard, configHome string, files *config.ProspectiveFiles, configDir string) (config.Loaded, error)
	Guests        func() (ports.IncusReader, ports.InstanceExecutor)
	Resources     func() *resources.Service

	// NoteUninitialized reports a yard that release work leaves to its init.
	NoteUninitialized func(Target, ports.InstanceInfo) bool
	// Installed is the applied configuration of a yard; baseline is false without a record.
	Installed func(context.Context, Target) (installed Target, baseline bool, err error)
	// PendingInit are the differences that wait for yard init, and
	// PendingEffective those of them that change what init installs.
	PendingInit      func(desired, installed config.Loaded) []domain.ConfigurationDifference
	PendingEffective func(desired, installed config.Loaded, settings []domain.ConfigurationDifference) ([]domain.ConfigurationDifference, error)
	// Finding attributes a failure to a yard and to the command that repairs it.
	Finding func(cause error, yard, phase, command, action, configHome string) error

	// WithOutput is the service of the same invocation, writing its results to output.
	WithOutput func(output io.Writer) *Service
	// CheckNative refuses yards that share one native instance.
	CheckNative func(current config.Loaded, allLocal bool, owners map[string]string) error
	// Hold serializes changes of one yard with its integrations.
	Hold func(context.Context, config.Loaded) (release func(), err error)
	// Applier writes the files of one yard: as a command of its own, or in this
	// process under the barrier the caller holds.
	Applier func(inProcess bool, output io.Writer) ports.ConfigApplier
	// VerifyApply reads refreshed yards again and compares the expected fingerprints.
	VerifyApply func(ctx context.Context, targets []Target, expected map[string]string, output io.Writer) error
	// AdmitRefresh decides after a publication how its yards are refreshed.
	AdmitRefresh func(ctx context.Context, yard string, names []string) (inProcess bool, finish func() error, err error)
	// ReceivedSteps shows the upstream commits that a pull or push receives.
	ReceivedSteps func(context.Context, config.Loaded, Received, []Request) ([]domain.OperationStep, error)

	effectYards string // the local yards that a plan names, read once

	ResourceRegistry func(root string) (resource.Registry, error)
	// Installation is the installed release's runtime root and configuration home.
	Installation func() (runtimeRoot, configHome string, installed bool, err error)
	// LoadInstalled loads a yard as the installed release at configHome records it.
	LoadInstalled    func(ctx context.Context, yard, configHome string) (config.Loaded, error)
	InspectGate      func(ctx context.Context, yard string) (*releasetransition.Outcome, error)
	CaptureOwner     func(config.Loaded) (hosts.OwnerWrite, error)
	OpenInspector    func() hosts.SourceInspector
	InspectAdmission func(context.Context, hosts.SourceInspector) (releasetransition.SourceAdmission, error)
	Platform         func(config.Loaded) ports.InitPlatform
	// PublishIdentity records the applied developer account of a yard.
	PublishIdentity func(context.Context, config.Loaded) error
}

// Received is the range of upstream commits that the checkout gets.
type Received struct {
	Checkout, HostID, Head, Upstream string
	Commits                          int
	Partial                          bool // count the settings that cannot be listed instead of refusing them
}

type withoutPromptsKey struct{}

// WithoutPrompts marks a plan that is prepared for a client: Git may not ask
// for a passphrase or a password while it contacts a server.
func WithoutPrompts(ctx context.Context) context.Context {
	return context.WithValue(ctx, withoutPromptsKey{}, true)
}

func (service *Service) forPlan(ctx context.Context) *Service {
	if ctx.Value(withoutPromptsKey{}) == true {
		return service.withoutPrompts()
	}
	return service
}

func (service *Service) withoutPrompts() *Service {
	silent := *service
	silent.GitEnvironment = maps.Clone(service.GitEnvironment)
	silent.GitEnvironment["SSH_ASKPASS_REQUIRE"], silent.GitEnvironment["GIT_ASKPASS"] = "never", ""
	silent.Detached = true
	return &silent
}

func (service *Service) now() time.Time {
	if service.Clock == nil {
		return time.Now()
	}
	return service.Clock.Now()
}
