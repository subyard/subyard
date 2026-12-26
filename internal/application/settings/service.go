package settings

import (
	"context"
	"io"
	"maps"
	"time"

	"github.com/Subyard/Subyard/internal/application/resources"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/ports"
)

// Service changes the configuration of this host for one invocation.
type Service struct {
	Catalog                                   config.Catalog
	Environment                               map[string]string // settings of the caller
	GitEnvironment                            map[string]string // processes of Git
	Program, RepositoryRoot, WorkingDirectory string
	Clock                                     ports.Clock
	Stdout                                    io.Writer

	Git ports.ConfigGit
	// Detached runs every Git command without the terminal.
	Detached bool
	// Connection is the SSH connection that Share opened for this invocation.
	Connection func() ports.GitConnection
	Share      func(ctx context.Context, directory string, remotes []ports.GitRemote) (release func())

	// Load reads another yard of the same host.
	Load      func(yard string, loaded config.Loaded) (config.Loaded, error)
	Guests    func() (ports.IncusReader, ports.InstanceExecutor)
	Resources func() *resources.Service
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
