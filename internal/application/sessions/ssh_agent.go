package sessions

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/sshidentity"
)

// SSHAgentGrants keeps the temporary SSH signing grant of one yard.
type SSHAgentGrants interface {
	// ValidateKey checks a selected encrypted key without changing any state.
	ValidateKey(path string) error
	Status(context.Context) (domain.SSHAgentStatus, error)
	Lock(context.Context) error
	Unlock(ctx context.Context, key string, ttl time.Duration) (domain.SSHAgentStatus, error)
	// CaptureLock captures the present grant for a planned revocation.
	CaptureLock(context.Context) (CapturedGrant, error)
}

// CapturedGrant is the grant a plan showed. Revoke ends only that grant: one
// that replaced it makes the plan stale, and an ended one needs nothing.
type CapturedGrant struct {
	State, Binding string
	Revoke         func(context.Context) error
}

// SSHAgent changes the SSH-agent grant of one yard.
type SSHAgent struct {
	Yard   domain.Context
	Grants SSHAgentGrants
	Remote domain.RemotePolicy
	// Interactive reports a terminal that can ask for the key passphrase.
	Interactive func() bool
	Incus       func() (ports.IncusReader, ports.InstanceExecutor)
	// Orchestrator starts the operation once its preconditions hold.
	Orchestrator func() *application.Orchestrator
	// CheckOwner refuses an owner installation that changed since the command started.
	CheckOwner func() error
	AdmitWrite func(context.Context) (func(), error)
	// CaptureInputs captures the owner configuration inputs and returns their recheck.
	CaptureInputs func() (func(context.Context) error, error)
	// FileIdentity is the comparable identity of an owner-local file.
	FileIdentity func(path string, info os.FileInfo) (any, error)
	// EnvironmentScripts reads the guest environment setup.
	EnvironmentScripts func() ([][]byte, error)
}

// Unavailable is a precondition whose message already names its command.
type Unavailable string

func (unavailable Unavailable) Error() string { return string(unavailable) }

// GrantChange is one prepared change of a grant.
type GrantChange struct {
	service      SSHAgent
	verb, key    string
	ttl          time.Duration
	identity     any
	target       ports.InstanceInfo
	checkInputs  func(context.Context) error
	scripts      [][]byte
	orchestrator *application.Orchestrator
	plan         domain.OperationPlan
}

// PrepareLock prepares the revocation of the grant.
func (service SSHAgent) PrepareLock() *GrantChange {
	return &GrantChange{service: service, verb: "lock"}
}

// PrepareUnlock prepares a grant of the key at an absolute path. It captures
// the key, the yard and the owner inputs that Run checks again.
func (service SSHAgent) PrepareUnlock(ctx context.Context, key string, ttl time.Duration) (*GrantChange, error) {
	change := &GrantChange{service: service, verb: "unlock", key: key, ttl: ttl}
	if err := service.CheckOwner(); err != nil {
		return nil, err
	}
	if service.Interactive == nil || !service.Interactive() {
		return nil, Unavailable("ssh-agent unlock requires a terminal on the owner host for the key passphrase")
	}
	if err := service.Grants.ValidateKey(key); err != nil {
		return nil, err
	}
	info, err := os.Lstat(key)
	if err != nil {
		return nil, err
	}
	if change.identity, err = service.FileIdentity(key, info); err != nil {
		return nil, err
	}
	yard := service.Yard
	if sshidentity.Classify(yard.Paths.OperatorHome, yard.Paths.DataHome, yard.YardName) != sshidentity.Dedicated {
		return nil, Unavailable("yard SSH transport requires reconciliation; run yard init first")
	}
	incus, _ := service.Incus()
	change.target, err = incus.Instance(ctx, yard.IncusProject, yard.YardInstanceName)
	if err != nil || !strings.EqualFold(change.target.Status, "running") {
		return nil, Unavailable("SSH access requires a running yard; run yard start first")
	}
	if change.checkInputs, err = service.CaptureInputs(); err != nil {
		return nil, err
	}
	if change.scripts, err = service.EnvironmentScripts(); err != nil {
		return nil, Unavailable("SSH agent environment adapter is unavailable")
	}
	return change, nil
}

// Confirm plans the change and asks the operator for it.
func (change *GrantChange) Confirm(ctx context.Context, assumeYes bool) error {
	yard := change.service.Yard
	unlock := change.verb == "unlock"
	consequences := []string(nil)
	if unlock {
		consequences = []string{
			fmt.Sprintf("allow processes in yard %s to authenticate with the selected SSH key for %s", yard.YardName, change.ttl),
			"replace any existing temporary grant for this yard; the host's ordinary agent is unchanged",
			"configure the yard SSH environment and repair installed profile guest services",
			"expiry and lock stop new authentication, not already authenticated SSH connections",
		}
	}
	change.orchestrator = change.service.Orchestrator()
	plan, err := change.orchestrator.PrepareAction(yard, "ssh-agent "+change.verb, change.service.Remote,
		domain.ActionID("ssh-agent."+change.verb), domain.ActionDelta{Changed: true, Consequences: consequences})
	if err != nil {
		return err
	}
	plan.Steps = []domain.OperationStep{{ID: "ssh-agent.grant", Target: "yard " + yard.YardName + " owner SSH access", Observed: "existing native grant",
		Desired: "locked", Decision: domain.StepApply, Preconditions: []string{"native manager retains the per-yard grant lock"}, Verify: "native status reports no usable grant"}}
	if unlock {
		plan.Steps[0].Desired = "selected owner-local key available for " + change.ttl.String()
		plan.Steps[0].Preconditions = append(plan.Steps[0].Preconditions, "captured key identity, protected mode and running yard ownership are unchanged", "key passphrase is read on the owner terminal after confirmation")
		plan.Steps[0].Verify = "native grant active with bounded expiry and verified guest environment"
		plan.Steps[0].Consequence = consequences[0]
	}
	change.plan, err = change.orchestrator.Confirm(ctx, plan, assumeYes)
	return err
}

// Run applies the confirmed change and returns the verified grant of an unlock.
func (change *GrantChange) Run(ctx context.Context) (domain.SSHAgentStatus, error) {
	var status domain.SSHAgentStatus
	change.orchestrator.Runner = grantRunner{execute: func(ctx context.Context) error {
		if change.verb == "lock" {
			return change.lock(ctx)
		}
		var err error
		status, err = change.unlock(ctx)
		return err
	}}
	_, _, err := change.orchestrator.RunAdapter(ctx, change.plan, domain.AdapterRequest{Schema: domain.AdapterProtocolSchema,
		OperationID: change.plan.OperationID, Adapter: "ssh-agent", Action: change.verb}, nil)
	return status, err
}

func (change *GrantChange) lock(ctx context.Context) error {
	if err := change.service.Grants.Lock(ctx); err != nil {
		return err
	}
	current, err := change.service.Grants.Status(ctx)
	if err != nil {
		return err
	}
	if current.State != "locked" {
		return errors.New("SSH access revocation verification failed")
	}
	return nil
}

func (change *GrantChange) unlock(ctx context.Context) (domain.SSHAgentStatus, error) {
	service := change.service
	release, err := service.AdmitWrite(ctx)
	if err != nil {
		return domain.SSHAgentStatus{}, err
	}
	defer release()
	if err := change.checkInputs(ctx); err != nil {
		return domain.SSHAgentStatus{}, err
	}
	info, err := os.Lstat(change.key)
	if err != nil {
		return domain.SSHAgentStatus{}, fmt.Errorf("%w: selected owner-local key is unavailable", domain.ErrPlanStale)
	}
	identity, err := service.FileIdentity(change.key, info)
	if err != nil {
		return domain.SSHAgentStatus{}, err
	}
	if identity != change.identity {
		return domain.SSHAgentStatus{}, fmt.Errorf("%w: selected owner-local key identity changed", domain.ErrPlanStale)
	}
	incus, executor := service.Incus()
	current, err := incus.Instance(ctx, service.Yard.IncusProject, service.Yard.YardInstanceName)
	if err != nil {
		return domain.SSHAgentStatus{}, err
	}
	if appoperation.StateDigest(current) != appoperation.StateDigest(change.target) {
		return domain.SSHAgentStatus{}, fmt.Errorf("%w: SSH access yard state changed", domain.ErrPlanStale)
	}
	setupCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if err := ApplySSHAgentEnvironment(setupCtx, executor, service.Yard, change.scripts); err != nil {
		return domain.SSHAgentStatus{}, err
	}
	status, err := service.Grants.Unlock(ctx, change.key, change.ttl)
	if err == nil && (status.State != "unlocked" || status.ExpiresAt.IsZero()) {
		return status, errors.New("SSH access grant verification failed")
	}
	return status, err
}

// SSHAgentEnvironmentScripts reads the generic guest environment setup and
// the hook of every profile that declares one.
func SSHAgentEnvironmentScripts(repositoryRoot string, profiles []profile.Definition) ([][]byte, error) {
	setup, err := os.ReadFile(filepath.Join(repositoryRoot, "scripts", "ssh-agent-environment.sh"))
	if err != nil {
		return nil, errors.New("SSH agent environment adapter is unavailable")
	}
	result := [][]byte{setup}
	for _, definition := range profiles {
		if definition.GuestEnvironment == nil {
			continue
		}
		hook, err := definition.ReadExecutable(definition.GuestEnvironment.Handler)
		if err != nil {
			return nil, errors.New("profile guest environment adapter is unavailable")
		}
		result = append(result, hook)
	}
	return result, nil
}

// ApplySSHAgentEnvironment runs the setup scripts in the yard in order.
func ApplySSHAgentEnvironment(
	ctx context.Context,
	executor ports.InstanceExecutor,
	yard domain.Context,
	scripts [][]byte,
) error {
	for _, script := range scripts {
		result, err := executor.Exec(ctx, yard.IncusProject, yard.YardInstanceName, ports.InstanceExecRequest{
			Command: []string{"sh", "-eu", "-s", "--", "ensure", yard.DevUser}, Stdin: script,
		})
		if err != nil || result.ExitCode != 0 {
			return errors.New("could not configure the yard SSH-agent environment")
		}
	}
	return nil
}

type grantRunner struct{ execute func(context.Context) error }

func (runner grantRunner) Run(ctx context.Context, request domain.AdapterRequest, _ io.Reader) (domain.AdapterResult, string, error) {
	if request.Adapter != "ssh-agent" || request.Action != "unlock" && request.Action != "lock" {
		return domain.AdapterResult{}, "", errors.New("unsupported SSH-agent adapter action")
	}
	if err := runner.execute(ctx); err != nil {
		return domain.AdapterResult{}, "", err
	}
	return domain.AdapterResult{Schema: domain.AdapterProtocolSchema, OperationID: request.OperationID, Status: "ok"}, "", nil
}
