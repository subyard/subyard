// Package sessions admits the sessions an operator opens in a yard: its
// journal, usage report, shell and SSH-agent grant. A use case decides whether
// the session may start and with which client arguments; the caller attaches
// its terminal to it.
package sessions

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
)

// IncusClient is the host program that opens yard sessions.
const IncusClient = "incus"

// Terminal runs a host program for the operator.
type Terminal interface {
	// Attach runs program on the operator's streams and returns its exit code;
	// the error reports a program that did not run.
	Attach(ctx context.Context, program string, arguments []string) (int, error)
	// Output returns the standard output of a program that succeeds.
	Output(ctx context.Context, program string, arguments ...string) ([]byte, error)
}

// Service admits yard sessions.
type Service struct {
	Incus    func() ports.IncusReader
	Terminal Terminal
	// YardCommand is the yard command that addresses a yard, for repair hints.
	YardCommand func(domain.Context) string
	// UsageRepair is the repair a forwarding controller names for its operator.
	UsageRepair string
}

// Logs admits a journal session.
func (service Service) Logs(ctx context.Context, yard domain.Context, journal []string) ([]string, error) {
	instance, err := service.Incus().Instance(ctx, yard.IncusProject, yard.YardInstanceName)
	if err != nil {
		return nil, fmt.Errorf("instance %q is unavailable: %w", yard.YardInstanceName, err)
	}
	if !strings.EqualFold(instance.Status, "running") {
		return nil, errors.New("yard is not running")
	}
	arguments := []string{"exec", yard.YardInstanceName, "--project", yard.IncusProject, "--"}
	return append(arguments, journal...), nil
}

// Usage admits a ccusage report.
func (service Service) Usage(ctx context.Context, yard domain.Context, report []string) ([]string, error) {
	if !service.Running(ctx, yard) {
		return nil, errors.New("yard is not running")
	}
	if _, err := service.Terminal.Output(ctx, IncusClient, "exec", yard.YardInstanceName, "--project", yard.IncusProject,
		"--", "sh", "-eu", "-c", "[ -f /usr/local/bin/ccusage ] && [ ! -L /usr/local/bin/ccusage ] && [ -x /usr/local/bin/ccusage ]"); err != nil {
		hint := service.UsageRepair
		if hint == "" {
			hint = service.YardCommand(yard) + " init"
		}
		return nil, fmt.Errorf("/usr/local/bin/ccusage is missing or not executable; repair with: %s", hint)
	}
	return usageArguments(yard, report), nil
}

func usageArguments(yard domain.Context, arguments []string) []string {
	home := "/home/" + yard.DevUser
	result := []string{
		"exec", yard.YardInstanceName, "--project", yard.IncusProject,
		"--user", strconv.Itoa(yard.DevUID), "--group", strconv.Itoa(yard.DevUID),
		"--cwd", home, "--env", "HOME=" + home, "--env", "USER=" + yard.DevUser,
		"--", "/usr/local/bin/ccusage",
	}
	return append(result, arguments...)
}

// Shell is a requested shell session.
type Shell struct {
	Root bool
	// Selector is the project the operator named, and Path its directory in
	// the yard; without one the shell starts in the developer's home.
	Selector, Path string
	// Command replaces the interactive login shell.
	Command []string
}

// Shell admits a shell session.
func (service Service) Shell(ctx context.Context, yard domain.Context, shell Shell) ([]string, error) {
	directory := "/home/" + yard.DevUser
	if shell.Selector != "" {
		if shell.Path == "" {
			return nil, fmt.Errorf("project %q has no yard path", shell.Selector)
		}
		directory = shell.Path
	}
	if !service.Running(ctx, yard) {
		return nil, fmt.Errorf("yard is not running - start it: %s start", service.YardCommand(yard))
	}
	return shellArguments(yard, shell.Root, directory, shell.Command), nil
}

func shellArguments(yard domain.Context, root bool, cwd string, guestCommand []string) []string {
	userArguments := []string{
		"--user", "0", "--group", "0",
		"--env", "HOME=/home/" + yard.DevUser,
		"--env", "SSH_AUTH_SOCK=/home/" + yard.DevUser + "/.ssh/subyard-agent.sock",
	}
	if root {
		userArguments = []string{"--user", "0", "--group", "0", "--env", "HOME=/root"}
	}
	result := []string{"exec", yard.YardInstanceName, "--project", yard.IncusProject}
	result = append(result, userArguments...)
	result = append(result, "--cwd", cwd)
	if len(guestCommand) == 0 {
		if root {
			return append(result, "-t", "--", "bash", "-l")
		}
		return append(result, "-t", "--", "/usr/sbin/runuser", "-u", yard.DevUser, "--", "bash", "-l")
	}
	result = append(result, "--")
	if !root {
		// The developer's commands, such as self-updating coding agents, come first, as in a login shell.
		result = append(result, "/usr/sbin/runuser", "-u", yard.DevUser, "--", "/bin/sh", "-c", devCommandPath, "sh")
	}
	return append(result, guestCommand...)
}

const devCommandPath = `PATH="$HOME/.local/bin:$PATH"; export PATH; exec "$@"`

// Running reports whether the host's incus client lists the yard as running.
func (service Service) Running(ctx context.Context, yard domain.Context) bool {
	// `incus list NAME` also lists every instance whose name starts with NAME.
	rows, err := service.Terminal.Output(ctx, IncusClient, "list", yard.YardInstanceName,
		"--project", yard.IncusProject, "-f", "csv", "-c", "ns")
	return err == nil && strings.EqualFold(instanceColumns(string(rows), yard.YardInstanceName), "running")
}

// instanceColumns returns the remaining CSV columns of exactly the named
// instance from `incus list -c n...` output, or "" when it is absent.
func instanceColumns(rows, instance string) string {
	for _, row := range strings.Split(rows, "\n") {
		if columns, ok := strings.CutPrefix(strings.TrimSpace(row), instance+","); ok {
			return columns
		}
	}
	return ""
}
