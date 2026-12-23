package cli

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/application/yards"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/testkit"
)

const (
	yardIDOne = "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"
	yardIDTwo = "1c9d8e7f-2a3b-4c5d-8e9f-0a1b2c3d4e5f"
)

// yardIDsFixture registers yard work, a remote alias and a yard only in the
// synced Git source; work's instance and owned project are in the fake.
func yardIDsFixture(t *testing.T, installation string) (*yardIDsActivation, *testkit.Incus, string, domain.Context) {
	t.Helper()
	f := newFixture(t, withWorkingDir(""))
	home := f.ConfigHome
	writeConfigCommandFile(t, filepath.Join(home, "yards", "work", "config.env"), "SSH_PORT=2223\n")
	writeConfigCommandFile(t, filepath.Join(home, "yards", "peer", "config.env"), "ACCESS_KIND=remote\nOWNER_ENDPOINT=dev@owner.example\nOWNER_YARD_NAME=work\n")
	writeConfigCommandFile(t, filepath.Join(home, config.GitSettingsRelativePath, "yards", "synced", "config.env"), "SSH_PORT=2224\n")
	incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{}}
	program := f.New(Options{RepositoryRoot: f.Root, Environment: f.Environment, Incus: incus, Stdout: &strings.Builder{}, Stderr: &strings.Builder{}})
	loaded, err := program.loadNativeTargetContext("work", home, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	work := loaded.Context
	instance := ports.InstanceInfo{Project: work.IncusProject, Name: work.YardInstanceName,
		Config: map[string]string{"user.subyard.managed": "true", "user.subyard.name": "work"}}
	instance.LocalConfig = map[string]string{"user.subyard.managed": "true", "user.subyard.name": "work"}
	incus.Instances[work.IncusProject+"/"+work.YardInstanceName] = instance
	incus.Reconcile = ports.ReconcileState{ProjectFound: true, InstanceFound: true, Instance: instance,
		ProjectConfig: map[string]string{"user.subyard.installation": installation, "user.subyard.yard_name": "work",
			"user.subyard.instance_name": work.YardInstanceName, "user.subyard.operator_uid": strconv.Itoa(os.Getuid()),
			"user.subyard.data_home": work.Paths.DataHome, "user.subyard.config_home": work.Paths.ConfigHome}}
	return &yardIDsActivation{cli: program, home: home}, incus, home, work
}

func TestYardIDsActivationRecordsAndMarksLocalYardsOnce(t *testing.T) {
	owner, incus, home, work := yardIDsFixture(t, "1")
	ctx := context.Background()
	first, err := owner.Observe(ctx, releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
	if err != nil || first.Converged || first.Actual == first.Desired || len(first.Consequences) != 1 ||
		first.Consequences[0] != "yard work: record its stable yard ID and mark its instance and project with it" {
		t.Fatalf("first = %+v, %v", first, err)
	}
	if err := owner.Reconcile(ctx, releasetransition.ReleaseLinks{}); err != nil {
		t.Fatal(err)
	}
	id, err := config.ReadYardID(home, "work")
	if err != nil || !domain.YardIDShape(id) {
		t.Fatalf("work ID = %q, %v", id, err)
	}
	// Remote aliases, Git-only yards and an uninstalled default yard get none.
	for _, name := range []string{"peer", "synced", "default"} {
		if _, err := os.Lstat(config.YardIdentityPath(home, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s identity: %v", name, err)
		}
	}
	marked := incus.Instances[work.IncusProject+"/"+work.YardInstanceName]
	if marked.LocalConfig[domain.YardIDKey] != id || incus.Reconcile.ProjectConfig[domain.YardIDKey] != id {
		t.Fatalf("markers = %v %v", marked.LocalConfig, incus.Reconcile.ProjectConfig)
	}
	writes := len(incus.ConfigUpdates) + len(incus.ProjectUpdates)
	again, err := owner.Observe(ctx, releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
	if err != nil || !again.Converged || again.Actual != again.Desired || again.Desired != first.Desired || len(again.Consequences) != 0 {
		t.Fatalf("again = %+v, %v", again, err)
	}
	if err := owner.Reconcile(ctx, releasetransition.ReleaseLinks{}); err != nil || len(incus.ConfigUpdates)+len(incus.ProjectUpdates) != writes {
		t.Fatalf("idempotent reconcile wrote again: %v", err)
	}
	if after, _ := config.ReadYardID(home, "work"); after != id {
		t.Fatalf("ID changed to %q", after)
	}
}

type failingInstanceWrites struct{ *testkit.Incus }

func (failingInstanceWrites) SetInstanceConfig(context.Context, string, string, map[string]string) error {
	return errors.New("interrupted")
}

func TestYardIDsActivationResumesAfterInterruption(t *testing.T) {
	owner, incus, home, work := yardIDsFixture(t, domain.AdoptedInstallation)
	ctx := context.Background()
	first, err := owner.Observe(ctx, releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
	if err != nil {
		t.Fatal(err)
	}
	// The instance write fails after the identity record was published.
	key := work.IncusProject + "/" + work.YardInstanceName
	owner.cli.options.Incus = failingInstanceWrites{incus}
	if err := owner.Reconcile(ctx, releasetransition.ReleaseLinks{}); err == nil {
		t.Fatal("interrupted reconcile succeeded")
	}
	owner.cli.options.Incus = incus
	id, err := config.ReadYardID(home, "work")
	if err != nil || id == "" {
		t.Fatalf("recorded ID = %q, %v", id, err)
	}
	resumed, err := owner.Observe(ctx, releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
	if err != nil || resumed.Converged || resumed.Desired != first.Desired {
		t.Fatalf("resumed = %+v, %v", resumed, err)
	}
	if err := owner.Reconcile(ctx, releasetransition.ReleaseLinks{}); err != nil {
		t.Fatal(err)
	}
	if again, _ := config.ReadYardID(home, "work"); again != id ||
		incus.Instances[key].LocalConfig[domain.YardIDKey] != id || incus.Reconcile.ProjectConfig[domain.YardIDKey] != id {
		t.Fatalf("resumed markers differ from the recorded ID %q", id)
	}
	final, err := owner.Observe(ctx, releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
	if err != nil || !final.Converged {
		t.Fatalf("final = %+v, %v", final, err)
	}
}

func TestYardIDsActivationNamesEachYardWithoutIncusAccess(t *testing.T) {
	owner, incus, home, _ := yardIDsFixture(t, "1")
	writeConfigCommandFile(t, filepath.Join(home, "yards", "alpha", "config.env"), "SSH_PORT=2225\n")
	incus.Err = fmt.Errorf("get instance: %w: %w", domain.ErrIncusAccessDenied, os.ErrPermission)
	_, err := owner.Observe(context.Background(), releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
	var diagnostic interface{ ActivationDiagnostic() (string, string) }
	if !errors.Is(err, domain.ErrIncusAccessDenied) || !errors.As(err, &diagnostic) {
		t.Fatalf("denied Incus access = %v", err)
	}
	// Default first, then by name: each yard gets its own public diagnostic.
	if message, next := diagnostic.ActivationDiagnostic(); !strings.HasPrefix(message, "yard default: native state cannot be inspected") ||
		next != domain.IncusAccessNextStep {
		t.Fatalf("diagnostic = %q, %q", message, next)
	}
	text := err.Error()
	positions := []int{strings.Index(text, "yard default: native state"), strings.Index(text, "yard alpha: native state"),
		strings.Index(text, "yard work: native state")}
	if positions[0] < 0 || !slices.IsSorted(positions) {
		t.Fatalf("denied Incus access does not name each yard in target order: %v", err)
	}
}

func TestYardIDsActivationWaitsForInitWithoutAnInstance(t *testing.T) {
	owner, incus, home, _ := yardIDsFixture(t, "1")
	incus.Instances = map[string]ports.InstanceInfo{}
	observation, err := owner.Observe(context.Background(), releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
	if err != nil || !observation.Converged {
		t.Fatalf("registered yard without an instance = %+v, %v", observation, err)
	}
	if id, _ := config.ReadYardID(home, "work"); id != "" {
		t.Fatalf("ID = %q", id)
	}
}

// A first init that failed after it recorded the yard's stable ID leaves the
// instance and project unmarked; that init marks them once its stages finish.
// Release activation leaves them to it and observes the yard again after it.
func TestYardIDsActivationLeavesAYardToItsUnfinishedInit(t *testing.T) {
	owner, incus, home, work := yardIDsFixture(t, "1")
	ctx := context.Background()
	loaded, err := owner.cli.loadNativeTargetContext("work", home, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.cli.initYardID(ctx, loaded, false); err != nil {
		t.Fatal(err)
	}
	key := work.IncusProject + "/" + work.YardInstanceName
	mark := func(initialized string) {
		instance := incus.Instances[key]
		instance.Config = maps.Clone(instance.Config)
		instance.Config["user.subyard.initialized"] = initialized
		incus.Instances[key], incus.Reconcile.Instance = instance, instance
	}
	activation := func() *yardIDsActivation {
		return &yardIDsActivation{cli: owner.cli.releaseActivationOperation(releasetransition.ProcessRequest{ConfigHome: home}), home: home}
	}
	mark("false")
	left := activation()
	observation, err := left.Observe(ctx, releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
	if err != nil || !observation.Converged || observation.Actual != observation.Desired || len(observation.Consequences) != 0 {
		t.Fatalf("yard left to its init = %+v, %v", observation, err)
	}
	if err := left.Reconcile(ctx, releasetransition.ReleaseLinks{}); err != nil || len(incus.ConfigUpdates)+len(incus.ProjectUpdates) != 0 {
		t.Fatalf("reconcile marked a yard left to its init: %v %v %v", err, incus.ConfigUpdates, incus.ProjectUpdates)
	}
	// After its init finished, its missing markers are drift again.
	mark("true")
	observation, err = activation().Observe(ctx, releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
	if err != nil || observation.Converged ||
		!slices.Equal(observation.Consequences, []string{"yard work: record its stable yard ID and mark its instance and project with it"}) {
		t.Fatalf("initialized yard without markers = %+v, %v", observation, err)
	}
}

// A yard left to its init still owns a correct record: a copied record whose
// ID another yard keeps is replaced, and only its markers wait for the init.
func TestYardIDsActivationReplacesADuplicateRecordOfAYardLeftToItsInit(t *testing.T) {
	owner, incus, home, work := yardIDsFixture(t, "1")
	ctx := context.Background()
	writeConfigCommandFile(t, filepath.Join(home, "yards", "alpha", "config.env"), "SSH_PORT=2231\n")
	for _, name := range []string{"alpha", "work"} {
		writeConfigCommandFile(t, config.YardIdentityPath(home, name), `{"schema":1,"id":"`+yardIDOne+`"}`+"\n")
	}
	key := work.IncusProject + "/" + work.YardInstanceName
	instance := incus.Instances[key]
	instance.Config = maps.Clone(instance.Config)
	instance.Config["user.subyard.initialized"] = "false"
	incus.Instances[key], incus.Reconcile.Instance = instance, instance
	left := &yardIDsActivation{cli: owner.cli.releaseActivationOperation(releasetransition.ProcessRequest{ConfigHome: home}), home: home}
	observation, err := left.Observe(ctx, releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
	if err != nil || observation.Converged || !slices.Equal(observation.Consequences, []string{"yard work: record its stable yard ID"}) {
		t.Fatalf("duplicate record of a yard left to its init = %+v, %v", observation, err)
	}
	if err := left.Reconcile(ctx, releasetransition.ReleaseLinks{}); err != nil || len(incus.ConfigUpdates)+len(incus.ProjectUpdates) != 0 {
		t.Fatalf("reconcile: %v %v %v", err, incus.ConfigUpdates, incus.ProjectUpdates)
	}
	if kept, _ := config.ReadYardID(home, "alpha"); kept != yardIDOne {
		t.Fatalf("alpha ID = %q", kept)
	}
	if replaced, _ := config.ReadYardID(home, "work"); replaced == yardIDOne || !domain.YardIDShape(replaced) {
		t.Fatalf("work ID = %q", replaced)
	}
	if again, err := left.Observe(ctx, releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{}); err != nil || !again.Converged {
		t.Fatalf("after reconcile = %+v, %v", again, err)
	}
}

// finishedInitIncus answers the instance read after an init finished, while
// the reconcile state still carries the snapshot from before it.
type finishedInitIncus struct{ *testkit.Incus }

func (fake finishedInitIncus) Instance(ctx context.Context, project, name string) (ports.InstanceInfo, error) {
	instance, err := fake.Incus.Instance(ctx, project, name)
	if err == nil {
		instance.Config = maps.Clone(instance.Config)
		instance.Config["user.subyard.initialized"] = "true"
	}
	return instance, err
}

// The owner judges a yard by the same read that carries its markers, so an
// init that finishes between two reads never turns its unmarked snapshot into
// drift.
func TestYardIDsActivationJudgesMarkersAndCompletionFromOneRead(t *testing.T) {
	owner, incus, home, work := yardIDsFixture(t, "1")
	ctx := context.Background()
	loaded, err := owner.cli.loadNativeTargetContext("work", home, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.cli.initYardID(ctx, loaded, false); err != nil {
		t.Fatal(err)
	}
	key := work.IncusProject + "/" + work.YardInstanceName
	instance := incus.Instances[key]
	instance.Config = maps.Clone(instance.Config)
	instance.Config["user.subyard.initialized"] = "false"
	incus.Instances[key], incus.Reconcile.Instance = instance, instance
	owner.cli.options.Incus = finishedInitIncus{incus}
	left := &yardIDsActivation{cli: owner.cli.releaseActivationOperation(releasetransition.ProcessRequest{ConfigHome: home}), home: home}
	if observation, err := left.Observe(ctx, releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{}); err != nil || !observation.Converged {
		t.Fatalf("unmarked snapshot of an unfinished init = %+v, %v", observation, err)
	}
	// The project is read before the init finishes and the instance after it:
	// the first instance read saw the unfinished init.
	id, _ := config.ReadYardID(home, "work")
	finished := incus.Instances[key]
	finished.Config = maps.Clone(finished.Config)
	finished.Config["user.subyard.initialized"], finished.Config[domain.YardIDKey] = "true", id
	incus.Reconcile.Instance = finished
	owner.cli.options.Incus = unfinishedFirstIncus{incus}
	left = &yardIDsActivation{cli: owner.cli.releaseActivationOperation(releasetransition.ProcessRequest{ConfigHome: home}), home: home}
	if observation, err := left.Observe(ctx, releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{}); err != nil || !observation.Converged {
		t.Fatalf("project read before an init finished = %+v, %v", observation, err)
	}
}

// unfinishedFirstIncus answers the first instance read before the init
// finished; the reconcile state carries the instance after it.
type unfinishedFirstIncus struct{ *testkit.Incus }

func (fake unfinishedFirstIncus) Instance(ctx context.Context, project, name string) (ports.InstanceInfo, error) {
	instance, err := fake.Incus.Instance(ctx, project, name)
	if err == nil {
		instance.Config = maps.Clone(instance.Config)
		instance.Config["user.subyard.initialized"] = "false"
		delete(instance.Config, domain.YardIDKey)
	}
	return instance, err
}

func TestYardIDsActivationLeavesLegacyContinuationNativeStateUnmarked(t *testing.T) {
	owner, incus, home, _ := yardIDsFixture(t, "")
	ctx := context.Background()
	if err := owner.Reconcile(ctx, releasetransition.ReleaseLinks{}); err != nil {
		t.Fatal(err)
	}
	if id, err := config.ReadYardID(home, "work"); err != nil || id == "" {
		t.Fatalf("ID = %q, %v", id, err)
	}
	if len(incus.ConfigUpdates) != 0 || len(incus.ProjectUpdates) != 0 {
		t.Fatalf("unowned native state was marked: %+v %+v", incus.ConfigUpdates, incus.ProjectUpdates)
	}
	if observation, err := owner.Observe(ctx, releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{}); err != nil || !observation.Converged {
		t.Fatalf("observation = %+v, %v", observation, err)
	}
}

func TestYardIDsActivationAdoptsAndRestoresNativeMarkers(t *testing.T) {
	owner, incus, home, work := yardIDsFixture(t, "1")
	key := work.IncusProject + "/" + work.YardInstanceName
	// The identity record was lost; the instance still carries the yard's ID.
	instance := incus.Instances[key]
	instance.Config[domain.YardIDKey], instance.LocalConfig[domain.YardIDKey] = yardIDOne, yardIDOne
	incus.Instances[key], incus.Reconcile.Instance = instance, instance
	if err := owner.Reconcile(context.Background(), releasetransition.ReleaseLinks{}); err != nil {
		t.Fatal(err)
	}
	if id, _ := config.ReadYardID(home, "work"); id != yardIDOne || incus.Reconcile.ProjectConfig[domain.YardIDKey] != yardIDOne {
		t.Fatalf("ID = %q, project %v", id, incus.Reconcile.ProjectConfig)
	}
}

func TestResolveYardIDsKeepsAnIDWithTheYardWhoseMarkerCarriesIt(t *testing.T) {
	minted := 0
	mint := func() (string, error) { minted++; return "minted", nil }
	targets := []yardIDTarget{
		// A copied identity record: only b's instance carries the ID.
		{name: "a", local: yardIDOne},
		{name: "b", local: yardIDOne, instance: true, instanceID: yardIDOne},
		// A record that differs from the yard's own marker yields to it.
		{name: "c", local: yardIDTwo, project: true, projectID: "2d0e9f8a-3b4c-4d5e-9f0a-1b2c3d4e5f60"},
		{name: "d"},
	}
	resolved, err := resolveYardIDs(targets, mint)
	if err != nil {
		t.Fatal(err)
	}
	if resolved["b"] != yardIDOne || resolved["a"] != "minted" || resolved["c"] != "2d0e9f8a-3b4c-4d5e-9f0a-1b2c3d4e5f60" || resolved["d"] != "minted" || minted != 2 {
		t.Fatalf("resolved = %v (minted %d)", resolved, minted)
	}
	// Two instances carrying one ID: the yard that also records it keeps it.
	resolved, _ = resolveYardIDs([]yardIDTarget{
		{name: "a", instance: true, instanceID: yardIDOne},
		{name: "b", local: yardIDOne, instance: true, instanceID: yardIDOne},
	}, mint)
	if resolved["b"] != yardIDOne || resolved["a"] != "minted" {
		t.Fatalf("resolved = %v", resolved)
	}
}

func TestInitRefusesNewYardNamesOfTheYardIDForm(t *testing.T) {
	f := newFixture(t, withWorkingDir(""))
	program := f.New(Options{RepositoryRoot: f.Root, Environment: f.Environment, Stdout: &strings.Builder{}, Stderr: &strings.Builder{}})
	if _, _, err := program.loadInitContext(yardIDOne, true, nil); !errors.Is(err, errYardNameIDShape) {
		t.Fatalf("init = %v", err)
	}
}

func TestStrictNativeInspectorsAcceptTheStableYardIDMarker(t *testing.T) {
	t.Run("legacy continuation instance", func(t *testing.T) {
		for value, accepted := range map[string]bool{yardIDOne: true, "work": false} {
			_, fake, runtime, _ := registeredIngressOwner(t)
			instance := &fake.Reconcile.Instance
			instance.LocalConfig[domain.YardIDKey], instance.Config[domain.YardIDKey] = value, value
			_, _, err := runtime.InspectLegacyContinuation(context.Background())
			refused := err != nil && strings.Contains(err.Error(), `unsupported instance configuration key "`+domain.YardIDKey+`"`)
			if refused == accepted {
				t.Fatalf("%s: %v", value, err)
			}
		}
	})
	t.Run("stamped adopted project", func(t *testing.T) {
		_, execution, fake := adoptionFixture(t)
		runtime := execution.platform.(reconcileruntime.Runtime)
		_, _, metadata, _, err := runtime.InspectYardAdoption(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		maps.Copy(fake.Reconcile.ProjectConfig, metadata)
		fake.Reconcile.ProjectConfig[domain.YardIDKey] = yardIDOne
		if _, _, _, before, err := runtime.InspectYardAdoption(context.Background()); err != nil || before[domain.YardIDKey] != yardIDOne {
			t.Fatalf("marked adopted project: %v", err)
		}
		fake.Reconcile.ProjectConfig[domain.YardIDKey] = "work"
		if _, _, _, _, err := runtime.InspectYardAdoption(context.Background()); err == nil || !strings.Contains(err.Error(), "partial, foreign or conflicting project ownership") {
			t.Fatalf("malformed marker: %v", err)
		}
	})
}

func TestYardIDsActivationLeavesAForeignOperatorsProjectUnmarked(t *testing.T) {
	owner, incus, _, _ := yardIDsFixture(t, "1")
	incus.Reconcile.ProjectConfig["user.subyard.data_home"] = "/foreign/data"
	if err := owner.Reconcile(context.Background(), releasetransition.ReleaseLinks{}); err != nil {
		t.Fatal(err)
	}
	if len(incus.ConfigUpdates) != 0 || len(incus.ProjectUpdates) != 0 {
		t.Fatalf("foreign project was marked: %+v %+v", incus.ConfigUpdates, incus.ProjectUpdates)
	}
}

// A copied yard directory carries another yard's record: the copy gets its own
// ID and never acts on the original's instance.
func TestCopiedIdentityRecordIsReplacedAndOwnsNothing(t *testing.T) {
	owner, incus, home, work := yardIDsFixture(t, "1")
	ctx := context.Background()
	if err := owner.Reconcile(ctx, releasetransition.ReleaseLinks{}); err != nil {
		t.Fatal(err)
	}
	id, _ := config.ReadYardID(home, "work")
	writeConfigCommandFile(t, filepath.Join(home, "yards", "copy", "config.env"), "SSH_PORT=2230\n")
	writeConfigCommandFile(t, config.YardIdentityPath(home, "copy"), `{"schema":1,"id":"`+id+`"}`+"\n")
	copied, err := owner.cli.loadNativeTargetContext("copy", home, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	marked := incus.Instances[work.IncusProject+"/"+work.YardInstanceName].Config
	if yards.LocalID(copied.Context) != "" || domain.YardMarkerOwned(marked, "user.subyard.name", "copy", id) {
		t.Fatal("a copied record claimed the original yard's instance")
	}
	if err := owner.cli.initYardID(ctx, copied, false); err != nil {
		t.Fatal(err)
	}
	if again, _ := config.ReadYardID(home, "copy"); again == id || !domain.YardIDShape(again) {
		t.Fatalf("copy ID = %q", again)
	}
	if kept, _ := config.ReadYardID(home, "work"); kept != id || yards.LocalID(work) != id {
		t.Fatalf("original ID = %q", kept)
	}
}

func TestYardIDsActivationRecordsFlatLayoutYards(t *testing.T) {
	owner, _, home, work := yardIDsFixture(t, "1")
	ctx := context.Background()
	flat := filepath.Join(home, "yards", "work.env")
	if err := os.Rename(filepath.Join(home, "yards", "work", "config.env"), flat); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(home, "yards", "work")); err != nil {
		t.Fatal(err)
	}
	if err := owner.Reconcile(ctx, releasetransition.ReleaseLinks{}); err != nil {
		t.Fatal(err)
	}
	if id, err := config.ReadYardID(home, "work"); err != nil || id == "" || yards.LocalID(work) != id {
		t.Fatalf("flat yard ID = %q, %v", id, err)
	}
	if observation, err := owner.Observe(ctx, releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{}); err != nil || !observation.Converged {
		t.Fatalf("observation = %+v, %v", observation, err)
	}
}

func TestYardIDsActivationSkipsAYardNamedLikeAnIDWithAWarning(t *testing.T) {
	owner, _, home, _ := yardIDsFixture(t, "1")
	ctx := context.Background()
	if err := owner.Reconcile(ctx, releasetransition.ReleaseLinks{}); err != nil {
		t.Fatal(err)
	}
	writeConfigCommandFile(t, filepath.Join(home, "yards", yardIDOne, "config.env"), "SSH_PORT=2231\n")
	observation, err := owner.Observe(ctx, releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
	if err != nil || !observation.Converged || len(observation.Warnings) != 1 || !strings.Contains(observation.Warnings[0], "form of a stable yard ID") {
		t.Fatalf("observation = %+v, %v", observation, err)
	}
	if err := owner.Reconcile(ctx, releasetransition.ReleaseLinks{}); err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Lstat(config.YardIdentityPath(home, yardIDOne)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("UUID-named yard got an identity: %v", statErr)
	}
	if loaded, err := owner.cli.loadNativeTargetContext(yardIDOne, home, nil, ""); err != nil || yards.LocalID(loaded.Context) != "" {
		t.Fatalf("UUID-named yard = %v", err)
	}
}

func TestHardCleanupRequiresTheInstancesOwnNameMarker(t *testing.T) {
	yard := domain.Context{YardName: "work", IncusBridge: "subyard-br"}
	own := map[string]string{"user.subyard.managed": "true", "user.subyard.name": "work", "user.subyard.bridge": "subyard-br"}
	instance := ports.InstanceInfo{Config: maps.Clone(own), LocalConfig: maps.Clone(own)}
	if err := hardCleanupOwnsInstance(yard, "", instance); err != nil {
		t.Fatal(err)
	}
	// The name marker only inherited from a profile is not ownership.
	delete(instance.LocalConfig, "user.subyard.name")
	if err := hardCleanupOwnsInstance(yard, "", instance); err == nil {
		t.Fatal("an inherited name marker passed the hard cleanup guard")
	}
	instance.LocalConfig["user.subyard.name"] = "work"
	instance.Config[domain.YardIDKey], instance.LocalConfig[domain.YardIDKey] = yardIDTwo, yardIDTwo
	if err := hardCleanupOwnsInstance(yard, yardIDOne, instance); err == nil {
		t.Fatal("another yard ID passed the hard cleanup guard")
	}
	if err := hardCleanupOwnsInstance(yard, yardIDTwo, instance); err != nil {
		t.Fatal(err)
	}
}

// keys reports a yard identity it cannot rely on, so a move refuses an
// assignment that may name the yard by that ID.
func TestKeysYardIDReportsAnUnreliableIdentity(t *testing.T) {
	home := testkit.TempDir(t)
	work := domain.Context{YardName: "work", Paths: domain.RuntimePaths{ConfigHome: home}}
	if id, err := yards.KeysID(work); id != "" || err != nil {
		t.Fatalf("yard without a record = %q, %v; want no ID", id, err)
	}
	writeConfigCommandFile(t, config.YardIdentityPath(home, "work"), `{"schema":1,"id":"`+yardIDOne+`"}`+"\n")
	if id, err := yards.KeysID(work); id != yardIDOne || err != nil {
		t.Fatalf("yard with its record = %q, %v; want %s", id, err, yardIDOne)
	}
	writeConfigCommandFile(t, config.YardIdentityPath(home, "copy"), `{"schema":1,"id":"`+yardIDOne+`"}`+"\n")
	if id, err := yards.KeysID(work); id != "" || err == nil {
		t.Fatalf("yard whose ID another yard records = %q, %v; want an error", id, err)
	}
	writeConfigCommandFile(t, config.YardIdentityPath(home, "work"), "{not json\n")
	if id, err := yards.KeysID(work); id != "" || err == nil {
		t.Fatalf("yard with an unreadable record = %q, %v; want an error", id, err)
	}
}
