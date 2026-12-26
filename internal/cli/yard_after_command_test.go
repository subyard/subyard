package cli

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
)

// A yard named after the command gives the run the leading form gives: a read
// shows that yard, and the plan of a destructive command names that yard only.
func TestYardSelectedAfterCommand(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	configHome := fixture.Env("SUBYARD_CONFIG_HOME")
	fixture.Write(filepath.Join(configHome, "yards", "work.env"), "SSH_PORT=3333\n")
	run := func(line string) (fixtureRun, string) {
		incus := &testkit.Incus{Reconcile: ports.ReconcileState{InstanceFound: true}, Instances: map[string]ports.InstanceInfo{}}
		for project, instance := range map[string]string{"subyard": "yard", "subyard-work": "yard-work"} {
			incus.Instances[project+"/"+instance] = ports.InstanceInfo{Name: instance, Project: project, Status: "Stopped"}
		}
		prompt, adapter := &testkit.Prompt{Answers: []bool{false}}, &testkit.ScriptedAdapter{}
		result := fixture.Run(Options{Program: "yard", Incus: incus, NetworkPolicy: allowTestNetworkPolicy(), Prompt: prompt, AdapterRunner: adapter}, strings.Fields(line)...)
		if len(adapter.Requests) != 0 {
			t.Fatalf("%s: a refused or declined command changed something: %#v", line, adapter.Requests)
		}
		var plan strings.Builder
		for _, request := range prompt.Requests {
			plan.WriteString(request.Summary + "\n" + strings.Join(request.Consequences, "\n"))
		}
		return result, plan.String()
	}

	leading, _ := run("-Y work config show SSH_PORT")
	trailing, _ := run("config show SSH_PORT --yard work")
	if leading.Code != 0 || trailing != leading || !strings.Contains(trailing.Stdout, "3333") {
		t.Fatalf("read: leading %+v, trailing %+v", leading, trailing)
	}

	leading, want := run("-Y work teardown")
	trailing, plan := run("teardown -Y work")
	if plan == "" || plan != want || trailing.Code != leading.Code || !strings.Contains(plan+trailing.Stdout, "subyard-work") {
		t.Fatalf("teardown: leading %+v %q, trailing %+v %q", leading, want, trailing, plan)
	}

	for _, line := range []string{"-Y work teardown -Y default --yes", "teardown --yes -Y work --yard=default", "-Y work -Y default teardown --yes"} {
		if result, plan := run(line); result.Code != 2 || plan != "" || !strings.Contains(result.Stderr, "two yards are selected") {
			t.Errorf("%s: %+v %q", line, result, plan)
		}
	}
	// An option in the place of the yard name is a name no yard can have.
	if result, _ := run("teardown -Y --yes"); result.Code == 0 || !strings.Contains(result.Stderr, "invalid yard name") {
		t.Errorf("teardown -Y --yes: %+v", result)
	}
}
