package cli

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/uninstall"
)

func TestFullTeardownRefusalDoesNotWaitForAuditOwner(t *testing.T) {
	for _, name := range []string{"active", "cancelled"} {
		t.Run(name, func(t *testing.T) {
			fixture := newFixture(t, withCheckoutConfig(), withAudit(), withWorkingDir(""))
			fixture.Write(filepath.Join(fixture.DataHome, "logs", "yard.log"), "")
			_, unlock, err := uninstall.OwnerLock(context.Background(), fixture.DataHome, nil)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if name == "cancelled" {
				cancel()
			}
			program := fixture.New(Options{Arguments: []string{"teardown", "--full", "--keep-data"}})
			done := make(chan int, 1)
			go func() { done <- program.Run(ctx) }()
			select {
			case code := <-done:
				unlock()
				if code != 2 {
					t.Fatalf("exit=%d", code)
				}
			case <-time.After(10 * time.Second):
				unlock()
				<-done
				t.Fatal("refusal waited for the owner barrier")
			}
		})
	}
}

func TestReadOnlyAuditRequiresValidImportArguments(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig(), withWorkingDir(""))
	program := fixture.New(Options{})
	definition, _ := program.manifest.Lookup("keys")
	args := strings.Fields("import FILE --consumer C --zone dev --label --dry-run")
	if program.auditQuery(&invocation{definition: definition, args: args}) {
		t.Fatal("an option value suppressed the audit of a credential import")
	}
	result := runGoldenShape(t, runShape{args: append([]string{"keys"}, args...)})
	if !strings.HasPrefix(result, "exit: 2\n") ||
		!strings.Contains(result, " -- keys import FILE --consumer C --zone dev --label --dry-run") {
		t.Fatalf("malformed import did not produce an audited usage refusal: %s", result)
	}
}

func TestReviewedUsageErrors(t *testing.T) {
	for _, invocation := range []string{
		"integration", "integration bogus", "integration enable", "profile", "profile bogus", "profile enable",
		"keys import", "keys import a b", "keys rollback", "keys revoke", "keys delete", "keys rotate",
		"keys resolve", "keys resolve x --bogus", "keys auto-sync bogus", "keys auto-sync status extra",
		"keys trust", "keys untrust", "keys move", "keys materialize --bogus", "keys history --bogus",
		"keys add x --kind --zone", "keys add x --file --kind",
	} {
		t.Run(invocation, func(t *testing.T) {
			result := runGoldenShape(t, runShape{args: strings.Fields(invocation)})
			if !strings.HasPrefix(result, "exit: 2\n") {
				t.Fatalf("expected usage exit 2, got %s", result)
			}
		})
	}
}

func TestIncusPlanningFailuresKeepOperationStatus(t *testing.T) {
	for _, invocation := range []string{"provision github", "clone https://example.invalid/repo.git"} {
		t.Run(invocation, func(t *testing.T) {
			args := strings.Fields(invocation)
			if result := runGoldenShape(t, runShape{args: args}); !strings.HasPrefix(result, "exit: 1\n") {
				t.Errorf("expected operation exit 1, got %s", result)
			}
			world := newGoldenWorld(t, "")
			if result := goldenRPCPlan(t, world, map[string]any{"command": args[0], "arguments": args[1:]}); !strings.HasPrefix(result, "plan_failed:") {
				t.Errorf("expected plan_failed, got %s", result)
			}
		})
	}
}

func TestCoreFamilyUsageRefusals(t *testing.T) {
	// Missing forms are listed only for an invocation that requires an operand.
	cases := []struct{ unknown, missing string }{
		{"access bogus", "access add"},
		{"_authorize --bogus", ""},
		{"check --bogus", ""},
		{"cleanup --bogus", ""},
		{"codex bogus", "codex"},
		{"config bogus", "config set"},
		{"migrate --bogus", ""},
		{"host bogus", "host add"},
		{"_info --bogus", ""},
		{"init --bogus", "init --profile"},
		{"integration bogus", "integration enable"},
		{"keys bogus", "keys import"},
		{"start --bogus", ""},
		{"list --bogus", ""},
		{"logs --bogus", "logs -n"},
		{"_migrate bogus", "_migrate"},
		{"network bogus", "network link"},
		{"profile bogus", "profile enable"},
		{"clone --bogus", "clone"},
		{"up --bogus", ""},
		{"_project-state bogus", "_project-state"},
		{"provision --bogus", ""},
		{"_release-transition --bogus", "_release-transition"},
		{"remote bogus", "remote add"},
		{"svc bogus", "svc"},
		{"rpc --bogus", "rpc"},
		{"security --bogus", ""},
		{"service bogus", "service"},
		{"shell --bogus", ""},
		{"space --bogus", ""},
		{"ssh-agent bogus", "ssh-agent unlock"},
		{"_state bogus", "_state project-id"},
		{"status --bogus", ""},
		{"teardown --bogus", ""},
		{"test-vms bogus", "test-vms revoke"},
		{"update --bogus", "update --version"},
		{"version --bogus", ""},
		{"_vm-start-policy --bogus", "_vm-start-policy"},
		{"rename --bogus", "rename"},
		{"yards --bogus", ""},
	}
	manifest := command.Shipped()
	covered := map[command.Family]bool{
		// usage forwards its operands to ccusage. Resource verbs are validated
		// by their owning handlers and covered by the synthetic resource tests.
		command.FamilyUsage: true, command.FamilyResourceVerb: true,
		// Help always prints top-level usage, including when given a topic.
		command.FamilyHelp: true,
	}
	for _, test := range cases {
		definition, ok := manifest.Lookup(strings.Fields(test.unknown)[0])
		if !ok {
			t.Fatalf("case has no definition: %s", test.unknown)
		}
		covered[definition.Family] = true
		for _, invocation := range []string{test.unknown, test.missing} {
			if invocation == "" {
				continue
			}
			t.Run(invocation, func(t *testing.T) {
				result := runGoldenShape(t, runShape{args: strings.Fields(invocation)})
				if !strings.HasPrefix(result, "exit: 2\n") {
					t.Fatalf("expected usage exit 2, got %s", result)
				}
			})
		}
	}
	for _, family := range command.Families() {
		if !covered[family] {
			t.Errorf("no usage case for %s", family)
		}
	}
}

func TestHelpTopicKeepsUnauditedUsage(t *testing.T) {
	result := runGoldenShape(t, runShape{args: []string{"help", "status"}})
	if !strings.HasPrefix(result, "exit: 0\n") || !strings.Contains(result, "Usage: yard [option]") ||
		!strings.HasSuffix(result, "--- effects\n--- audit\n") {
		t.Fatalf("help topic did not show unaudited usage: %s", result)
	}
}

func TestInvalidProjectNamesAreUsageErrors(t *testing.T) {
	for _, invocation := range []string{"clone https://example.invalid/repo.git ../x", "sync --name ../x"} {
		t.Run(invocation, func(t *testing.T) {
			args := strings.Fields(invocation)
			message := `invalid project name "../x"; choose a safe name with --name`
			if result := runGoldenShape(t, runShape{args: args}); !strings.HasPrefix(result, "exit: 2\n") ||
				!strings.Contains(result, "yard: prepare "+args[0]+": "+message+"\n") {
				t.Errorf("expected CLI usage refusal, got %s", result)
			}
			world := newGoldenWorld(t, "")
			if result := goldenRPCPlan(t, world, map[string]any{"command": args[0], "arguments": args[1:]}); result != "invalid_params: "+message {
				t.Errorf("expected RPC invalid_params, got %s", result)
			}
		})
	}
}
