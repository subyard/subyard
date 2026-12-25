package profile

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
)

// ReadinessTimeout bounds read-only profile readiness observation.
const ReadinessTimeout = 30 * time.Second

// ServiceCheckError contains only a validated public owner, native status and
// optional closed readiness reason.
type ServiceCheckError struct {
	Owner      string
	NativeExit int
	Reason     string
	cause      error
}

func (failure *ServiceCheckError) Error() string {
	message := fmt.Sprintf("profile service check owner=%s native-exit=%d", failure.Owner, failure.NativeExit)
	if ValidServiceReadinessReason(failure.Reason) {
		message += " reason=" + failure.Reason
	}
	return message
}
func (failure *ServiceCheckError) Unwrap() error { return failure.cause }

// ValidServiceReadinessReason admits only public, secret-free readiness facts.
func ValidServiceReadinessReason(reason string) bool {
	switch reason {
	case "boot-link-missing", "boot-link-target-mismatch", "unit-fragment-mismatch", "boot-dependency-unloaded", "unit-inactive", "transport-unavailable":
		return true
	}
	return false
}

// ValidServiceAdvisory admits the closed codes a converged profile may report.
// An advisory never changes readiness; the profile declares its remediation.
func ValidServiceAdvisory(code string) bool { return code == "storage-capacity" }

// ServiceAdvisory reads one `subyard-profile-advisory-v1 CODE` record from a
// converged check's bounded stderr.
func ServiceAdvisory(output []byte) string {
	buffer := serviceReadinessBuffer(output[:min(len(output), serviceReadinessLimit)])
	return buffer.record("subyard-profile-advisory-v1 ", ValidServiceAdvisory)
}

type serviceReadinessBuffer []byte

const serviceReadinessLimit = 128

func (buffer *serviceReadinessBuffer) Write(data []byte) (int, error) {
	*buffer = append(*buffer, data[:min(len(data), serviceReadinessLimit-len(*buffer))]...)
	return len(data), nil
}

func (buffer *serviceReadinessBuffer) reason() string {
	return buffer.record("subyard-profile-readiness-v1 ", ValidServiceReadinessReason)
}

func (buffer *serviceReadinessBuffer) record(prefix string, valid func(string) bool) string {
	data := string(*buffer)
	// Every valid closed record is shorter than a full (possibly truncated) buffer.
	if len(*buffer) == serviceReadinessLimit || !strings.HasPrefix(data, prefix) || !strings.HasSuffix(data, "\n") {
		return ""
	}
	code := strings.TrimSuffix(strings.TrimPrefix(data, prefix), "\n")
	if !valid(code) {
		return ""
	}
	return code
}

// ServiceCheckExit preserves ordinary drift and native failures separately from
// dispatcher failures. Other service verbs retain their existing exit policy.
func ServiceCheckExit(err error) int {
	var failure *ServiceCheckError
	if errors.As(err, &failure) && failure.NativeExit > 0 && failure.NativeExit <= 255 {
		return failure.NativeExit
	}
	return 2
}

// RunServices is a physical leaf behind the core operation's approval. Hooks
// belong to shipped profiles; secret values never travel in the command line.
func RunServices(ctx context.Context, root string, arguments []string, environment map[string]string, stdout, stderr io.Writer) error {
	if environment["SUBYARD_ENGINE_CONTEXT"] != "1" || environment["SUBYARD_ENGINE_CONTEXT_SCHEMA"] != "1" {
		return errors.New("prepared engine context required")
	}
	if len(arguments) < 1 || len(arguments) > 2 {
		return errors.New("invalid profile service arguments")
	}
	action := arguments[0]
	if !slices.Contains([]string{"--check", "--check-root", "--yes", "--pause", "--resume", "--remove", "--wait-ready", "--init-refresh"}, action) || len(arguments) == 2 && !slices.Contains([]string{"--check", "--check-root", "--yes", "--remove", "--resume"}, action) {
		return errors.New("invalid profile service action")
	}
	definitions, err := Load(root)
	if err != nil {
		return err
	}
	if action == "--wait-ready" {
		return waitStartupReadiness(ctx, root, definitions, environment, time.Second)
	}
	if action == "--init-refresh" {
		return runInitRefresh(ctx, root, definitions, environment, InitRefreshTimeout, stdout, stderr)
	}
	selectedResume := []string{}
	if len(arguments) == 2 {
		selectedResume = strings.Fields(arguments[1])
		if action != "--resume" && len(selectedResume) != 1 {
			return errors.New("scoped profile service requires one profile")
		}
	}
	for _, name := range selectedResume {
		if !slices.ContainsFunc(definitions, func(d Definition) bool { return d.Name == name && d.OwnerService != "" }) {
			return errors.New("unknown profile service")
		}
	}
	paused := []Definition{}
	yard := serviceYard(environment)
	// A scoped removal keeps the yard; an unscoped one runs inside teardown, which deletes
	// the bound instance next.
	removeScope := "yard"
	if len(arguments) == 2 {
		removeScope = "profile"
	}
	run := func(definition Definition, action string, output io.Writer) error {
		command := exec.CommandContext(ctx, "bash", filepath.Join(definition.Root, definition.OwnerService), action)
		command.Dir = root
		command.Env = serviceEnvironment(definition, yard, environment)
		if action == "--remove" {
			command.Env = append(command.Env, RemoveScopeEnvironment+"="+removeScope)
		}
		command.Stdout = output
		command.Stderr = stderr
		var diagnostic serviceReadinessBuffer
		if action == "--check" || action == "--check-root" {
			command.Stdout, command.Stderr = io.Discard, io.Discard
			if environment["SUBYARD_PROFILE_DIAGNOSTICS"] == "1" {
				command.Stderr = &diagnostic
			}
		}
		if err := command.Run(); err != nil {
			if action == "--check" || action == "--check-root" {
				var exit *exec.ExitError
				if errors.As(err, &exit) && exit.ExitCode() > 0 {
					return &ServiceCheckError{Owner: definition.Name, NativeExit: exit.ExitCode(), Reason: diagnostic.reason(), cause: err}
				}
				return errors.New("profile service check unavailable")
			}
			return fmt.Errorf("profile %s owner service %s failed: %w", definition.Name, action, err)
		}
		if code := diagnostic.record("subyard-profile-advisory-v1 ", ValidServiceAdvisory); code != "" {
			fmt.Fprintf(stderr, "profile service advisory owner=%s code=%s\n", definition.Name, code)
		}
		return nil
	}
	// Each paused owner resumes independently: one refusal must not leave the
	// later owners paused.
	resumeFailures := []error{}
	// An unscoped removal names each removed owner on stdout, so teardown resumes
	// only the paused owners that are still installed when a later step fails.
	reportRemoved := action == "--remove" && len(arguments) == 1
	for _, definition := range definitions {
		if definition.OwnerService == "" || action == "--check-root" && !definition.OwnerServiceRoot {
			continue
		}
		if len(arguments) == 2 && !slices.Contains(selectedResume, definition.Name) {
			continue
		}
		var captured bytes.Buffer
		output := stdout
		if action == "--pause" {
			output = &captured
		}
		if reportRemoved {
			output = stderr
		}
		err := run(definition, action, output)
		if action == "--resume" {
			resumeFailures = append(resumeFailures, err)
			continue
		}
		if err == nil && reportRemoved {
			fmt.Fprintln(stdout, definition.Name)
		}
		if err != nil {
			// A failed pause must not strand earlier services; the caller receives no
			// usable pause list on failure and cannot restore those itself.
			for _, previous := range paused {
				_ = run(previous, "--resume", stderr)
			}
			return err
		}
		if action == "--pause" {
			result := strings.TrimSpace(captured.String())
			if result != "" && result != "paused" {
				_ = run(definition, "--resume", stderr)
				for _, previous := range paused {
					_ = run(previous, "--resume", stderr)
				}
				return errors.New("invalid profile service pause response")
			}
			if result == "paused" {
				paused = append(paused, definition)
			}
		}
	}
	if action == "--pause" {
		for _, definition := range paused {
			fmt.Fprintln(stdout, definition.Name)
		}
	}
	return domain.CollectRefusals(resumeFailures...)
}

// RemoveScopeEnvironment tells an owner hook's --remove what stays: "yard" inside
// teardown, which deletes the instance next, or "profile" when the yard stays.
const RemoveScopeEnvironment = "SUBYARD_PROFILE_REMOVE_SCOPE"

// InitRefreshTimeout bounds one profile's best-effort refresh after init.
const InitRefreshTimeout = 5 * time.Minute

// The prepared shell context represents the default yard with an empty selector.
func serviceYard(environment map[string]string) string {
	if yard := environment["SUBYARD_YARD"]; yard != "" {
		return yard
	}
	return "default"
}

func serviceEnvironment(definition Definition, yard string, environment map[string]string) []string {
	env := make([]string, 0, len(environment))
	for key, value := range environment {
		if key != "SUBYARD_PROFILE_SELECTED" && key != RemoveScopeEnvironment {
			env = append(env, key+"="+value)
		}
	}
	selected := "0"
	if definition.Selected(yard, environment) {
		selected = "1"
	}
	return append(env, "SUBYARD_PROFILE_SELECTED="+selected)
}

// runInitRefresh runs `--init-refresh` of every selected owner service that
// declares `init_refresh`, each under its own deadline. A failure never stops
// the next profile; the joined failures are only the caller's warnings.
func runInitRefresh(ctx context.Context, root string, definitions []Definition, environment map[string]string, timeout time.Duration, stdout, stderr io.Writer) error {
	yard := serviceYard(environment)
	var failures []error
	for _, definition := range definitions {
		if !definition.InitRefresh || definition.OwnerService == "" || !definition.Selected(yard, environment) {
			continue
		}
		bounded, cancel := context.WithTimeout(ctx, timeout)
		command := exec.CommandContext(bounded, "bash", filepath.Join(definition.Root, definition.OwnerService), "--init-refresh")
		command.Dir = root
		command.Env = serviceEnvironment(definition, yard, environment)
		command.Stdout, command.Stderr = stdout, stderr
		command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		command.Cancel = func() error { return syscall.Kill(-command.Process.Pid, syscall.SIGKILL) }
		command.WaitDelay = time.Second
		err := command.Run()
		if err != nil && errors.Is(bounded.Err(), context.DeadlineExceeded) {
			err = fmt.Errorf("stopped after %s", timeout)
		}
		cancel()
		if err != nil {
			failures = append(failures, fmt.Errorf("profile %s refresh: %w", definition.Name, err))
		}
	}
	return errors.Join(failures...)
}
