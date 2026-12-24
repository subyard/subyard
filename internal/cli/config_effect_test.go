package cli

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"slices"
	"testing"

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/rpc"
)

func TestConfigPlanSaysWhenTheChangeTakesEffect(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig(), withYards("work"))
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards/work/config.env"), "SSH_PORT=2302\n", 0o600)
	program := fixture.New(Options{Stdout: io.Discard, Stderr: io.Discard})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ arguments, want string }{
		{`["set","LIMITS_CPU","4","--scope","yard"]`, "set LIMITS_CPU in persistent yard settings; LIMITS_CPU takes effect after yard init of default; until then a running yard keeps the old value"},
		{`["set","LIMITS_CPU","4","--scope","host"]`, "set LIMITS_CPU in persistent host settings; LIMITS_CPU takes effect after yard init of default, work; until then a running yard keeps the old value"},
		{`["set","SSH_PORT","2444","--scope","yard"]`, "set SSH_PORT in persistent yard settings; SSH_PORT takes effect with the next command"},
		{`["set","AGENT_sample_CONFIG_DEST",".sample/config","--scope","yard"]`, "set AGENT_sample_CONFIG_DEST in persistent yard settings; AGENT_sample_CONFIG_DEST takes effect after yard config apply of default"},
		// Names that do not fit twice in one plan step are not repeated.
		{`["set","E2E_DISK_BUDGET","30GiB","E2E_CACHE_BUDGET","25GiB","E2E_DISK_RESERVE","6GiB","E2E_MEMORY_RESERVE","5GiB","E2E_VM_OVERHEAD","1GiB","E2E_VM_SLOT_COUNT","3","VM_FREE_PAGE_REPORTING","0","CODING_TOOL_GIT_APPROVAL","prompt","GIT_USER_NAME","Sample","GIT_USER_EMAIL","sample@example.org","YARD_IMAGE_FALLBACK","images:debian/13","E2E_VM_BOOT_TIMEOUT","400","--scope","yard"]`,
			"set E2E_DISK_BUDGET, E2E_CACHE_BUDGET, E2E_DISK_RESERVE, E2E_MEMORY_RESERVE, E2E_VM_OVERHEAD, E2E_VM_SLOT_COUNT, VM_FREE_PAGE_REPORTING, CODING_TOOL_GIT_APPROVAL, GIT_USER_NAME, GIT_USER_EMAIL, YARD_IMAGE_FALLBACK, E2E_VM_BOOT_TIMEOUT in persistent yard settings; takes effect with the next command or after yard init"},
	} {
		handler := &rpcHandler{cli: program, loaded: loaded}
		value, err := handler.Handle(context.Background(), rpc.Call{Method: rpc.MethodOperationPlan, OperationID: "effect",
			Params: json.RawMessage(`{"command":"config","arguments":` + test.arguments + `,"exact":true}`)}, nil)
		if err != nil {
			t.Fatalf("%s: %v", test.arguments, err)
		}
		if plan := value.(appoperation.ExactPlan).Plan; !slices.Equal(plan.Consequences, []string{test.want}) {
			t.Errorf("%s: %q", test.arguments, plan.Consequences)
		}
		handler.closePlans()
	}
}

// The host change below repairs a yard that does not load yet, so the plan
// cannot name every yard it reaches.
func TestConfigPlanDoesNotNameAnIncompleteYardList(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig(), withYards("work"))
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards/work/config.env"), "SSH_PORT=2302\nVM_FREE_PAGE_REPORTING=1\n", 0o600)
	program := fixture.New(Options{Stdout: io.Discard, Stderr: io.Discard})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	handler := &rpcHandler{cli: program, loaded: loaded}
	defer handler.closePlans()
	value, err := handler.Handle(context.Background(), rpc.Call{Method: rpc.MethodOperationPlan, OperationID: "effect",
		Params: json.RawMessage(`{"command":"config","arguments":["set","YARD_KIND","vm","--scope","host"],"exact":true}`)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := "set YARD_KIND in persistent host settings; YARD_KIND takes effect after yard init of each local yard; until then a running yard keeps the old value"
	if plan := value.(appoperation.ExactPlan).Plan; !slices.Equal(plan.Consequences, []string{want}) {
		t.Fatalf("%q", plan.Consequences)
	}
}
