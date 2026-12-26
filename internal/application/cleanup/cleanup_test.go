package cleanup

import (
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
)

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
		service := &Service{Guest: cleanupExecResultFixture{result: ports.InstanceExecResult{ExitCode: 1, Stderr: []byte(stderr)}}.Execute}
		_, err := service.cleanupGuest(context.Background(), config.Loaded{}, "mount backup", ports.InstanceExecRequest{})
		if err == nil || !strings.Contains(err.Error(), "cleanup guest mount backup:") || !strings.Contains(err.Error(), "status 1") || !strings.Contains(err.Error(), strings.TrimSpace(stderr)) {
			t.Fatalf("guest failure lost context: %v", err)
		}
	}
	transport := errors.New("transport unavailable")
	service := &Service{Guest: cleanupExecResultFixture{err: transport}.Execute}
	if _, err := service.cleanupGuest(context.Background(), config.Loaded{}, "mount backup", ports.InstanceExecRequest{}); !errors.Is(err, transport) {
		t.Fatalf("guest failure lost transport cause: %v", err)
	}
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
	journal := &Journal{Schema: 1, Token: "0123456789abcdef0123456789abcdef", Phase: "recreate"}
	path := JournalPath(yard)
	if err := SaveJournal(path, journal); err != nil {
		t.Fatal(err)
	}
	if err := CheckPending(yard); err == nil {
		t.Fatal("selected pending cleanup ignored")
	}
	neighbor := yard
	neighbor.IncusProject = "two"
	if err := CheckPending(neighbor); err != nil {
		t.Fatal("neighbor blocked", err)
	}
	recovered, err := ReadJournal(path)
	if err != nil || recovered.Phase != "recreate" {
		t.Fatal(recovered, err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadJournal(path); err != nil {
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
	if _, err := ReadJournal(path); err == nil {
		t.Fatal("shared unsafe checkpoint accepted")
	}
}

func TestRetirementReaderRefusesAFIFO(t *testing.T) {
	yard := domain.Context{IncusProject: "one", YardInstanceName: "yard", Paths: domain.RuntimePaths{DataHome: testkit.TempDir(t)}}
	path := RetirementPath(yard)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { _, err := ReadRetirement(yard); result <- err }()
	select {
	case err := <-result:
		if err == nil || err.Error() != "unsafe hard cleanup retirement receipt" {
			t.Fatalf("FIFO receipt: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("reading a FIFO receipt waits for a writer")
	}
}

// cleanup --hard discloses on its reset step, in the consequences its
// operation plan shows before it deletes the yard, that recreating the
// host's only yard can enable isolation, as yard init does on a new host.
func TestHardCleanupDisclosesConditionalIsolation(t *testing.T) {
	steps := hardSteps(domain.Context{IncusProject: "subyard", YardInstanceName: "yard"})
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

func TestHardCleanupRequiresTheInstancesOwnNameMarker(t *testing.T) {
	const otherID = "2d9f1a6b-7a2e-4c68-8e6f-1b3c4d5e6f70"
	yard := domain.Context{YardName: "work", IncusBridge: "subyard-br"}
	own := map[string]string{"user.subyard.managed": "true", "user.subyard.name": "work", "user.subyard.bridge": "subyard-br"}
	instance := ports.InstanceInfo{Config: maps.Clone(own), LocalConfig: maps.Clone(own)}
	if err := ownsInstance(yard, "", instance); err != nil {
		t.Fatal(err)
	}
	// The name marker only inherited from a profile is not ownership.
	delete(instance.LocalConfig, "user.subyard.name")
	if err := ownsInstance(yard, "", instance); err == nil {
		t.Fatal("an inherited name marker passed the hard cleanup guard")
	}
	instance.LocalConfig["user.subyard.name"] = "work"
	instance.Config[domain.YardIDKey], instance.LocalConfig[domain.YardIDKey] = otherID, otherID
	if err := ownsInstance(yard, "1c8e0f5a-6f1d-4b57-9d5e-0a2b3c4d5e6f", instance); err == nil {
		t.Fatal("another yard ID passed the hard cleanup guard")
	}
	if err := ownsInstance(yard, otherID, instance); err != nil {
		t.Fatal(err)
	}
}

func TestCleanupUsesOnlySelectedExplicitDisposableSubset(t *testing.T) {
	root := testkit.TempDir(t)
	for _, name := range []string{"selected", "other"} {
		directory := filepath.Join(root, "config", "profiles", name)
		if err := os.MkdirAll(directory, 0700); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, filepath.Join(directory, "profile.conf"), []byte("CACHES=/srv/cache/runtime\nCLEANUP_CACHES=/srv/cache/"+name+"\n"), 0644)
	}
	service := &Service{Setup: &setup.Service{RepositoryRoot: root}}
	loaded := config.Loaded{Context: domain.Context{DevUser: "dev"}, Environment: map[string]string{"ENVIRONMENT_PROFILES": "selected"}}
	paths, err := service.declaredPaths(loaded)
	if err != nil || !slices.Equal(paths, []string{"/srv/cache/selected"}) {
		t.Fatal(paths, err)
	}
	loaded.Environment["ENVIRONMENT_PROFILES"] = ""
	paths, err = service.declaredPaths(loaded)
	if err != nil || len(paths) != 0 {
		t.Fatal(paths, err)
	}
}
