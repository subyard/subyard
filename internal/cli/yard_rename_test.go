package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/uninstall"
	"github.com/Subyard/Subyard/internal/yardrename"
)

// renameIncus records the marker relabel on top of the shared Incus fake.
type renameIncus struct {
	*testkit.Incus
	relabeled []string
	// projects names the yard each project's markers belong to.
	projects map[string]string
	// persistPending marks every persist mapping as an interrupted transfer.
	persistPending bool
}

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
func (incus *renameIncus) InspectYardMarkers(_ context.Context, project, instance, old, renamed string) (bool, error) {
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
	return found || projectFound, domain.CollectRefusals(refusals...)
}

func yardRenameFixture(t *testing.T) (*cliFixture, *renameIncus, string) {
	t.Helper()
	fixture := newFixture(t, withCheckoutConfig(), withYards("vpn"))
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards", "vpn", "config.env"), "SSH_PORT=2224\n")
	identity, _, err := config.EnsureYardIdentity(fixture.ConfigHome, "vpn")
	if err != nil {
		t.Fatal(err)
	}
	incus := &renameIncus{Incus: &testkit.Incus{Instances: map[string]ports.InstanceInfo{"subyard-vpn/yard-vpn": {
		Name: "yard-vpn", Project: "subyard-vpn", Status: "Running", Config: map[string]string{"user.subyard.name": "vpn"},
	}}}}
	return fixture, incus, identity.ID
}

func TestYardRenameCheckRenameAndSelectByID(t *testing.T) {
	fixture, incus, id := yardRenameFixture(t)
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
	if len(incus.relabeled) != 1 || incus.relabeled[0] != "subyard-vpn/yard-vpn:vpn->work" {
		t.Fatalf("relabeled = %v", incus.relabeled)
	}
	registration := fixture.Read(filepath.Join(fixture.ConfigHome, "yards", "work", "config.env"))
	for _, pin := range []string{"INCUS_PROJECT='subyard-vpn'", "YARD_INSTANCE_NAME='yard-vpn'", "SRV_VOLUME='yard-srv-vpn'", "SSH_HOST='yard-vpn'"} {
		if !strings.Contains(registration, pin) {
			t.Fatalf("registration %q lacks %s", registration, pin)
		}
	}
	// The stable ID now selects the renamed yard; a profile command name stays refused.
	if refused := fixture.Run(Options{Incus: incus, Executor: incus}, "-Y", id, "rename", "vpn", "--check"); refused.Code == 0 || !strings.Contains(refused.Stderr, "profile command name") {
		t.Fatalf("rename to a command name = %+v", refused)
	}
	byID := fixture.Run(Options{Incus: incus, Executor: incus}, "-Y", id, "rename", "play", "--check")
	if byID.Code != 0 || !strings.Contains(byID.Stdout, "Yard work can be renamed to play") {
		t.Fatalf("-Y by ID = %+v", byID)
	}
}

func TestYardRenamePendingJournalGatesAndRecovers(t *testing.T) {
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
	gated := fixture.Run(Options{Incus: incus, Executor: incus}, "-Y", "vpn", "start", "--yes")
	if gated.Code == 0 || !strings.Contains(gated.Stderr, "yard rename vpn -> work is pending") {
		t.Fatalf("start with a pending rename = %+v", gated)
	}
	other := fixture.Run(Options{Incus: incus, Executor: incus}, "-Y", "vpn", "rename", "play", "--yes")
	if other.Code == 0 || !strings.Contains(other.Stderr, "run yard -Y vpn rename work to finish it first") {
		t.Fatalf("other rename with a pending rename = %+v", other)
	}
	resumed := fixture.Run(Options{Incus: incus, Executor: incus}, "-Y", "vpn", "rename", "work", "--yes")
	if resumed.Code != 0 || !strings.Contains(resumed.Stdout, "rolled back") || !strings.Contains(resumed.Stdout, "Yard renamed: vpn -> work") {
		t.Fatalf("resumed rename = %+v", resumed)
	}
	if _, pending, err := yardrename.Pending(fixture.ConfigHome); err != nil || pending {
		t.Fatalf("journal after resume: pending=%v err=%v", pending, err)
	}
}

func TestPendingYardRenameAdoptionRefusesMigration(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	fixture.Write(filepath.Join(fixture.DataHome, "owner-inventory", "yard-rename-adoption.json"), "{}\n")
	run := fixture.Run(Options{Incus: lifecycleIncus()}, "migrate", "--yes")
	if run.Code == 0 || !strings.Contains(run.Stderr, "yard rename adoption is pending") {
		t.Fatalf("migrate with a pending adoption = %+v", run)
	}
}

func TestSyncedYardGetsItsIDAtItsFirstOwnerLocalMutation(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig(), withYards("synced"))
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards", "synced", "config.env"), "SSH_PORT=2225\n")
	// Read-only commands and refusals leave the absent identity alone.
	if run := fixture.Run(Options{Incus: lifecycleIncus()}, "-Y", "synced", "status"); strings.Contains(run.Stderr, "identity") {
		t.Fatalf("status reported the absent identity: %+v", run)
	}
	if identity, _, err := config.ReadYardIdentity(fixture.ConfigHome, "synced"); err != nil || identity != nil {
		t.Fatalf("read-only command minted %v, %v", identity, err)
	}
	// A refused or failed mutation leaves it alone too.
	if run := fixture.Run(Options{Incus: lifecycleIncus()}, "-Y", "synced", "stop", "--yes"); run.Code == 0 {
		t.Fatalf("stop of an absent instance succeeded: %+v", run)
	}
	if identity, _, err := config.ReadYardIdentity(fixture.ConfigHome, "synced"); err != nil || identity != nil {
		t.Fatalf("failed mutation minted %v, %v", identity, err)
	}
	if run := fixture.Run(Options{Incus: lifecycleIncus()}, "-Y", "synced", "config", "set", "SSH_PORT", "2226", "--scope", "yard", "--local", "--yes"); run.Code != 0 {
		t.Fatalf("config set = %+v", run)
	}
	if identity, _, err := config.ReadYardIdentity(fixture.ConfigHome, "synced"); err != nil || identity == nil {
		t.Fatalf("mutation did not mint the identity: %v, %v", identity, err)
	}
}

type renameProfileRuntime struct{ calls *[]string }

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
	options := Options{Incus: incus, Executor: incus, ProfileRuntime: func(loaded config.Loaded) ProfileServiceRuntime {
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

func TestYardRenameCommitsSourceManagedSettingsLocally(t *testing.T) {
	testkit.UseHostTempDir(t)
	fixture, incus, _ := yardRenameFixture(t)
	origin, source := configBareSourceRepository(t, "owner-a", "YARD_IMAGE=images:debian/13\n")
	writeConfigCommandFile(t, filepath.Join(source, "hosts", "owner-a", "yards", "vpn", "config.env"), "SSH_PORT=2224\n")
	writeConfigCommandFile(t, filepath.Join(source, "hosts", "owner-a", "yards", "vpn", "overrides", "agents", "codex", "rules", "repo.rules"), "allow\n")
	commitConfigSource(t, source, "vpn rules")
	runConfigSyncGit(t, source, "config", "user.name", "Subyard Test")
	runConfigSyncGit(t, source, "config", "user.email", "test@invalid")
	fixture.Write(configsync.HostIDPath(fixture.ConfigHome), "owner-a\n")
	syncOptions := func() configsync.Options {
		loaded := loadConfigCommandContext(t, fixture.Root, fixture.Environment, "default")
		return configsync.Options{SourceRoot: source, ConfigHome: fixture.ConfigHome, RepositoryRoot: fixture.Root, OperatorHome: fixture.Home,
			Environment: environmentMap(fixture.Environment), FileSettings: config.SyncableFileMappings(loaded)}
	}
	plan, err := configsync.BuildPlan(syncOptions())
	if err != nil {
		t.Fatal(err)
	}
	if err := configsync.Apply(plan); err != nil {
		t.Fatal(err)
	}
	if err := configsync.RegisterSourceOrigin(fixture.ConfigHome, source, origin); err != nil {
		t.Fatal(err)
	}
	before := strings.TrimSpace(configSourceGitOutput(t, source, "rev-parse", "HEAD"))
	published := strings.TrimSpace(configSourceGitOutput(t, origin, "rev-parse", "HEAD"))
	subtree := strings.TrimSpace(configSourceGitOutput(t, source, "rev-parse", "HEAD:hosts/owner-a/yards/vpn"))
	check := fixture.Run(Options{Incus: incus, Executor: incus}, "-Y", "vpn", "rename", "work", "--check")
	if check.Code != 0 || !strings.Contains(check.Stdout, "separate local Git commit") || !strings.Contains(check.Stdout, "managed settings cache") {
		t.Fatalf("check = %+v", check)
	}
	if configSourceGitOutput(t, source, "rev-parse", "HEAD") != before+"\n" {
		t.Fatal("check changed the source")
	}
	run := fixture.Run(Options{Incus: incus, Executor: incus}, "-Y", "vpn", "rename", "work", "--yes")
	if run.Code != 0 {
		t.Fatalf("rename = %+v", run)
	}
	if strings.TrimSpace(configSourceGitOutput(t, source, "rev-parse", "HEAD:hosts/owner-a/yards/work")) != subtree ||
		strings.TrimSpace(configSourceGitOutput(t, source, "rev-parse", "HEAD^")) != before ||
		strings.TrimSpace(configSourceGitOutput(t, origin, "rev-parse", "HEAD")) != published {
		t.Fatal("rename changed content, produced extra commits or pushed")
	}
	if status := configSourceGitOutput(t, source, "status", "--porcelain"); status != "" {
		t.Fatalf("source is not clean: %s", status)
	}
	if _, err := os.Stat(filepath.Join(fixture.ConfigHome, config.GitSettingsRelativePath, "yards", "work", "overrides", "agents", "codex", "rules", "repo.rules")); err != nil {
		t.Fatalf("managed cache did not move: %v", err)
	}
	next, err := configsync.BuildPlan(syncOptions())
	if err != nil {
		t.Fatal(err)
	}
	if next.NeedsApply() {
		t.Fatalf("config sync after the rename is not converged: %+v", next)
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

func TestYardRenameMovesTheSSHClientSnippet(t *testing.T) {
	fixture, incus, _ := yardRenameFixture(t)
	fixture.Write(filepath.Join(fixture.Home, ".ssh", "subyard-vpn.config"), "Host yard-vpn\n    Port 2224\n")
	fixture.Write(filepath.Join(fixture.Home, ".ssh", "config"), "Include subyard-vpn.config\nHost other\n")
	check := fixture.Run(Options{Incus: incus, Executor: incus}, "-Y", "vpn", "rename", "work", "--check")
	if check.Code != 0 || !strings.Contains(check.Stdout, "move the SSH client snippet ~/.ssh/subyard-vpn.config") {
		t.Fatalf("check = %+v", check)
	}
	if run := fixture.Run(Options{Incus: incus, Executor: incus}, "-Y", "vpn", "rename", "work", "--yes"); run.Code != 0 {
		t.Fatalf("rename = %+v", run)
	}
	if content, err := os.ReadFile(filepath.Join(fixture.Home, ".ssh", "config")); err != nil || string(content) != "Include subyard-work.config\nHost other\n" {
		t.Fatalf("SSH config = %q, %v", content, err)
	}
	if content, err := os.ReadFile(filepath.Join(fixture.Home, ".ssh", "subyard-work.config")); err != nil || !strings.Contains(string(content), "Host yard-vpn\n") {
		t.Fatalf("snippet = %q, %v", content, err)
	}
}

func TestYardCheckReportsAYardRenameAdoptionProblem(t *testing.T) {
	data := testkit.TempDir(t)
	store := ownerinventory.Connections{Root: filepath.Join(data, "owner-inventory")}
	if err := store.RecordYardAdoptionProblem("owner-a", errors.New("alias work is registered in the Git configuration cache; register it locally")); err != nil {
		t.Fatal(err)
	}
	findings := inspectYardAdoptionConflicts(data)
	if !slices.ContainsFunc(findings, func(finding domain.Inspected) bool {
		return finding.State == domain.InspectedBlocked && finding.Resource == "owner-a" && strings.Contains(finding.Message, "register it locally")
	}) {
		t.Fatalf("findings = %+v", findings)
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

func TestYardCheckNamesYardsThatShareAnID(t *testing.T) {
	fixture, _, id := yardRenameFixture(t)
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards", "copy", "config.env"), "SSH_PORT=2225\n")
	identity, err := os.ReadFile(config.YardIdentityPath(fixture.ConfigHome, "vpn"))
	if err != nil {
		t.Fatal(err)
	}
	fixture.Write(config.YardIdentityPath(fixture.ConfigHome, "copy"), string(identity))
	findings := inspectDuplicateYardIDs(fixture.ConfigHome)
	if !slices.ContainsFunc(findings, func(finding domain.Inspected) bool {
		return finding.State == domain.InspectedBlocked && strings.Contains(finding.Message, "yards copy, vpn share yard ID "+id)
	}) {
		t.Fatalf("findings = %+v", findings)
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
	if err := os.MkdirAll(fixture.ConfigHome, 0o700); err != nil {
		t.Fatal(err)
	}
	identity, _, err := config.EnsureYardIdentity(fixture.ConfigHome, "default")
	if err != nil {
		t.Fatal(err)
	}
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
	if err != nil || kept == nil || kept.ID != identity.ID {
		t.Fatalf("teardown changed the identity: %+v, %v", kept, err)
	}
}
