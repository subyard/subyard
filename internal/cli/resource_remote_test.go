package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/shellquote"
	"github.com/Subyard/Subyard/internal/uninstall"
)

// testOwnerRoot makes this test executable run as the yard command of an owner
// whose engine is in that directory.
const testOwnerRoot = "SUBYARD_TEST_OWNER_ROOT"

// remoteOwnerFixture adds the yard "remote", whose owner is this fixture's own
// default yard: a fake ssh runs the remote command line with the real engine.
// The log has one line for each command the owner received.
func remoteOwnerFixture(t *testing.T, fixture *cliFixture) (environment []string, log string) {
	t.Helper()
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards/remote/config.env"),
		"ACCESS_KIND=remote\nOWNER_ENDPOINT=owner.example\nOWNER_YARD_NAME=default\nSSH_PORT=4444\n", 0o600)
	bin := filepath.Join(fixture.Root, "owner-bin")
	log = filepath.Join(fixture.Root, "owner-commands.log")
	// SSH passes none of the controller's environment.
	owner := []string{"env", "-i", "PATH=" + os.Getenv("PATH"), uninstall.OwnerLockRootEnvironment + "=" + os.Getenv(uninstall.OwnerLockRootEnvironment)}
	owner = append(append(owner, fixture.Environment...), testOwnerRoot+"="+fixture.Root, os.Args[0])
	fixture.Write("owner-bin/yard", "#!/bin/sh\nprintf '%s\\n' \"$*\" >>"+shellquote.Word(log)+"\nexec "+shellquote.Command(owner)+" \"$@\"\n", 0o700)
	// The last argument is the quoted line for the owner's login shell.
	fixture.Write("owner-bin/ssh", "#!/bin/sh\n"+trustedSSHMock(t)+
		"for line in \"$@\"; do :; done\nPATH="+shellquote.Word(bin)+":$PATH\nexport PATH\neval \"eval $line\"\n", 0o700)
	path := bin + string(os.PathListSeparator) + os.Getenv("PATH")
	t.Setenv("PATH", path)
	return append(append([]string{}, fixture.Environment...), "PATH="+path), log
}

// A verb whose handler has no v2 plan runs on the owner as its own command.
func TestRemoteResourceVerbWithoutExactPlanRunsOnOwner(t *testing.T) {
	fixture, _ := newResourceCommandFixture(t)
	fixture.Write("config/profiles/fixture/resources/demo.res", strings.Join([]string{
		"COMMAND=demo", "HANDLER=resources/demo/handler.sh", "TITLE=Fixture leases",
		`ACTION="status status read-only not-needed"`,
		`ACTION="down down shared-workload-change reversible"`,
		"PLAN_VERBS=none", "BRINGUP=status", "SHUTDOWN=down",
	}, "\n")+"\n", 0o600)
	fixture.Write("config/profiles/fixture/resources/demo/handler.sh", `#!/bin/sh
if [ "$SUBYARD_RESOURCE_MODE" = prepare ]; then
  printf '{"schema":"yard.resource-action-assessment.v1","action":"%s","changed":true,"consequences":["close fixture leases"]}\n' "$1"
  exit 0
fi
printf '%s\n' "$1" >>"$SUBYARD_REPOSITORY_ROOT/resource-apply.log"
`, 0o700)
	environment, log := remoteOwnerFixture(t, fixture)
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{Arguments: []string{"-Y", "remote", "--yes", "demo", "down", "--yes"},
		Environment: environment, Stdout: &stdout, Stderr: &stderr})
	code := program.Run(context.Background())
	commands, _ := os.ReadFile(log)
	applied, _ := os.ReadFile(filepath.Join(fixture.Root, "resource-apply.log"))
	if code != 0 || string(applied) != "down\n" {
		t.Fatalf("code=%d applied=%q owner commands=%q stderr=%s", code, applied, commands, stderr.String())
	}
}

// A bounded write is planned only when the descriptor declares its v2 plan;
// otherwise a remote yard's owner runs it as its own command.
func TestBoundedWriteIsPlannedOnlyWhenDeclared(t *testing.T) {
	for _, declared := range []bool{true, false} {
		t.Run(fmt.Sprintf("declared=%t", declared), func(t *testing.T) {
			fixture, _ := newResourceCommandFixture(t)
			descriptor := `COMMAND=demo
HANDLER=resources/demo/handler.sh
TITLE=Fixture service
ACTION="up up yard-change reversible"
ACTION="down down yard-change reversible"
ACTION="sync sync bounded-write not-needed"
`
			if declared {
				descriptor += "PLAN_VERBS=\"up down sync\"\n"
			}
			fixture.Write("config/profiles/fixture/resources/demo.res", descriptor, 0o600)
			fixture.Write("config/profiles/fixture/resources/demo/handler.sh", `#!/bin/sh
log=$SUBYARD_REPOSITORY_ROOT/resource-apply.log
if [ "$SUBYARD_RESOURCE_MODE" = apply ]; then printf '%s\n' "$*" >>"$log"; exit; fi
observed=requested; decision=apply; changed=true; consequences='["reconcile fixture"]'
if [ "$SUBYARD_RESOURCE_MODE" = verify ] && [ -s "$log" ]; then observed=registered; decision=skip; changed=false; consequences='[]'; fi
printf '{"schema":"yard.resource-action-assessment.v2","action":"%s","changed":%s,"consequences":%s,"steps":[{"id":"registration","target":"fixture","observed":"%s","desired":"registered","decision":"%s","verify":"fixture registered","consequence":"reconcile fixture"}]}\n' "$1" "$changed" "$consequences" "$observed" "$decision"
`, 0o700)
			applied := func() string {
				content, _ := os.ReadFile(filepath.Join(fixture.Root, "resource-apply.log"))
				return string(content)
			}
			program := fixture.New(Options{Stdout: io.Discard, Stderr: io.Discard})
			loaded, err := program.loadContext("default")
			if err != nil {
				t.Fatal(err)
			}
			handler := &rpcHandler{cli: program, loaded: loaded}
			t.Cleanup(handler.closePlans)
			result, fault := planRepair(handler, "sync", &rpc.Repair{Command: "demo", Arguments: []string{"sync"}})
			if declared {
				if fault != nil {
					t.Fatal(fault)
				}
				plan := result.(appoperation.ExactPlan)
				if plan.Plan.Confirmation != domain.ConfirmationNever || len(plan.Plan.Steps) != 1 {
					t.Fatalf("bounded write plan: %+v", plan.Plan)
				}
				if _, fault = rpcCall(handler, rpc.MethodOperationExecute, "sync", map[string]any{"confirmed": true, "digest": plan.Digest}); fault != nil || applied() != "sync\n" {
					t.Fatalf("bounded write: %v, applied=%q", fault, applied())
				}
			} else if fault == nil || fault.Code != rpc.CodeInteractiveOrPayloadCommand {
				t.Fatalf("undeclared bounded write: %+v, %v", result, fault)
			}

			before := applied()
			environment, log := remoteOwnerFixture(t, fixture)
			var stderr bytes.Buffer
			remote := fixture.New(Options{Arguments: []string{"-Y", "remote", "demo", "sync"},
				Environment: environment, Stdout: io.Discard, Stderr: &stderr})
			if code := remote.Run(context.Background()); code != 0 || applied() != before+"sync\n" {
				t.Fatalf("remote bounded write: code=%d applied=%q stderr=%s", code, applied(), stderr.String())
			}
			commands, _ := os.ReadFile(log)
			if planned := string(commands) == "rpc --stdio\n"; planned != declared || !declared && string(commands) != "-Y default demo sync\n" {
				t.Fatalf("owner commands=%q", commands)
			}
		})
	}
}
