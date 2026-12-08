package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/testkit"
	"golang.org/x/sys/unix"
)

func TestRepositoryQueriesUseGoManifest(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig(), withWorkingDir(""))
	var stdout bytes.Buffer
	program := fixture.New(Options{
		Arguments:   []string{"--command-effect", "status"},
		Environment: []string{"HOME=" + testkit.TempDir(t), "SUBYARD_NO_AUDIT=1"}, Stdout: &stdout,
	})
	if code := program.Run(context.Background()); code != 0 || stdout.String() != "read\n" {
		t.Fatalf("manifest query failed: code=%d output=%q", code, stdout.String())
	}
}

func TestHeadlessReportingReaderProbe(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig(), withWorkingDir(""))
	var stdout bytes.Buffer
	program := fixture.New(Options{Arguments: []string{"--command-effect", "_vm-start-policy"},
		Environment: []string{"HOME=" + testkit.TempDir(t), "SUBYARD_NO_AUDIT=1"}, Stdout: &stdout})
	if code := program.Run(context.Background()); code != 0 || stdout.String() != "mutate\n" {
		t.Fatalf("headless reader probe: code=%d output=%q", code, stdout.String())
	}
}

func TestVMStartPolicyRejectsGlobalOptionsBeforeAdmission(t *testing.T) {
	for _, arguments := range [][]string{
		{"--yes", "_vm-start-policy", "p", "i"},
		{"-Y", "default", "_vm-start-policy", "p", "i"},
		{"--yes", "-Y", "remote/yard", "_vm-start-policy", "p", "i"},
	} {
		t.Run(strings.Join(arguments, " "), func(t *testing.T) {
			fixture := newFixture(t, withCheckoutConfig(), withWorkingDir(""))
			home := testkit.TempDir(t)
			var stdout, stderr bytes.Buffer
			program := fixture.New(Options{
				Arguments:   arguments,
				Environment: []string{"HOME=" + home}, Stdout: &stdout, Stderr: &stderr,
			})
			if code := program.Run(context.Background()); code != 2 || stdout.Len() != 0 ||
				stderr.String() != "yard: _vm-start-policy must be invoked directly without global options\n" {
				t.Fatalf("internal invocation: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
			}
			entries, err := os.ReadDir(home)
			if err != nil || len(entries) != 0 {
				t.Fatalf("internal invocation reached admission or audit: entries=%v err=%v", entries, err)
			}
		})
	}
}

func TestStreamPromptAcceptsDefaultYesOnlyOnInteractiveEnter(t *testing.T) {
	var output bytes.Buffer
	accepted, err := (streamPrompt{
		input: strings.NewReader("\n"), output: &output, interactive: func() bool { return true },
	}).Confirm(context.Background(), domain.ConfirmationRequest{
		Summary: "Update configuration", Consequences: []string{"replace local settings"},
		Default: domain.ConfirmationDefaultYes,
	})
	if !accepted || err != nil || !strings.Contains(output.String(), "  - replace local settings\n") ||
		!strings.Contains(output.String(), "Proceed? [Y/n]") {
		t.Fatalf("interactive default yes accepted=%v err=%v output=%q", accepted, err, output.String())
	}
}

func TestStreamPromptDeclinesDefaultNoOnEnter(t *testing.T) {
	var output bytes.Buffer
	accepted, err := (streamPrompt{
		input: strings.NewReader("\n"), output: &output, interactive: func() bool { return true },
	}).Confirm(context.Background(), domain.ConfirmationRequest{
		Summary: "Delete data", Default: domain.ConfirmationDefaultNo,
	})
	if accepted || !errors.Is(err, domain.ErrOperationDeclined) ||
		domain.ConfirmationErrorClass(err) != domain.OperationDeclinedCode ||
		!strings.Contains(output.String(), "Proceed? [y/N]") {
		t.Fatalf("default no accepted=%v err=%v class=%q output=%q", accepted, err,
			domain.ConfirmationErrorClass(err), output.String())
	}
}

func TestStreamPromptAcceptsExplicitYes(t *testing.T) {
	for _, answer := range []string{"y\n", "YES\n", "н\n"} {
		t.Run(strings.TrimSpace(answer), func(t *testing.T) {
			accepted, err := (streamPrompt{
				input: strings.NewReader(answer), output: io.Discard, interactive: func() bool { return true },
			}).Confirm(context.Background(), domain.ConfirmationRequest{
				Summary: "Update configuration", Default: domain.ConfirmationDefaultNo,
			})
			if !accepted || err != nil {
				t.Fatalf("answer %q accepted=%v err=%v", answer, accepted, err)
			}
		})
	}
}

func TestStreamPromptDeclinesExplicitNo(t *testing.T) {
	for _, answer := range []string{"n\n", "NO\n", "т\n"} {
		t.Run(strings.TrimSpace(answer), func(t *testing.T) {
			accepted, err := (streamPrompt{
				input: strings.NewReader(answer), output: io.Discard, interactive: func() bool { return true },
			}).Confirm(context.Background(), domain.ConfirmationRequest{
				Summary: "Update configuration", Default: domain.ConfirmationDefaultYes,
			})
			if accepted || !errors.Is(err, domain.ErrOperationDeclined) {
				t.Fatalf("answer %q accepted=%v err=%v", answer, accepted, err)
			}
		})
	}
}

func TestStreamPromptRetriesInvalidInteractiveInput(t *testing.T) {
	for name, invalid := range map[string]string{"unknown": "ы", "malformed UTF-8": "\xa5"} {
		t.Run(name, func(t *testing.T) {
			var output bytes.Buffer
			accepted, err := (streamPrompt{
				input: strings.NewReader(invalid + "\nн\n"), output: &output, interactive: func() bool { return true },
			}).Confirm(context.Background(), domain.ConfirmationRequest{
				Summary: "Update configuration", Default: domain.ConfirmationDefaultNo,
			})
			if !accepted || err != nil || strings.Count(output.String(), "Proceed?") != 2 ||
				strings.Count(output.String(), "Unrecognized answer; asking again.\n") != 1 {
				t.Fatalf("invalid retry accepted=%v err=%v output=%q", accepted, err, output.String())
			}
		})
	}
}

func TestStreamPromptRejectsEOF(t *testing.T) {
	for _, input := range []string{"", "y"} {
		t.Run(input, func(t *testing.T) {
			accepted, err := (streamPrompt{
				input: strings.NewReader(input), output: io.Discard, interactive: func() bool { return true },
			}).Confirm(context.Background(), domain.ConfirmationRequest{
				Summary: "Update configuration", Default: domain.ConfirmationDefaultYes,
			})
			if accepted || !errors.Is(err, domain.ErrConfirmationRequired) ||
				domain.ConfirmationErrorClass(err) != domain.ConfirmationRequiredCode {
				t.Fatalf("EOF accepted=%v err=%v class=%q", accepted, err, domain.ConfirmationErrorClass(err))
			}
		})
	}
}

func TestStreamPromptUsesOriginalDescriptor(t *testing.T) {
	for _, name := range []string{"stdin", "migration descriptor"} {
		t.Run(name, func(t *testing.T) {
			// Linux cannot reopen a socket through procfs, even with full permissions.
			fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
			if err != nil {
				t.Fatal(err)
			}
			input := os.NewFile(uintptr(fds[0]), "operator input")
			defer input.Close()
			keys := os.NewFile(uintptr(fds[1]), "operator keys")
			defer keys.Close()
			if reopened, err := os.Open(fmt.Sprintf("/proc/self/fd/%d", fds[0])); err == nil {
				reopened.Close()
				t.Fatal("fixture unexpectedly permits reopening the descriptor")
			}
			flags, err := unix.FcntlInt(uintptr(fds[0]), unix.F_GETFL, 0)
			if err != nil {
				t.Fatal(err)
			}
			prompt := streamPrompt{input: input, output: io.Discard, interactive: func() bool { return true }}
			if name == "migration descriptor" {
				prompt.input = descriptorReader(fds[0])
			}
			request := domain.ConfirmationRequest{Summary: "Confirm update", Default: domain.ConfirmationDefaultYes}
			if _, err := keys.WriteString("y\nn\ny"); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if accepted, err := prompt.Confirm(ctx, request); err != nil || !accepted {
				t.Fatalf("confirmation: accepted=%v err=%v", accepted, err)
			}
			if accepted, err := prompt.Confirm(ctx, request); !errors.Is(err, domain.ErrOperationDeclined) || accepted {
				t.Fatalf("next confirmation: accepted=%v err=%v", accepted, err)
			}

			done := make(chan struct{})
			var accepted bool
			var promptErr error
			go func() {
				defer close(done)
				accepted, promptErr = prompt.Confirm(ctx, request)
			}()
			defer func() {
				cancel()
				keys.Close()
				<-done
			}()
			ticker := time.NewTicker(time.Millisecond)
			defer ticker.Stop()
			for {
				queued, err := unix.IoctlGetInt(fds[0], unix.TIOCINQ)
				if err != nil {
					t.Fatal(err)
				}
				if queued == 0 {
					break
				}
				select {
				case <-ticker.C:
				case <-done:
					t.Fatalf("confirmation exited with an incomplete answer: accepted=%v err=%v", accepted, promptErr)
				case <-ctx.Done():
					t.Fatal("confirmation did not read input")
				}
			}
			cancel()
			select {
			case <-done:
				if accepted || !errors.Is(promptErr, context.Canceled) {
					t.Fatalf("interrupted confirmation: accepted=%v err=%v", accepted, promptErr)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("confirmation waited for input after cancellation")
			}
			if got, err := unix.FcntlInt(uintptr(fds[0]), unix.F_GETFL, 0); err != nil || got != flags {
				t.Fatalf("confirmation changed input flags: got=%#x want=%#x err=%v", got, flags, err)
			}
		})
	}
}

func TestStreamPromptRejectsPipedInputWithoutConsumingIt(t *testing.T) {
	input := strings.NewReader("y\n")
	accepted, err := (streamPrompt{
		input: input, output: io.Discard, interactive: func() bool { return false },
	}).Confirm(context.Background(), domain.ConfirmationRequest{
		Summary: "Update configuration", Default: domain.ConfirmationDefaultYes,
	})
	if accepted || !errors.Is(err, domain.ErrConfirmationRequired) || input.Len() != len("y\n") {
		t.Fatalf("piped accepted=%v err=%v remaining=%d", accepted, err, input.Len())
	}
}

func TestStreamPromptRejectsUnknownDefault(t *testing.T) {
	accepted, err := (streamPrompt{
		input: strings.NewReader("y\n"), output: io.Discard, interactive: func() bool { return true },
	}).Confirm(context.Background(), domain.ConfirmationRequest{
		Summary: "Update configuration", Default: domain.ConfirmationDefault("unknown"),
	})
	if accepted || !errors.Is(err, domain.ErrConfirmationRequired) {
		t.Fatalf("unknown default accepted=%v err=%v", accepted, err)
	}
}

func TestOperationPromptAcceptsInteractiveInputWithRedirectedOutput(t *testing.T) {
	var output bytes.Buffer
	program := &CLI{
		options: Options{
			Stdin: strings.NewReader("\n"), Stdout: &output,
			AdapterRunner: &testkit.ScriptedAdapter{}, Clock: testkit.NewManualClock(time.Unix(100, 0)),
		},
		promptInputTerminal: func() bool { return true },
		operatorTerminal:    func() bool { return false },
	}
	orchestrator := program.operationOrchestrator(
		"operation-redirected-output",
		config.Loaded{Context: domain.Context{AccessKind: domain.AccessLocal}}, nil, nil,
	)
	plan, err := orchestrator.Plan(
		context.Background(), domain.Context{AccessKind: domain.AccessLocal},
		domain.CommandPolicy{
			Name: "Update configuration", Effect: domain.CommandMutate,
			Confirmation: domain.ConfirmationPromptDefaultYes, RemotePolicy: domain.RemoteOnOwner,
		}, false,
	)
	if err != nil || !plan.Confirmed || !strings.Contains(output.String(), "Proceed? [Y/n]") {
		t.Fatalf("redirected output prompt: plan=%#v err=%v output=%q", plan, err, output.String())
	}
}

func TestValidatedContextIsHandedToShellAdapterWithoutReload(t *testing.T) {
	root := testkit.TempDir(t)
	for _, directory := range []string{"config", "scripts"} {
		if err := os.MkdirAll(filepath.Join(root, directory), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	manifest := "show||show.sh||local|read|never|public|lifecycle|simple|show|show context||\n"
	writeCLIFile(t, filepath.Join(root, "config", "commands.registry"), manifest, 0o600)
	for _, name := range []string{"incus.project.env", "subyard.env", "host.env", "agents.env", "ports.env"} {
		writeCLIFile(t, filepath.Join(root, "config", name), "", 0o600)
	}
	writeCLIFile(t, filepath.Join(root, "scripts", "show.sh"), `#!/bin/sh
printf '%s|%s|%s\n' "$SUBYARD_CONFIG_LOADED" "$SSH_HOST" "$HOST_BASE"
`, 0o700)
	home := filepath.Join(root, "home")
	hostBase := filepath.Join(root, "host")
	environment := []string{
		"HOME=" + home, "SUBYARD_OPERATOR_HOME=" + home,
		"SUBYARD_CONFIG_HOME=" + filepath.Join(root, "state"),
		"SUBYARD_HOME=" + filepath.Join(root, "data"),
		"STORAGE_PATH=" + filepath.Join(root, "data", "storage"),
		"HOST_BASE=" + hostBase, "RESTRICTED_DISK_PATHS=" + hostBase,
		"SHIFT_MODE=shift", "FORWARD_SSH_AGENT=0", "DEV_SUDO=no", "DEV_UID=1000", "SSH_PORT=2222",
		"SUBYARD_NO_AUDIT=1",
	}
	var stdout, stderr bytes.Buffer
	program := mustNew(t, Options{
		RepositoryRoot: root, Program: "yard", Arguments: []string{"show"}, Environment: environment,
		WorkingDir: root, Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("adapter failed: code=%d stderr=%q", code, stderr.String())
	}
	if stdout.String() != "1|yard|"+hostBase+"\n" {
		t.Fatalf("validated context was not handed off: %q", stdout.String())
	}
}

func TestUnknownCommandIsDiagnosticOnly(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig(), withWorkingDir(""))
	var stderr bytes.Buffer
	program := fixture.New(Options{
		Arguments:   []string{"not-a-command"},
		Environment: []string{"HOME=" + testkit.TempDir(t), "SUBYARD_NO_AUDIT=1"}, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 2 || !strings.Contains(stderr.String(), "unknown command") {
		t.Fatalf("unexpected diagnostic: code=%d stderr=%q", code, stderr.String())
	}
}

func TestOldYardTeardownRequiresCanonicalTemplateMigration(t *testing.T) {
	root := testkit.TempDir(t)
	configHome := filepath.Join(root, "config-home")
	yardFile := filepath.Join(configHome, "yards", "e2e-yard.env")
	for _, directory := range []string{
		filepath.Join(root, "config", "yards", "profiles"),
		filepath.Join(configHome, "yards"),
		filepath.Join(root, "scripts"),
	} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeCLIFile(t, filepath.Join(root, "config", "commands.registry"), strings.Join([]string{
		"teardown|uninstall|@teardown||forward|mutate|dynamic|public|lifecycle|teardown|teardown|delete the yard|--keep-data --yes --help|",
		"list||@list||local|read|never|public|projects|simple|list|list projects currently registered in yards|--live --help|",
		"yards||@yards||local|read|never|public|lifecycle|simple|yards|list registered local and remote yards|--help|",
	}, "\n")+"\n", 0o600)
	for _, name := range []string{"incus.project.env", "subyard.env", "host.env", "agents.env", "ports.env"} {
		writeCLIFile(t, filepath.Join(root, "config", name), "", 0o600)
	}
	writeCLIFile(t, filepath.Join(root, "config", "yards", "profiles", "test-vms.env"),
		"NESTED_E2E_VMS=1\n", 0o600)
	writeCLIFile(t, filepath.Join(root, "scripts", "99-teardown.sh"), "#!/bin/sh\nexit 90\n", 0o700)
	writeCLIFile(t, yardFile, "YARD_TEMPLATE=e2e-vms\nSSH_PORT=3333\n", 0o600)

	home := filepath.Join(root, "home")
	hostBase := filepath.Join(root, "host")
	environment := []string{
		"HOME=" + home,
		"SUBYARD_OPERATOR_HOME=" + home,
		"SUBYARD_CONFIG_HOME=" + configHome,
		"SUBYARD_HOME=" + filepath.Join(root, "data"),
		"STORAGE_PATH=" + filepath.Join(root, "data", "storage"),
		"HOST_BASE=" + hostBase,
		"RESTRICTED_DISK_PATHS=" + hostBase,
		"SHIFT_MODE=shift",
		"FORWARD_SSH_AGENT=0",
		"DEV_SUDO=no",
		"DEV_UID=1000",
		"DEV_USER=dev",
		"SSH_PORT=2222",
		"SUBYARD_NO_AUDIT=1",
		"SUBYARD_OPERATION_ID=operation-teardown",
	}
	for _, query := range []string{"list", "yards"} {
		queryEnvironment := append([]string(nil), environment...)
		queryEnvironment = append(queryEnvironment, "SUBYARD_YARD=e2e-yard")
		var stdout, stderr bytes.Buffer
		program := mustNew(t, Options{
			RepositoryRoot: root,
			Program:        "yard",
			Arguments:      []string{query},
			Environment:    queryEnvironment,
			WorkingDir:     root,
			Stdout:         &stdout,
			Stderr:         &stderr,
		})
		if code := program.Run(context.Background()); code != 0 {
			t.Fatalf("global %s was blocked by retired registration: code=%d stderr=%q",
				query, code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "requires registration migration") &&
			!strings.Contains(stderr.String(), "until its registration is migrated") {
			t.Fatalf("global %s omitted the retired-yard warning: %q", query, stderr.String())
		}
		if !strings.Contains(stderr.String(), "YARD_TEMPLATE=test-vms") {
			t.Fatalf("global %s omitted the migration command: %q", query, stderr.String())
		}
		if strings.Contains(stderr.String(), configHome) || !strings.Contains(stderr.String(), `retired in "yards/e2e-yard.env"`) {
			t.Fatalf("global %s printed the registration by absolute path: %q", query, stderr.String())
		}
		if query == "yards" && !strings.Contains(stdout.String(), "NAME") {
			t.Fatalf("global yards omitted its inventory header: %q", stdout.String())
		}
	}

	var explicitListStderr bytes.Buffer
	explicitList := mustNew(t, Options{
		RepositoryRoot: root,
		Program:        "yard",
		Arguments:      []string{"-Y", "e2e-yard", "list"},
		Environment:    environment,
		WorkingDir:     root,
		Stderr:         &explicitListStderr,
	})
	if code := explicitList.Run(context.Background()); code == 0 ||
		!strings.Contains(explicitListStderr.String(), "YARD_TEMPLATE=test-vms") {
		t.Fatalf("explicit retired-yard list did not fail closed: code=%d stderr=%q",
			code, explicitListStderr.String())
	}

	retiredRunner := &testkit.ScriptedAdapter{}
	var retiredStderr bytes.Buffer
	program := mustNew(t, Options{
		RepositoryRoot: root,
		Program:        "yard",
		Arguments:      []string{"-Y", "e2e-yard", "teardown", "--yes"},
		Environment:    environment,
		WorkingDir:     root,
		Stderr:         &retiredStderr,
		AdapterRunner:  retiredRunner,
	})
	if code := program.Run(context.Background()); code == 0 {
		t.Fatal("teardown loaded the retired template")
	}
	// The registration is named relative to the config home, never by absolute path.
	if len(retiredRunner.Requests) != 0 ||
		strings.Contains(retiredStderr.String(), yardFile) ||
		!strings.Contains(retiredStderr.String(), `retired in "yards/e2e-yard.env"`) ||
		!strings.Contains(retiredStderr.String(), "YARD_TEMPLATE=test-vms") {
		t.Fatalf("retired registration did not fail before teardown: requests=%#v stderr=%q",
			retiredRunner.Requests, retiredStderr.String())
	}

	writeCLIFile(t, yardFile, "YARD_TEMPLATE=test-vms\nSSH_PORT=3333\n", 0o600)
	runner := &testkit.ScriptedAdapter{Steps: []testkit.AdapterStep{{Result: domain.AdapterResult{
		Schema: 1, OperationID: "operation-teardown", Status: "ok",
	}}}}
	teardownIncus := &testkit.Incus{Reconcile: ports.ReconcileState{InstanceFound: true}}
	var stderr bytes.Buffer
	program = mustNew(t, Options{
		RepositoryRoot: root,
		Program:        "yard",
		Arguments:      []string{"-Y", "e2e-yard", "teardown", "--yes"},
		Environment:    environment,
		WorkingDir:     root,
		Stderr:         &stderr,
		AdapterRunner:  runner,
		Incus:          teardownIncus,
		NetworkPolicy:  allowTestNetworkPolicy(),
	})
	teardownLoaded, err := program.loadContext("e2e-yard")
	if err != nil {
		t.Fatal(err)
	}
	teardownIncus.Instances = map[string]ports.InstanceInfo{teardownLoaded.Context.IncusProject + "/" + teardownLoaded.Context.YardInstanceName: {Name: teardownLoaded.Context.YardInstanceName, Project: teardownLoaded.Context.IncusProject, Status: "Stopped"}}
	runner.Steps[0].Apply = func(domain.AdapterRequest) {
		teardownIncus.Reconcile.InstanceFound = false
		teardownIncus.Instances = map[string]ports.InstanceInfo{}
		if err := os.RemoveAll(teardownLoaded.Context.Paths.StateDir); err != nil {
			t.Fatal(err)
		}
	}
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("canonical-template teardown failed: code=%d stderr=%q", code, stderr.String())
	}
	if len(runner.Requests) != 1 ||
		runner.Requests[0].Action != "apply" ||
		runner.Requests[0].Context["YARD_NAME"] != "e2e-yard" ||
		runner.Requests[0].Context["INCUS_PROJECT"] != "subyard-e2e-yard" ||
		runner.Requests[0].Context["YARD_TEMPLATE"] != "test-vms" ||
		runner.Requests[0].Context["SUBYARD_SUDO_PREAUTHORIZED"] != "" {
		t.Fatalf("teardown lost the migrated old-yard identity: %#v", runner.Requests)
	}
}

func TestMigrationPathsLoadExplicitMachineContext(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	home := testkit.TempDir(t)
	configHome := filepath.Join(home, ".config", "subyard")
	dataHome := filepath.Join(home, ".subyard")
	explicitState := filepath.Join(home, "custom-projects")
	for _, directory := range []string{configHome, dataHome, explicitState} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{
		Arguments: []string{"_migrate", "paths"},
		Environment: []string{
			"HOME=" + home, "SUBYARD_OPERATOR_HOME=" + home,
			"SUBYARD_CONFIG_HOME=" + configHome, "SUBYARD_HOME=" + dataHome,
			"SUBYARD_STATE_DIR=" + explicitState, "SUBYARD_NO_AUDIT=1",
		},
		WorkingDir: home, Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.Run(context.Background()); code != 0 {
		t.Fatalf("migration paths failed: code=%d stderr=%q", code, stderr.String())
	}
	var payload struct {
		ConfigHome         string   `json:"configHome"`
		DataHome           string   `json:"dataHome"`
		ProjectDirectories []string `json:"projectDirectories"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.ConfigHome != configHome || payload.DataHome != dataHome {
		t.Fatalf("migration roots do not use loaded context: %#v", payload)
	}
	if len(payload.ProjectDirectories) != 2 ||
		payload.ProjectDirectories[0] != filepath.Join(configHome, "projects") ||
		payload.ProjectDirectories[1] != explicitState {
		t.Fatalf("migration state roots are missing or duplicated: %#v", payload.ProjectDirectories)
	}
}

func TestMigrationEnvironmentDropsPreviousRuntimeContext(t *testing.T) {
	target := filepath.Join(testkit.TempDir(t), "candidate")
	environment := (&CLI{}).freshMigrationEnvironment(map[string]string{
		"HOME":                           "/operator",
		"PATH":                           "/usr/bin",
		"SUBYARD_CONFIG_HOME":            "/operator/.config/subyard",
		"SUBYARD_HOME":                   "/operator/.subyard",
		"SUBYARD_STATE_DIR":              "/operator/custom-projects",
		"SUBYARD_CONFIG_DIR":             "/operator/.subyard/runtime/releases/old/config",
		"SUBYARD_CONFIG_LOADED":          "1",
		"SUBYARD_ENGINE_CONTEXT":         "1",
		"SUBYARD_ENGINE_CONTEXT_SCHEMA":  "1",
		"SUBYARD_DISPATCH_PATH":          "/operator/.subyard/runtime/releases/old/bin/yard-engine",
		"SUBYARD_YARD":                   "old-yard",
		"INSTANCE_NAME":                  "yard",
		"E2E_VM_DISK":                    "10GiB",
		"E2E_VM_TTL_MINUTES":             "1200",
		"SUBYARD_SUDO_PREAUTHORIZED":     "1",
		"SUBYARD_INTERNAL_TEST_SENTINEL": "preserved",
	}, target)

	for _, name := range []string{
		"SUBYARD_CONFIG_DIR",
		"SUBYARD_CONFIG_LOADED",
		"SUBYARD_ENGINE_CONTEXT",
		"SUBYARD_ENGINE_CONTEXT_SCHEMA",
		"SUBYARD_DISPATCH_PATH",
		"SUBYARD_YARD",
		"INSTANCE_NAME",
		"E2E_VM_DISK",
		"E2E_VM_TTL_MINUTES",
		"SUBYARD_SUDO_PREAUTHORIZED",
	} {
		if _, exists := environment[name]; exists {
			t.Fatalf("migration inherited stale runtime field %s", name)
		}
	}
	if environment["SUBYARD_REPOSITORY_ROOT"] != target ||
		environment["SUBYARD_CONFIG_HOME"] != "/operator/.config/subyard" ||
		environment["SUBYARD_HOME"] != "/operator/.subyard" ||
		environment["SUBYARD_STATE_DIR"] != "/operator/custom-projects" ||
		environment["SUBYARD_INTERNAL_TEST_SENTINEL"] != "preserved" {
		t.Fatalf("migration lost bootstrap process inputs: %#v", environment)
	}
}

func repositoryRoot(t *testing.T) string {
	t.Helper()
	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve source path")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(source), "..", ".."))
}

// frozenRegistryPath is the published v0.30.0 migration registry. Fixtures that
// exercise the 0.28-era migrations or absent-as-floor history use it in place of
// the shipped registry, which retires those migrations.
func frozenRegistryPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(repositoryRoot(t), "internal", "releasetransition", "testdata", "v0.30.0-release-transition.json")
}

// shippedRegistryPath is this engine's registry. Above its retired prefixes
// it has one ledger migration.
func shippedRegistryPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(repositoryRoot(t), "config", "release-transition.json")
}

// seedRetiredFloorLedger writes the ledger a retained installation keeps at the
// registry's retired prefixes, so its ledger migration is pending.
func seedRetiredFloorLedger(t *testing.T, configHome string, payload []byte) {
	t.Helper()
	registry, _, err := releasetransition.ParseRegistryV2(payload, releasetransition.BuiltinCapabilityCatalog())
	if err != nil {
		t.Fatal(err)
	}
	encoded, _, err := releasetransition.MarshalLedgerV2(releasetransition.BaselineLedgerV2(registry), registry)
	if err != nil {
		t.Fatal(err)
	}
	writeReleaseTransitionTestFile(t, filepath.Join(configHome, "release-transition", "v2", "ledger.json"), encoded, 0o600)
}

func writeCLIFile(t *testing.T, path, contents string, mode os.FileMode) {
	t.Helper()
	testkit.WriteFile(t, path, []byte(contents), mode)
}

func trustedSSHMock(t *testing.T) string {
	t.Helper()
	knownHosts := filepath.Join(testkit.TempDir(t), "known_hosts")
	writeCLIFile(t, knownHosts,
		"owner.example,remote.example,127.0.0.1,yard-legacy-route ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA fixture\n",
		0o600)
	return strings.ReplaceAll(`if [ "${1-}" = "-G" ]; then
  target=${2##*@}
  printf 'hostname %s\nport 22\nuserknownhostsfile %s\n' "$target" '__KNOWN_HOSTS__'
  exit 0
fi
`, "__KNOWN_HOSTS__", knownHosts)
}

// Unset DEV_SUDO is the default prompt mode.
func TestSudoStatusLineNamesTheDefaultPrompt(t *testing.T) {
	for mode, want := range map[string]string{"": "sudo     prompt", "prompt": "sudo     prompt", "yes": "sudo     yes", "no": "sudo     no"} {
		if got := sudoStatusLine(mode); !strings.HasPrefix(strings.TrimSpace(got), want) {
			t.Fatalf("sudoStatusLine(%q) = %q, want %q", mode, got, want)
		}
	}
}
