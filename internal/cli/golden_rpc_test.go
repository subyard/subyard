package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/testkit"
)

// goldenRPCPlanExtras are operation.plan parameters beyond the rows that
// TestGoldenRPCPlanRefusals derives from the registry: one per line, a
// command, then its arguments; a leading "{json}" sets extra parameters.
const goldenRPCPlanExtras = `
update --check
update --version --check
update --rollback
teardown --full
teardown --keep-data
cleanup --hard
init --configs
init --profile ghost
stop --force
start --bogus
stop --bogus
provision --bogus
provision github
clone https://example.invalid/repo.git
teardown --bogus
config set --scope yard --local SSH_PORT 2224
config apply --check
remove --soft ghost
frobnicate
{"stepSchema":1} start
{"stepSchema":2,"exact":true} start
{"source":{}} start
{"export":{}} sync
{"targetYard":"next"} start
{"targetYard":"default","exact":true} init --profile sample
`

// TestGoldenRPCPlanRefusals records the operation.plan result code and
// message of every registry command and verb, planned and exact, and of the
// extra parameter shapes, in the golden world without Incus.
func TestGoldenRPCPlanRefusals(t *testing.T) {
	skipOnIncusHost(t)
	type request struct {
		label  string
		params map[string]any
	}
	var requests []request
	add := func(extra map[string]any, command string, arguments ...string) {
		params := map[string]any{"command": command, "arguments": append([]string{}, arguments...)}
		label := strings.TrimSpace(command + " " + strings.Join(arguments, " "))
		if len(extra) != 0 {
			encoded, err := json.Marshal(extra)
			if err != nil {
				t.Fatal(err)
			}
			label = string(encoded) + " " + label
		}
		for key, value := range extra {
			params[key] = value
		}
		if slices.ContainsFunc(requests, func(previous request) bool { return previous.label == label }) {
			t.Fatalf("duplicate request %q", label)
		}
		requests = append(requests, request{label: label, params: params})
	}
	for _, definition := range command.Shipped().Commands() {
		for _, exact := range []bool{false, true} {
			extra := map[string]any{}
			if exact {
				extra["exact"] = true
			}
			add(extra, definition.Name)
			for _, verb := range definition.Verbs {
				add(extra, definition.Name, verb)
			}
		}
	}
	for _, line := range strings.Split(goldenRPCPlanExtras, "\n") {
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		extra := map[string]any{}
		if strings.HasPrefix(line, "{") {
			encoded, rest, _ := strings.Cut(line, " ")
			if err := json.Unmarshal([]byte(encoded), &extra); err != nil {
				t.Fatalf("extra %q: %v", line, err)
			}
			line = rest
		}
		fields := strings.Fields(line)
		add(extra, fields[0], fields[1:]...)
	}
	world := newGoldenWorld(t, "")
	var sections []string
	for _, request := range requests {
		sections = append(sections, "=== "+request.label+"\n"+goldenRPCPlan(t, world, request.params)+"\n")
	}
	compareGolden(t, filepath.Join("testdata", "rpc", "operation-plan.golden"), sections)
}

// goldenRPCPlan sends one operation.plan request to a fresh session of the
// world's default yard and renders its result code and message.
func goldenRPCPlan(t *testing.T, world *goldenWorld, params map[string]any) string {
	t.Helper()
	options := world.options
	options.Program, options.Prompt = "yard", &testkit.Prompt{}
	options.Clock, options.AdapterRunner = testkit.NewManualClock(goldenClock), &goldenAdapter{}
	program := mustNew(t, options)
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	handler := &rpcHandler{cli: program, loaded: loaded, plans: make(map[string]*preparedCommand)}
	defer handler.closePlans()
	encoded, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	_, err = handler.Handle(context.Background(), rpc.Call{Method: rpc.MethodOperationPlan, OperationID: "op-golden", Params: encoded},
		func(string, any) (uint64, error) { return 1, nil })
	var result string
	switch fault := err.(type) {
	case nil:
		result = "planned"
	case *rpc.Error:
		result = fmt.Sprintf("%s: %s", fault.Code, fault.Message)
	default:
		result = "error: " + err.Error()
	}
	return world.normalize(result)
}
