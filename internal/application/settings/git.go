// Package settings owns the desired configuration of a host: its Git source, the
// yards it configures, and the changes a command applies to both.
package settings

import (
	"context"
	"errors"
	"maps"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/guestconfig"
	"github.com/Subyard/Subyard/internal/ports"
)

// Native are the host programs that configuration commands run.
type Native struct {
	Git ports.ConfigGit
	// ObserveFiles reads the configuration files of a running yard.
	ObserveFiles func(context.Context, ports.InstanceExecutor, domain.Context, []guestconfig.Desired) ([]guestconfig.File, error)
}

func (service *Service) gitRun(
	ctx context.Context,
	checkout string,
	arguments ...string,
) error {
	_, err := service.gitOutputBytes(ctx, checkout, arguments...)
	return err
}

func (service *Service) gitOutput(
	ctx context.Context,
	checkout string,
	arguments ...string,
) (string, error) {
	output, err := service.gitOutputBytes(ctx, checkout, arguments...)
	return string(output), err
}

func (service *Service) gitInspect(
	ctx context.Context,
	checkout string,
	arguments ...string,
) (string, error) {
	output, err := service.gitInspectBytes(ctx, checkout, arguments...)
	return string(output), err
}

func (service *Service) gitOutputBytes(
	ctx context.Context,
	checkout string,
	arguments ...string,
) ([]byte, error) {
	return service.gitOutputWithEnvironment(ctx, checkout, nil, arguments...)
}

func (service *Service) gitInspectBytes(
	ctx context.Context,
	checkout string,
	arguments ...string,
) ([]byte, error) {
	// Registered-checkout inspection is action planning. Git status may
	// otherwise refresh the index before consent or during a no-op.
	return service.gitOutputWithEnvironment(
		ctx, checkout, gitInspectionOverrides(), arguments...,
	)
}

func gitInspectionOverrides() map[string]string {
	return map[string]string{"GIT_OPTIONAL_LOCKS": "0"}
}

func (service *Service) gitOutputWithEnvironment(
	ctx context.Context,
	checkout string,
	overrides map[string]string,
	arguments ...string,
) ([]byte, error) {
	stdout, stderr, err := service.Git.Run(ctx,
		service.gitCommand("", overrides, append([]string{"-C", checkout}, arguments...)...))
	if err != nil {
		detail := BoundedGitText(strings.TrimSpace(string(stderr)))
		if detail == "" {
			detail = err.Error()
		}
		return nil, errors.New(detail)
	}
	return stdout, nil
}

func (service *Service) gitCommand(directory string, overrides map[string]string, arguments ...string) ports.GitCommand {
	environment := maps.Clone(service.GitEnvironment)
	environment["GIT_TERMINAL_PROMPT"], environment["LC_ALL"] = "0", "C"
	maps.Copy(environment, overrides)
	return ports.GitCommand{Directory: directory, Arguments: arguments, Environment: environment,
		Detached: service.Detached, Connection: service.Connection()}
}

// ShareRegisteredGit scopes one SSH connection per endpoint to this
// command's registered configuration upstream. Git resolves insteadOf and
// pushInsteadOf locally, so the effective fetch and push URLs decide sharing.
func (service *Service) ShareRegisteredGit(ctx context.Context, loaded config.Loaded, push bool) func() {
	record, exists, err := configsync.ReadSourceRecord(loaded.Context.Paths.ConfigHome)
	if err != nil || !exists {
		return func() {}
	}
	remotes, err := service.gitEffectiveRemotes(ctx, record.Checkout, push)
	if err != nil {
		return func() {}
	}
	return service.Share(ctx, record.Checkout, remotes)
}

func (service *Service) gitEffectiveRemotes(ctx context.Context, checkout string, push bool) ([]ports.GitRemote, error) {
	upstream, err := service.gitInspect(ctx, checkout, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}")
	if err != nil {
		return nil, err
	}
	name, _, found := strings.Cut(strings.TrimSpace(upstream), "/")
	if !found || name == "" {
		return nil, errors.New("upstream has no remote")
	}
	// A custom remote program changes the command that OpenSSH matches; the
	// isolated candidate fetches through a remote named origin.
	for _, remote := range []string{name, "origin"} {
		for _, key := range []string{"uploadpack", "receivepack"} {
			value, err := service.gitInspect(ctx, checkout, "config", "--get", "--default=", "remote."+remote+"."+key)
			if err != nil {
				return nil, err
			}
			if strings.TrimSpace(value) != "" {
				return nil, errors.New("remote uses a custom Git program")
			}
		}
	}
	fetch, err := service.gitInspect(ctx, checkout, "remote", "get-url", "--", name)
	if err != nil {
		return nil, err
	}
	remotes := []ports.GitRemote{{URL: strings.TrimRight(fetch, "\r\n"), Program: "git-upload-pack"}}
	if push {
		urls, err := service.gitInspect(ctx, checkout, "remote", "get-url", "--push", "--all", "--", name)
		if err != nil {
			return nil, err
		}
		// One URL per line; a URL may contain spaces.
		for _, url := range strings.Split(urls, "\n") {
			if url = strings.TrimRight(url, "\r"); url != "" {
				remotes = append(remotes, ports.GitRemote{URL: url, Program: "git-receive-pack"})
			}
		}
	}
	return remotes, nil
}
