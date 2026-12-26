package cli

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/uninstall"
)

// removalHost is a one-yard host with one boot service that the removal of the
// yard deletes first. The first removal fails, as when Incus refuses a deletion.
type removalHost struct {
	*cleanupFailureNative
	*cleanupBasePlatformFixture
	ports.YardExecutor
	units, stateDir string
	keepsService    bool // the first removal fails before it deletes the service
}

func (host *removalHost) PrepareYardBackup(_ context.Context, project, instance, pool, volume, token string, _ map[string]string) (ports.YardCleanupBackup, error) {
	return ports.YardCleanupBackup{Project: project, Instance: instance, Pool: pool, Volume: volume, Token: token, OriginalUUID: "original", Native: []byte("{}")}, nil
}

func (*removalHost) Execute(context.Context, domain.Context, ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
	return ports.InstanceExecResult{Stdout: []byte(`{"projects":[]}`)}, nil
}

func (host *removalHost) create(uuid string) {
	markers := maps.Clone(lifecycleIncus().Instances["subyard/yard"].Config)
	markers["volatile.uuid"] = uuid
	host.Instances["subyard/yard"] = ports.InstanceInfo{Name: "yard", Project: "subyard", Status: "Running", Config: markers, LocalConfig: markers}
}

func (host *removalHost) Teardown(context.Context) error {
	host.teardowns++
	if host.teardowns > 1 || !host.keepsService {
		if err := os.Remove(filepath.Join(host.units, "boot.service")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if host.teardowns == 1 {
		return errors.New("Incus refused to delete the instance")
	}
	delete(host.Instances, "subyard/yard")
	clear(host.converged)
	return os.RemoveAll(host.stateDir)
}

func (host *removalHost) ApplyStage(ctx context.Context, stage ports.ReconcileStageID) error {
	if stage == ports.ReconcileStageInstance {
		host.create("replacement")
	}
	return host.initPlatformFixture.ApplyStage(ctx, stage)
}

// services reports the boot services as the product does: those that exist,
// and only while no other yard of this host needs them.
func (host *removalHost) services(_ config.Loaded, _ uninstall.RecoveryPlan, owners []string, _ int) ([]uninstall.RecoveryService, error) {
	service := uninstall.RecoveryService{Scope: "system", Units: []string{"boot.service"}}
	paths, err := filepath.Glob(filepath.Join(host.units, "*.service"))
	if err != nil || len(paths) == 0 || !slices.Contains(owners, "power") {
		return nil, err
	}
	for _, path := range paths {
		artifact, err := uninstall.CaptureArtifact(path)
		if err != nil {
			return nil, err
		}
		service.Artifacts = append(service.Artifacts, artifact)
	}
	return []uninstall.RecoveryService{service}, nil
}

// cleanup --hard finishes when it is repeated after a removal that failed with
// the boot service already gone. It refuses, and removes nothing, when a service
// nobody approved appears, or an approved one remains but is needed by another
// yard or cannot be read.
func TestHardCleanupFinishesAfterAFailedRemoval(t *testing.T) {
	for _, test := range []struct {
		name, refusal string
		keepsService  bool
		between       func(*testing.T, *removalHost)
	}{
		{name: "same host"},
		{name: "unapproved service", refusal: "new.service appeared", between: func(t *testing.T, host *removalHost) {
			testkit.WriteFile(t, filepath.Join(host.units, "new.service"), []byte("foreign\n"), 0o600)
		}},
		{name: "service needed by another yard", refusal: "boot.service remains, but this yard may no longer remove it", keepsService: true, between: func(_ *testing.T, host *removalHost) {
			host.Instances["peer/yard"] = ports.InstanceInfo{Name: "yard", Project: "peer", Config: map[string]string{"user.subyard.managed": "true"}}
		}},
		{name: "unreadable service", refusal: "permission denied", keepsService: true, between: func(t *testing.T, host *removalHost) {
			if os.Geteuid() == 0 {
				t.Skip("root reads every directory")
			}
			if err := os.Chmod(host.units, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(host.units, 0o700) })
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newFixture(t, withEnv("SRV_POOL=default", "SRV_VOLUME=yard-srv"))
			registry, err := os.ReadFile(filepath.Join(repositoryRoot(t), "config", "commands.registry"))
			if err != nil {
				t.Fatal(err)
			}
			fixture.Write("config/commands.registry", string(registry))
			fixture.Write("scripts/lib/yard-cleanup-hard.py", "# fixture\n")
			fixture.Write("data/keep", "")
			host := &removalHost{keepsService: test.keepsService, units: filepath.Dir(fixture.Write("units/boot.service", "unit\n")),
				cleanupFailureNative:       &cleanupFailureNative{Incus: &testkit.Incus{Instances: map[string]ports.InstanceInfo{"other/vm": {Name: "vm", Project: "other"}}}},
				cleanupBasePlatformFixture: &cleanupBasePlatformFixture{initPlatformFixture: newInitPlatformFixture()}}
			host.create("original")
			options := Options{Incus: host, InitPlatform: host, ProjectData: host, NetworkPolicy: allowTestNetworkPolicy(), ObserveCoreProducers: host.services}
			loaded, err := fixture.New(options).loadContext("default")
			if err != nil {
				t.Fatal(err)
			}
			host.stateDir = loaded.Context.Paths.StateDir
			if err := os.MkdirAll(host.stateDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if first := fixture.Run(options, "cleanup", "--hard", "--yes"); first.Code != 1 || !strings.Contains(first.Stderr, "rerun cleanup --hard for the same yard: Incus refused") {
				t.Fatalf("first run: %+v", first)
			}
			if test.between != nil {
				test.between(t, host)
			}
			second := fixture.Run(options, "cleanup", "--hard", "--yes")
			_, foreign := host.Instances["other/vm"]
			uuid := host.Instances["subyard/yard"].Config["volatile.uuid"]
			if test.refusal == "" {
				if second.Code != 0 || uuid != "replacement" || host.backup || !foreign {
					t.Fatalf("yard=%s foreign=%t: %+v", uuid, foreign, second)
				}
			} else if second.Code != 1 || !strings.Contains(second.Stderr, test.refusal) || host.teardowns != 1 || uuid != "original" || !host.backup {
				t.Fatalf("removals=%d yard=%s, want refusal %q: %+v", host.teardowns, uuid, test.refusal, second)
			}
		})
	}
}
