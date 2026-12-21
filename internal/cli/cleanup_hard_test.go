package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

func TestHardCleanupRuntimePreservesReportingPolicy(t *testing.T) {
	fixture := newFixture(t, withWorkingDir(""))
	environment := fixture.Environment
	server, err := testkit.NewIncusServer(testkit.SocketDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	server.SetProject("subyard", map[string]any{"name": "subyard", "config": map[string]string{"restricted": "true", "restricted.virtual-machines.lowlevel": "allow"}})
	environment = append(environment, "SUBYARD_INCUS_SOCKET="+server.SocketPath)
	// Caller-controlled preservation must not affect an admitted creation.
	environment = append(environment, "SUBYARD_PRESERVE_VM_REPORTING=1")
	cli := fixture.New(Options{Environment: environment})
	loaded, err := cli.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	loaded.Context.YardKind = domain.YardVM
	for _, reporting := range []string{"0", "1"} {
		loaded.Environment["VM_FREE_PAGE_REPORTING"] = reporting
		for _, cleanup := range []bool{false, true} {
			operation := cli
			if cleanup {
				operation = cli.hardCleanupOperation()
			}
			runtime := operation.initPlatform(loaded, nil).(reconcileruntime.Runtime)
			command := exec.Command("bash", "-c", `source "$1"; vm_raw_qemu_target ""`, "renderer", filepath.Join(repositoryRoot(t), "scripts/lib-vm-page-reporting.sh"))
			command.Env = runtime.Environment
			output, err := command.Output()
			want := domain.VMRawQEMUConfig(reporting == "1")
			if cleanup && reporting == "1" {
				want = "[device \"qemu_balloon\"]\nfree-page-reporting = \"on\""
			}
			if err != nil || string(output) != want {
				t.Fatalf("reporting=%s cleanup=%v rendered %q, want %q: %v", reporting, cleanup, output, want, err)
			}
			// The same production runtime supplies network reconciliation's client;
			// it may restart peers during cleanup, outside CLI admission.
			current := ""
			if reporting == "1" {
				current = "[device \"qemu_balloon\"]\nfree-page-reporting = \"on\""
			}
			values := map[string]string{"raw.qemu.conf": current}
			server.SetInstance("subyard", "yard", map[string]any{"name": "yard", "type": "virtual-machine", "status": "Stopped", "config": values, "expanded_config": values})
			before := len(server.ConfigUpdates())
			if err := runtime.NetworkPolicy.(*yardnetwork.Service).Host.NetworkPower(context.Background(), networkYard(loaded.Context), "start"); err != nil {
				t.Fatal(err)
			}
			instance, err := runtime.Incus.Instance(context.Background(), "subyard", "yard")
			writes := len(server.ConfigUpdates()) - before
			if err != nil || instance.LocalConfig["raw.qemu.conf"] != want || (writes == 0) != (cleanup && reporting == "1") {
				t.Fatalf("reporting=%s cleanup=%v started with %q, writes=%d: %v", reporting, cleanup, instance.LocalConfig["raw.qemu.conf"], writes, err)
			}
		}
	}
}

// The fixed serial follows Incus's PathNameEncode("cleanup-backup"), which
// doubles hyphens before the virtio-scsi driver prefixes the serial with incus_.
// Every system effect is intercepted; the shell only exercises the real probe.
const cleanupBlockProbeFixture = `scenario=$1
test() {
    case "$1" in
        -b) command test "$2" = /dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_incus_cleanup--backup && command test "$scenario" != missing ;;
        -L) command test "$scenario" = unsafe || command test "$scenario" = missing ;;
        -e|-d) return 0 ;;
        *) command test "$@" ;;
    esac
}
udevadm() { test "$scenario" != unsafe; }
blockdev() { if test "$scenario" = unsafe; then printf '0\n'; else printf '1\n'; fi; }
dumpe2fs() {
    if test "$scenario" = read-failures; then return 1; fi
    if test "$scenario" = unsafe; then printf 'Filesystem features: needs_recovery extents\n'; else printf 'Filesystem features: extents\n'; fi
}
lsblk() {
    test "$scenario" != read-failures || return 1
    test "$*" = "-rdn -o MAJ:MIN $disk" || return 1
    printf '8:16\n'
}
mountpoint() { case "$scenario" in existing|wrong-mount|read-failures|mount-read-failures) return 0 ;; *) return 1 ;; esac; }
mkdir() { return 0; }
mount() {
    test "$scenario" != mount-failure || return 1
    test "$*" = "-t ext4 -o ro,noload $disk /mnt/subyard-cleanup-backup" || return 1
    printf 'mount called\n' >&3
}
findmnt() {
    test "$scenario" != mount-read-failures || return 1
    case "$*" in
        '-rn -o MAJ:MIN --mountpoint /mnt/subyard-cleanup-backup')
            if test "$scenario" = wrong-mount; then printf '8:32\n'; else printf '8:16\n'; fi ;;
        '-rn -o OPTIONS --mountpoint /mnt/subyard-cleanup-backup')
            case "$scenario" in wrong-mount|read-failures) printf 'rw,relatime\n' ;; *) printf 'ro,relatime,noload\n' ;; esac ;;
        *) return 1 ;;
    esac
}
exec 3>&1
`

func TestCleanupBlockBackupProbe(t *testing.T) {
	for _, tc := range []struct {
		name   string
		phases []string
		mount  bool
	}{
		{name: "clean", mount: true},
		{name: "existing"},
		{name: "unsafe", phases: []string{"device-settle", "device-readonly", "filesystem", "mountpoint"}},
		{name: "missing", phases: []string{"block-device", "mountpoint"}},
		{name: "read-failures", phases: []string{"filesystem", "device-identity", "mounted-readonly"}},
		{name: "wrong-mount", phases: []string{"mounted-identity", "mounted-readonly"}},
		{name: "mount-read-failures", phases: []string{"mounted-identity", "mounted-readonly"}},
		{name: "mount-failure", phases: []string{"mount"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command("sh", "-ec", cleanupBlockProbeFixture+cleanupBackupMountScript, "cleanup-probe", tc.name)
			cmd.Dir = testkit.TempDir(t)
			output, err := cmd.CombinedOutput()
			if (err != nil) != (len(tc.phases) != 0) {
				t.Fatalf("probe result: %v\n%s", err, output)
			}
			if strings.Contains(string(output), "mount called") != tc.mount {
				t.Fatalf("unexpected mount effect: %s", output)
			}
			var phases []string
			for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
				if strings.HasPrefix(line, "cleanup backup [") {
					phases = append(phases, strings.SplitN(strings.TrimPrefix(line, "cleanup backup ["), "]:", 2)[0])
				}
			}
			if strings.Join(phases, ",") != strings.Join(tc.phases, ",") {
				t.Fatalf("refusal order = %v, want %v\n%s", phases, tc.phases, output)
			}
		})
	}
}

type cleanupExecResultFixture struct {
	ports.YardExecutor
	result ports.InstanceExecResult
	err    error
}

func (f cleanupExecResultFixture) Execute(context.Context, domain.Context, ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
	return f.result, f.err
}

func TestCleanupGuestFailureIdentifiesPhaseAndExit(t *testing.T) {
	for _, stderr := range []string{"", "cleanup backup [block-device]: expected Incus backup block device is missing\n"} {
		program := &CLI{options: Options{ProjectData: cleanupExecResultFixture{result: ports.InstanceExecResult{ExitCode: 1, Stderr: []byte(stderr)}}}}
		_, err := program.cleanupGuest(context.Background(), config.Loaded{}, "mount backup", ports.InstanceExecRequest{})
		if err == nil || !strings.Contains(err.Error(), "cleanup guest mount backup:") || !strings.Contains(err.Error(), "status 1") || !strings.Contains(err.Error(), strings.TrimSpace(stderr)) {
			t.Fatalf("guest failure lost context: %v", err)
		}
	}
	transport := errors.New("transport unavailable")
	program := &CLI{options: Options{ProjectData: cleanupExecResultFixture{err: transport}}}
	if _, err := program.cleanupGuest(context.Background(), config.Loaded{}, "mount backup", ports.InstanceExecRequest{}); !errors.Is(err, transport) {
		t.Fatalf("guest failure lost transport cause: %v", err)
	}
}

type cleanupDataFixture struct{ ports.YardExecutor }

func (f *cleanupDataFixture) Execute(context.Context, domain.Context, ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
	return ports.InstanceExecResult{}, nil
}

func TestCleanupRegistryRoundTripRetainsReservationsAndModes(t *testing.T) {
	root := testkit.TempDir(t)
	source := filepath.Join(root, "registry")
	destination := filepath.Join(root, "restored")
	if err := os.Mkdir(source, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(source, "reservations"), 0700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(source, "project.json"), []byte("exact registration bytes\n"), 0600)
	testkit.WriteFile(t, filepath.Join(source, "reservations", "operation.json"), []byte("pending reservation\n"), 0400)
	original, err := captureCleanupState(source)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := restoreCleanupState(destination, original); err != nil {
			t.Fatal(err)
		}
	}
	actual, err := captureCleanupState(destination)
	if err != nil || appoperation.StateDigest(actual) != appoperation.StateDigest(original) {
		t.Fatal("registry backup differs", err)
	}
	if err := os.Symlink(source, filepath.Join(root, "linked")); err != nil {
		t.Fatal(err)
	}
	if _, err := captureCleanupState(filepath.Join(root, "linked")); err == nil {
		t.Fatal("linked registry accepted")
	}
}

func TestCleanupCheckpointIsPrivateAndYardScoped(t *testing.T) {
	root := testkit.TempDir(t)
	yard := domain.Context{IncusProject: "one", YardInstanceName: "yard", Paths: domain.RuntimePaths{DataHome: root}}
	journal := &hardCleanupJournal{Schema: 1, Token: "0123456789abcdef0123456789abcdef", Phase: "recreate"}
	path := hardCleanupPath(yard)
	if err := saveHardCleanup(path, journal); err != nil {
		t.Fatal(err)
	}
	if err := pendingHardCleanup(yard); err == nil {
		t.Fatal("selected pending cleanup ignored")
	}
	neighbor := yard
	neighbor.IncusProject = "two"
	if err := pendingHardCleanup(neighbor); err != nil {
		t.Fatal("neighbor blocked", err)
	}
	recovered, err := readHardCleanup(path)
	if err != nil || recovered.Phase != "recreate" {
		t.Fatal(recovered, err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := readHardCleanup(path); err != nil {
		t.Fatalf("broader own checkpoint was not repaired: %v", err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("checkpoint mode = %v (%v)", info.Mode(), err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(path, path+".alias"); err != nil {
		t.Fatal(err)
	}
	if _, err := readHardCleanup(path); err == nil {
		t.Fatal("shared unsafe checkpoint accepted")
	}
}

type cleanupBasePlatformFixture struct {
	*initPlatformFixture
	baseReady bool
	baseErr   error
}

func (platform *cleanupBasePlatformFixture) ProvisionBase(context.Context) error {
	if platform.baseErr != nil {
		return platform.baseErr
	}
	platform.baseReady = true
	return nil
}

func TestCleanupBootstrapsBeforeRestoreAndPlansHooksAfterRetry(t *testing.T) {
	fixture := newFixture(t, withWorkingDir(""))
	platform := &cleanupBasePlatformFixture{initPlatformFixture: &initPlatformFixture{converged: map[ports.ReconcileStageID]bool{ports.ReconcileStageIncus: true}}}
	program := fixture.New(Options{InitPlatform: platform, Stdout: io.Discard, Stderr: io.Discard})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		called := false
		restore := func(context.Context) error {
			called = true
			if !platform.converged[ports.ReconcileStageInstance] || !platform.converged[ports.ReconcileStageMounts] || !platform.baseReady || platform.converged[ports.ReconcileStageProvision] || platform.projectHooks != 0 {
				t.Fatal("project restore needs the base guest before guarded power or normal init planning")
			}
			if attempt == 0 {
				return errors.New("restore interrupted")
			}
			return nil
		}
		err = program.recreateCleanupProjects(context.Background(), loaded, restore, io.Discard)
		if attempt == 0 && (err == nil || platform.projectHooks != 0 || !platform.baseReady || platform.converged[ports.ReconcileStageProvision]) {
			t.Fatal("failed restore must retain the base guest without reaching project hooks", err)
		}
		if attempt == 1 && err != nil {
			t.Fatal("fresh init retry", err)
		}
		if !called {
			t.Fatal("restore callback skipped")
		}
	}
	if platform.projectHooks != 1 {
		t.Fatal("ordinary hooks did not complete")
	}
}

func TestCleanupBaseProvisionFailureDefersRestoreAndCanRetry(t *testing.T) {
	fixture := newFixture(t, withWorkingDir(""))
	failed := errors.New("base provisioning interrupted")
	platform := &cleanupBasePlatformFixture{initPlatformFixture: newInitPlatformFixture(), baseErr: failed}
	platform.converged[ports.ReconcileStageProject] = true
	platform.converged[ports.ReconcileStageProvision] = false
	program := fixture.New(Options{InitPlatform: platform, Stdout: io.Discard, Stderr: io.Discard})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	restored := false
	restore := func(context.Context) error { restored = true; return nil }
	if err := program.recreateCleanupProjects(context.Background(), loaded, restore, io.Discard); !errors.Is(err, failed) || restored || platform.projectHooks != 0 {
		t.Fatalf("base failure reached project restoration: restored=%v hooks=%d err=%v", restored, platform.projectHooks, err)
	}
	platform.baseErr = nil
	if err := program.recreateCleanupProjects(context.Background(), loaded, restore, io.Discard); err != nil || !restored || platform.projectHooks != 1 {
		t.Fatalf("base retry did not finish: restored=%v hooks=%d err=%v", restored, platform.projectHooks, err)
	}
}

type cleanupFailureNative struct {
	*testkit.Incus
	failure string
	backup  bool
}

func (f *cleanupFailureNative) PrepareYardBackup(context.Context, string, string, string, string, string, map[string]string) (ports.YardCleanupBackup, error) {
	return ports.YardCleanupBackup{}, nil
}
func (f *cleanupFailureNative) CheckYardBackupSource(context.Context, ports.YardCleanupBackup) error {
	return nil
}
func (f *cleanupFailureNative) CopyYardBackup(context.Context, ports.YardCleanupBackup) error {
	if f.failure == "copy" {
		return errors.New("copy failed")
	}
	f.backup = true
	return nil
}
func (f *cleanupFailureNative) CheckYardBackup(context.Context, ports.YardCleanupBackup) error {
	if !f.backup {
		return errors.New("backup absent")
	}
	return nil
}
func (f *cleanupFailureNative) AttachYardBackup(context.Context, ports.YardCleanupBackup, string) error {
	if f.failure == "attach" {
		return errors.New("attach failed")
	}
	return nil
}
func (f *cleanupFailureNative) DetachYardBackup(context.Context, ports.YardCleanupBackup, string) error {
	return nil
}
func (f *cleanupFailureNative) ReleaseYardBackup(context.Context, ports.YardCleanupBackup) error {
	f.backup = false
	return nil
}
func (f *cleanupFailureNative) RestoreYardBinds(context.Context, ports.YardCleanupBackup, string) error {
	return nil
}

type cleanupFailureData struct{ ports.YardExecutor }

func (cleanupFailureData) Execute(context.Context, domain.Context, ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
	return ports.InstanceExecResult{ExitCode: 1, Stderr: []byte("external Git alternates")}, nil
}
func TestCleanupPredeleteFailuresKeepOriginalAndCheckpoint(t *testing.T) {
	for _, failure := range []string{"copy", "attach", "inspect"} {
		t.Run(failure, func(t *testing.T) {
			root := testkit.TempDir(t)
			yard := domain.Context{IncusProject: "selected", YardInstanceName: "yard", Paths: domain.RuntimePaths{DataHome: root}}
			native := &cleanupFailureNative{Incus: &testkit.Incus{Instances: map[string]ports.InstanceInfo{"selected/yard": {Name: "yard", Project: "selected", Status: "Running", Config: map[string]string{"volatile.uuid": "original"}}}}, failure: failure}
			platform := &initPlatformFixture{converged: map[ports.ReconcileStageID]bool{}}
			program := &CLI{options: Options{Incus: native, InitPlatform: platform, ProjectData: cleanupFailureData{}}}
			journal := &hardCleanupJournal{Schema: 1, Token: "0123456789abcdef0123456789abcdef", Phase: "backup", Native: ports.YardCleanupBackup{Project: "selected", Instance: "yard", OriginalUUID: "original"}}
			path := hardCleanupPath(yard)
			if err := saveHardCleanup(path, journal); err != nil {
				t.Fatal(err)
			}
			err := program.applyHardCleanup(context.Background(), config.Loaded{Context: yard}, journal, path, native, []byte("inspector"), io.Discard)
			if err == nil || platform.teardowns != 0 || native.Instances["selected/yard"].Config["volatile.uuid"] != "original" {
				t.Fatal("predelete failure lost original", err)
			}
			saved, err := readHardCleanup(path)
			if err != nil || saved.Phase != "backup" {
				t.Fatal("recovery checkpoint lost", err)
			}
			if failure != "copy" && !native.backup {
				t.Fatal("independent completed backup lost")
			}
		})
	}
}

// cleanup --hard discloses on its reset step, in the consequences its
// operation plan shows before it deletes the yard, that recreating the
// host's only yard can enable isolation, as yard init does on a new host.
func TestHardCleanupDisclosesConditionalIsolation(t *testing.T) {
	steps := hardCleanupSteps(domain.Context{IncusProject: "subyard", YardInstanceName: "yard"})
	if err := domain.ValidateOperationSteps(steps); err != nil {
		t.Fatal(err)
	}
	reset := slices.IndexFunc(steps, func(step domain.OperationStep) bool { return step.ID == "cleanup.hard.reset" })
	disclosed := func(text string) bool {
		return strings.Contains(text, "without a saved network policy or any Incus instance") && strings.Contains(text, "enable yard network isolation")
	}
	if reset >= 0 && !strings.Contains(steps[reset].Consequence, "until yard network isolation off lets it continue") {
		t.Fatalf("reset step = %q", steps[reset].Consequence)
	}
	if reset < 0 || !disclosed(steps[reset].Consequence) || !slices.ContainsFunc(domain.OperationStepConsequences(steps), disclosed) {
		t.Fatalf("steps = %+v", steps)
	}
}
