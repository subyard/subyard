package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/shellquote"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestInfrastructureServiceOperationBinding(t *testing.T) {
	refused := map[string]struct{ payload, want string }{
		"malformed":   {`{"schema_version":1,"binding":"unsafe"}`, "invalid service operation binding"},
		"not hex":     {fmt.Sprintf(`{"schema_version":1,"binding":%q}`, strings.Repeat("z", 64)), "invalid service operation binding"},
		"unsafe fact": {fmt.Sprintf(`{"schema_version":1,"binding":%q,"facts":["escape \u001b[2J"]}`, strings.Repeat("a", 64)), "unsafe service operation fact"},
		"unavailable": {"", "service operation binding unavailable"},
	}
	for _, kind := range []string{"same", "changed", "source", "malformed", "not hex", "unsafe fact", "unavailable", "stopped"} {
		t.Run(kind, func(t *testing.T) {
			fixture := newFixture(t, withWorkingDir(""), withCommands("config/profiles/synthetic-service/binding.sh"))
			root := fixture.Root
			incus := lifecycleIncus()
			instance := incus.Instances["subyard/yard"]
			instance.Status = "Running"
			if kind == "stopped" {
				instance.Status = "Stopped"
			}
			incus.Instances["subyard/yard"] = instance
			program := fixture.New(Options{Incus: incus})
			selection := infrastructureFixture(t, program, incus, "fixture-service")
			payload := filepath.Join(root, "binding.json")
			handler := fixture.Exec().Path("config/profiles/synthetic-service/binding.sh")
			valid := fmt.Sprintf(`{"schema_version":1,"binding":%q,"facts":["synthetic-allocation generation=3 epoch=4"]}`, strings.Repeat("a", 64))
			fixture.Write(payload, valid, 0o600)
			fixture.Exec().On(testkit.Match{Tool: "config/profiles/synthetic-service/binding.sh", Args: []string{"--project", "subyard", "--instance", "yard"}}, testkit.Reply{Script: "IFS= read -r value < " + shellquote.Word(payload) + " || :\n[ -n \"$value\" ] || return 1\nprintf '%s' \"$value\""}).
				On(testkit.Match{Tool: "config/profiles/synthetic-service/binding.sh", Args: []string{"--project", "subyard", "--instance", "yard", "--apply-binding", strings.Repeat("a", 64)}}, testkit.Reply{})
			selection.Definition.InfrastructureService.BindingHandler = "binding.sh"
			applied := 0
			prepared := &preparedCommand{CLI: admitPreparedFixture(program), steps: func() []domain.OperationStep { return nil }, execute: func(context.Context, *application.Orchestrator, io.Writer) (domain.AdapterResult, error) {
				applied++
				return domain.AdapterResult{Status: "ok"}, nil
			}}
			refusal, isRefused := refused[kind]
			if isRefused {
				fixture.Write(payload, refusal.payload, 0o600)
			}
			err := prepared.bindServiceOperation(context.Background(), selection)
			if isRefused {
				if err == nil || err.Error() != refusal.want {
					t.Fatalf("binding refusal = %v, want %q", err, refusal.want)
				}
				fixture.Exec().AssertCalls(testkit.Call{Tool: "config/profiles/synthetic-service/binding.sh", Args: []string{"--project", "subyard", "--instance", "yard"}})
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if kind == "changed" {
				fixture.Write(payload, strings.ReplaceAll(valid, strings.Repeat("a", 64), strings.Repeat("b", 64)), 0o600)
			}
			if kind == "source" {
				file, err := os.OpenFile(handler, os.O_APPEND|os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				_, _ = file.WriteString("# changed source\n")
				_ = file.Close()
			}
			_, err = prepared.execute(context.Background(), nil, io.Discard)
			if kind == "changed" || kind == "source" {
				if !errors.Is(err, domain.ErrPlanStale) || applied != 0 {
					t.Fatalf("changed scope applied: %v effects=%d", err, applied)
				}
			} else if err != nil || applied != 1 {
				t.Fatalf("exact scope failed: %v effects=%d", err, applied)
			}
			expected := []testkit.Call{}
			if kind != "stopped" {
				observe := testkit.Call{Tool: "config/profiles/synthetic-service/binding.sh", Args: []string{"--project", "subyard", "--instance", "yard"}}
				expected = append(expected, observe, observe)
				if kind == "same" {
					expected = append(expected, testkit.Call{Tool: "config/profiles/synthetic-service/binding.sh", Args: []string{"--project", "subyard", "--instance", "yard", "--apply-binding", strings.Repeat("a", 64)}})
				}
			}
			fixture.Exec().AssertCalls(expected...)
		})
	}
}
