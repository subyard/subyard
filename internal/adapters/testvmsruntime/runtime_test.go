package testvmsruntime

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Subyard/Subyard/internal/safefs"
	"github.com/Subyard/Subyard/internal/testkit"
	"golang.org/x/crypto/ssh"
)

func TestWritePrivateFileRefusesSymlink(t *testing.T) {
	root := testkit.TempDir(t)
	target, link := filepath.Join(root, "target"), filepath.Join(root, "state")
	testkit.WriteFile(t, target, []byte("untouched"), 0o644)
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := writePrivateFile(link, []byte("changed")); !errors.Is(err, safefs.ErrSymlink) {
		t.Fatalf("write through symlink = %v", err)
	}
	if destination, err := os.Readlink(link); err != nil || destination != target {
		t.Fatalf("state symlink = %q, %v", destination, err)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "untouched" {
		t.Fatalf("state symlink target = %q, %v", data, err)
	}
}

func TestEnsureKeyRetainsOldPairWhenRevocationCannotBeRecorded(t *testing.T) {
	cfg := fixtureConfig(t)
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	public := fixturePublicKey(t) + "\n"
	testkit.WriteFile(t, cfg.keyPath(), []byte("fixture private key"), 0o600)
	testkit.WriteFile(t, cfg.keyPath()+".pub", []byte(public), 0o644)
	if err := os.Symlink(cfg.keyPath()+".pub", cfg.revokedKey()); err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{handler: func(string, []string, []string, io.Reader) ([]byte, []byte, error) {
		t.Fatal("key generation ran after failed revocation recording")
		return nil, nil, nil
	}}
	runtime := Runtime{Config: cfg, Runner: runner}
	if err := runtime.ensureKey(context.Background()); !errors.Is(err, safefs.ErrSymlink) {
		t.Fatalf("key rotation = %v", err)
	}
	for path, want := range map[string]string{cfg.keyPath(): "fixture private key", cfg.keyPath() + ".pub": public} {
		if data, err := os.ReadFile(path); err != nil || string(data) != want {
			t.Fatalf("old key pair changed at %s: %v", path, err)
		}
	}
	if _, err := os.Lstat(cfg.keyRevision()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("key revision marker exists after failed rotation: %v", err)
	}
}

type fakeRunner struct {
	mu       sync.Mutex
	calls    [][]string
	contexts []context.Context
	handler  func(string, []string, []string, io.Reader) ([]byte, []byte, error)
	// contextHandler, when set, replaces handler and also receives the call's context.
	contextHandler func(context.Context, string, []string, []string, io.Reader) ([]byte, []byte, error)
	missing        map[string]bool
}

type requestDeadlineRunner struct {
	project         string
	requestDeadline time.Time
	cancelRequest   context.CancelFunc
	trimDeadline    time.Time
	trimTimedOut    bool
	stopAttempted   bool
	stopContextErr  error
	stopped         bool
}

type pairRequestBudgetRunner struct {
	project           string
	cancelRequest     context.CancelFunc
	facadeLimit       time.Duration
	firstTrimDeadline time.Time
	elapsed           time.Duration
	trimAttempts      []string
	stopAttempts      []string
	stopContextErr    error
	stopped           map[string]bool
	verifiedStops     []string
}

func (runner *pairRequestBudgetRunner) consume(ctx context.Context, duration time.Duration) error {
	if duration > 0 {
		runner.elapsed += duration
	}
	if runner.elapsed >= runner.facadeLimit {
		runner.cancelRequest()
	}
	return context.Cause(ctx)
}

func (runner *pairRequestBudgetRunner) Run(
	ctx context.Context,
	_ string,
	arguments []string,
	_ []string,
	_ io.Reader,
) ([]byte, []byte, error) {
	joined := strings.Join(arguments, " ")
	if strings.Contains(joined, "fstrim -av") {
		deadline, ok := ctx.Deadline()
		if !ok {
			return nil, nil, errors.New("trim command has no outer deadline")
		}
		vm := arguments[1]
		runner.trimAttempts = append(runner.trimAttempts, vm)
		trimBudget := time.Until(deadline)
		if runner.firstTrimDeadline.IsZero() {
			runner.firstTrimDeadline = deadline
		} else if deadline.Equal(runner.firstTrimDeadline) {
			// The first trim already consumed this shared virtual deadline.
			trimBudget = 0
		}
		if err := runner.consume(ctx, trimBudget); err != nil {
			return []byte("sensitive guest trim output"), nil, err
		}
		return []byte("sensitive guest trim output"), nil, context.DeadlineExceeded
	}
	for _, vm := range []string{"e2e-vm-1", "e2e-vm-2"} {
		if joined == "stop "+vm+" --project "+runner.project+" --timeout 60" {
			runner.stopAttempts = append(runner.stopAttempts, vm)
			if err := context.Cause(ctx); err != nil {
				runner.stopContextErr = err
				return nil, nil, err
			}
			if err := runner.consume(ctx, 5*time.Second); err != nil {
				runner.stopContextErr = err
				return nil, nil, err
			}
			runner.stopped[vm] = true
			return nil, nil, nil
		}
	}
	if err := context.Cause(ctx); err != nil {
		return nil, nil, err
	}
	switch joined {
	case "project list --format csv -c n":
		return []byte(runner.project + "\n"), nil, nil
	case "project get " + runner.project + " user.subyard.managed":
		return []byte(managedMarker + "\n"), nil, nil
	case "info e2e-vm-1 --project " + runner.project,
		"info e2e-vm-2 --project " + runner.project:
		return nil, nil, nil
	case "list e2e-vm-1 --project " + runner.project + " -f csv -c ns":
		return runner.vmState(ctx, "e2e-vm-1")
	case "list e2e-vm-2 --project " + runner.project + " -f csv -c ns":
		return runner.vmState(ctx, "e2e-vm-2")
	}
	if len(arguments) > 0 && arguments[0] == "exec" {
		return nil, nil, nil
	}
	return nil, nil, fmt.Errorf("unexpected call: %s", joined)
}

func (runner *pairRequestBudgetRunner) vmState(
	ctx context.Context,
	vm string,
) ([]byte, []byte, error) {
	if !runner.stopped[vm] {
		return []byte(vm + ",RUNNING\n"), nil, nil
	}
	if err := runner.consume(ctx, 5*time.Second); err != nil {
		return nil, nil, err
	}
	runner.verifiedStops = append(runner.verifiedStops, vm)
	return []byte(vm + ",STOPPED\n"), nil, nil
}

func (*pairRequestBudgetRunner) LookPath(name string) (string, error) {
	return "/fixture/" + name, nil
}

func (runner *requestDeadlineRunner) Run(
	ctx context.Context,
	_ string,
	arguments []string,
	_ []string,
	_ io.Reader,
) ([]byte, []byte, error) {
	joined := strings.Join(arguments, " ")
	if strings.Contains(joined, "fstrim -av") {
		deadline, ok := ctx.Deadline()
		if !ok {
			return nil, nil, errors.New("trim command has no outer deadline")
		}
		runner.trimDeadline = deadline
		runner.trimTimedOut = true
		if deadline.After(runner.requestDeadline.Add(-20 * time.Second)) {
			runner.cancelRequest()
		}
		return nil, nil, context.DeadlineExceeded
	}
	if joined == "stop e2e-vm-1 --project "+runner.project+" --timeout 60" {
		runner.stopAttempted = true
		runner.stopContextErr = context.Cause(ctx)
		if runner.stopContextErr != nil {
			return nil, nil, runner.stopContextErr
		}
		runner.stopped = true
		return nil, nil, nil
	}
	if err := context.Cause(ctx); err != nil {
		return nil, nil, err
	}
	switch joined {
	case "project list --format csv -c n":
		return []byte(runner.project + "\n"), nil, nil
	case "project get " + runner.project + " user.subyard.managed":
		return []byte(managedMarker + "\n"), nil, nil
	case "info e2e-vm-1 --project " + runner.project:
		return nil, nil, nil
	case "info e2e-vm-2 --project " + runner.project:
		return nil, nil, errors.New("not found")
	case "list e2e-vm-1 --project " + runner.project + " -f csv -c ns":
		if runner.stopped {
			return []byte(arguments[1] + ",STOPPED\n"), nil, nil
		}
		return []byte(arguments[1] + ",RUNNING\n"), nil, nil
	}
	if len(arguments) > 0 && arguments[0] == "exec" {
		return nil, nil, nil
	}
	return nil, nil, fmt.Errorf("unexpected call: %s", joined)
}

func (*requestDeadlineRunner) LookPath(name string) (string, error) {
	return "/fixture/" + name, nil
}

func (runner *fakeRunner) Run(
	ctx context.Context,
	name string,
	arguments []string,
	environment []string,
	stdin io.Reader,
) ([]byte, []byte, error) {
	call := append([]string{name}, arguments...)
	runner.mu.Lock()
	runner.calls = append(runner.calls, call)
	runner.contexts = append(runner.contexts, ctx)
	runner.mu.Unlock()
	if runner.contextHandler != nil {
		return runner.contextHandler(ctx, name, arguments, environment, stdin)
	}
	if runner.handler != nil {
		return runner.handler(name, arguments, environment, stdin)
	}
	return nil, nil, nil
}

func (runner *fakeRunner) LookPath(name string) (string, error) {
	if runner.missing[name] {
		return "", errors.New("missing")
	}
	return "/fixture/" + name, nil
}

func fixtureConfig(t *testing.T) Config {
	t.Helper()
	root := testkit.TempDir(t)
	cfg := Config{
		Enabled: true, Project: "subyard-e2e-vms", Prefix: "e2e-vm",
		Image: "images:debian/13/cloud", CPU: 2, Memory: "1GiB", Disk: "10GiB",
		SlotCount: 2, BootTimeout: 30 * time.Second, DevUser: "dev",
		StateDir:  filepath.Join(root, "state"),
		AgentUser: "root", AgentPublicKey: fixturePublicKey(t),
		AgentHome:     filepath.Join(root, "agent"),
		StatusCommand: "sudo -n " + DefaultInstalledPath + " _test-vms-facade", Incus: "incus",
	}
	cfg.AgentAuthorizedKeys = filepath.Join(cfg.AgentHome, ".ssh", "authorized_keys")
	return cfg
}

func fixturePublicKey(t *testing.T) string {
	t.Helper()
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
}

func TestCloudConfigLeavesToolchainToExplicitReconciliation(t *testing.T) {
	cfg := fixtureConfig(t)
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	publicKey := fixturePublicKey(t)
	testkit.WriteFile(t, cfg.keyPath()+".pub", []byte(publicKey+"\n"), 0o600)
	payload := (&Runtime{Config: cfg}).cloudConfig()
	if !strings.Contains(payload, "name: dev") ||
		!strings.Contains(payload, publicKey) {
		t.Fatalf("cloud config omitted the dev bootstrap: %s", payload)
	}
	if !strings.Contains(payload, "    lock_passwd: true\n") ||
		!strings.Contains(payload, "ssh_pwauth: false\n") {
		t.Fatalf("cloud config must leave account activation to SSH reconciliation: %s", payload)
	}
	for _, duplicate := range []string{"package_update:", "packages:", "runcmd:", "\n    passwd:", "\n    hashed_passwd:", "\n    plain_text_passwd:"} {
		if strings.Contains(payload, duplicate) {
			t.Fatalf("cloud config retained duplicate provisioning %q: %s", duplicate, payload)
		}
	}
}

func TestEnsureGuestToolsReconcilesShellToolsOnRetainedVM(t *testing.T) {
	cfg := fixtureConfig(t)
	var checkedZsh, installedZsh, checkedSg, installedSg, usedCurrentRevision bool
	var installArguments []string
	installCommands := 0
	runner := &fakeRunner{handler: func(
		_ string, arguments, _ []string, _ io.Reader,
	) ([]byte, []byte, error) {
		joined := strings.Join(arguments, " ")
		switch {
		case !strings.Contains(joined, "apt-get") && strings.Contains(joined, "e2e-dependencies.revision") &&
			strings.Contains(joined, "command -v git"):
			checkedZsh = strings.Contains(joined, "command -v zsh")
			checkedSg = strings.Contains(joined, "command -v sg")
			usedCurrentRevision = strings.Contains(joined,
				"DEPENDENCY_REVISION=subyard-test-vms-dependencies-v5")
			return nil, nil, errors.New("retained VM is missing shell tools")
		case strings.Contains(joined, "apt-get") && strings.Contains(joined, "build-essential"):
			installCommands++
			installArguments = append([]string(nil), arguments...)
			installedZsh = strings.Contains(joined, " zsh")
			installedSg = strings.Contains(joined, "command -v sg") &&
				strings.Contains(joined, "group_tools=util-linux-extra") &&
				strings.Contains(joined, "zsh $group_tools")
			if !installedZsh {
				return nil, nil, errors.New("toolchain install omitted zsh")
			}
			return nil, nil, nil
		case strings.Contains(joined, "passwd --status dev"):
			return []byte("dev P 2026-08-06 0 99999 7 -1\n"), nil, nil
		case strings.Contains(joined, "sshd -T"):
			return []byte("passwordauthentication no\n"), nil, nil
		default:
			return nil, nil, nil
		}
	}}
	runtime := &Runtime{
		Config: cfg, Runner: runner, Stdout: io.Discard, Now: time.Now,
	}
	if err := runtime.ensureGuestTools(context.Background(), "e2e-vm-2", false); err != nil {
		t.Fatal(err)
	}
	if !checkedZsh || !installedZsh || !usedCurrentRevision {
		t.Fatalf("toolchain reconciliation is incomplete: checked-zsh=%t installed-zsh=%t current-revision=%t",
			checkedZsh, installedZsh, usedCurrentRevision)
	}
	if !checkedSg || !installedSg {
		t.Fatalf("group tool reconciliation is incomplete: checked-sg=%t installed-sg=%t", checkedSg, installedSg)
	}
	if installCommands != 1 {
		t.Fatalf("toolchain install commands=%d, want 1", installCommands)
	}
	timeoutIndex := slices.Index(installArguments, "timeout")
	if timeoutIndex < 0 || timeoutIndex+5 > len(installArguments) || !slices.Equal(
		installArguments[timeoutIndex:timeoutIndex+5],
		[]string{"timeout", "--signal=TERM", "--kill-after=10", "1800", "sh"},
	) {
		t.Fatalf("toolchain command has no hard 1800-second wrapper: %q", installArguments)
	}
	script := installArguments[len(installArguments)-1]
	if strings.Count(script, "apt-get") != 2 ||
		!strings.Contains(script, "apt_options='Acquire::Retries=5'") ||
		!strings.Contains(script, " update -qq") ||
		!strings.Contains(script, " install -y -qq") ||
		strings.Contains(script, "\ntimeout ") {
		t.Fatalf("bounded toolchain script does not contain one update+install phase: %s", script)
	}
}

// A retained guest can have the dependency marker but lose its SSH host keys.
// Inspect adapter requests, rather than the source of the generated policy.
func TestEnsureGuestToolsRepairsHostKeysBeforeSSHReadiness(t *testing.T) {
	for _, fixture := range []struct {
		name        string
		active      bool
		repairFails bool
	}{
		{name: "active-service", active: true},
		{name: "socket-activation"},
		{name: "host-key-repair-fails", active: true, repairFails: true},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			repaired, readiness := false, false
			sshActive := fixture.active
			repairError := errors.New("host key repair failed")
			runner := &fakeRunner{handler: func(_ string, arguments, _ []string, _ io.Reader) ([]byte, []byte, error) {
				joined := strings.Join(arguments, " ")
				switch {
				case strings.Contains(joined, "passwd --status dev"):
					return []byte("dev P 2026-08-06 0 99999 7 -1\n"), nil, nil
				case len(arguments) > 0 && strings.Contains(arguments[len(arguments)-1], "ssh-keygen -A"):
					policy := arguments[len(arguments)-1]
					repair := strings.Index(policy, "ssh-keygen -A\n")
					validate := strings.Index(policy, "sshd -t\n")
					apply := strings.LastIndex(policy, "\nsystemctl ")
					if repair < 0 || validate <= repair || apply <= validate {
						t.Fatalf("host-key repair must precede validation and service reconciliation: %q", policy)
					}
					if fixture.repairFails {
						return nil, nil, repairError
					}
					repaired = true
					switch policy[apply+1:] {
					case "systemctl reload ssh", "systemctl reload ssh.service":
						if !sshActive {
							return nil, nil, errors.New("ssh.service is not active, cannot reload")
						}
					case "systemctl reload-or-restart ssh.service":
						sshActive = true
					default:
						t.Fatalf("unexpected SSH service command: %s", policy[apply+1:])
					}
				case strings.Contains(joined, "sshd -T"):
					readiness = true
					if !repaired {
						t.Fatal("SSH readiness ran before missing host keys were repaired")
					}
					return []byte("passwordauthentication no\n"), nil, nil
				case strings.HasSuffix(joined, "systemctl is-active --quiet ssh"):
					if !sshActive {
						return nil, nil, errors.New("ssh.service is not active")
					}
				}
				return nil, nil, nil
			}}
			runtime := &Runtime{Config: fixtureConfig(t), Runner: runner, Stdout: io.Discard, Now: time.Now}
			err := runtime.ensureGuestTools(context.Background(), "e2e-vm-1", false)
			if fixture.repairFails {
				if !errors.Is(err, repairError) || readiness {
					t.Fatalf("failed host-key repair reached readiness: err=%v readiness=%t", err, readiness)
				}
			} else if err != nil || !repaired || !readiness {
				t.Fatalf("guest SSH reconciliation incomplete: err=%v repaired=%t readiness=%t", err, repaired, readiness)
			}
		})
	}
}

func TestGuestToolchainTimeoutKillsTermIgnoringDescendant(t *testing.T) {
	pidFile := filepath.Join(testkit.TempDir(t), "child.pid")
	const script = `trap '' TERM
sleep 30 &
child=$!
printf '%s\n' "$child" > "$PID_FILE"
wait "$child"`
	command := guestToolchainCommand(script, time.Second, time.Second)
	started := time.Now()
	_, _, err := (ProcessRunner{}).Run(
		context.Background(), command[0], command[1:], []string{"PID_FILE=" + pidFile}, nil,
	)
	if err == nil {
		t.Fatal("toolchain timeout unexpectedly accepted a TERM-ignoring descendant")
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("toolchain timeout elapsed=%s, want at most 10s", elapsed)
	}
	payload, readErr := os.ReadFile(pidFile)
	if readErr != nil {
		t.Fatal(readErr)
	}
	pid, parseErr := strconv.Atoi(strings.TrimSpace(string(payload)))
	if parseErr != nil {
		t.Fatal(parseErr)
	}
	for attempt := 0; attempt < 20; attempt++ {
		if killErr := syscall.Kill(pid, 0); errors.Is(killErr, syscall.ESRCH) {
			return
		}
		stat, statErr := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if errors.Is(statErr, os.ErrNotExist) {
			return
		}
		if closingParen := bytes.LastIndex(stat, []byte(") ")); statErr == nil &&
			closingParen >= 0 && len(stat) > closingParen+2 && stat[closingParen+2] == 'Z' {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("TERM-ignoring toolchain descendant %d survived the KILL deadline", pid)
}

func TestEnsureVMRetriesTransientRemoteImageLookup(t *testing.T) {
	cfg := fixtureConfig(t)
	initAttempts := 0
	sleeps := 0
	runner := &fakeRunner{handler: func(
		name string, arguments, _ []string, _ io.Reader,
	) ([]byte, []byte, error) {
		joined := strings.Join(arguments, " ")
		switch {
		case joined == "info e2e-vm-1 --project "+cfg.Project:
			return nil, nil, errors.New("not found")
		case strings.HasPrefix(joined, "init "+cfg.Image+" e2e-vm-1 --vm"):
			initAttempts++
			if initAttempts < 3 {
				return nil, nil, &CommandError{
					Name: name, Args: arguments, ExitCode: 1,
					Message: "Failed getting remote image info: " +
						"Failed getting image: The requested image couldn't be found",
				}
			}
			return nil, nil, nil
		default:
			return nil, nil, nil
		}
	}}
	runtime := &Runtime{
		Config: cfg, Runner: runner, Stdout: io.Discard, Now: time.Now,
		Sleep: func(context.Context, time.Duration) error {
			sleeps++
			return nil
		},
	}
	if err := runtime.ensureVM(context.Background(), "e2e-vm-1"); err != nil {
		t.Fatal(err)
	}
	if initAttempts != 3 || sleeps != 2 {
		t.Fatalf("remote image retries = attempts %d, sleeps %d; want 3, 2",
			initAttempts, sleeps)
	}
}

func TestAcquireSlotRejectsUntypedGrantBeforeMutation(t *testing.T) {
	runtime := &Runtime{Config: fixtureConfig(t)}
	var mutations int
	runtime.Runner = &fakeRunner{handler: func(_ string, arguments, _ []string, _ io.Reader) ([]byte, []byte, error) {
		joined := strings.Join(arguments, " ")
		if strings.HasPrefix(joined, "info ") {
			return nil, nil, errors.New("not found")
		}
		mutations++
		return nil, nil, fmt.Errorf("unexpected mutation: %s", joined)
	}}
	store := LeaseStore{Path: filepath.Join(testkit.TempDir(t), "leases.json"), SlotCount: 2}
	grant, err := store.AcquireSlot("client", "SHA256:key", "", "", "slot-001")
	if err != nil {
		t.Fatal(err)
	}
	_, err = runtime.AcquireSlot(context.Background(), store, grant, fixturePublicKey(t))
	if err == nil || !strings.Contains(err.Error(), "explicit disposable environment is required") {
		t.Fatalf("untyped acquire error = %v", err)
	}
	if mutations != 0 {
		t.Fatalf("untyped acquire performed %d mutation(s)", mutations)
	}
}

func TestInstallLeaseContextUsesBoundedAtomicGuestFile(t *testing.T) {
	cfg := fixtureConfig(t)
	var guestArguments []string
	runner := &fakeRunner{handler: func(
		name string, arguments, _ []string, _ io.Reader,
	) ([]byte, []byte, error) {
		if name != "incus" || len(arguments) < 6 || arguments[0] != "exec" {
			return nil, nil, fmt.Errorf("unexpected call: %s %s", name, strings.Join(arguments, " "))
		}
		guestArguments = append([]string(nil), arguments...)
		return nil, nil, nil
	}}
	runtime := &Runtime{Config: cfg, Runner: runner}
	leaseContext := LeaseContext{
		SchemaVersion: LeaseAttributionSchemaVersion,
		Yard:          "default", Project: "Subyard-2", Run: "run-a", Purpose: "unit-tests",
	}
	grant := LeaseGrant{SlotID: "slot-001", Context: &leaseContext}
	if err := runtime.installLeaseContext(
		context.Background(), "e2e-vm-1", grant,
	); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(guestArguments, "\n")
	for _, expected := range []string{
		`"yard":"default"`,
		`"project":"Subyard-2"`,
		`"run":"run-a"`,
		`"purpose":"unit-tests"`,
		`"slot":"slot-001"`,
	} {
		if !strings.Contains(joined, expected) {
			t.Fatalf("guest context omitted %s: %s", expected, joined)
		}
	}
	call := strings.Join(runner.calls[0], " ")
	for _, expected := range []string{
		"mktemp /var/lib/subyard/.e2e-lease-context.XXXXXX",
		`mv -f "$temp" "$state"`,
		"subyard-e2e-lease-context.service",
		"systemctl enable",
		`cmp -s "$state" "$target"`,
	} {
		if !strings.Contains(call, expected) {
			t.Fatalf("guest context omitted reboot-safe atomic contract %q: %s", expected, call)
		}
	}
}

func TestRemoveLeaseContextClearsRuntimeAndPersistentState(t *testing.T) {
	runner := &fakeRunner{}
	runtime := &Runtime{Config: fixtureConfig(t), Runner: runner}
	if err := runtime.removeLeaseContext(context.Background(), "e2e-vm-1"); err != nil {
		t.Fatal(err)
	}
	call := strings.Join(runner.calls[0], " ")
	if !strings.Contains(call, "/run/subyard-e2e-lease.json") ||
		!strings.Contains(call, "/var/lib/subyard/e2e-lease-context.json") {
		t.Fatalf("lease cleanup omitted state: %s", call)
	}
}

func TestStopRunningVMAcceptsConcurrentSuccessfulStop(t *testing.T) {
	cfg := fixtureConfig(t)
	runner := &fakeRunner{handler: func(
		_ string, arguments, _ []string, _ io.Reader,
	) ([]byte, []byte, error) {
		switch strings.Join(arguments, " ") {
		case "stop e2e-vm-1 --project subyard-e2e-vms --timeout 60":
			return nil, nil, errors.New("matching non-reusable operation has now succeeded")
		case "list e2e-vm-1 --project subyard-e2e-vms -f csv -c ns":
			return []byte(arguments[1] + ",STOPPED\n"), nil, nil
		default:
			return nil, nil, fmt.Errorf("unexpected call: %s", strings.Join(arguments, " "))
		}
	}}
	runtime := &Runtime{Config: cfg, Runner: runner}
	if err := runtime.stopRunningVM(context.Background(), "e2e-vm-1", gracefulStopTimeout); err != nil {
		t.Fatalf("concurrent successful stop was rejected: %v", err)
	}
}

func TestStopRunningVMFailureIncludesLogTails(t *testing.T) {
	for _, scenario := range []string{"stop failure", "still running", "state unavailable", "success"} {
		t.Run(scenario, func(t *testing.T) {
			cfg := fixtureConfig(t)
			stopFailure := errors.New("clean stop timed out")
			console := "old console\n" + strings.Repeat(strings.Repeat("ü", 100)+"\n", 65) +
				"\x00\x1b\u0085\u202eA stop job is running for fixture.service\npassword=fixture-secret"
			info := "old info\n" + strings.Repeat(strings.Repeat("i", 200)+"\n", 65) + "recent QEMU log"
			runner := &fakeRunner{handler: func(
				_ string, args, _ []string, _ io.Reader,
			) ([]byte, []byte, error) {
				switch strings.Join(args, " ") {
				case "stop e2e-vm-1 --project " + cfg.Project + " --timeout 60":
					if scenario == "stop failure" {
						return nil, nil, stopFailure
					}
					return nil, nil, nil
				case "list e2e-vm-1 --project " + cfg.Project + " -f csv -c ns":
					if scenario == "success" {
						return []byte(args[1] + ",STOPPED\n"), nil, nil
					}
					if scenario == "state unavailable" {
						return nil, nil, errors.New("state probe failed")
					}
					return []byte(args[1] + ",RUNNING\n"), nil, nil
				case "console e2e-vm-1 --project " + cfg.Project + " --show-log":
					return []byte(console), nil, nil
				case "info --show-log e2e-vm-1 --project " + cfg.Project:
					return []byte(info), nil, nil
				default:
					t.Fatalf("unexpected call: %s", strings.Join(args, " "))
					return nil, nil, nil
				}
			}}
			runtime := &Runtime{Config: cfg, Runner: runner}
			err := runtime.stopRunningVM(context.Background(), "e2e-vm-1", gracefulStopTimeout)
			if scenario == "success" {
				if err != nil || len(runner.calls) != 2 {
					t.Fatalf("successful stop: error=%v calls=%v", err, runner.calls)
				}
				return
			}
			if err == nil || len(runner.calls) != 4 {
				t.Fatalf("failed stop: error=%v calls=%v", err, runner.calls)
			}
			if scenario == "stop failure" && !errors.Is(err, stopFailure) {
				t.Fatal("original stop error was lost")
			}
			event, recordErr := runtime.eventRecorder().Record(BrokerEvent{
				Kind: "slot.quarantined", SlotID: "slot-001", Error: err.Error(),
			})
			if recordErr != nil {
				t.Fatal(recordErr)
			}
			for _, text := range []string{err.Error(), event.Error} {
				for _, expected := range []string{"A stop job is running for fixture.service", "recent QEMU log", "password=[redacted]"} {
					if !strings.Contains(text, expected) {
						t.Fatalf("stop diagnostic missing %q", expected)
					}
				}
				if len(text) > 8192 || !utf8.ValidString(text) || strings.ContainsAny(text, "\x00\x1b\u0085\u202e") ||
					strings.Contains(text, "old console") || strings.Contains(text, "old info") ||
					strings.Contains(text, "fixture-secret") {
					t.Fatal("stop diagnostic was not bounded and sanitized")
				}
			}
		})
	}
}

func TestReleaseStopsRebootingGuestWhenKeyCleanupIsTemporarilyUnavailable(t *testing.T) {
	cfg := fixtureConfig(t)
	cfg.Project += "-slot-1"
	cfg.AgentPublicKey = ""
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, cfg.keyPath()+".pub",
		[]byte(fixturePublicKey(t)+"\n"), 0o600)
	stopped := false
	runner := &fakeRunner{handler: func(
		_ string, arguments, _ []string, _ io.Reader,
	) ([]byte, []byte, error) {
		joined := strings.Join(arguments, " ")
		switch joined {
		case "project list --format csv -c n":
			return []byte(cfg.Project + "\n"), nil, nil
		case "project get " + cfg.Project + " user.subyard.managed":
			return []byte(managedMarker + "\n"), nil, nil
		case "info e2e-vm-1 --project " + cfg.Project:
			return nil, nil, nil
		case "info e2e-vm-2 --project " + cfg.Project:
			return nil, nil, errors.New("not found")
		case "list e2e-vm-1 --project " + cfg.Project + " -f csv -c ns":
			if stopped {
				return []byte(arguments[1] + ",STOPPED\n"), nil, nil
			}
			return []byte(arguments[1] + ",RUNNING\n"), nil, nil
		case "stop e2e-vm-1 --project " + cfg.Project + " --timeout 60":
			stopped = true
			return nil, nil, nil
		}
		if len(arguments) > 0 && arguments[0] == "exec" {
			return nil, nil, errors.New("VM agent isn't currently running")
		}
		return nil, nil, fmt.Errorf("unexpected call: %s", joined)
	}}
	var warnings bytes.Buffer
	runtime := &Runtime{Config: cfg, Runner: runner, Stderr: &warnings}
	if err := runtime.stopRetained(context.Background()); err != nil {
		t.Fatalf("rebooting guest was not stopped: %v", err)
	}
	if !strings.Contains(callsText(runner.calls),
		"incus stop e2e-vm-1 --project "+cfg.Project+" --timeout 60") {
		t.Fatal("release did not stop the rebooting guest after key cleanup failed")
	}
	if !strings.Contains(warnings.String(), "guest lease cleanup deferred") {
		t.Fatalf("deferred cleanup warning = %q", warnings.String())
	}
}

func TestReleaseTrimsRunningRetainedVMAfterCleanupBeforeVerifiedStop(t *testing.T) {
	cfg := fixtureConfig(t)
	cfg.Project += "-slot-1"
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, cfg.keyPath()+".pub",
		[]byte(fixturePublicKey(t)+"\n"), 0o600)
	if err := os.MkdirAll(filepath.Dir(cfg.AgentAuthorizedKeys), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, cfg.AgentAuthorizedKeys, []byte("still-reachable\n"), 0o600)
	stopped := false
	trace := []string{}
	runner := &fakeRunner{handler: func(
		_ string, arguments, _ []string, _ io.Reader,
	) ([]byte, []byte, error) {
		switch strings.Join(arguments, " ") {
		case "project list --format csv -c n":
			return []byte(cfg.Project + "\n"), nil, nil
		case "project get " + cfg.Project + " user.subyard.managed":
			return []byte(managedMarker + "\n"), nil, nil
		case "info e2e-vm-1 --project " + cfg.Project:
			return nil, nil, nil
		case "info e2e-vm-2 --project " + cfg.Project:
			return nil, nil, errors.New("not found")
		case "list e2e-vm-1 --project " + cfg.Project + " -f csv -c ns":
			if stopped {
				trace = append(trace, "stopped-verified")
				return []byte(arguments[1] + ",STOPPED\n"), nil, nil
			}
			return []byte(arguments[1] + ",RUNNING\n"), nil, nil
		case "stop e2e-vm-1 --project " + cfg.Project + " --timeout 60":
			stopped = true
			trace = append(trace, "stop")
			return nil, nil, nil
		}
		if len(arguments) > 0 && arguments[0] == "exec" {
			payload, err := os.ReadFile(cfg.AgentAuthorizedKeys)
			if err != nil || strings.Contains(string(payload), "port-forwarding") ||
				strings.Contains(string(payload), "still-reachable") {
				return nil, nil, fmt.Errorf("guest command ran before host fence: %q, %v", payload, err)
			}
			if len(trace) == 0 {
				trace = append(trace, "host-fenced")
			}
			joined := strings.Join(arguments, " ")
			switch {
			case strings.Contains(joined, "WORKER_KEY="):
				trace = append(trace, "managed-key-dev")
			case strings.Contains(joined, "ssh_dir=/root/.ssh"):
				trace = append(trace, "managed-key-root")
			case strings.Contains(joined, "/run/subyard-e2e-lease.json"):
				trace = append(trace, "lease-context")
			case strings.Contains(joined, "fstrim -av"):
				trace = append(trace, "trim")
			}
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("unexpected call: %s", strings.Join(arguments, " "))
	}}
	runtime := &Runtime{Config: cfg, Runner: runner, Stdout: io.Discard, Stderr: io.Discard}
	if err := runtime.stopRetained(context.Background()); err != nil {
		t.Fatal(err)
	}
	if payload, err := os.ReadFile(cfg.AgentAuthorizedKeys); err != nil ||
		strings.Contains(string(payload), "port-forwarding") ||
		strings.Contains(string(payload), "still-reachable") {
		t.Fatalf("host access fence = %q, %v", payload, err)
	}
	if !strings.Contains(callsText(runner.calls), "incus exec e2e-vm-1 --project "+cfg.Project+
		" -- timeout --signal=TERM --kill-after=10 15 sh -eu -c sync\nfstrim -av") {
		t.Fatalf("trim command was not bounded sync plus fstrim:\n%s", callsText(runner.calls))
	}
	if want := []string{
		"host-fenced", "managed-key-dev", "managed-key-root", "lease-context",
		"trim", "stop", "stopped-verified",
	}; !slices.Equal(trace, want) {
		t.Fatalf("release trace = %v, want %v", trace, want)
	}
}

func TestReleaseContinuesAfterRetainedGuestTrimDeadlineWithoutGuestOutput(t *testing.T) {
	cfg := fixtureConfig(t)
	cfg.Project += "-slot-1"
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, cfg.keyPath()+".pub",
		[]byte(fixturePublicKey(t)+"\n"), 0o600)
	stopped := false
	runner := &fakeRunner{handler: func(
		_ string, arguments, _ []string, _ io.Reader,
	) ([]byte, []byte, error) {
		switch strings.Join(arguments, " ") {
		case "project list --format csv -c n":
			return []byte(cfg.Project + "\n"), nil, nil
		case "project get " + cfg.Project + " user.subyard.managed":
			return []byte(managedMarker + "\n"), nil, nil
		case "info e2e-vm-1 --project " + cfg.Project:
			return nil, nil, nil
		case "info e2e-vm-2 --project " + cfg.Project:
			return nil, nil, errors.New("not found")
		case "list e2e-vm-1 --project " + cfg.Project + " -f csv -c ns":
			if stopped {
				return []byte(arguments[1] + ",STOPPED\n"), nil, nil
			}
			return []byte(arguments[1] + ",RUNNING\n"), nil, nil
		case "stop e2e-vm-1 --project " + cfg.Project + " --timeout 60":
			stopped = true
			return nil, nil, nil
		}
		if len(arguments) > 0 && arguments[0] == "exec" {
			if strings.Contains(strings.Join(arguments, " "), "fstrim -av") {
				return []byte("secret guest output"), nil, context.DeadlineExceeded
			}
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("unexpected call: %s", strings.Join(arguments, " "))
	}}
	var warnings bytes.Buffer
	runtime := &Runtime{Config: cfg, Runner: runner, Stdout: io.Discard, Stderr: &warnings}
	if err := runtime.stopRetained(context.Background()); err != nil {
		t.Fatalf("trim deadline prevented release: %v", err)
	}
	trimIndex := -1
	for index, call := range runner.calls {
		if strings.Contains(strings.Join(call, " "), "fstrim -av") {
			trimIndex = index
			break
		}
	}
	if trimIndex < 0 {
		t.Fatal("release did not attempt retained guest trim")
	}
	deadline, ok := runner.contexts[trimIndex].Deadline()
	if !ok {
		t.Fatal("retained guest trim Incus execution has no outer deadline")
	}
	if remaining := time.Until(deadline); remaining < retainedGuestTrimTotalTimeout-time.Second ||
		remaining > retainedGuestTrimTotalTimeout+time.Second {
		t.Fatalf("retained guest trim outer deadline remaining=%s, want about %s",
			remaining, retainedGuestTrimTotalTimeout)
	}
	if got, want := warnings.String(), "test-vms: retained guest disk trim failed; continuing to stop\n"; got != want {
		t.Fatalf("trim warning = %q, want %q", got, want)
	}
	if strings.Contains(warnings.String(), "secret guest output") {
		t.Fatalf("trim warning leaked guest output: %q", warnings.String())
	}
	if !strings.Contains(callsText(runner.calls),
		"incus stop e2e-vm-1 --project "+cfg.Project+" --timeout 60") {
		t.Fatal("trim deadline did not continue to verified stop")
	}
}

func TestRetainedGuestTrimTimeoutLeavesRequestContextForVerifiedStop(t *testing.T) {
	cfg := fixtureConfig(t)
	cfg.Project += "-slot-1"
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, cfg.keyPath()+".pub",
		[]byte(fixturePublicKey(t)+"\n"), 0o600)
	runner := &requestDeadlineRunner{project: cfg.Project}
	runtime := &Runtime{Config: cfg, Runner: runner, Stdout: io.Discard, Stderr: io.Discard}
	requestDeadline := time.Now().Add(time.Minute)
	ctx, cancel := context.WithDeadline(context.Background(), requestDeadline)
	defer cancel()
	runner.requestDeadline = requestDeadline
	runner.cancelRequest = cancel
	if err := runtime.stopRetained(ctx); err != nil {
		t.Fatalf("trim timeout consumed the stop context: %v", err)
	}
	if !runner.trimTimedOut {
		t.Fatal("fixture trim did not reach its bounded deadline")
	}
	if reserve := runner.requestDeadline.Sub(runner.trimDeadline); reserve < 20*time.Second {
		t.Fatalf("trim left %s of the request lifetime for stop, want at least 20s", reserve)
	}
	if !runner.stopAttempted {
		t.Fatal("trim timeout prevented stop")
	}
	if runner.stopContextErr != nil {
		t.Fatalf("stop inherited an exhausted request context: %v", runner.stopContextErr)
	}
	if !runner.stopped {
		t.Fatal("stop was not verified")
	}
}

func TestRetainedGuestPairTrimBudgetsLeaveTimeForBothVerifiedStops(t *testing.T) {
	cfg := fixtureConfig(t)
	cfg.Project += "-slot-1"
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, cfg.keyPath()+".pub",
		[]byte(fixturePublicKey(t)+"\n"), 0o600)
	runner := &pairRequestBudgetRunner{
		project:     cfg.Project,
		facadeLimit: time.Minute,
		stopped:     map[string]bool{},
	}
	runtime := &Runtime{Config: cfg, Runner: runner, Stdout: io.Discard}
	var warnings bytes.Buffer
	runtime.Stderr = &warnings
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(runner.facadeLimit))
	defer cancel()
	runner.cancelRequest = cancel
	if err := runtime.stopRetained(ctx); err != nil {
		t.Fatalf("cumulative trim budgets exhausted the request before both verified stops: %v", err)
	}
	if got, want := runner.trimAttempts, []string{"e2e-vm-1", "e2e-vm-2"}; !slices.Equal(got, want) {
		t.Fatalf("trim attempts = %v, want %v", got, want)
	}
	if got, want := runner.stopAttempts, []string{"e2e-vm-1", "e2e-vm-2"}; !slices.Equal(got, want) {
		t.Fatalf("stop attempts = %v, want %v", got, want)
	}
	if got, want := runner.verifiedStops, []string{"e2e-vm-1", "e2e-vm-2"}; !slices.Equal(got, want) {
		t.Fatalf("verified stops = %v, want %v", got, want)
	}
	if runner.stopContextErr != nil {
		t.Fatalf("stop inherited an exhausted request context: %v", runner.stopContextErr)
	}
	if runner.elapsed >= runner.facadeLimit {
		t.Fatalf("pair release consumed %s, facade limit %s", runner.elapsed, runner.facadeLimit)
	}
	if got, want := warnings.String(), strings.Repeat(
		"test-vms: retained guest disk trim failed; continuing to stop\n", 2,
	); got != want {
		t.Fatalf("trim warnings = %q, want %q", got, want)
	}
	if strings.Contains(warnings.String(), "sensitive guest trim output") {
		t.Fatalf("trim warning leaked guest output: %q", warnings.String())
	}
}

func TestReleaseSlotContinuesAfterOrdinaryRetainedGuestTrimCommandError(t *testing.T) {
	cfg := fixtureConfig(t)
	cfg.Project += "-slot-1"
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, cfg.keyPath()+".pub",
		[]byte(fixturePublicKey(t)+"\n"), 0o600)
	store := LeaseStore{Path: cfg.leaseState(), SlotCount: cfg.SlotCount}
	grant, err := store.AcquireSlot("client", "SHA256:key", "", "trim-command-error", "slot-001")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkHeld(grant); err != nil {
		t.Fatal(err)
	}
	stopped := false
	runner := &fakeRunner{handler: func(
		_ string, arguments, _ []string, _ io.Reader,
	) ([]byte, []byte, error) {
		switch strings.Join(arguments, " ") {
		case "project list --format csv -c n":
			return []byte(cfg.Project + "\n"), nil, nil
		case "project get " + cfg.Project + " user.subyard.managed":
			return []byte(managedMarker + "\n"), nil, nil
		case "info e2e-vm-1 --project " + cfg.Project:
			return nil, nil, nil
		case "info e2e-vm-2 --project " + cfg.Project:
			return nil, nil, errors.New("not found")
		case "list e2e-vm-1 --project " + cfg.Project + " -f csv -c ns":
			if stopped {
				return []byte(arguments[1] + ",STOPPED\n"), nil, nil
			}
			return []byte(arguments[1] + ",RUNNING\n"), nil, nil
		case "stop e2e-vm-1 --project " + cfg.Project + " --timeout 60":
			stopped = true
			return nil, nil, nil
		}
		if len(arguments) > 0 && arguments[0] == "exec" {
			if strings.Contains(strings.Join(arguments, " "), "fstrim -av") {
				return []byte("sensitive guest output"), nil, &CommandError{
					Name: "incus", Args: append([]string(nil), arguments...), ExitCode: 1,
					Message: "ordinary guest trim command failure",
				}
			}
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("unexpected call: %s", strings.Join(arguments, " "))
	}}
	var warnings bytes.Buffer
	runtime := &Runtime{Config: cfg, Runner: runner, Stdout: io.Discard, Stderr: &warnings}
	runtime.finishDrain = func(ctx context.Context, store LeaseStore, slot LeaseSlot) error {
		evidence, stopErr := runtime.stopRetainedWithEvidence(ctx)
		runtime.recordStopOutcome(slot, evidence, stopErr)
		return store.FinishDrain(slot.SlotID, stopErr)
	}
	if err := runtime.ReleaseSlot(context.Background(), store, grant); err != nil {
		t.Fatalf("ordinary trim command error prevented release: %v", err)
	}
	if got, want := warnings.String(), "test-vms: retained guest disk trim failed; continuing to stop\n"; got != want {
		t.Fatalf("trim warning = %q, want %q", got, want)
	}
	for _, secret := range []string{"sensitive guest output", "ordinary guest trim command failure"} {
		if strings.Contains(warnings.String(), secret) {
			t.Fatalf("trim warning leaked guest detail %q: %q", secret, warnings.String())
		}
	}
	if !strings.Contains(callsText(runner.calls),
		"incus stop e2e-vm-1 --project "+cfg.Project+" --timeout 60") {
		t.Fatal("ordinary trim command error did not continue to stop")
	}
	pool, err := store.Status()
	if err != nil {
		t.Fatal(err)
	}
	if got := pool.Slots[0].State; got != SlotAvailable {
		t.Fatalf("slot state after ordinary trim command error = %s, want %s", got, SlotAvailable)
	}
}

func TestReleaseDoesNotTrimStoppedRetainedVM(t *testing.T) {
	cfg := fixtureConfig(t)
	cfg.Project += "-slot-1"
	runner := &fakeRunner{handler: func(
		_ string, arguments, _ []string, _ io.Reader,
	) ([]byte, []byte, error) {
		switch strings.Join(arguments, " ") {
		case "project list --format csv -c n":
			return []byte(cfg.Project + "\n"), nil, nil
		case "project get " + cfg.Project + " user.subyard.managed":
			return []byte(managedMarker + "\n"), nil, nil
		case "info e2e-vm-1 --project " + cfg.Project:
			return nil, nil, nil
		case "info e2e-vm-2 --project " + cfg.Project:
			return nil, nil, errors.New("not found")
		case "list e2e-vm-1 --project " + cfg.Project + " -f csv -c ns":
			return []byte(arguments[1] + ",STOPPED\n"), nil, nil
		}
		return nil, nil, fmt.Errorf("unexpected call: %s", strings.Join(arguments, " "))
	}}
	runtime := &Runtime{Config: cfg, Runner: runner, Stdout: io.Discard, Stderr: io.Discard}
	if err := runtime.stopRetained(context.Background()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(callsText(runner.calls), "fstrim -av") ||
		strings.Contains(callsText(runner.calls), "incus stop e2e-vm-1") {
		t.Fatalf("stopped retained VM received trim or stop:\n%s", callsText(runner.calls))
	}
}

func TestUnavailableInnerIncusIsNotTreatedAsAnAbsentProject(t *testing.T) {
	cfg := fixtureConfig(t)
	cfg.Project += "-slot-1"
	daemonFailure := &CommandError{
		Name:     "incus",
		Args:     []string{"project", "list", "--format", "csv", "-c", "n"},
		ExitCode: 1,
		Message:  "Error: Failed to connect to local daemon",
	}
	runner := &fakeRunner{handler: func(
		_ string, arguments, _ []string, _ io.Reader,
	) ([]byte, []byte, error) {
		if strings.Join(arguments, " ") == "project list --format csv -c n" {
			return nil, nil, daemonFailure
		}
		return nil, nil, fmt.Errorf("unexpected call: %s", strings.Join(arguments, " "))
	}}
	runtime := &Runtime{Config: cfg, Runner: runner}

	err := runtime.stopRetained(context.Background())
	if err == nil ||
		!strings.Contains(err.Error(), "inventory retained slot project") ||
		!strings.Contains(err.Error(), "Failed to connect to local daemon") {
		t.Fatalf("release inventory error = %v", err)
	}
	err = runtime.deleteStoppedLegacyPair(context.Background())
	if err == nil ||
		!strings.Contains(err.Error(), "Failed to connect to local daemon") {
		t.Fatalf("rebuild inventory error = %v", err)
	}
	if strings.Contains(callsText(runner.calls), "incus delete ") ||
		strings.Contains(callsText(runner.calls), "incus init ") {
		t.Fatalf("failed inventory allowed mutation:\n%s", callsText(runner.calls))
	}
}

func TestQuarantineLocalSpoolFailureBlocksDestructiveRecovery(t *testing.T) {
	root := testkit.TempDir(t)
	stateRoot := filepath.Join(root, "state")
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(stateRoot, "spool"), []byte("fixture"), 0o600)
	cfg := fixtureConfig(t)
	cfg.StateDir = stateRoot
	store := LeaseStore{
		Path:      filepath.Join(root, "leases.json"),
		SlotCount: 1,
	}
	grant, err := store.AcquireSlot(
		"client", "SHA256:key", "", "fsync-gate", "slot-001",
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Quarantine(grant, errors.New("stop timeout")); err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{handler: func(
		_ string,
		arguments []string,
		_ []string,
		_ io.Reader,
	) ([]byte, []byte, error) {
		joined := strings.Join(arguments, " ")
		if strings.Contains(joined, " delete ") || strings.HasPrefix(joined, "delete ") {
			return nil, nil, errors.New("destructive command must not run")
		}
		return nil, nil, errors.New("diagnostic unavailable")
	}}
	runtime := &Runtime{Config: cfg, Runner: runner}
	err = runtime.HandleQuarantine(
		context.Background(),
		store,
		grant.SlotID,
		errors.New("stop timeout"),
	)
	if err == nil || !strings.Contains(err.Error(), "persist emergency incident") {
		t.Fatalf("local spool failure = %v", err)
	}
	pool, statusErr := store.Status()
	if statusErr != nil {
		t.Fatal(statusErr)
	}
	if pool.Slots[0].State != SlotQuarantined ||
		pool.Slots[0].IncidentID != "" ||
		pool.Slots[0].RecoveryAttempt != 0 {
		t.Fatalf("failed local fsync changed recovery state: %#v", pool.Slots[0])
	}
	if strings.Contains(callsText(runner.calls), "incus delete ") {
		t.Fatalf("local fsync failure deleted VM: %s", callsText(runner.calls))
	}
}

func TestFailedRecoveryKeepsTheOriginalIncidentTimeline(t *testing.T) {
	cfg := fixtureConfig(t)
	cfg.SlotCount = 1
	cfg.BrokerSource = "test-yard"
	store := LeaseStore{Path: cfg.leaseState(), SlotCount: 1}
	grant, err := store.AcquireSlot(
		"client", "SHA256:key", "", "recovery", "slot-001",
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Quarantine(grant, errors.New("stop timeout")); err != nil {
		t.Fatal(err)
	}
	slot, err := storeSlot(store, grant.SlotID)
	if err != nil {
		t.Fatal(err)
	}
	recorder := EventRecorder{StateDir: cfg.StateDir, Source: cfg.BrokerSource}
	incident, err := recorder.SaveIncident(slot, errors.New("stop timeout"), nil)
	if err != nil {
		t.Fatal(err)
	}
	quarantined, err := recorder.Record(BrokerEvent{
		Kind:               "slot.quarantined",
		SlotID:             slot.SlotID,
		ResourceGeneration: slot.ResourceGeneration,
		LeaseEpoch:         slot.LeaseEpoch,
		FromState:          slot.State,
		ToState:            SlotQuarantined,
		IncidentID:         incident.IncidentID,
		Context:            leaseContextFromSlot(slot),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetQuarantineIncident(
		slot.SlotID,
		quarantined.EventID,
		incident.IncidentID,
	); err != nil {
		t.Fatal(err)
	}

	daemonFailure := &CommandError{
		Name:     "incus",
		Args:     []string{"project", "list", "--format", "csv", "-c", "n"},
		ExitCode: 1,
		Message:  "Error: Failed to connect to local daemon",
	}
	runner := &fakeRunner{handler: func(
		_ string, arguments, _ []string, _ io.Reader,
	) ([]byte, []byte, error) {
		if strings.Join(arguments, " ") == "project list --format csv -c n" {
			return nil, nil, daemonFailure
		}
		return nil, nil, nil
	}}
	runtime := &Runtime{
		Config: cfg,
		Runner: runner,
		Stdout: io.Discard,
		Stderr: io.Discard,
	}
	if err := runtime.RecoverScheduled(
		context.Background(),
		store,
		slot.SlotID,
		true,
	); err == nil {
		t.Fatal("synthetic recovery failure succeeded")
	}
	pool, err := store.Status()
	if err != nil {
		t.Fatal(err)
	}
	if pool.Slots[0].IncidentID != incident.IncidentID {
		t.Fatalf(
			"recovery replaced incident %s with %s",
			incident.IncidentID,
			pool.Slots[0].IncidentID,
		)
	}
	batch, err := recorder.Export()
	if err != nil {
		t.Fatal(err)
	}
	if len(batch.Incidents) != 1 ||
		batch.Incidents[0].IncidentID != incident.IncidentID {
		t.Fatalf("recovery incidents = %#v", batch.Incidents)
	}
	for _, kind := range []string{"recovery.start", "recovery.failed", "recovery.scheduled"} {
		found := false
		for _, event := range batch.Events {
			if event.Kind != kind {
				continue
			}
			found = true
			if event.IncidentID != incident.IncidentID {
				t.Fatalf("%s incident = %s", kind, event.IncidentID)
			}
		}
		if !found {
			t.Fatalf("%s event is missing", kind)
		}
	}
}

func TestReconcilePoolRetriesPhysicalShrinkAndRejectsForeignNetwork(t *testing.T) {
	for _, test := range []struct {
		name          string
		networkMarker string
		failFirst     bool
		wantSuccess   bool
	}{
		{name: "partial cleanup retry", networkMarker: managedMarker, failFirst: true, wantSuccess: true},
		{name: "foreign marker", networkMarker: "foreign", wantSuccess: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := fixtureConfig(t)
			cfg.SlotCount = 1
			storePath := cfg.leaseState()
			large := LeaseStore{Path: storePath, SlotCount: 2}
			if _, err := large.PrepareResize(); err != nil {
				t.Fatal(err)
			}
			deleteAttempts := 0
			runner := &fakeRunner{handler: func(
				_ string, arguments, _ []string, _ io.Reader,
			) ([]byte, []byte, error) {
				joined := strings.Join(arguments, " ")
				switch joined {
				case "project list --format csv -c n":
					return nil, nil, nil
				case "network show e2e-vm-net-2 --project default":
					return nil, nil, nil
				case "network get e2e-vm-net-2 user.subyard.managed --project default":
					return []byte(test.networkMarker + "\n"), nil, nil
				case "network delete e2e-vm-net-2 --project default":
					deleteAttempts++
					if test.failFirst && deleteAttempts == 1 {
						return nil, nil, errors.New("synthetic delete failure")
					}
					return nil, nil, nil
				default:
					return nil, nil, fmt.Errorf("unexpected call: %s", joined)
				}
			}}
			var output bytes.Buffer
			runtime := &Runtime{
				Config: cfg, Runner: runner, Stdout: &output,
				AvailableBytes: func(string) (uint64, error) {
					return 20 * 1024 * 1024 * 1024, nil
				},
			}
			small := LeaseStore{Path: storePath, SlotCount: 1}
			err := runtime.ReconcilePool(context.Background(), small)
			if test.failFirst && err != nil {
				err = runtime.ReconcilePool(context.Background(), small)
			}
			if test.wantSuccess {
				if err != nil {
					t.Fatal(err)
				}
				pool, statusErr := small.Status()
				if statusErr != nil || len(pool.Slots) != 1 {
					t.Fatalf("shrunk pool = %#v, %v", pool.Slots, statusErr)
				}
				if !strings.Contains(output.String(), "slots 2 -> 1, maximum VMs 2") {
					t.Fatalf("resize plan missing from output: %q", output.String())
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), "not Subyard-managed") {
					t.Fatalf("foreign marker error = %v", err)
				}
				payload, readErr := os.ReadFile(storePath)
				if readErr != nil || !bytes.Contains(payload, []byte(`"slot_id": "slot-002"`)) {
					t.Fatalf("retiring state was truncated: %q, %v", payload, readErr)
				}
			}
		})
	}
}

func TestConfigRejectsUnsafeRuntimeValues(t *testing.T) {
	base := map[string]string{"NESTED_E2E_VMS": "1"}
	if cfg, err := ConfigFromValues(base); err != nil || cfg.DiskBudget != "0GiB" || cfg.MemoryReserve != "4GiB" {
		t.Fatalf("default budgets: %+v, %v", cfg, err)
	}
	for _, value := range []string{"0GiB", "160GiB"} {
		if cfg, err := ConfigFromValues(map[string]string{"E2E_DISK_BUDGET": value}); err != nil || cfg.DiskBudget != value {
			t.Fatalf("disk quota %q: %v", value, err)
		}
	}
	for name, value := range map[string]string{
		"E2E_DISK_BUDGET": "-1GiB", "E2E_CACHE_BUDGET": "0GiB", "E2E_DISK_RESERVE": "0GiB",
		"E2E_VM_PROJECT": "../foreign", "E2E_VM_CPU": "0",
		"E2E_VM_DISK": "9GiB", "E2E_VM_SLOT_COUNT": "0",
		"E2E_VM_BOOT_TIMEOUT": "1801", "E2E_AGENT_HOME": "/home/dev",
		"E2E_AGENT_STATUS_COMMAND": "/bin/sh",
	} {
		values := map[string]string{"NESTED_E2E_VMS": "1", name: value}
		if _, err := ConfigFromValues(values); err == nil {
			t.Errorf("%s=%q was accepted", name, value)
		}
	}
}

func TestVMIPFollowsTheOnlyDefaultRouteInterface(t *testing.T) {
	cfg := fixtureConfig(t)
	runner := &fakeRunner{handler: func(_ string, arguments, _ []string, _ io.Reader) ([]byte, []byte, error) {
		switch {
		case reflect.DeepEqual(arguments[:2], []string{"exec", cfg.vm(1)}):
			return []byte("default via 10.42.0.1 dev enp5s0 proto dhcp\n"), nil, nil
		case reflect.DeepEqual(arguments, []string{"query", "/1.0/instances/" + cfg.vm(1) + "/state?project=" + cfg.Project}):
			return []byte(`{"network":{
				"enp5s0":{"addresses":[{"family":"inet","scope":"global","address":"10.42.0.7"}]},
				"incusbr0":{"addresses":[{"family":"inet","scope":"global","address":"10.99.0.1"}]}
			}}`), nil, nil
		}
		return nil, nil, fmt.Errorf("unexpected call: %v", arguments)
	}}
	runtime := Runtime{Config: cfg, Runner: runner}
	address, err := runtime.vmIP(context.Background(), cfg.vm(1))
	if err != nil {
		t.Fatal(err)
	}
	if address != "10.42.0.7" {
		t.Fatalf("address = %q", address)
	}
}

func TestVMIPRejectsAmbiguousDefaultRoutes(t *testing.T) {
	cfg := fixtureConfig(t)
	runner := &fakeRunner{handler: func(_ string, arguments, _ []string, _ io.Reader) ([]byte, []byte, error) {
		if arguments[0] == "exec" {
			return []byte("default via 10.42.0.1 dev enp5s0\n" +
				"default via 10.43.0.1 dev enp6s0\n"), nil, nil
		}
		return nil, nil, errors.New("should not inspect addresses")
	}}
	runtime := Runtime{Config: cfg, Runner: runner}
	if _, err := runtime.vmIP(context.Background(), cfg.vm(1)); err == nil {
		t.Fatal("ambiguous routes were accepted")
	}
}

func TestExistingProjectRejectsUnexpectedInstances(t *testing.T) {
	cfg := fixtureConfig(t)
	runner := &fakeRunner{handler: func(_ string, arguments, _ []string, _ io.Reader) ([]byte, []byte, error) {
		switch strings.Join(arguments, " ") {
		case "project list --format csv -c n":
			return []byte(cfg.Project + "\n"), nil, nil
		case "project get " + cfg.Project + " user.subyard.managed":
			return []byte(managedMarker + "\n"), nil, nil
		case "list --project " + cfg.Project + " -f csv -c n":
			return []byte("foreign-vm\n"), nil, nil
		}
		return nil, nil, fmt.Errorf("unexpected call: %v", arguments)
	}}
	runtime := Runtime{Config: cfg, Runner: runner}
	if err := runtime.ensureProject(context.Background()); err == nil ||
		!strings.Contains(err.Error(), "unexpected instance") {
		t.Fatalf("error = %v", err)
	}
}

func TestLegacyRetirementDeletesStoppedOwnedPairAndRejectsForeignInventory(t *testing.T) {
	for _, test := range []struct {
		name        string
		inventory   string
		wantDeletes int
		wantError   string
	}{
		{
			name:        "owned full pair",
			inventory:   "e2e-vm-1\ne2e-vm-2\n",
			wantDeletes: 2,
		},
		{
			name:        "interrupted delete with one owned VM left",
			inventory:   "e2e-vm-2\n",
			wantDeletes: 1,
		},
		{
			name:        "interrupted delete with no VM left",
			inventory:   "",
			wantDeletes: 0,
		},
		{
			name:      "foreign instance",
			inventory: "e2e-vm-1\nforeign-vm\n",
			wantError: "unexpected instance",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := fixtureConfig(t)
			deletes := 0
			runner := &fakeRunner{handler: func(
				_ string,
				arguments []string,
				_ []string,
				_ io.Reader,
			) ([]byte, []byte, error) {
				joined := strings.Join(arguments, " ")
				switch joined {
				case "project list --format csv -c n":
					return []byte(cfg.Project + "\n"), nil, nil
				case "project get " + cfg.Project + " user.subyard.managed":
					return []byte(managedMarker + "\n"), nil, nil
				case "list --project " + cfg.Project + " -f csv -c n":
					if deletes == test.wantDeletes && test.wantError == "" {
						return nil, nil, nil
					}
					return []byte(test.inventory), nil, nil
				case "config get e2e-vm-1 user.subyard.managed --project " + cfg.Project,
					"config get e2e-vm-2 user.subyard.managed --project " + cfg.Project:
					return []byte(managedMarker + "\n"), nil, nil
				case "list e2e-vm-1 --project " + cfg.Project + " -f csv -c ns", "list e2e-vm-2 --project " + cfg.Project + " -f csv -c ns":
					return []byte(arguments[1] + ",STOPPED"), nil, nil
				case "delete e2e-vm-1 --project " + cfg.Project,
					"delete e2e-vm-2 --project " + cfg.Project:
					deletes++
					return nil, nil, nil
				default:
					return nil, nil, fmt.Errorf("unexpected call: %s", joined)
				}
			}}
			runtime := &Runtime{Config: cfg, Runner: runner}
			err := runtime.deleteStoppedLegacyPair(context.Background())
			if test.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantError) {
					t.Fatalf("foreign inventory error = %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if deletes != test.wantDeletes {
				t.Fatalf("delete count = %d, want %d", deletes, test.wantDeletes)
			}
		})
	}
}

func TestReaperFatalErrorIsDurable(t *testing.T) {
	cfg := fixtureConfig(t)
	cfg.BrokerSource = "test-yard"
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, cfg.leaseState(), []byte("{not-json\n"), 0o600)
	started := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	now := started
	runtime := &Runtime{
		Config: cfg,
		Runner: &fakeRunner{},
		Stdout: io.Discard,
		Stderr: io.Discard,
		Now:    func() time.Time { return now },
	}
	// Every failed pass is recorded, but its start at most once an hour.
	for _, offset := range []time.Duration{0, time.Minute, time.Hour} {
		now = started.Add(offset)
		if err := runtime.runGC(context.Background()); err == nil {
			t.Fatal("corrupt lease state did not fail the reaper")
		}
	}
	batch, err := runtime.eventRecorder().Export()
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, event := range batch.Events {
		kinds = append(kinds, event.Kind)
		if event.Kind == "reaper.fatal" && event.Error == "" {
			t.Fatalf("reaper failure lost its cause: %#v", event)
		}
	}
	if !slices.Equal(kinds, []string{"reaper.start", "reaper.fatal", "reaper.fatal", "reaper.start", "reaper.fatal"}) {
		t.Fatalf("reaper timeline = %v", kinds)
	}
	// An unwritable limit is reported and does not skip the pass.
	limit := filepath.Join(runtime.eventRecorder().spoolRoot(), "limits", "reaper.start")
	if err := os.Remove(limit); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(limit, 0o700); err != nil {
		t.Fatal(err)
	}
	now = started.Add(3 * time.Hour)
	if err := runtime.runGC(context.Background()); err == nil || !strings.Contains(err.Error(), "persist reaper start") {
		t.Fatalf("unwritable limit = %v", err)
	}
	if batch, err = runtime.eventRecorder().Export(); err != nil {
		t.Fatal(err)
	}
	if last := batch.Events[len(batch.Events)-1]; len(batch.Events) != 7 || last.Kind != "reaper.fatal" {
		t.Fatalf("pass after an unwritable limit recorded %d events, last %s", len(batch.Events), last.Kind)
	}
}

func TestProjectLimitsShrinkOnlyAfterVMReconciliation(t *testing.T) {
	cfg := fixtureConfig(t)
	cfg.Memory = "768MiB"
	runner := &fakeRunner{handler: func(_ string, arguments, _ []string, _ io.Reader) ([]byte, []byte, error) {
		switch strings.Join(arguments, " ") {
		case "project list --format csv -c n":
			return []byte(cfg.Project + "\n"), nil, nil
		case "project get " + cfg.Project + " user.subyard.managed":
			return []byte(managedMarker + "\n"), nil, nil
		case "list --project " + cfg.Project + " -f csv -c n":
			return []byte(cfg.vm(1) + "\n" + cfg.vm(2) + "\n"), nil, nil
		case "config get " + cfg.vm(1) + " user.subyard.managed --project " + cfg.Project,
			"config get " + cfg.vm(2) + " user.subyard.managed --project " + cfg.Project:
			return []byte(managedMarker + "\n"), nil, nil
		case "project get " + cfg.Project + " limits.cpu":
			return []byte("4\n"), nil, nil
		case "project get " + cfg.Project + " limits.memory":
			return []byte("2GiB\n"), nil, nil
		case "query /1.0/profiles/default?project=" + cfg.Project:
			return []byte(`{"devices":{"root":{},"eth0":{}}}`), nil, nil
		}
		return nil, nil, nil
	}}
	runtime := Runtime{Config: cfg, Runner: runner}
	if err := runtime.ensureProject(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, call := range runner.calls {
		if strings.Join(call, " ") ==
			"incus project set "+cfg.Project+" limits.memory 1536MiB" {
			t.Fatal("aggregate memory was lowered before VM limits")
		}
	}
	projectCalls := callsText(runner.calls)
	allow := "incus project set " + cfg.Project + " restricted.virtual-machines.lowlevel allow"
	if strings.Contains(projectCalls, allow) != (imageArchitecture() == "x86_64") {
		t.Fatalf("low-level permission does not match architecture: %s", projectCalls)
	}
	for _, expected := range []string{
		"incus project set " + cfg.Project + " restricted true",
		"incus project set " + cfg.Project + " restricted.networks.access " + cfg.Network,
	} {
		if !strings.Contains(projectCalls, expected) {
			t.Errorf("missing isolation setting %q in:\n%s", expected, projectCalls)
		}
	}
	runner.calls = nil
	if err := runtime.tightenProject(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := callsText(runner.calls)
	for _, expected := range []string{
		"incus project set " + cfg.Project + " limits.cpu 4",
		"incus project set " + cfg.Project + " limits.memory 1536MiB",
	} {
		if !strings.Contains(got, expected) {
			t.Errorf("missing call %q in:\n%s", expected, got)
		}
	}
	unset := "incus project unset " + cfg.Project + " restricted.virtual-machines.lowlevel"
	if strings.Contains(got, unset) != (imageArchitecture() != "x86_64") {
		t.Fatalf("low-level restriction does not match architecture: %s", got)
	}
}

func TestVMLowLevelPolicyIsFixedAndArchitectureScoped(t *testing.T) {
	for _, architecture := range []string{"x86_64", "aarch64", "unknown"} {
		t.Run(architecture, func(t *testing.T) {
			lowlevel, rawQEMU := vmLowLevelPolicy(architecture)
			if architecture == "x86_64" {
				if lowlevel != "allow" || rawQEMU != "[global][0]\ndriver = \"ICH9-LPC\"\nproperty = \"disable_s3\"\nvalue = \"0\"\n\n[device \"qemu_balloon\"]\nfree-page-reporting = \"on\"\n\n[device \"qemu_gpu\"]\n\n[machine]\ndump-guest-core = \"off\"\n" {
					t.Fatalf("unexpected x86_64 low-level policy: %q, %q", lowlevel, rawQEMU)
				}
			} else if lowlevel != "" || rawQEMU != "" {
				t.Fatalf("unsupported architecture received low-level override: %q, %q", lowlevel, rawQEMU)
			}
		})
	}
}

func TestExistingVMReconcilesSleepAndDropsLegacyRawAppArmorPolicy(t *testing.T) {
	cfg := fixtureConfig(t)
	runner := &fakeRunner{handler: func(_ string, arguments, _ []string, _ io.Reader) ([]byte, []byte, error) {
		switch strings.Join(arguments, " ") {
		case "info " + cfg.vm(1) + " --project " + cfg.Project:
			return nil, nil, nil
		case "list " + cfg.vm(1) + " --project " + cfg.Project + " -f csv -c nt":
			return []byte(arguments[1] + ",VIRTUAL-MACHINE\n"), nil, nil
		case "config get " + cfg.vm(1) + " user.subyard.managed --project " + cfg.Project:
			return []byte(managedMarker + "\n"), nil, nil
		case "config get " + cfg.vm(1) + " raw.apparmor --project " + cfg.Project:
			return []byte("legacy-rule\n"), nil, nil
		}
		return nil, nil, nil
	}}
	runtime := Runtime{Config: cfg, Runner: runner}
	if err := runtime.ensureVM(context.Background(), cfg.vm(1)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(callsText(runner.calls),
		"incus config unset "+cfg.vm(1)+" raw.apparmor --project "+cfg.Project) {
		t.Fatal("legacy raw.apparmor was not removed")
	}
	rawQEMU := "incus config set " + cfg.vm(1) + " raw.qemu.conf [global][0]\ndriver = \"ICH9-LPC\"\nproperty = \"disable_s3\"\nvalue = \"0\"\n\n[device \"qemu_balloon\"]\nfree-page-reporting = \"on\"\n\n[device \"qemu_gpu\"]\n\n[machine]\ndump-guest-core = \"off\"\n --project " + cfg.Project
	if strings.Contains(callsText(runner.calls), rawQEMU) != (imageArchitecture() == "x86_64") {
		t.Fatalf("VM sleep config does not match architecture: %s", callsText(runner.calls))
	}
}

func TestVMSleepReconciliationRejectsForeignOwnership(t *testing.T) {
	for _, marker := range []string{"project", "user.subyard.managed", "user.subyard.generation", "user.subyard.lease-epoch"} {
		t.Run(marker, func(t *testing.T) {
			for _, route := range []string{"project then VM", "VM"} {
				if marker == "project" && route == "VM" {
					continue
				}
				t.Run(route, func(t *testing.T) {
					cfg := fixtureConfig(t)
					runner := &fakeRunner{handler: func(_ string, args, _ []string, _ io.Reader) ([]byte, []byte, error) {
						command := strings.Join(args, " ")
						switch command {
						case "project list --format csv -c n":
							return []byte(cfg.Project), nil, nil
						case "project get " + cfg.Project + " user.subyard.managed":
							if marker == "project" {
								return []byte("foreign"), nil, nil
							}
							return []byte(managedMarker), nil, nil
						case "list --project " + cfg.Project + " -f csv -c n":
							return []byte(cfg.vm(1)), nil, nil
						case "project get " + cfg.Project + " limits.cpu":
							return []byte("8"), nil, nil
						case "project get " + cfg.Project + " limits.memory":
							return []byte("8GiB"), nil, nil
						case "info " + cfg.vm(1) + " --project " + cfg.Project:
							return nil, nil, nil
						case "list " + cfg.vm(1) + " --project " + cfg.Project + " -f csv -c nt":
							return []byte(args[1] + ",VIRTUAL-MACHINE"), nil, nil
						}
						if len(args) > 3 && args[0] == "config" && args[1] == "get" {
							if args[3] == marker {
								return []byte("foreign"), nil, nil
							}
							if args[3] == "user.subyard.managed" {
								return []byte(managedMarker), nil, nil
							}
							return []byte("7"), nil, nil
						}
						t.Fatalf("ownership failure allowed mutation: %v", args)
						return nil, nil, nil
					}}
					runtime := Runtime{Config: cfg, Runner: runner,
						allocation: &LeaseIdentity{ResourceGeneration: 7, LeaseEpoch: 7}}
					var err error
					if route == "project then VM" {
						err = runtime.ensureProject(context.Background())
					}
					if err == nil {
						err = runtime.ensureVM(context.Background(), cfg.vm(1))
					}
					if err == nil {
						t.Fatal("foreign ownership was accepted")
					}
				})
			}
		})
	}
}

func TestGuardedCleanupUsesNormalProjectDelete(t *testing.T) {
	cfg := fixtureConfig(t)
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{handler: func(_ string, arguments, _ []string, _ io.Reader) ([]byte, []byte, error) {
		switch strings.Join(arguments, " ") {
		case "project list --format csv -c n":
			return []byte(cfg.Project + "\n"), nil, nil
		case "project get " + cfg.Project + " user.subyard.managed":
			return []byte(managedMarker + "\n"), nil, nil
		case "list --project " + cfg.Project + " -f csv -c n":
			return []byte(cfg.vm(1) + "\n" + cfg.vm(2) + "\n"), nil, nil
		case "info " + cfg.vm(1) + " --project " + cfg.Project,
			"info " + cfg.vm(2) + " --project " + cfg.Project:
			return nil, nil, nil
		case "config get " + cfg.vm(1) + " user.subyard.managed --project " + cfg.Project,
			"config get " + cfg.vm(2) + " user.subyard.managed --project " + cfg.Project:
			return []byte(managedMarker + "\n"), nil, nil
		}
		return nil, nil, nil
	}}
	runtime := Runtime{Config: cfg, Runner: runner, Stdout: io.Discard}
	if err := runtime.cleanupManaged(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	got := callsText(runner.calls)
	if !strings.Contains(got, "incus project delete "+cfg.Project) {
		t.Fatal("empty project was not deleted")
	}
	if strings.Contains(got, "project delete "+cfg.Project+" --force") {
		t.Fatal("interactive forced project deletion was used")
	}
}

func TestCleanupRejectsForeignProject(t *testing.T) {
	cfg := fixtureConfig(t)
	runner := &fakeRunner{handler: func(_ string, arguments, _ []string, _ io.Reader) ([]byte, []byte, error) {
		if strings.Join(arguments, " ") == "project list --format csv -c n" {
			return []byte(cfg.Project + "\n"), nil, nil
		}
		if arguments[0] == "project" && arguments[1] == "get" {
			return []byte("foreign\n"), nil, nil
		}
		return nil, nil, nil
	}}
	runtime := Runtime{Config: cfg, Runner: runner, Stdout: io.Discard}
	if err := runtime.cleanupManaged(context.Background(), true); err == nil {
		t.Fatal("foreign project was accepted")
	}
}

func TestLeaseDataAccountPolicyIsAtomic(t *testing.T) {
	cfg := fixtureConfig(t)
	cfg.AgentAuthorizedKeys = filepath.Join(cfg.AgentHome, ".ssh", "authorized_keys")
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	runtime := Runtime{Config: cfg, Runner: &fakeRunner{}}
	if err := runtime.writeAgentAuthorizedKeys("10.42.0.11", "10.42.0.12"); err != nil {
		t.Fatal(err)
	}
	authorized, err := os.ReadFile(cfg.AgentAuthorizedKeys)
	if err != nil {
		t.Fatal(err)
	}
	expected := `restrict,port-forwarding,permitopen="10.42.0.11:22",` +
		`permitopen="10.42.0.12:22",command="` + cfg.StatusCommand + `"`
	if !strings.HasPrefix(string(authorized), expected) {
		t.Fatalf("authorized_keys = %q", authorized)
	}
	first := append([]byte(nil), authorized...)
	if err := runtime.writeAgentAuthorizedKeys("10.42.0.11", "10.42.0.12"); err != nil {
		t.Fatal(err)
	}
	second, _ := os.ReadFile(cfg.AgentAuthorizedKeys)
	if !bytes.Equal(first, second) {
		t.Fatal("agent reconciliation is not idempotent")
	}
	if err := runtime.restrictAgentAccess("operator-down"); err != nil {
		t.Fatal(err)
	}
	authorized, _ = os.ReadFile(cfg.AgentAuthorizedKeys)
	if strings.Contains(string(authorized), "port-forwarding") {
		t.Fatal("down policy retained forwarding")
	}
}

func TestRuntimeMutatingSlotCommandsRequireExpectedIdentity(t *testing.T) {
	for _, action := range []string{"revoke-slot-1", "recover-slot-1"} {
		t.Run(action, func(t *testing.T) {
			runtime := Runtime{
				Config: fixtureConfig(t), Runner: &fakeRunner{},
				Stdout: io.Discard, Stderr: io.Discard,
			}
			err := runtime.Run(context.Background(), []string{action, "--yes"}, nil)
			if err == nil || !strings.Contains(err.Error(), "complete lease target identity") {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestRuntimeRejectsStaleRevokeBeforePhysicalStop(t *testing.T) {
	cfg := fixtureConfig(t)
	store := LeaseStore{Path: cfg.leaseState(), SlotCount: cfg.SlotCount}
	original, err := store.AcquireSlot("original", "SHA256:key", "", "stale", "slot-001")
	if err != nil {
		t.Fatal(err)
	}
	expected := LeaseIdentity{
		SlotID: original.SlotID, ResourceGeneration: original.ResourceGeneration,
		LeaseEpoch: original.LeaseEpoch,
	}
	if err := store.BeginDrainSlot(original.SlotID, "fixture replacement"); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishDrain(original.SlotID, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AcquireSlot("replacement", "SHA256:key", "", "stale", "slot-001"); err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{}
	runtime := Runtime{Config: cfg, Runner: runner, Stdout: io.Discard, Stderr: io.Discard}
	if err := runtime.RevokeExpectedSlot(context.Background(), store, expected); !errors.Is(err, ErrLeaseTargetStale) {
		t.Fatalf("error = %v", err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("stale revoke reached physical runner: %#v", runner.calls)
	}
}

func TestRuntimeExpectedRevokeDoesNotReapUnrelatedDrainingSlot(t *testing.T) {
	cfg := fixtureConfig(t)
	store := LeaseStore{Path: cfg.leaseState(), SlotCount: cfg.SlotCount}
	target, err := store.AcquireSlot("target", "SHA256:key", "", "targeted-revoke", "slot-001")
	if err != nil {
		t.Fatal(err)
	}
	unrelated, err := store.AcquireSlot("unrelated", "SHA256:key", "", "targeted-revoke", "slot-002")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.BeginDrainSlot(unrelated.SlotID, "unrelated background drain"); err != nil {
		t.Fatal(err)
	}
	runtime := Runtime{
		Config: cfg, Runner: &fakeRunner{}, Stdout: io.Discard, Stderr: io.Discard,
	}
	err = runtime.RevokeExpectedSlot(context.Background(), store, LeaseIdentity{
		SlotID: target.SlotID, ResourceGeneration: target.ResourceGeneration,
		LeaseEpoch: target.LeaseEpoch,
	})
	if err == nil || !strings.Contains(err.Error(), "agent bastion account is missing") {
		t.Fatalf("target fixture error = %v", err)
	}
	pool, err := store.Status()
	if err != nil {
		t.Fatal(err)
	}
	if pool.Slots[0].State != SlotQuarantined {
		t.Fatalf("target state = %s", pool.Slots[0].State)
	}
	if pool.Slots[1].State != SlotDraining || pool.Slots[1].LeaseEpoch != unrelated.LeaseEpoch {
		t.Fatalf("unrelated slot was reaped by targeted revoke: %#v", pool.Slots[1])
	}
}

func TestRuntimeSerializesReleaseWithBackgroundDrain(t *testing.T) {
	cfg := fixtureConfig(t)
	store := LeaseStore{Path: cfg.leaseState(), SlotCount: cfg.SlotCount}
	grant, err := store.AcquireSlot("client", "SHA256:key", "", "release", "slot-001")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkHeld(grant); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	allowFinish := make(chan struct{})
	stops := 0
	runtime := Runtime{
		Config: cfg, Runner: &fakeRunner{}, Stdout: io.Discard, Stderr: io.Discard,
	}
	runtime.finishDrain = func(_ context.Context, store LeaseStore, slot LeaseSlot) error {
		stops++
		if stops == 1 {
			close(entered)
			<-allowFinish
		}
		return store.FinishDrain(slot.SlotID, nil)
	}
	releaseDone := make(chan error, 1)
	go func() {
		releaseDone <- runtime.ReleaseSlot(context.Background(), store, grant)
	}()
	<-entered
	reapDone := make(chan error, 1)
	go func() {
		reapDone <- runtime.ReapExpired(context.Background(), store)
	}()
	close(allowFinish)
	if err := <-releaseDone; err != nil {
		t.Fatalf("release = %v", err)
	}
	if err := <-reapDone; err != nil {
		t.Fatalf("reap = %v", err)
	}
	if stops != 1 {
		t.Fatalf("physical stop count = %d, want 1", stops)
	}
	replacement, err := store.AcquireSlot(
		"replacement", "SHA256:replacement", "", "replacement", "slot-001",
	)
	if err != nil {
		t.Fatal(err)
	}
	if replacement.LeaseEpoch == grant.LeaseEpoch {
		t.Fatal("replacement reused the released lease epoch")
	}
}

func TestRuntimeSerializesQuarantineFencingBeforeRecovery(t *testing.T) {
	cfg := fixtureConfig(t)
	store := LeaseStore{Path: cfg.leaseState(), SlotCount: cfg.SlotCount}
	grant, err := store.AcquireSlot("client", "SHA256:key", "", "quarantine", "slot-001")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkHeld(grant); err != nil {
		t.Fatal(err)
	}
	cause := errors.New("fixture fencing failure")
	if err := store.Quarantine(grant, cause); err != nil {
		t.Fatal(err)
	}
	fencingStarted := make(chan struct{})
	allowFencing := make(chan struct{})
	recoveryStarted := make(chan struct{})
	quarantineCalls := 0
	runtime := Runtime{
		Config: cfg, Runner: &fakeRunner{}, Stdout: io.Discard, Stderr: io.Discard,
	}
	runtime.finishQuarantine = func(
		_ context.Context, store LeaseStore, slot LeaseSlot, _ error,
	) error {
		quarantineCalls++
		close(fencingStarted)
		<-allowFencing
		return store.SetQuarantineIncident(
			slot.SlotID,
			"00000000000000000001-0123456789abcdef",
			"00000000000000000002-fedcba9876543210",
		)
	}
	runtime.finishRecovery = func(
		_ context.Context, store LeaseStore, slot LeaseSlot,
	) error {
		close(recoveryStarted)
		_, err := store.FinishRecovery(slot.SlotID, nil, "")
		return err
	}
	fencingDone := make(chan error, 1)
	go func() {
		fencingDone <- runtime.HandleQuarantine(
			context.Background(), store, grant.SlotID, cause,
		)
	}()
	<-fencingStarted
	recoveryDone := make(chan error, 1)
	go func() {
		recoveryDone <- runtime.RecoverScheduled(
			context.Background(), store, grant.SlotID, true,
		)
	}()
	select {
	case <-recoveryStarted:
		t.Fatal("recovery started before quarantine fencing completed")
	case <-time.After(100 * time.Millisecond):
	}
	close(allowFencing)
	if err := <-fencingDone; err != nil {
		t.Fatalf("quarantine fencing = %v", err)
	}
	if err := <-recoveryDone; err != nil {
		t.Fatalf("recovery = %v", err)
	}
	if quarantineCalls != 1 {
		t.Fatalf("quarantine fencing calls = %d, want 1", quarantineCalls)
	}
	replacement, err := store.AcquireSlot(
		"replacement", "SHA256:replacement", "", "replacement", "slot-001",
	)
	if err != nil {
		t.Fatal(err)
	}
	if replacement.ResourceGeneration <= grant.ResourceGeneration {
		t.Fatal("recovery did not publish a new resource generation")
	}
}

func TestRuntimeRejectsStaleRecoveryBeforePhysicalRebuild(t *testing.T) {
	cfg := fixtureConfig(t)
	store := LeaseStore{Path: cfg.leaseState(), SlotCount: cfg.SlotCount}
	original, err := store.AcquireSlot("original", "SHA256:key", "", "stale", "slot-001")
	if err != nil {
		t.Fatal(err)
	}
	expected := LeaseIdentity{
		SlotID: original.SlotID, ResourceGeneration: original.ResourceGeneration,
		LeaseEpoch: original.LeaseEpoch,
	}
	if err := store.Quarantine(original, errors.New("fixture quarantine")); err != nil {
		t.Fatal(err)
	}
	if _, started, err := store.BeginScheduledRecovery(original.SlotID, true); err != nil || !started {
		t.Fatalf("begin fixture recovery = %v, %v", started, err)
	}
	if _, err := store.FinishRecovery(original.SlotID, nil, ""); err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{}
	runtime := Runtime{Config: cfg, Runner: runner, Stdout: io.Discard, Stderr: io.Discard}
	if err := runtime.RecoverExpectedSlot(context.Background(), store, expected); !errors.Is(err, ErrLeaseTargetStale) {
		t.Fatalf("error = %v", err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("stale recovery reached physical runner: %#v", runner.calls)
	}
}

func TestRuntimeRejectsInvalidExpectedRecoveryIdentityBeforeCreatingLockPath(t *testing.T) {
	cfg := fixtureConfig(t)
	store := LeaseStore{Path: cfg.leaseState(), SlotCount: cfg.SlotCount}
	runtime := Runtime{Config: cfg, Runner: &fakeRunner{}, Stdout: io.Discard, Stderr: io.Discard}
	err := runtime.RecoverExpectedSlot(context.Background(), store, LeaseIdentity{
		SlotID: "../escape", ResourceGeneration: 1, LeaseEpoch: 1,
	})
	if err == nil || !strings.Contains(err.Error(), "complete lease target identity") {
		t.Fatalf("error = %v", err)
	}
	if _, err := os.Stat(cfg.StateDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid identity created recovery state: %v", err)
	}
}

func TestLeaseReaperDoesNotDeleteRetainedAllocation(t *testing.T) {
	cfg := fixtureConfig(t)
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	runner := &fakeRunner{handler: func(_ string, arguments, _ []string, _ io.Reader) ([]byte, []byte, error) {
		switch strings.Join(arguments, " ") {
		case "project show " + cfg.Project:
			return nil, nil, nil
		case "project get " + cfg.Project + " user.subyard.managed":
			return []byte(managedMarker + "\n"), nil, nil
		case "list --project " + cfg.Project + " -f csv -c n":
			return nil, nil, nil
		}
		if arguments[0] == "info" {
			return nil, nil, errors.New("missing")
		}
		return nil, nil, nil
	}}
	runtime := Runtime{
		Config: cfg, Runner: runner, Stdout: io.Discard, Now: func() time.Time { return now },
	}
	if err := runtime.gc(context.Background()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(callsText(runner.calls), "incus project delete "+cfg.Project) {
		t.Fatal("lease reaper deleted retained project")
	}
	if _, err := os.Stat(cfg.leaseState()); err != nil {
		t.Fatalf("lease reaper did not initialize broker state: %v", err)
	}
}

func callsText(calls [][]string) string {
	var lines []string
	for _, call := range calls {
		lines = append(lines, strings.Join(call, " "))
	}
	return strings.Join(lines, "\n")
}

func TestWaitForTimeoutReportsOnlyLatestProbeMetadata(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		want string
	}{
		{
			name: "native command",
			err: fmt.Errorf("private wrapper: %w", &CommandError{
				Name: "private-command", Args: []string{"private-argument"},
				ExitCode: 17, Duration: 750 * time.Millisecond, Message: "private-output",
			}),
			want: "error_kind=command_error exit_code=17 duration=750ms",
		},
		{name: "generic replaces native", err: errors.New("private-output"), want: "error_kind=probe_error"},
		{name: "deadline", err: context.DeadlineExceeded, want: "error_kind=context_deadline_exceeded"},
		{name: "canceled probe", err: context.Canceled, want: "error_kind=context_canceled"},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := time.Unix(1_800_000_000, 0)
			started := now
			var delays []time.Duration
			runtime := Runtime{
				Config: Config{BootTimeout: 5 * time.Second}, Stdout: io.Discard,
				Now: func() time.Time { return now },
				Sleep: func(_ context.Context, delay time.Duration) error {
					delays = append(delays, delay)
					now = now.Add(delay)
					return nil
				},
			}
			probes := 0
			err := runtime.waitFor(context.Background(), "fixture readiness", func(context.Context) error {
				probes++
				if probes < 3 {
					return &CommandError{ExitCode: 99, Duration: 99 * time.Second, Message: "earlier failure"}
				}
				return test.err
			})
			want := "fixture readiness did not become ready within 5s; last readiness probe: " + test.want
			if err == nil || err.Error() != want {
				t.Fatalf("readiness timeout = %v, want %q", err, want)
			}
			if probes != 3 || now.Sub(started) != 5*time.Second ||
				!reflect.DeepEqual(delays, []time.Duration{2 * time.Second, 2 * time.Second, time.Second}) {
				t.Fatalf("polling changed: probes=%d elapsed=%s delays=%v", probes, now.Sub(started), delays)
			}
			var commandError *CommandError
			if errors.As(err, &commandError) {
				t.Fatal("readiness timeout retained the raw command failure")
			}
		})
	}
}

func TestWaitForDoesNotProbeAtDeadline(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	runtime := Runtime{
		Config: Config{BootTimeout: 2 * time.Second}, Stdout: io.Discard,
		Now: func() time.Time { return now },
		Sleep: func(_ context.Context, delay time.Duration) error {
			now = now.Add(delay)
			return nil
		},
	}
	probes := 0
	err := runtime.waitFor(context.Background(), "fixture readiness", func(context.Context) error {
		probes++
		if probes == 1 {
			return &CommandError{ExitCode: 1, Message: "temporary failure"}
		}
		return nil
	})
	if err == nil || probes != 1 {
		t.Fatalf("readiness accepted probe at deadline: err=%v probes=%d", err, probes)
	}
}

func TestWaitForPreservesSleepCancellation(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	cause := errors.New("fixture cancellation")
	probes, sleeps := 0, 0
	runtime := Runtime{
		Config: Config{BootTimeout: time.Minute}, Stdout: io.Discard,
		Now: func() time.Time { return time.Unix(1_800_000_000, 0) },
		Sleep: func(got context.Context, delay time.Duration) error {
			sleeps++
			if got == ctx || got.Err() != nil || delay != 2*time.Second {
				t.Fatal("readiness sleep did not receive the live child context or interval")
			}
			cancel(cause)
			return context.Cause(got)
		},
	}
	err := runtime.waitFor(ctx, "fixture readiness", func(context.Context) error {
		probes++
		return &CommandError{ExitCode: 1, Message: "probe failed"}
	})
	if err != cause || probes != 1 || sleeps != 1 {
		t.Fatalf("readiness cancellation: err=%v probes=%d sleeps=%d", err, probes, sleeps)
	}
}

func TestWaitForTimeoutPersistsSafeIncident(t *testing.T) {
	secrets := []string{
		"private-command", "private-argv", "bearer-fixture-secret", "quoted-fixture-secret",
		"multiline-fixture-secret", "key-fixture-secret", "AAAAPublicKeyFixture",
	}
	probeErr := &CommandError{
		Name: secrets[0], Args: []string{secrets[1], "Authorization: Bearer " + secrets[2]},
		ExitCode: 23, Duration: 1250 * time.Millisecond,
		Message: "Authorization: Bearer " + secrets[2] + "\n" +
			"token=\"" + secrets[3] + "\n" + secrets[4] + "\"\n" +
			"-----BEGIN OPENSSH PRIVATE KEY-----\n" + secrets[5] + "\n-----END OPENSSH PRIVATE KEY-----\n" +
			"ssh-ed25519 " + secrets[6],
	}
	var progress bytes.Buffer
	now := time.Unix(1_800_000_000, 0)
	runtime := Runtime{
		Config: Config{BootTimeout: time.Second}, Stdout: &progress, Now: func() time.Time { return now },
		Sleep: func(context.Context, time.Duration) error {
			t.Fatal("expired probe unexpectedly slept")
			return nil
		},
	}
	err := runtime.waitFor(context.Background(), "fixture readiness", func(context.Context) error { now = now.Add(time.Second); return probeErr })
	if err == nil {
		t.Fatal("failed probe became ready")
	}
	recorder := EventRecorder{StateDir: testkit.TempDir(t), Source: "test-yard"}
	incident, saveErr := recorder.SaveIncident(LeaseSlot{
		SlotID: "slot-001", ResourceGeneration: 1, LeaseEpoch: 1,
	}, err, nil)
	if saveErr != nil {
		t.Fatal(saveErr)
	}
	batch, exportErr := recorder.Export()
	if exportErr != nil {
		t.Fatal(exportErr)
	}
	if len(batch.Incidents) != 1 || batch.Incidents[0].FailureReason != err.Error() || incident.Command != nil {
		t.Fatal("incident did not retain the safe timeout or retained raw command evidence")
	}
	payload, marshalErr := json.Marshal(batch)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	if !bytes.Contains(payload, []byte("error_kind=command_error exit_code=23 duration=1.25s")) {
		t.Fatal("incident lost safe native probe metadata")
	}
	for _, secret := range secrets {
		if strings.Contains(err.Error()+progress.String()+string(payload), secret) {
			t.Fatal("readiness diagnostics disclosed synthetic probe credentials, keys, argv or output")
		}
	}
}
