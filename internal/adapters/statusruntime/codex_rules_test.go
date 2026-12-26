package statusruntime

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestCodexRulesProbe(t *testing.T) {
	for _, tc := range []struct {
		name, protected, local, state       string
		off, sudo, cliFailure, missingRules bool
		policyFailure, missingPolicy        bool
	}{
		{name: "prompt", protected: `{}`, local: `{}`, state: "rules-ok"},
		{name: "prompt keeps operator home prompts", protected: `{"decision":"prompt"}`, local: `{}`, state: "rules-ok"},
		{name: "off", protected: `{}`, local: `{}`, state: "rules-ok", off: true},
		{name: "off keeps operator home prompts", protected: `{"decision":"prompt"}`, local: `{}`, state: "rules-ok", off: true},
		{name: "sudo prompt", protected: `{}`, local: `{}`, state: "rules-ok", sudo: true},
		{name: "off sudo prompt", protected: `{}`, local: `{}`, state: "rules-ok", off: true, sudo: true},
		{name: "local gated", protected: `{}`, local: `{"decision":"prompt"}`, state: "incompatible"},
		{name: "off local gated", protected: `{}`, local: `{"decision":"prompt"}`, state: "incompatible", off: true},
		{name: "invalid JSON", protected: `{}`, local: `private diagnostic`, state: "incompatible"},
		{name: "oversized response", protected: `{}`, local: `{"extra":"` + strings.Repeat("x", 32768) + `"}`, state: "incompatible"},
		{name: "CLI failure", state: "incompatible", cliFailure: true},
		{name: "missing rules", state: "incompatible", missingRules: true},
		{name: "managed policy check failure", state: "incompatible", policyFailure: true},
		{name: "missing managed policy check", state: "missing", missingPolicy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := testkit.TempDir(t)
			write := func(name, content string, mode os.FileMode) {
				t.Helper()
				path := filepath.Join(home, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				testkit.WriteFile(t, path, []byte(content), mode)
			}
			if !tc.missingRules {
				write(".codex/rules/a.rules", "", 0o600)
				write(".codex/rules/b.rules", "", 0o600)
			}
			// A user PATH shadow must not satisfy the managed check.
			write("bin/codex-policy-check", "#!/bin/sh\nexit 0\n", 0o700)
			write("protected", tc.protected, 0o600)
			requirements := "check_for_update_on_startup = false\n"
			if !tc.off || tc.sudo {
				requirements += "[rules]\nprefix_rules = [\n"
			}
			if !tc.off {
				requirements += "  { pattern = [{ token = \"git\" }, { any_of = [\"commit\", \"push\"] }], decision = \"prompt\" },\n"
			}
			if tc.sudo {
				requirements += "  { pattern = [{ token = \"sudo\" }], decision = \"prompt\" },\n"
			}
			if !tc.off || tc.sudo {
				requirements += "]\n"
			}
			write("requirements.toml", requirements, 0o600)
			write("local", tc.local, 0o600)
			if !tc.missingPolicy {
				policyCheck := "#!/bin/sh\nexit 0\n"
				if tc.policyFailure {
					policyCheck = "#!/bin/sh\nprintf 'private policy diagnostic' >&2\nexit 2\n"
				}
				write("managed-check", policyCheck, 0o700)
			}
			script := `#!/bin/bash
set -eu
[[ "$PWD" = "$HOME" && "$1 $2" = 'execpolicy check' ]] || exit 1
shift 2
[[ "$1" = --rules && "$2" = "$CODEX_HOME/rules/a.rules" ]] || exit 1
[[ "$3" = --rules && "$4" = "$CODEX_HOME/rules/b.rules" && "$5" = -- ]] || exit 1
shift 5
printf '%s\n' "$*" >> "$HOME/calls"
case "$*" in
  'git commit'*|'git push'*) cat "$HOME/protected" ;;
  *) cat "$HOME/local" ;;
esac
`
			if tc.cliFailure {
				script = "#!/bin/sh\nprintf 'private diagnostic' >&2\nexit 2\n"
			}
			write("bin/codex", script, 0o700)
			runtime := Runtime{StatusContract: resource.StatusContract{Executor: statusExecutorFunc(func(ctx context.Context, _, _ string, req ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
				args := append([]string(nil), req.Command[1:]...)
				args[len(args)-1] = strings.ReplaceAll(args[len(args)-1], "/usr/local/bin/codex-policy-check", filepath.Join(home, "managed-check"))
				args[len(args)-1] = strings.ReplaceAll(args[len(args)-1], "/etc/codex/requirements.toml", filepath.Join(home, "requirements.toml"))
				command := exec.CommandContext(ctx, req.Command[0], args...)
				command.Env = []string{"HOME=" + home, "CODEX_HOME=" + home + "/.codex", "PATH=" + home + "/bin:/usr/bin:/bin"}
				output, err := command.CombinedOutput()
				if len(output) != 0 {
					t.Fatalf("probe leaked output: %q", output)
				}
				var exitErr *exec.ExitError
				if errors.As(err, &exitErr) {
					return ports.InstanceExecResult{ExitCode: exitErr.ExitCode()}, err
				}
				return ports.InstanceExecResult{}, err
			})}}
			got := runtime.codexRulesStatus(context.Background(), domain.Context{}, true)
			if got.State != tc.state || tc.state == "rules-ok" && (strings.Contains(got.Hint, "managed Git prompts off") != tc.off ||
				strings.Contains(got.Hint, "sudo prompt") != tc.sudo) {
				t.Fatalf("got %#v; want %s", got, tc.state)
			}
			if tc.state == "rules-ok" {
				calls, err := os.ReadFile(filepath.Join(home, "calls"))
				want := "git status\nsh dev-check.sh\n"
				if err != nil || string(calls) != want {
					t.Fatalf("matcher inputs = %q, err=%v", calls, err)
				}
			}
		})
	}
}

func TestCodexRulesStatusKeepsUnavailableChecksUnknown(t *testing.T) {
	yard := domain.Context{IncusProject: "project", YardInstanceName: "yard", DevUser: "developer", DevUID: 1234}
	for _, tc := range []struct {
		name, state string
		code        int
		err         error
	}{
		{"missing CLI", "missing", 127, errors.New("instance command exited with status 127")},
		{"timeout", "?", 124, errors.New("instance command exited with status 124")},
		{"killed", "?", 137, errors.New("instance command exited with status 137")},
		{"transport error", "?", 0, errors.New("private diagnostic")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			runtime := Runtime{StatusContract: resource.StatusContract{Environment: map[string]string{"CODING_TOOL_INTEGRATIONS": "codex claude opencode pi"}, Executor: statusExecutorFunc(func(ctx context.Context, project, instance string, req ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
				calls++
				_, bounded := ctx.Deadline()
				if project != "project" || instance != "yard" || !bounded || req.User != 1234 || req.Group != 1234 ||
					req.Environment["HOME"] != "/home/developer" || req.Environment["CODEX_HOME"] != "/home/developer/.codex" ||
					!slices.Equal(req.Command[:5], []string{"/usr/bin/timeout", "--kill-after=1", "8", "/bin/bash", "-c"}) {
					t.Fatal("probe target, identity or time bound changed")
				}
				return ports.InstanceExecResult{ExitCode: tc.code, Stderr: []byte("private diagnostic")}, tc.err
			})}}
			statuses := runtime.agentStatus(context.Background(), yard, true)
			if statuses[0].State != tc.state || strings.Contains(statuses[0].Hint, "private diagnostic") || calls != 1 {
				t.Fatalf("statuses = %#v, calls = %d", statuses, calls)
			}
			for _, status := range statuses[1:] {
				if status.State != "unverified" {
					t.Fatalf("unsupported approval check reported %#v", status)
				}
			}
			if got := runtime.codexRulesStatus(context.Background(), yard, false); got.State != "?" || calls != 1 {
				t.Fatalf("stopped yard probed: %#v, calls=%d", got, calls)
			}
		})
	}
}
