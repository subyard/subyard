package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/sessions"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestSSHAgentStatusDoesNotCreateState(t *testing.T) {
	fixture := newFixture(t)
	root := fixture.Root
	var out, stderr bytes.Buffer
	program := fixture.New(Options{Arguments: []string{"ssh-agent", "status", "--json"}, Stdout: &out, Stderr: &stderr})
	if code := program.Run(context.Background()); code != 0 || !strings.Contains(out.String(), `"state":"locked"`) {
		t.Fatalf("code=%d output=%s stderr=%s", code, &out, &stderr)
	}
	if _, err := os.Stat(filepath.Join(root, "data")); !os.IsNotExist(err) {
		t.Fatalf("status created data: %v", err)
	}
}

type sshAgentDispatchExecutor struct {
	requests []ports.InstanceExecRequest
	failAt   int
}

func (executor *sshAgentDispatchExecutor) Exec(
	_ context.Context, _, _ string, request ports.InstanceExecRequest,
) (ports.InstanceExecResult, error) {
	request.Command = append([]string(nil), request.Command...)
	request.Stdin = append([]byte(nil), request.Stdin...)
	executor.requests = append(executor.requests, request)
	if executor.failAt == len(executor.requests) {
		return ports.InstanceExecResult{ExitCode: 9}, nil
	}
	return ports.InstanceExecResult{}, nil
}

func TestSSHAgentEnvironmentIncludesDeselectedProfileHooksAndStopsOnFailure(t *testing.T) {
	fixture := newFixture(t)
	root := fixture.Root
	writeCLIFile(t, filepath.Join(root, "scripts", "ssh-agent-environment.sh"), "generic", 0o700)
	for _, item := range []struct{ name, body string }{
		{"selected", "selected hook"}, {"deselected", "deselected hook"},
	} {
		directory := filepath.Join(root, "config", "profiles", item.name)
		fixture.Write(filepath.Join(directory, "profile.json"), `{"schema_version":1,"guest_environment":{"handler":"guest.sh"}}`)
		fixture.Write(filepath.Join(directory, "guest.sh"), item.body, 0o700)
	}
	catalog, err := config.LoadCatalog(root)
	if err != nil {
		t.Fatal(err)
	}
	scripts, err := sessions.SSHAgentEnvironmentScripts(root, catalog.Profiles())
	if err != nil {
		t.Fatal(err)
	}
	if len(scripts) != 3 || string(scripts[0]) != "generic" || string(scripts[1]) != "deselected hook" || string(scripts[2]) != "selected hook" {
		t.Fatalf("dispatch order/payloads: %q", scripts)
	}
	yard := domain.Context{IncusProject: "subyard", YardInstanceName: "yard", DevUser: "dev"}
	executor := &sshAgentDispatchExecutor{}
	if err := sessions.ApplySSHAgentEnvironment(context.Background(), executor, yard, scripts); err != nil {
		t.Fatal(err)
	}
	if len(executor.requests) != 3 {
		t.Fatalf("executed %d setup scripts, want generic plus both profile hooks", len(executor.requests))
	}
	for _, request := range executor.requests {
		if strings.Join(request.Command, " ") != "sh -eu -s -- ensure dev" {
			t.Fatalf("unexpected guest setup command %q", request.Command)
		}
	}
	executor = &sshAgentDispatchExecutor{failAt: 2}
	if err := sessions.ApplySSHAgentEnvironment(context.Background(), executor, yard, scripts); err == nil || len(executor.requests) != 2 {
		t.Fatalf("failed hook was ignored or dispatch continued: requests=%d err=%v", len(executor.requests), err)
	}
	if err := os.Remove(filepath.Join(root, "config", "profiles", "deselected", "guest.sh")); err != nil {
		t.Fatal(err)
	}
	if _, err := sessions.SSHAgentEnvironmentScripts(root, catalog.Profiles()); err == nil {
		t.Fatal("missing snapshotted hook was accepted")
	}
}

func TestSSHAgentUnlockNeedsTerminalEvenWithConsent(t *testing.T) {
	fixture := newFixture(t)
	var out bytes.Buffer
	program := fixture.New(Options{Arguments: []string{"ssh-agent", "unlock", "--key", "absent", "--ttl", "2h", "--yes"}, Stderr: &out})
	program.operatorTerminal = func() bool { return false }
	if code := program.Run(context.Background()); code != 1 || !strings.Contains(out.String(), "requires a terminal") {
		t.Fatalf("code=%d err=%s", code, &out)
	}
}

func TestSSHAgentLockIsPromptFreeAndUnlockAssessesAccess(t *testing.T) {
	registry, err := application.NewCoreActionRegistry()
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		action domain.ActionID
		policy domain.ActionConfirmationPolicy
	}{
		{"ssh-agent.lock", domain.ActionConfirmationNever},
		{"ssh-agent.unlock", domain.ActionConfirmationPromptDefaultYes},
	} {
		assessment, err := registry.Assess(item.action, domain.ActionDelta{Changed: true, Consequences: []string{"change temporary key access"}})
		if err != nil {
			t.Fatal(err)
		}
		policy, _, err := registry.Resolve(assessment)
		if err != nil || policy != item.policy {
			t.Fatalf("%s: %s %v", item.action, policy, err)
		}
	}
}

func TestSSHAgentRejectsInvalidKeyBeforeGuestPreparation(t *testing.T) {
	fixture := newFixture(t)
	root := fixture.Root
	key := filepath.Join(root, "invalid-key")
	writeCLIFile(t, key, "invalid private key", 0600)
	var out bytes.Buffer
	program := fixture.New(Options{Arguments: []string{"ssh-agent", "unlock", "--key", key, "--ttl", "2h", "--yes"}, Stderr: &out})
	program.operatorTerminal = func() bool { return true }
	if code := program.Run(context.Background()); code != 1 || !strings.Contains(out.String(), "encrypted private key") {
		t.Fatalf("invalid key reached transport preparation: code=%d err=%s", code, &out)
	}
}

func TestSSHAgentRevocationRemainsAvailableDuringReleaseRecovery(t *testing.T) {
	fixture := newFixture(t)
	root, environment := fixture.Root, fixture.Environment
	runtimeRoot := testkit.TempDir(t)
	environment = append(environment, "YARD_RUNTIME_ROOT="+runtimeRoot, "V2_GATE_CAPTURE="+filepath.Join(root, "capture"))
	journal, _ := installUnfinishedV2MutationGateFixture(t, root, environment, runtimeRoot)
	before, err := os.ReadFile(journal)
	if err != nil {
		t.Fatal(err)
	}
	for _, verb := range []string{"status", "lock"} {
		var stderr bytes.Buffer
		program := fixture.New(Options{Arguments: []string{"ssh-agent", verb}, Environment: environment, Stderr: &stderr})
		if code := program.Run(context.Background()); code != 0 {
			t.Fatalf("%s: code=%d %s", verb, code, &stderr)
		}
	}
	after, err := os.ReadFile(journal)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("SSH agent inspection/revocation changed release journal")
	}
}
