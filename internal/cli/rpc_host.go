package cli

import (
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"

	"github.com/Subyard/Subyard/internal/adapters/hostruntime"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/operatoraccess"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/rpc"
)

// hostCheckResult is the host preflight as data. It needs no yard and no
// configuration, so it answers before the first init.
type hostCheckResult struct {
	SchemaVersion int                  `json:"schemaVersion"`
	Findings      []domain.HostFinding `json:"findings"`
	Root          rootAccess           `json:"root"`
}

// rootAccess says whether this session can run root steps: ready or unavailable.
type rootAccess struct {
	Authorization string `json:"authorization"`
	Reason        string `json:"reason,omitempty"`
}

func (handler *rpcHandler) hostCheck(ctx context.Context) (hostCheckResult, error) {
	if err := handler.requireQueryOwner(); err != nil {
		return hostCheckResult{}, err
	}
	yard := handler.loaded.Context
	if handler.ownerServicesOnly {
		yard = domain.Context{} // The session's yard only locates the owner.
	}
	findings, err := handler.cli.hostCheck(yard, nil, handler.loaded.Environment).Report(ctx)
	if err != nil {
		return hostCheckResult{}, err
	}
	return hostCheckResult{SchemaVersion: 1, Findings: findings, Root: handler.cli.rootAccess(ctx)}, nil
}

func (cli *CLI) rootAccess(ctx context.Context) rootAccess {
	if os.Geteuid() == 0 {
		return rootAccess{Authorization: "ready"}
	}
	if _, err := exec.LookPath("sudo"); err != nil {
		return rootAccess{Authorization: "unavailable", Reason: "no-sudo"}
	}
	if cli.sudoAvailableWithoutPrompt(ctx) {
		return rootAccess{Authorization: "ready"}
	}
	return rootAccess{Authorization: "unavailable", Reason: "no-helper"}
}

// releaseReplaced reports that the active release is not the one this engine
// runs from. A development engine belongs to no release.
func (cli *CLI) releaseReplaced() bool {
	root := filepath.Clean(cli.options.RepositoryRoot)
	releases := filepath.Dir(root)
	if filepath.Base(releases) != "releases" {
		return false
	}
	active, err := os.Readlink(filepath.Join(filepath.Dir(releases), "current"))
	return err == nil && filepath.Base(active) != filepath.Base(root)
}

// requireActiveRelease refuses the changes of a session that outlived its
// release. Its queries stay available.
func (handler *rpcHandler) requireActiveRelease() error {
	if handler.cli.releaseReplaced() {
		return &rpc.Error{Code: rpc.CodeOwnerContextChanged, Message: "another Subyard release is active; reconnect before changing anything"}
	}
	return nil
}

// followUp is something the host or the session still needs after an operation.
type followUp struct {
	Code string `json:"code"`
	Text string `json:"text"`
}

func (cli *CLI) withFollowUps(result domain.AdapterResult) domain.AdapterResult {
	var needed []followUp
	switch reminder := cli.native().HostRebootReminder(); reminder {
	case hostruntime.NetworkManagerRebootReminder, hostruntime.NetworkManagerUnreadReminder:
		needed = append(needed, followUp{"host-reboot-required", reminder})
	}
	if incusLoginPending() {
		needed = append(needed, followUp{"new-login-required", newLoginText})
	}
	if cli.releaseReplaced() {
		needed = append(needed, followUp{"reconnect-required", "another Subyard release is active; this session still runs the previous one"})
	}
	if len(needed) == 0 {
		return result
	}
	output := map[string]any{"followUps": needed}
	maps.Copy(output, result.Output)
	result.Output = output
	return result
}

// incusLoginPending is replaced by tests.
var incusLoginPending = operatoraccess.IncusLoginPending

const newLoginText = "this account received access to Incus, but its current login does not have it yet: log in again, or open a new connection to a remote host"

// newLoginRefusals is the typed refusal of an Incus access that starts with
// the next login. A denied access with another cause keeps its own text.
func newLoginRefusals(accessDenied bool) []rpc.Refusal {
	if !accessDenied || !incusLoginPending() {
		return nil
	}
	return []rpc.Refusal{{Source: rpc.RefusalSourceHost, Code: "incus-access-new-login", Text: newLoginText}}
}

func hostRefusals(err error) []rpc.Refusal {
	return newLoginRefusals(errors.Is(err, domain.ErrIncusAccessDenied))
}

func gateHostRefusals(blockers []releasetransition.Blocker) []rpc.Refusal {
	return newLoginRefusals(slices.ContainsFunc(blockers, func(blocker releasetransition.Blocker) bool {
		return blocker.Retry == domain.IncusAccessNextStep
	}))
}

// withHostRefusals types an error that a handler returned without a code.
func withHostRefusals(ctx context.Context, err error) error {
	var fault *rpc.Error
	if errors.As(err, &fault) {
		return err
	}
	refusals := hostRefusals(err)
	if len(refusals) == 0 {
		return err
	}
	fault = rpc.FaultOf(ctx, err)
	return rpc.RefusalError(fault.Code, fault.Message, rpc.ErrorData{Refusals: refusals})
}
