package reconcileruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
)

func hostTools(t *testing.T, tools ...string) string {
	t.Helper()
	bin := testkit.TempDir(t)
	for _, tool := range tools {
		testkit.WriteFile(t, filepath.Join(bin, tool), []byte("#!/bin/sh\nexit 0\n"), 0o700)
	}
	return "PATH=" + bin
}

// A minimal host is drift of the Incus stage, whose plan names every package.
func TestMissingHostPackagesReopenTheIncusStage(t *testing.T) {
	aclTools := true
	runtime := Runtime{
		Incus: &testkit.Incus{ServerInfo: ports.ServerInfo{Version: "6.0.6"},
			Reconcile: ports.ReconcileState{HostPoolFound: true, HostNetworkFound: true}},
		ACLToolsAvailable: func() (bool, error) { return aclTools, nil },
	}
	all := []string{"incus", "jq", "git", "curl"}
	runtime.Environment = []string{hostTools(t, all...)}
	assertStage(t, runtime, "incus", true, "complete host")
	if packages, err := runtime.IncusStagePackages(); err != nil || len(packages) != 0 {
		t.Fatalf("complete host lacks %v, %v", packages, err)
	}
	for _, missing := range all[1:] {
		runtime.Environment = []string{hostTools(t, slices.DeleteFunc(slices.Clone(all), func(tool string) bool { return tool == missing })...)}
		assertStage(t, runtime, "incus", false, "host without "+missing)
		if packages, err := runtime.IncusStagePackages(); err != nil || !slices.Equal(packages, []string{missing}) {
			t.Fatalf("host without %s: packages %v, %v", missing, packages, err)
		}
	}
	aclTools = false
	runtime.Environment = []string{hostTools(t)}
	runtime.Yard.YardKind = domain.YardVM
	want := append(slices.Clone(all), "acl", "qemu-system-x86")
	if os.Getuid() == 0 {
		want = slices.DeleteFunc(want, func(name string) bool { return name == "acl" })
	}
	packages, err := runtime.IncusStagePackages()
	// conntrack is also found in the system directories of this host.
	packages = slices.DeleteFunc(packages, func(name string) bool { return name == "conntrack" })
	if err != nil || !slices.Equal(packages, want) {
		t.Fatalf("empty host: packages %v, %v; want %v", packages, err, want)
	}
}

// Without jq the timer check would report the timer files as foreign. A host
// without installed key tools needs no jq, as before its first init.
func TestInstalledKeyRuntimeNamesTheMissingJQ(t *testing.T) {
	root := testkit.TempDir(t)
	runtime := Runtime{RepositoryRoot: root, Environment: []string{hostTools(t)},
		Yard: domain.Context{Paths: domain.RuntimePaths{DataHome: root, OperatorHome: root, ConfigHome: root}}}
	state, err := runtime.ObserveInstalledRuntime(context.Background(), "key-tools-runtime")
	if err != nil || state.State != ports.RuntimeStateAbsent {
		t.Fatalf("cold host = %+v, %v", state, err)
	}
	unit := filepath.Join(root, ".config/systemd/user/subyard-keys-sync.timer")
	if err := os.MkdirAll(filepath.Dir(unit), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, unit, nil, 0o600)
	var missing *MissingHostToolError
	if _, err := runtime.ObserveInstalledRuntime(context.Background(), "key-tools-runtime"); !errors.As(err, &missing) {
		t.Fatalf("installed timer without jq: %v", err)
	}
}

// Init may plan the runtime of an existing yard only because its Incus stage
// installs jq first.
func TestProfileRuntimeWithoutJQWaitsForThePendingIncusStage(t *testing.T) {
	runtime := profileRuntimeFixtureAt(t, testkit.TempDir(t), "#!/bin/sh\nexit 1\n")
	runtime.Environment = []string{hostTools(t)}
	var missing *MissingHostToolError
	if _, err := runtime.PrepareProfileRuntimes(context.Background(), false, false); !errors.As(err, &missing) {
		t.Fatalf("converged Incus stage: %v", err)
	}
	plan, err := runtime.PrepareProfileRuntimes(context.Background(), true, false)
	if err != nil {
		t.Fatal(err)
	}
	if steps := plan.OperationSteps("project/yard"); len(steps) != 1 || steps[0].Decision != domain.StepConditional {
		t.Fatalf("steps = %+v", steps)
	}
}
