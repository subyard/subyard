package teardown

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/sessions"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/uninstall"
	"github.com/Subyard/Subyard/internal/yardnetwork"
	"github.com/Subyard/Subyard/internal/yardnetwork/yardnetworktest"
)

type lockedGrants struct{ sessions.SSHAgentGrants }

func (lockedGrants) Status(context.Context) (domain.SSHAgentStatus, error) {
	return domain.SSHAgentStatus{State: "locked"}, nil
}

func (lockedGrants) CaptureLock(context.Context) (*ports.CapturedGrant, error) {
	return &ports.CapturedGrant{State: "locked", Revoke: func(context.Context) error { return nil }}, nil
}

type unknownProducer struct{}

func (unknownProducer) ProducerEvidence(context.Context, string) (uninstall.ProducerEvidence, error) {
	return uninstall.ProducerEvidence{}, os.ErrNotExist
}

func (unknownProducer) VerifyLegacySource(context.Context, string) error { return os.ErrNotExist }

type clock struct{}

func (clock) Now() time.Time                             { return time.Now() }
func (clock) After(delay time.Duration) <-chan time.Time { return time.After(delay) }

// newTestService removes registered yards below root on a host without a
// network policy.
func newTestService(t *testing.T) (*Service, *yardnetwork.Service) {
	t.Helper()
	policy := &yardnetwork.Service{Host: yardnetworktest.NewHost(yardnetwork.Snapshot{}), Lock: &yardnetworktest.Lock{}}
	return &Service{
		RepositoryRoot: testkit.TempDir(t), Environment: map[string]string{}, Incus: &testkit.Incus{Instances: map[string]ports.InstanceInfo{}},
		Grants:  func(domain.Context) sessions.SSHAgentGrants { return lockedGrants{} },
		Network: func([]domain.Context) *yardnetwork.Service { return policy },
		CommandContext: func(loaded config.Loaded) map[string]string {
			values := map[string]string{"SUBYARD_STATE_DIR": loaded.Context.Paths.StateDir}
			for _, name := range []string{"DEV_USER", "DEV_UID", "ENVIRONMENT_PROFILES"} {
				values[name] = loaded.Environment[name]
			}
			return values
		},
		Peers:       func(loaded config.Loaded) ([]domain.Context, error) { return []domain.Context{loaded.Context}, nil },
		CheckTarget: func(context.Context, config.Loaded, bool) error { return nil },
		InstalledOwner: func(context.Context, config.Loaded) domain.YardOwner {
			return domain.YardOwner{User: "dev", UID: 1000}
		},
		ObserveProducers: func(config.Loaded, uninstall.RecoveryPlan, []string, int) ([]uninstall.RecoveryService, error) {
			return nil, nil
		},
		Provenance: unknownProducer{}, SudoPreauthorized: func() bool { return false },
		Diagnostics: func(io.Writer, string) {}, RetirePending: func(config.Loaded) error { return nil },
	}, policy
}

func testYard(t *testing.T, service *Service, name string) config.Loaded {
	t.Helper()
	root := service.RepositoryRoot
	paths := domain.RuntimePaths{RepositoryRoot: root, ConfigDir: filepath.Join(root, "config"), OperatorHome: filepath.Join(root, "home"), DataHome: filepath.Join(root, "data"),
		ConfigHome: filepath.Join(root, "state"), StateDir: filepath.Join(root, "data", "state-"+name)}
	if err := os.MkdirAll(paths.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	return config.Loaded{Environment: map[string]string{}, Context: domain.Context{YardName: name, AccessKind: domain.AccessLocal,
		IncusProject: "subyard-" + name, YardInstanceName: "yard-" + name, IncusBridge: "incusbr0", Paths: paths}}
}

func confirmed(t *testing.T, orchestrator *application.Orchestrator, id string) domain.OperationPlan {
	t.Helper()
	plan, err := orchestrator.Confirm(t.Context(), domain.OperationPlan{OperationID: id, Command: "teardown",
		Effect: domain.CommandMutate, Confirmation: domain.ConfirmationPromptDefaultYes}, true)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}
