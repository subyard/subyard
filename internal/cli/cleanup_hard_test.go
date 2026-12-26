package cli

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/application/cleanup"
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

type cleanupDataFixture struct{ ports.YardExecutor }

func (f *cleanupDataFixture) Execute(context.Context, domain.Context, ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
	return ports.InstanceExecResult{}, nil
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
		err = program.cleanup().RecreateProjects(context.Background(), loaded, restore, io.Discard)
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
	if err := program.cleanup().RecreateProjects(context.Background(), loaded, restore, io.Discard); !errors.Is(err, failed) || restored || platform.projectHooks != 0 {
		t.Fatalf("base failure reached project restoration: restored=%v hooks=%d err=%v", restored, platform.projectHooks, err)
	}
	platform.baseErr = nil
	if err := program.cleanup().RecreateProjects(context.Background(), loaded, restore, io.Discard); err != nil || !restored || platform.projectHooks != 1 {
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
			journal := &cleanup.Journal{Schema: 1, Token: "0123456789abcdef0123456789abcdef", Phase: "backup", Native: ports.YardCleanupBackup{Project: "selected", Instance: "yard", OriginalUUID: "original"}}
			path := cleanup.JournalPath(yard)
			if err := cleanup.SaveJournal(path, journal); err != nil {
				t.Fatal(err)
			}
			err := program.cleanup().ApplyHard(context.Background(), config.Loaded{Context: yard}, journal, path, native, []byte("inspector"), io.Discard)
			if err == nil || platform.teardowns != 0 || native.Instances["selected/yard"].Config["volatile.uuid"] != "original" {
				t.Fatal("predelete failure lost original", err)
			}
			saved, err := cleanup.ReadJournal(path)
			if err != nil || saved.Phase != "backup" {
				t.Fatal("recovery checkpoint lost", err)
			}
			if failure != "copy" && !native.backup {
				t.Fatal("independent completed backup lost")
			}
		})
	}
}
