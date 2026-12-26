package resources

import (
	"context"
	"io"
	"maps"
	"os"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

// PrepareTimeout bounds one read-only handler run.
const PrepareTimeout = 30 * time.Second

// Service runs the resources of one invocation.
type Service struct {
	Catalog         config.Catalog
	RepositoryRoot  string
	BaseEnvironment map[string]string
	Registry        resource.Registry
	Actions         *domain.ActionRegistry
	Incus           ports.IncusReader
	Processes       Processes

	WorkingDirectory string
	Stdin            io.Reader
	Stdout, Stderr   io.Writer
	// Wire is the verb whose session this process serves for a controller, and
	// SessionTransport the command that reaches such a session.
	Wire, SessionTransport string

	// CommandContext and HandlerContext are the yard's and the engine's values
	// for a handler.
	CommandContext func(config.Loaded) map[string]string
	HandlerContext func(command string) map[string]string
	YardContexts   func(config.Loaded) ([]domain.Context, error)
	Network        func([]domain.Context) *yardnetwork.Service
	// OwnerBarrier borrows the installation barrier for a bounded handler; nil
	// without one. Sessions receive none.
	OwnerBarrier func(context.Context, config.Loaded) (*os.File, func(), error)
	// Hold takes the lock of the yard's integrations.
	Hold func(context.Context, config.Loaded) (func(), error)
	// InstalledAccount addresses the account that the yard has now.
	InstalledAccount func(context.Context, config.Loaded) config.Loaded
	// AuthorizeIngress acquires the root that publishing an ingress needs.
	AuthorizeIngress func(context.Context, resource.Definition, *Ingress) error
}

// Prepare returns the native assessment of one resource invocation.
func (service *Service) Prepare(ctx context.Context, loaded config.Loaded, definition resource.Definition, arguments []string) ([]byte, error) {
	return service.PrepareMode(ctx, loaded, definition, arguments, "prepare", nil)
}

// PrepareMode is Prepare for another read-only mode; native adds the facts that
// the handler compares with.
func (service *Service) PrepareMode(ctx context.Context, loaded config.Loaded, definition resource.Definition, arguments []string, mode string, native map[string]string) ([]byte, error) {
	return service.prepareMode(ctx, loaded, definition, arguments, mode, PrepareTimeout, native)
}

func (service *Service) prepareMode(
	ctx context.Context,
	loaded config.Loaded,
	definition resource.Definition,
	arguments []string,
	mode string,
	timeout time.Duration,
	native map[string]string,
) ([]byte, error) {
	if err := resource.CheckHandler(definition.HandlerPath()); err != nil {
		return nil, err
	}
	prepareContext, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	environment := service.environment(loaded, definition, mode, "", "")
	maps.Copy(environment, native)
	call := service.Call(definition, arguments, environment)
	// Session preparation belongs to the session transport, including verbs
	// which have more than one declared local action.
	session := false
	if len(arguments) != 0 {
		for _, action := range service.Registry.ActionDefinitions() {
			local, ok := LocalAction(definition, action.Action)
			if !ok || action.Effect != domain.ActionSession {
				continue
			}
			if _, ok := service.Registry.LookupAction(definition.Command, arguments[0], local); ok {
				session = true
			}
		}
	}
	if !session {
		owner, release, err := service.OwnerBarrier(prepareContext, loaded)
		if err != nil {
			return nil, err
		}
		defer release()
		call.OwnerLock = owner
	}
	return service.Processes.Prepare(prepareContext, call)
}

// Call is a handler run with this invocation's directory and streams.
func (service *Service) Call(definition resource.Definition, arguments []string, environment map[string]string) resource.HandlerCall {
	return resource.HandlerCall{Path: definition.HandlerPath(), Arguments: arguments, Directory: service.WorkingDirectory,
		Environment: resource.EnvironmentList(environment), Stdin: service.Stdin, Stdout: service.Stdout, Stderr: service.Stderr}
}

// Help prints the handler's own help.
func (service *Service) Help(ctx context.Context, loaded config.Loaded, definition resource.Definition) error {
	return service.Processes.Probe(ctx, service.Call(definition, []string{"--help"}, service.environment(loaded, definition, "", "", "")))
}

func (service *Service) environment(
	loaded config.Loaded,
	definition resource.Definition,
	mode string,
	localAction string,
	operationID string,
) map[string]string {
	values := service.CommandContext(loaded)
	for _, name := range []string{
		"ASSUME_YES", "SUBYARD_OPERATION_ID", "SUBYARD_RESOURCE_ACTION",
		"SUBYARD_RESOURCE_MODE", "SUBYARD_RESOURCE_VERB", "SUBYARD_SUDO_PREAUTHORIZED",
	} {
		delete(values, name)
	}
	for name, value := range service.HandlerContext(definition.Command) {
		values[name] = value
	}
	path := service.BaseEnvironment["PATH"]
	if path == "" {
		path = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	}
	definition.SetEndpointState(values)
	values["PATH"] = path
	values["LANG"] = "C.UTF-8"
	values["LC_ALL"] = "C.UTF-8"
	if service.SessionTransport != "" {
		values["SUBYARD_RESOURCE_SESSION_TRANSPORT"] = service.SessionTransport
		if agent, ok := service.BaseEnvironment["SSH_AUTH_SOCK"]; ok {
			values["SSH_AUTH_SOCK"] = agent
		}
	}
	if service.Wire != "" {
		mode = "wire"
		values["SUBYARD_RESOURCE_VERB"] = service.Wire
	}
	if mode != "" {
		values["SUBYARD_RESOURCE_MODE"] = mode
	}
	if localAction != "" {
		values["SUBYARD_RESOURCE_ACTION"] = localAction
	}
	if operationID != "" {
		values["SUBYARD_OPERATION_ID"] = operationID
	}
	return values
}

var sessionEnvironment = []string{
	"HOME", "USER", "LOGNAME", "SHELL", "TERM", "COLORTERM",
	"DISPLAY", "WAYLAND_DISPLAY", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "XAUTHORITY",
}

// ApplyEnvironment is what a handler that acts receives.
func (service *Service) ApplyEnvironment(
	loaded config.Loaded,
	definition resource.Definition,
	localAction string,
	operationID string,
	effect domain.ActionEffect,
) map[string]string {
	values := service.environment(loaded, definition, "apply", localAction, operationID)
	for _, name := range definition.ContextEnvironment {
		_, prepared := values[name]
		_, setting := loaded.Catalog.LookupSetting(name)
		if value, exists := service.BaseEnvironment[name]; exists && !prepared && !setting && len(value) <= 4096 && !strings.ContainsAny(value, "\x00\x1b\r\n") {
			values[name] = value
		}
	}
	if effect == domain.ActionSession {
		for _, name := range sessionEnvironment {
			if value, ok := service.BaseEnvironment[name]; ok {
				values[name] = value
			}
		}
	}
	return values
}

// LocalAction is the action's name within its resource.
func LocalAction(definition resource.Definition, action domain.ActionID) (string, bool) {
	prefix := "resource." + definition.Profile + "." + definition.Name + "."
	local := strings.TrimPrefix(string(action), prefix)
	return local, local != string(action) && domain.SafeName(local)
}
