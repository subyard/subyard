package cli

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/uninstall"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

// With the Incus projects of two isolated yards deleted outside Subyard, yard
// start of another yard works and names the command that removes each saved
// binding; that command works while the other project is missing too.
func TestStartAndTeardownBesideMissingProjects(t *testing.T) {
	fixture, host, options := brokenYardsFixture(t)
	for index := 2; index < 4; index++ {
		host.Snapshot.Yards[index] = yardnetwork.ObservedYard{Yard: host.Snapshot.Yards[index].Yard, ACL: host.Snapshot.Yards[index].ACL}
	}
	incus := lifecycleIncus()
	alpha := host.Snapshot.Yards[1]
	instance := incus.Instances["subyard/yard"]
	instance.Name, instance.Project, instance.Status = alpha.Instance, alpha.Project, "Stopped"
	instance.Config = maps.Clone(instance.Config)
	for key, value := range map[string]string{"name": "alpha", "bridge": alpha.Network} {
		instance.Config["user.subyard."+key] = value
	}
	incus.Instances[alpha.Project+"/"+alpha.Instance] = instance
	started := false
	options.Incus = incus
	options.ObserveCoreProducers = func(config.Loaded, uninstall.RecoveryPlan, []string, int) ([]uninstall.RecoveryService, error) {
		return nil, nil
	}
	options.AdapterRunner = runnerFunc(func(request domain.AdapterRequest) error {
		if request.Action == "start" {
			started = true
			return incus.SetInstancePower(t.Context(), alpha.Project, alpha.Instance, "start", false)
		}
		return nil
	})

	start := fixture.Run(options, "-Y", "alpha", "start")
	// The fixture has no guest, so the profile check after the start fails.
	if !started || !strings.Contains(start.Stdout, "yard-alpha started") || !strings.Contains(start.Stderr, "warning: yard beta is missing its Incus project subyard-beta;") ||
		!strings.Contains(start.Stderr, "yard -Y gamma teardown") {
		t.Fatalf("start: %+v", start)
	}
	if reconcile := fixture.Run(options, "network", "reconcile", "--yes"); reconcile.Code != 0 || !strings.Contains(reconcile.Stderr, "yard -Y beta teardown") {
		t.Fatalf("reconcile: %+v", reconcile)
	}
	options.Incus = projectIncus{isolatedYardIncus: &isolatedYardIncus{Incus: incus, host: host}}
	for _, name := range []string{"beta", "gamma"} {
		result := fixture.Run(options, "-Y", name, "teardown", "--yes")
		if result.Code != 0 || slices.ContainsFunc(host.Stored.Policy.Bindings, func(b yardnetwork.Binding) bool { return b.Yard.Name == name }) {
			t.Fatalf("teardown of %s: %+v", name, result)
		}
	}
	if status := fixture.Run(options, "network", "status"); status.Code != 0 || !strings.Contains(status.Stdout, "converged=true") {
		t.Fatalf("status: %+v", status)
	}
}
