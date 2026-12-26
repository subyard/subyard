package migration

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/testkit"
)

// openClawDocker answers the cleanup from files: "all" and "running" list
// container names, "down" stops the daemon, "stuck" keeps containers running.
const openClawDocker = `#!/bin/sh
cd "$FAKE_DOCKER" || exit 3
echo "$*" >> log
case "$1" in
  info) [ ! -e down ] ;;
  ps) case "$*" in *staging=1*) kind=staging ;; *) kind=qa ;; esac
      case " $* " in *" -a "*) list=all ;; *) list=running ;; esac
      grep "$kind" "$list" || true ;;
  stop) [ ! -e stuck ] || exit 1
        grep -vx "$2" running > next || true; mv next running ;;
  *) exit 9 ;;
esac
`

func openClawGuest(t *testing.T) (guestFixture, func(action string, approved ...string) (int, string)) {
	t.Helper()
	fixture := newGuestFixture(t, nil)
	fixture.state = testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(fixture.bin, "docker"), []byte(openClawDocker), 0o755)
	for _, name := range []string{"grep", "mv"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, filepath.Join(fixture.bin, name), []byte("#!/bin/sh\nexec "+path+" \"$@\"\n"), 0o755)
	}
	return fixture, func(action string, approved ...string) (int, string) {
		t.Helper()
		program, err := retiredGuestProgram("../..", "retired/openclaw-guest-cleanup.py")
		if err != nil {
			t.Fatal(err)
		}
		arguments := []string{"-", action, "dev"}
		if action == "apply" {
			arguments = append(arguments, strings.Join(approved, ","))
		}
		command := exec.Command(filepath.Join(fixture.bin, "python3"), arguments...)
		command.Env = []string{"PATH=" + fixture.bin, "SUBYARD_GUEST_TEST_ROOT=" + fixture.root, "FAKE_DOCKER=" + fixture.state}
		command.Stdin = bytes.NewReader(program)
		output, err := command.Output()
		if err != nil && command.ProcessState == nil {
			t.Fatal(err)
		}
		return command.ProcessState.ExitCode(), string(output)
	}
}

func (fixture guestFixture) setDocker(t *testing.T, name, content string) {
	t.Helper()
	testkit.WriteFile(t, filepath.Join(fixture.state, name), []byte(content), 0o600)
}

func TestOpenClawCleanupStopsContainersAndKeepsData(t *testing.T) {
	fixture, run := openClawGuest(t)
	fixture.setDocker(t, "all", "subyard-staging-canonical\nsubyard-staging-old\nsubyard-qa-broker\n")
	fixture.setDocker(t, "running", "subyard-staging-canonical\nsubyard-qa-broker\n")
	for path, content := range map[string]string{
		"srv/staging/canonical/zone.env": "zone", "srv/qa-pool/data/db": "pool",
		"srv/env-secrets/staging-canonical/staging.env": "bot", "srv/env-secrets/staging-site/profile.env": "a project's own file",
		"etc/subyard/openclaw-l1.md": "guide", "home/dev/.config/systemd/user/docker.service": "unit",
	} {
		fixture.write(t, path, content)
	}
	left := "left container subyard-qa-broker\nleft container subyard-staging-canonical\nleft container subyard-staging-old\n" +
		"left data /srv/staging\nleft data /srv/qa-pool\nleft data /srv/env-secrets/staging-canonical\nleft service rootless-docker\n"
	if code, output := run("assess"); code != retiredGuestPending || output != "running\n"+left {
		t.Fatalf("assess %d: %s", code, output)
	}
	// Nothing outside the approved group happens, and a stuck container fails the cleanup.
	if code, _ := run("apply"); code != 0 || !strings.Contains(fixture.dockerFile(t, "running"), "qa-broker") {
		t.Fatalf("unapproved apply %d", code)
	}
	fixture.setDocker(t, "stuck", "")
	if code, _ := run("apply", "running"); code != 1 {
		t.Fatalf("a running container passed: %d", code)
	}
	if err := os.Remove(filepath.Join(fixture.state, "stuck")); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if code, _ := run("apply", "running"); code != 0 || strings.TrimSpace(fixture.dockerFile(t, "running")) != "" {
			t.Fatalf("apply %d: %s", code, fixture.dockerFile(t, "running"))
		}
	}
	if code, output := run("assess"); code != 0 || output != left {
		t.Fatalf("after apply %d: %s", code, output)
	}
	if fixture.read(t, "srv/staging/canonical/zone.env") != "zone" || fixture.read(t, "srv/qa-pool/data/db") != "pool" || strings.Contains("\n"+fixture.dockerFile(t, "log"), "\nrm") {
		t.Fatal("the cleanup deleted operator data")
	}
	fixture.setDocker(t, "down", "")
	if code, _ := run("assess"); code != 3 {
		t.Fatalf("an unanswering Docker proved a clean guest: %d", code)
	}
}

// A yard that never ran the services answers without its Docker.
func TestOpenClawCleanupIgnoresYardsWithoutTheServices(t *testing.T) {
	fixture, run := openClawGuest(t)
	fixture.setDocker(t, "down", "")
	fixture.write(t, "etc/subyard/openclaw-l1.md", "guide")
	if code, output := run("assess"); code != 0 || output != "" {
		t.Fatalf("assess %d: %s", code, output)
	}
}

func (fixture guestFixture) dockerFile(t *testing.T, name string) string {
	t.Helper()
	return guestFixture{root: fixture.state}.read(t, name)
}

// openClawOwner is an update of a host whose yard may still select the profile.
func openClawOwner(t *testing.T, incus *testkit.Incus, data, consumers string, selected bool) *RetiredLeftovers {
	t.Helper()
	owner := retiredOwner(t, incus, &bytes.Buffer{}, data)
	owner.RepositoryRoot = declaring(t, "openclaw")
	load := owner.LoadTargets
	owner.LoadTargets = func(ctx context.Context) ([]RegisteredYardTarget, error) {
		targets, err := load(ctx)
		if selected {
			targets[0].Loaded.EnvironmentProfiles.Requested = []string{"android", "openclaw"}
		}
		targets[0].Loaded.Environment = map[string]string{"SUBYARD_KEYS_CONSUMER_ROOT": consumers}
		return targets, err
	}
	return owner
}

func TestUpdateStopsOpenClawAndTellsTheOperatorOnce(t *testing.T) {
	published := releasetransition.ReleasePair{From: "0.42.1-aaaaaaaaaaaa", Target: "0.43.0-bbbbbbbbbbbb"}
	next := releasetransition.ReleasePair{From: "0.43.0-bbbbbbbbbbbb", Target: "0.44.0-cccccccccccc"}
	running := pendingGuest("running", "left container subyard-qa-broker", "left data /srv/qa-pool", "left data ../escape", "left service rootless-docker")
	incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"fixture/yard": openLITInstance("Running", map[string]string{}, map[string]map[string]string{})}}
	incus.RetiredGuestSteps = []testkit.IncusExecStep{running, {}, running, {}}
	data, consumers := t.TempDir(), testkit.TempDir(t)
	guestFixture{root: consumers}.write(t, "staging/canonical.env", "secret")
	observe := func(owner *RetiredLeftovers, pair releasetransition.ReleasePair) releasetransition.V2ActivationObservation {
		t.Helper()
		observed, err := owner.Observe(context.Background(), pair, releasetransition.ReleaseLinks{})
		if err != nil || !observed.Converged || slices.ContainsFunc(observed.Warnings, func(text string) bool { return len(text) > 512 }) {
			t.Fatalf("observation: %+v %v", observed, err)
		}
		return observed
	}
	want := []string{
		"credential files of the removed openclaw stay on this host; yard keys list shows their credentials, and yard keys delete ID deletes a credential with its file",
		"yard default: a rootless Docker service that openclaw installed for user dev can still run; remove it with: yard -Y default shell -- dockerd-rootless-setuptool.sh uninstall",
		"yard default: openclaw left data in the yard, which Subyard keeps; when you no longer need them, delete them with: yard -Y default shell --root -- rm -r /srv/qa-pool",
		"yard default: openclaw left stopped containers in the yard, which Subyard keeps; when you no longer need them, delete them with: yard -Y default shell --root -- docker rm subyard-qa-broker",
		"yard default: the openclaw profile no longer exists in Subyard and its selection is ignored; its tools stay in the yard; remove the selection with: yard -Y default profile disable openclaw",
	}
	plan := []string{"yard default: stop the running openclaw containers; the containers and their data stay"}
	// A rollback to the published release can start the containers again, so
	// every update from it checks the guest; later updates stay silent.
	for range 2 {
		owner := openClawOwner(t, incus, data, consumers, true)
		if observed := observe(owner, published); !slices.Equal(observed.Planned, plan) || !slices.Equal(observed.Warnings, want) {
			t.Fatalf("update from the published release: %q\n%s", observed.Planned, strings.Join(observed.Warnings, "\n"))
		}
		if err := owner.Reconcile(context.Background(), releasetransition.ReleaseLinks{}); err != nil {
			t.Fatal(err)
		}
	}
	calls := len(incus.RetiredGuestCalls)
	for _, pair := range []releasetransition.ReleasePair{next, {From: published.Target, Target: published.Target}} {
		if observed := observe(openClawOwner(t, incus, data, consumers, true), pair); len(observed.Planned)+len(observed.Warnings) != 0 {
			t.Fatalf("told again: %+v", observed)
		}
	}
	if calls != 4 || len(incus.RetiredGuestCalls) != calls {
		t.Fatalf("guest calls: %d then %d", calls, len(incus.RetiredGuestCalls))
	}
}

func TestUpdateOfAStoppedOrUnrelatedYard(t *testing.T) {
	for _, test := range []struct {
		status   string
		selected bool
		warnings int
	}{{"Stopped", true, 2}, {"Stopped", false, 0}, {"Running", true, 1}, {"Running", false, 0}} {
		incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"fixture/yard": openLITInstance(test.status, map[string]string{}, map[string]map[string]string{})}}
		observed, err := observe(openClawOwner(t, incus, t.TempDir(), "", test.selected))
		if err != nil || !observed.Converged || len(observed.Planned) != 0 || len(observed.Warnings) != test.warnings {
			t.Fatalf("%+v: %+v %v", test, observed, err)
		}
	}
}

func TestLongRetiredNoticesStayWithinTheProtocol(t *testing.T) {
	owner := openClawOwner(t, &testkit.Incus{}, t.TempDir(), "", true)
	targets, err := owner.LoadTargets(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	targets[0].Loaded.Context = domain.Context{YardName: strings.Repeat("y", 63), DevUser: "dev"}
	var names []string
	for range 12 {
		names = append(names, "subyard-staging-"+strings.Repeat("z", 100))
	}
	components, err := profile.LoadRetired(owner.RepositoryRoot)
	if err != nil {
		t.Fatal(err)
	}
	for _, notice := range retiredNotices(targets[0].Loaded, components[0], map[string][]string{"container": names, "data": names}, true) {
		if len(notice) > 512 {
			t.Fatalf("%d characters: %s", len(notice), notice)
		}
	}
}
