package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/application/owners"
	"github.com/Subyard/Subyard/internal/application/profiles"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/uninstall"
	"github.com/Subyard/Subyard/internal/yardnetwork"
	"github.com/Subyard/Subyard/internal/yardnetwork/yardnetworktest"
	"github.com/Subyard/Subyard/internal/yardrename"
)

// renameIncus records the marker relabel on top of the shared Incus fake;
// its host network has no policy and no ACL.
type renameIncus struct {
	*testkit.Incus
	renameNetwork
	relabeled []string
	// projects names the yard each project's markers belong to.
	projects map[string]string
	// unregistered says the project has no installation mark.
	unregistered bool
	// persistPending marks every persist mapping as an interrupted transfer.
	persistPending bool
}

// renameNetwork promotes the host network methods one level below the
// shared Incus fake, whose fields of the same name win.
type renameNetwork struct{ *yardnetworktest.Host }

// Exec answers the persist program's read-only observation in the guest.
func (incus *renameIncus) Exec(ctx context.Context, project, name string, request ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
	if len(request.Command) != 5 || request.Command[0] != "python3" || request.Command[4] != "observe" {
		return incus.Incus.Exec(ctx, project, name, request)
	}
	var observed struct {
		Mappings []map[string]any `json:"mappings"`
	}
	if err := json.Unmarshal(request.Stdin, &observed); err != nil {
		return ports.InstanceExecResult{}, err
	}
	entries := []map[string]any{}
	for _, mapping := range observed.Mappings {
		state := "none"
		if incus.persistPending {
			state = "exchanged"
		}
		entries = append(entries, map[string]any{"integration": mapping["integration"], "source": mapping["source"], "target": mapping["target"],
			"selected": mapping["selected"], "ops": []string{}, "id": "", "state": state, "persist": "", "existing": []string{}})
	}
	payload, err := json.Marshal(map[string]any{"fingerprint": strings.Repeat("a", 64), "entries": entries})
	return ports.InstanceExecResult{Stdout: payload}, err
}

func (incus *renameIncus) RenameYardMarkers(_ context.Context, project, instance, old, renamed string) error {
	incus.relabeled = append(incus.relabeled, project+"/"+instance+":"+old+"->"+renamed)
	if info, ok := incus.Instances[project+"/"+instance]; ok {
		info.Config["user.subyard.name"] = renamed
	}
	return nil
}

// InspectYardMarkers mirrors the adapter preflight over the fake instances
// and project markers.
func (incus *renameIncus) InspectYardMarkers(_ context.Context, project, instance, old, renamed string) (bool, bool, error) {
	var refusals []error
	_, projectFound := incus.projects[project]
	if owner := incus.projects[project]; owner != "" && owner != old && owner != renamed {
		refusals = append(refusals, fmt.Errorf("project %s belongs to yard %s (user.subyard.yard_name)", project, owner))
	}
	info, found := incus.Instances[project+"/"+instance]
	if found {
		if owner := info.Config["user.subyard.name"]; owner != old && owner != renamed {
			refusals = append(refusals, fmt.Errorf("instance %s/%s belongs to yard %s (user.subyard.name)", project, instance, owner))
		}
	}
	return found || projectFound, incus.unregistered, domain.CollectRefusals(refusals...)
}

func yardRenameFixture(t *testing.T) (*cliFixture, *renameIncus, string) {
	t.Helper()
	fixture := newFixture(t, withCheckoutConfig(), withYards("vpn"))
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards", "vpn", "config.env"), "SSH_PORT=2224\n")
	id := writeTestYardID(t, fixture.ConfigHome, "vpn")
	incus := &renameIncus{renameNetwork: renameNetwork{yardnetworktest.NewHost(yardnetwork.Snapshot{})}, Incus: &testkit.Incus{Instances: map[string]ports.InstanceInfo{"subyard-vpn/yard-vpn": {
		Name: "yard-vpn", Project: "subyard-vpn", Status: "Running", Config: map[string]string{"user.subyard.managed": "true", "user.subyard.name": "vpn", domain.YardIDKey: id},
	}}}}
	return fixture, incus, id
}

func TestYardRenameCheckAndRename(t *testing.T) {
	fixture, incus, id := yardRenameFixture(t)
	record := filepath.Join(fixture.ConfigHome, "ownership", "legacy-continuations", "vpn.json")
	requireDiagnosticNoError(t, os.MkdirAll(filepath.Dir(record), 0700))
	fixture.Write(record, "unreadable", 0600)
	incus.unregistered = true
	if refused := fixture.Run(Options{Incus: incus, Executor: incus}, "-Y", "vpn", "rename", "work", "--yes"); refused.Code == 0 || !strings.Contains(refused.Stderr, "legacy continuation record; run yard -Y vpn init first") {
		t.Fatalf("rename of an unregistered recorded yard = %+v", refused)
	}
	incus.unregistered = false
	check := fixture.Run(Options{Incus: incus, Executor: incus}, "-Y", "vpn", "rename", "work", "--check")
	if check.Code != 0 || !strings.Contains(check.Stdout, "can be renamed to work") || len(incus.relabeled) != 0 {
		t.Fatalf("check = %+v, relabeled %v", check, incus.relabeled)
	}
	if _, err := os.Lstat(filepath.Join(fixture.ConfigHome, "yards", "vpn", "config.env")); err != nil {
		t.Fatalf("--check changed the yard: %v", err)
	}
	run := fixture.Run(Options{Incus: incus, Executor: incus}, "-Y", "vpn", "rename", "work", "--yes")
	if run.Code != 0 || !strings.Contains(run.Stdout, "Yard renamed: vpn -> work") {
		t.Fatalf("rename = %+v", run)
	}
	if entries, err := os.ReadDir(filepath.Dir(record)); err != nil || len(entries) != 0 {
		t.Fatalf("leftover legacy record outlived the old name: %v, %v", entries, err)
	}
	if len(incus.relabeled) != 1 || incus.relabeled[0] != "subyard-vpn/yard-vpn:vpn->work" {
		t.Fatalf("relabeled = %v", incus.relabeled)
	}
	registration := fixture.Read(filepath.Join(fixture.ConfigHome, "yards", "work", "config.env"))
	for _, pin := range []string{"INCUS_PROJECT='subyard-vpn'", "YARD_INSTANCE_NAME='yard-vpn'", "SRV_VOLUME='yard-srv-vpn'", "SSH_HOST='yard-vpn'"} {
		if !strings.Contains(registration, pin) {
			t.Fatalf("registration %q lacks %s", registration, pin)
		}
	}
	if identity, _, err := config.ReadYardIdentity(fixture.ConfigHome, "work"); err != nil || identity != id {
		t.Fatalf("renamed identity = %+v, %v; want ID %s", identity, err, id)
	}
	if refused := fixture.Run(Options{Incus: incus, Executor: incus}, "-Y", "work", "rename", "awg", "--check"); refused.Code == 0 || !strings.Contains(refused.Stderr, "profile command name") {
		t.Fatalf("rename to a command name = %+v", refused)
	}
}

func TestYardRenamePendingJournalGatesAndRecovers(t *testing.T) {
	fixture, incus, _ := yardRenameFixture(t)
	plan, err := yardrename.Prepare(yardrename.Facts{ConfigHome: fixture.ConfigHome, DataHome: fixture.DataHome, OperatorHome: fixture.Home, Old: "vpn", New: "work",
		Environment: map[string]string{}, Profiles: []string{"github"}, Project: "subyard-vpn", Instance: "yard-vpn"})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(yardrename.JournalPath(fixture.ConfigHome)), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, yardrename.JournalPath(fixture.ConfigHome), payload, 0o600)
	gated := fixture.Run(Options{Incus: incus, Executor: incus}, "-Y", "vpn", "start", "--yes")
	if gated.Code == 0 || !strings.Contains(gated.Stderr, "yard rename vpn -> work is pending") {
		t.Fatalf("start with a pending rename = %+v", gated)
	}
	other := fixture.Run(Options{Incus: incus, Executor: incus}, "-Y", "vpn", "rename", "play", "--yes")
	if other.Code == 0 || !strings.Contains(other.Stderr, "run yard -Y vpn rename work to finish it first") {
		t.Fatalf("other rename with a pending rename = %+v", other)
	}
	// The recovery puts the services back, so it asks first; a refused password changes nothing.
	bin := testkit.TempDir(t)
	refuseRootPassword(t, bin)
	var calls []string
	options := Options{Incus: incus, Executor: incus, Arguments: []string{"-Y", "vpn", "rename", "work", "--yes"},
		ProfileRuntime: func(config.Loaded) profiles.Runtime {
			return renameProfileRuntime{calls: &calls, applyRoot: "publish a route"}
		}}
	if code := asRootless(fixture.New(options), true).Run(context.Background()); code == 0 || len(calls) != 0 {
		t.Fatalf("recovery without the password = %d, calls %v", code, calls)
	}
	if _, pending, err := yardrename.Pending(fixture.ConfigHome); err != nil || !pending {
		t.Fatalf("journal after the refusal: pending=%v err=%v", pending, err)
	}
	resumed := fixture.Run(options, "-Y", "vpn", "rename", "work", "--yes")
	if resumed.Code != 0 || !strings.Contains(resumed.Stdout, "rolled back") || !strings.Contains(resumed.Stdout, "Yard renamed: vpn -> work") {
		t.Fatalf("resumed rename = %+v", resumed)
	}
	if _, pending, err := yardrename.Pending(fixture.ConfigHome); err != nil || pending {
		t.Fatalf("journal after resume: pending=%v err=%v", pending, err)
	}
}

// The inventory served to a controller carries the stable ID of each locally
// registered yard that has its own; a yard without a record, or only in the
// synced Git source, is served without one.
func TestServedInventoryCarriesRecordedYardIDs(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig(), withYards("synced", "plain"))
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards", "synced", "config.env"), "SSH_PORT=2225\n")
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards", "plain", "config.env"), "SSH_PORT=2226\n")
	fixture.Write(filepath.Join(fixture.ConfigHome, config.GitSettingsRelativePath, "yards", "pending", "config.env"), "DEV_UID=2234\n")
	id := writeTestYardID(t, fixture.ConfigHome, "synced")
	program := fixture.New(Options{Incus: lifecycleIncus()})
	runtime := func(name string) string {
		t.Helper()
		result, _ := owners.Source{Service: program.owners(), ReadOnly: true}.Runtime(context.Background(), domain.Context{YardName: name, Paths: domain.RuntimePaths{ConfigHome: fixture.ConfigHome}})
		return result.ID
	}
	if got := runtime("synced"); got != id {
		t.Fatalf("served ID %q, want %q", got, id)
	}
	for _, name := range []string{"plain", "pending"} {
		if got := runtime(name); got != "" {
			t.Fatalf("yard %s got ID %s", name, got)
		}
	}
	if _, err := os.Lstat(filepath.Join(fixture.ConfigHome, "yards", "pending")); !os.IsNotExist(err) {
		t.Fatalf("serving created yards/pending: %v", err)
	}
}

// writeTestYardID records a fresh stable ID for a registered yard.
func writeTestYardID(t *testing.T, configHome, name string) string {
	t.Helper()
	id, err := config.NewYardID()
	if err != nil {
		t.Fatal(err)
	}
	if err := config.WriteYardIdentity(configHome, name, id, config.PersistentFileSnapshot{}); err != nil {
		t.Fatal(err)
	}
	return id
}

type renameProfileRuntime struct {
	calls *[]string
	// What the removal and the return of the services need root for.
	root, applyRoot string
}

func (runtime renameProfileRuntime) ProfileServiceRoot(_ context.Context, _ string, remove bool) string {
	if remove {
		return runtime.root
	}
	return runtime.applyRoot
}

func (runtime renameProfileRuntime) ProfileServiceConverged(context.Context, string) (bool, error) {
	return true, nil
}

func (runtime renameProfileRuntime) ApplyProfileService(_ context.Context, name string, artifacts []ports.TeardownArtifact) error {
	action := "apply"
	if artifacts != nil {
		action = "remove"
	}
	*runtime.calls = append(*runtime.calls, action+" "+name)
	return nil
}

func TestYardRenameMovesProfileOwnerServices(t *testing.T) {
	fixture, incus, _ := yardRenameFixture(t)
	fixture.Write(filepath.Join(fixture.DataHome, "github-broker", "vpn.json"), "{}\n")
	var calls, yards []string
	options := Options{Incus: incus, Executor: incus, ProfileRuntime: func(loaded config.Loaded) profiles.Runtime {
		yards = append(yards, loaded.Context.YardName)
		return renameProfileRuntime{calls: &calls}
	}}
	check := fixture.Run(options, "-Y", "vpn", "rename", "work", "--check")
	if check.Code != 0 || !strings.Contains(check.Stdout, "owner services of profiles github") || len(calls) != 0 {
		t.Fatalf("check = %+v, calls %v", check, calls)
	}
	run := fixture.Run(options, "-Y", "vpn", "rename", "work", "--yes")
	if run.Code != 0 || strings.Join(calls, ",") != "remove github,apply github" || strings.Join(yards, ",") != "vpn,work" {
		t.Fatalf("rename = %+v, calls %v under %v", run, calls, yards)
	}
}

func refuseRootPassword(t *testing.T, bin string) {
	t.Helper()
	writeCLIFile(t, filepath.Join(bin, "sudo"), "#!/bin/sh\nexit 1\n", 0o700)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
}

// The owner scripts run in the background of the terminal and cannot ask themselves.
func TestYardRenameWithoutTheRootPasswordKeepsProfileOwnerServices(t *testing.T) {
	for _, test := range []struct {
		name     string
		terminal bool
		root     string
		renamed  bool
	}{{"refused password", true, "take a route down", false}, {"no terminal", false, "take a route down", true}, {"no root work", true, "", true}} {
		fixture, incus, _ := yardRenameFixture(t)
		fixture.Write(filepath.Join(fixture.DataHome, "github-broker", "vpn.json"), "{}\n")
		refuseRootPassword(t, testkit.TempDir(t))
		var calls []string
		program := fixture.New(Options{Incus: incus, Executor: incus, Arguments: []string{"-Y", "vpn", "rename", "work", "--yes"},
			ProfileRuntime: func(config.Loaded) profiles.Runtime { return renameProfileRuntime{calls: &calls, root: test.root} }})
		code := asRootless(program, test.terminal).Run(context.Background())
		if test.renamed != (code == 0) || test.renamed != (len(calls) == 2) {
			t.Fatalf("%s: rename = %d, calls %v", test.name, code, calls)
		}
	}
}

// changingPrompt changes the yard while the operator reads the plan.
type changingPrompt struct{ change func() }

func (prompt changingPrompt) Confirm(context.Context, domain.ConfirmationRequest) (bool, error) {
	prompt.change()
	return true, nil
}

func TestYardRenameRefusesStateThatChangedAfterConfirmation(t *testing.T) {
	fixture, incus, _ := yardRenameFixture(t)
	registration := filepath.Join(fixture.ConfigHome, "yards", "vpn", "config.env")
	run := fixture.Run(Options{Incus: incus, Executor: incus, Prompt: changingPrompt{change: func() {
		testkit.WriteFile(t, registration, []byte("SSH_PORT=2299\n"), 0o600)
	}}, Environment: append(slices.Clone(fixture.Environment), "SUBYARD_ASSUME_TTY=1")}, "-Y", "vpn", "rename", "work")
	if run.Code == 0 || !strings.Contains(run.Stderr, "changed after confirmation") {
		t.Fatalf("rename over changed state = %+v", run)
	}
	if _, err := os.Lstat(filepath.Join(fixture.ConfigHome, "yards", "vpn")); err != nil || len(incus.relabeled) != 0 {
		t.Fatalf("stale rename changed the yard: %v, relabeled %v", err, incus.relabeled)
	}
	if _, pending, _ := yardrename.Pending(fixture.ConfigHome); pending {
		t.Fatal("stale rename left a journal")
	}
}

// A yard that only uses test VMs has no host state under its name: its
// client state lives in the guest, keyed by the service yard, and a held
// lease is bound to its credentials. Only a yard that runs the test-VM
// backend publishes e2e/routes/<yard>.
func TestYardRenameKeepsTestVMClientYardsRenamable(t *testing.T) {
	fixture, incus, _ := yardRenameFixture(t)
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards", "vpn", "config.env"), "SSH_PORT=2224\nENVIRONMENT_PROFILES=test-vms-client\nALLOW_HOST_ACCESS=1\n")
	fixture.Write(filepath.Join(fixture.DataHome, "e2e", "routes", "test-yard", "current", "route.tsv"), "subyard-e2e-route-v1\n")
	run := fixture.Run(Options{Incus: incus, Executor: incus}, "-Y", "vpn", "rename", "work", "--yes")
	if run.Code != 0 {
		t.Fatalf("client yard rename = %+v", run)
	}
	backend := fixture.Run(Options{Incus: incus, Executor: incus}, "-Y", "work", "rename", "lab", "--check")
	if backend.Code != 0 {
		t.Fatalf("client yard check = %+v", backend)
	}
	fixture.Write(filepath.Join(fixture.DataHome, "e2e", "routes", "work", "current", "route.tsv"), "subyard-e2e-route-v1\n")
	refused := fixture.Run(Options{Incus: incus, Executor: incus}, "-Y", "work", "rename", "lab", "--check")
	if refused.Code == 0 || !strings.Contains(refused.Stderr, "e2e/routes/work") {
		t.Fatalf("backend yard rename = %+v", refused)
	}
}

func TestYardRenamePreflightRefusesForeignProjectMarkersAndKeepsProjectOnlyYards(t *testing.T) {
	fixture, incus, _ := yardRenameFixture(t)
	incus.projects = map[string]string{"subyard-vpn": "other"}
	refused := fixture.Run(Options{Incus: incus, Executor: incus}, "-Y", "vpn", "rename", "work", "--yes")
	if refused.Code == 0 || !strings.Contains(refused.Stderr, "user.subyard.yard_name") {
		t.Fatalf("foreign project markers = %+v", refused)
	}
	if _, err := os.Lstat(filepath.Join(fixture.ConfigHome, "yards", "vpn")); err != nil || len(incus.relabeled) != 0 {
		t.Fatalf("refused rename changed the yard: %v, %v", err, incus.relabeled)
	}
	// Without its instance the yard's project still carries markers to move.
	incus.projects = map[string]string{"subyard-vpn": "vpn"}
	delete(incus.Instances, "subyard-vpn/yard-vpn")
	check := fixture.Run(Options{Incus: incus, Executor: incus}, "-Y", "vpn", "rename", "work", "--check")
	if check.Code != 0 || !strings.Contains(check.Stdout, "relabel the Incus ownership markers") {
		t.Fatalf("project-only check = %+v", check)
	}
	if run := fixture.Run(Options{Incus: incus, Executor: incus}, "-Y", "vpn", "rename", "work", "--yes"); run.Code != 0 || len(incus.relabeled) != 1 {
		t.Fatalf("project-only rename = %+v, relabeled %v", run, incus.relabeled)
	}
}

// Recovery holds the release transition lock like an apply does, so it never
// runs beside a release transition.
func TestYardRenameRecoveryWaitsForTheReleaseLock(t *testing.T) {
	fixture, incus, _ := yardRenameFixture(t)
	plan, err := yardrename.Prepare(yardrename.Facts{ConfigHome: fixture.ConfigHome, DataHome: fixture.DataHome, OperatorHome: fixture.Home, Old: "vpn", New: "work",
		Environment: map[string]string{}, Project: "subyard-vpn", Instance: "yard-vpn"})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(yardrename.JournalPath(fixture.ConfigHome)), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, yardrename.JournalPath(fixture.ConfigHome), payload, 0o600)
	store, err := releasetransition.NewPOSIXV2Store(fixture.ConfigHome)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := store.Lock()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan fixtureRun, 1)
	go func() {
		done <- fixture.Run(Options{Incus: incus, Executor: incus}, "-Y", "vpn", "rename", "work", "--yes")
	}()
	time.Sleep(300 * time.Millisecond)
	if _, pending, _ := yardrename.Pending(fixture.ConfigHome); !pending {
		t.Error("recovery ran while the release lock was held")
	}
	unlock()
	if recovered := <-done; recovered.Code != 0 || !strings.Contains(recovered.Stdout, "Yard renamed: vpn -> work") {
		t.Fatalf("recovery = %+v", recovered)
	}
}

// The yard ID lives with its registration: ordinary teardown keeps it, and
// only a configuration reset (or --full, or deleting yards/NAME) ends it.
func TestOnlyAConfigurationResetEndsTheYardIdentity(t *testing.T) {
	fixture, _, _ := yardRenameFixture(t)
	paths, err := config.YardResetPaths(fixture.ConfigHome, "vpn")
	if err != nil || !slices.Contains(paths, config.YardIdentityPath(fixture.ConfigHome, "vpn")) {
		t.Fatalf("reset paths %v do not end the identity: %v", paths, err)
	}
}

func TestYardRenameWaitsForAPendingPersistTransfer(t *testing.T) {
	fixture, incus, _ := yardRenameFixture(t)
	incus.persistPending = true
	refused := fixture.Run(Options{Incus: incus, Executor: incus}, "-Y", "vpn", "rename", "work", "--check")
	if refused.Code == 0 || !strings.Contains(refused.Stderr, "is pending under the current yard name; run yard -Y vpn init") {
		t.Fatalf("pending persist transfer = %+v", refused)
	}
	incus.persistPending = false
	if check := fixture.Run(Options{Incus: incus, Executor: incus}, "-Y", "vpn", "rename", "work", "--check"); check.Code != 0 {
		t.Fatalf("check without a pending transfer = %+v", check)
	}
}

func TestOrdinaryTeardownKeepsTheYardIdentity(t *testing.T) {
	fixture := newFixture(t)
	if err := os.MkdirAll(filepath.Join(fixture.ConfigHome, "yards", "default"), 0o700); err != nil {
		t.Fatal(err)
	}
	identity := writeTestYardID(t, fixture.ConfigHome, "default")
	incus := lifecycleIncus()
	incus.Reconcile.InstanceFound = true
	runner := &testkit.ScriptedAdapter{Steps: []testkit.AdapterStep{{Result: domain.AdapterResult{Schema: 1, OperationID: "teardown-identity-test", Status: "ok"}}}}
	runner.Steps[0].Apply = func(domain.AdapterRequest) {
		incus.Reconcile.InstanceFound = false
		incus.Instances = map[string]ports.InstanceInfo{}
	}
	program := fixture.New(Options{Arguments: []string{"teardown", "--yes"}, Environment: append(fixture.Environment, "SUBYARD_OPERATION_ID=teardown-identity-test"), AdapterRunner: runner, Prompt: &testkit.Prompt{}, Incus: incus, Clock: testkit.NewManualClock(time.Unix(100, 0)), NetworkPolicy: allowTestNetworkPolicy()})
	program.releaseTransitionChild = true
	program.options.ObserveCoreProducers = func(config.Loaded, uninstall.RecoveryPlan, []string, int) ([]uninstall.RecoveryService, error) {
		return nil, nil
	}
	if code := program.Run(context.Background()); code != 0 || len(runner.Requests) != 1 {
		t.Fatalf("teardown = %d, requests %d", code, len(runner.Requests))
	}
	kept, _, err := config.ReadYardIdentity(fixture.ConfigHome, "default")
	if err != nil || kept != identity {
		t.Fatalf("teardown changed the identity: %+v, %v", kept, err)
	}
}
