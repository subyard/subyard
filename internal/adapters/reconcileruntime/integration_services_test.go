package reconcileruntime

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/shellquote"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestIntegrationServiceConflictDiagnostics(t *testing.T) {
	incus := &testkit.Incus{ExecSteps: []testkit.IncusExecStep{{Result: ports.InstanceExecResult{
		ExitCode: 1,
		Stdout:   []byte("synthetic-private-stdout"),
		Stderr:   []byte("synthetic-private-stderr\nsubyard-integration-conflict:ccusage\n" + bubblewrapRefusalPrefix + "synthetic-private-finding\n" + bubblewrapRefusalPrefix + "second synthetic-private-finding\n"),
	}, Err: errors.New("guest command exited with status 1: synthetic-private-cause")}}}
	runtime := Runtime{Executor: incus, Yard: domain.Context{YardName: "example"}}
	fingerprint, changed, err := runtime.integrationServices(context.Background(), "observe")
	if err == nil || changed || fingerprint != "" {
		t.Fatalf("conflict did not fail closed: fingerprint=%q changed=%v error=%v", fingerprint, changed, err)
	}
	var diagnostic integrationOwnershipError
	if !errors.As(err, &diagnostic) {
		t.Fatalf("known native conflict lost its public diagnostic: %v", err)
	}
	message, retry := diagnostic.ActivationDiagnostic()
	if want := "run " + shellquote.Command([]string{"yard", "-Y", "example", "integration", "status"}); retry != want {
		t.Fatalf("unsafe conflict retry: %q", retry)
	}
	for _, want := range []string{"ALLOWS_CODING_TOOLS=false", "/usr/local/bin/ccusage", "/var/lib/subyard/ccusage-ownership", "utility preserved"} {
		if !strings.Contains(message, want) {
			t.Fatalf("diagnostic omitted %q: %s", want, message)
		}
	}
	if len(message) > 512 || strings.ContainsAny(message+retry, "\r\n") {
		t.Fatalf("release diagnostic is not bounded/control-free: %q / %q", message, retry)
	}
	if message = err.Error(); strings.Contains(message, "synthetic-private") || strings.Contains(message, "--yes") {
		t.Fatalf("diagnostic exposed raw output or bypassed confirmation: %s", message)
	}
	if strings.Count(message, bubblewrapRefusalText) != 1 {
		t.Fatalf("independent Bubblewrap refusal was lost or repeated: %s", message)
	}
}

func TestIntegrationServiceUnknownErrorsStaySanitized(t *testing.T) {
	for _, stderr := range []string{
		"synthetic-private-stderr",
		"subyard-integration-conflict:unknown",
		"prefix subyard-integration-conflict:ccusage",
		"subyard-integration-conflict:ccusage synthetic-private-stderr",
	} {
		incus := &testkit.Incus{ExecSteps: []testkit.IncusExecStep{{
			Result: ports.InstanceExecResult{ExitCode: 1, Stderr: []byte(stderr)},
			Err:    errors.New("synthetic-private-transport-error"),
		}}}
		runtime := Runtime{Executor: incus}
		_, _, err := runtime.integrationServices(context.Background(), "observe")
		if err == nil || err.Error() != "integration service or utility ownership is unknown or changed" {
			t.Fatalf("unknown failure was not sanitized: %v", err)
		}
		var diagnostic interface{ ActivationDiagnostic() (string, string) }
		if errors.As(err, &diagnostic) {
			t.Fatal("unknown native output was promoted to a public diagnostic")
		}
	}
}

func TestBubblewrapPolicyRefusalDiagnosticIsBounded(t *testing.T) {
	retry := "run 'yard' '-Y' 'example' 'integration' 'status'"
	message, got := bubblewrapPolicyRefusal{line: bubblewrapRefusalText, yard: "example", retry: retry}.ActivationDiagnostic()
	if got != retry || message != "yard example: "+bubblewrapRefusalText {
		t.Fatalf("unexpected diagnostic: %q / %q", message, got)
	}
	if message, _ := (bubblewrapPolicyRefusal{line: bubblewrapRefusalText, yard: strings.Repeat("y", 64), retry: retry}).ActivationDiagnostic(); message != "" {
		t.Fatalf("invalid yard name was rendered: %q", message)
	}
}

// The host recognizes every refusal by the prefix the policy program prints.
func TestBubblewrapRefusalPrefixMatchesThePolicyProgram(t *testing.T) {
	if !strings.Contains(bubblewrapPolicy, "printf '"+bubblewrapRefusalPrefix+"%s.") {
		t.Fatal("policy program refusal format changed")
	}
}

func TestBubblewrapPolicyRunsInPrivateMountNamespace(t *testing.T) {
	policy := bubblewrapPolicy
	t.Cleanup(func() { bubblewrapPolicy = policy })
	// The policy installs its own text as the boot loader, so it must arrive unchanged.
	bubblewrapPolicy = `printf '%s\n' "$FIXTURE_NAMESPACE" "$*"; printf '%s' "$BASH_EXECUTION_STRING"; exit 7`
	incus := &testkit.Incus{ExecSteps: []testkit.IncusExecStep{{}}}
	runtime := Runtime{Executor: incus, Yard: domain.Context{DevUser: "dev", YardKind: domain.YardContainer}}
	if _, _, err := runtime.integrationServices(context.Background(), "observe"); err != nil {
		t.Fatal(err)
	}
	bin := testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(bin, "unshare"), []byte("#!/bin/sh\n"+
		"[ \"$1 $2 $3\" = '--mount --propagation private' ] || exit 90\nshift 3\nFIXTURE_NAMESPACE=private exec \"$@\"\n"), 0755)
	argv := incus.ExecCalls[0].Request.Command
	command := exec.Command(argv[0], argv[1:]...)
	command.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "FIXTURE_NAMESPACE=shared")
	output, err := command.Output()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("policy failure was not returned: %v", err)
	}
	if want := "changed=0\nprivate\nobserve on dev 0 container 0\n" + bubblewrapPolicy; string(output) != want {
		t.Fatalf("policy ran as %q, want %q", output, want)
	}
}
