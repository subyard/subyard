package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/adapters/releaseruntime"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/testkit"
)

// The fake hop launcher records how it was started and exits as told.
const updatePathLauncher = `#!/bin/sh
printf '%s\n' "$*" >"$WALK_LOG"
printf '%s %s %s\n' "$SUBYARD_UPDATE_PATH" "${YARD_ENGINE_PATH:-unset}" "$SUBYARD_OPERATION_ID" >>"$WALK_LOG"
printf 'child update\n'
exit "${WALK_EXIT:-0}"
`

func updatePathExecution(t *testing.T, status releasetransition.PublicStatus) (*releaseExecution, string) {
	t.Helper()
	root := testkit.TempDir(t)
	launcher := filepath.Join(root, "runtime", "current", "bin", "yard")
	if err := os.MkdirAll(filepath.Dir(launcher), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, launcher, []byte(updatePathLauncher), 0o700)
	return &releaseExecution{
		yard: "default",
		prepared: releaseruntime.Prepared{
			Action: "update.activate", ActiveLauncher: launcher, TargetVersion: "0.40.1",
			UpdatePath: []string{"0.29.0", "0.40.1", "0.45.0"},
		},
		inspection: &releasetransition.Inspection{Outcome: &releasetransition.Outcome{Status: status}},
	}, root
}

func TestUpdatePathContinuesOnlyAfterAReadyHop(t *testing.T) {
	execution, root := updatePathExecution(t, releasetransition.StatusReady)
	got := execution.updatePathContinuation([]string{"--offline", "--version", "0.45.0"}, true)
	want := []string{"-Y", "default", "update", "--version", "0.45.0", "--runtime-root", filepath.Join(root, "runtime"), "--offline", "--yes"}
	if !slices.Equal(got, want) {
		t.Fatalf("continuation = %q, want %q", got, want)
	}
	if got := execution.updatePathContinuation(nil, false); slices.Contains(got, "--offline") || slices.Contains(got, "--yes") {
		t.Fatalf("online interactive continuation = %q", got)
	}
	if !execution.hopReady() {
		t.Fatal("a ready hop is not ready")
	}
	for name, change := range map[string]func(*releaseExecution){
		"not ready": func(execution *releaseExecution) {
			execution.inspection.Outcome.Status = releasetransition.StatusMigrationRequired
		},
		"unverified": func(execution *releaseExecution) { execution.inspection = nil },
	} {
		execution, _ := updatePathExecution(t, releasetransition.StatusReady)
		change(execution)
		if execution.hopReady() {
			t.Errorf("%s: hop is ready", name)
		}
	}
	for name, change := range map[string]func(*releaseExecution){
		"direct":      func(execution *releaseExecution) { execution.prepared.UpdatePath = nil },
		"other hop":   func(execution *releaseExecution) { execution.prepared.TargetVersion = "0.45.0" },
		"rollback":    func(execution *releaseExecution) { execution.prepared.Action = "update.rollback" },
		"repair only": func(execution *releaseExecution) { execution.prepared.Action = "update.check" },
	} {
		execution, _ := updatePathExecution(t, releasetransition.StatusReady)
		change(execution)
		if got := execution.updatePathContinuation(nil, false); got != nil {
			t.Errorf("%s: continued with %q", name, got)
		}
	}
}

func TestUpdatePathContinuationRunsTheHopLauncher(t *testing.T) {
	for _, exit := range []string{"0", "3"} {
		execution, root := updatePathExecution(t, releasetransition.StatusReady)
		log := filepath.Join(root, "walk.log")
		var output bytes.Buffer
		env := map[string]string{"PATH": os.Getenv("PATH"), "WALK_LOG": log, "WALK_EXIT": exit,
			"YARD_ENGINE_PATH": "/stale/engine", "SUBYARD_OPERATION_ID": "op-parent"}
		cli := &CLI{options: Options{Program: "yard", Stdout: &output, Stderr: &output, Stdin: strings.NewReader("")}, env: env, baseEnv: env}
		arguments := execution.updatePathContinuation(nil, true)
		code := cli.continueUpdatePath(t.Context(), execution, arguments)
		recorded, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		wantLog := strings.Join(arguments, " ") + "\n0.29.0,0.40.1,0.45.0 unset "
		if !strings.HasPrefix(string(recorded), wantLog) || strings.Contains(string(recorded), "op-parent") {
			t.Fatalf("hop launcher saw %q, want %q", recorded, wantLog)
		}
		text := output.String()
		if !strings.Contains(text, "Continuing update path v0.29.0 -> v0.40.1 -> v0.45.0, 2 steps with the v0.40.1 launcher.") ||
			!strings.Contains(text, "child update") {
			t.Fatalf("output:\n%s", text)
		}
		if exit == "0" && code != 0 {
			t.Fatalf("successful hop returned %d:\n%s", code, text)
		}
		if exit == "3" && (code != 3 || !strings.Contains(text, "stopped after v0.40.1; next: yard update --version 0.45.0")) {
			t.Fatalf("failed hop returned %d:\n%s", code, text)
		}
	}
}

// The hop release's launcher records the continuation it is asked to run. It
// has a pending profile, which only the last release of the path provisions.
const walkHopLauncher = `#!/bin/sh
case " $* " in
*" profile list "*) printf '{"schemaVersion":1,"profiles":[{"name":"synthetic","selected":true,"eligible":true,"provisionable":true,"convergence":"changes-required"}]}\n'; exit ;;
*" provision "*) printf '%s\n' "$*" >>"$WALK_LOG.provision"; exit ;;
esac
case " $* " in *" update "*) ;; *) exit 0 ;; esac
printf '%s\n%s\n' "$*" "$SUBYARD_UPDATE_PATH" >"$WALK_LOG"
exit "${WALK_EXIT:-0}"
`

const walkTargetEngine = `#!/bin/sh
[ "$1" = --version ] || exit 64
printf 'yard-engine 1.3.0\n'
`

const walkInstaller = `#!/bin/sh
set -eu
bundle=
while [ "$#" -gt 0 ]; do
  case "$1" in --runtime-root) root=$2; shift 2 ;; --bundle) bundle=$2; shift 2 ;; --publish-only) shift ;; *) shift ;; esac
done
case "$bundle" in
*/1.3.0/*)
  destination="$root/releases/1.3.0-f16d05ec6b29"
  install -d -m 0700 "$destination/bin" "$destination/config"
  install -m 0700 "$UPDATE_FOLLOWUP_REPOSITORY/target-engine" "$destination/bin/yard-engine"
  install -m 0600 "$UPDATE_FOLLOWUP_REPOSITORY/config/release-update-path.json" "$destination/config/release-update-path.json"
  (cd "$destination"; sha256sum ./bin/yard-engine ./config/release-update-path.json > runtime-files.sha256)
  printf 'releases/1.3.0-f16d05ec6b29\n' ;;
*)
  destination="$root/releases/1.2.3-f16d05ec6b29"
  install -d -m 0700 "$destination/bin" "$destination/config"
  install -m 0700 "$UPDATE_FOLLOWUP_REPOSITORY/followup-engine" "$destination/bin/yard-engine"
  install -m 0700 "$UPDATE_FOLLOWUP_REPOSITORY/hop-launcher" "$destination/bin/yard"
  install -m 0600 "$UPDATE_FOLLOWUP_REPOSITORY/config/release-transition.json" "$destination/config/release-transition.json"
  (cd "$destination"; sha256sum ./bin/yard ./bin/yard-engine ./config/release-transition.json > runtime-files.sha256)
  printf 'releases/1.2.3-f16d05ec6b29\n' ;;
esac
`

// newUpdatePathWalkFixture serves target v1.3.0, whose sealed table routes the
// installed v1.2.2 through the v1.2.3 hop of the update follow-up fixture.
func newUpdatePathWalkFixture(t *testing.T, scenario, exit, table string) (*cliFixture, string, []string, string, string) {
	t.Helper()
	cliFixture, root, environment, runtimeRoot := newUpdateFollowupFixture(t)
	name := "subyard-1.3.0-linux-" + runtime.GOARCH + ".tar.gz"
	for _, suffix := range []string{"", ".sha256", ".manifest.json", ".provenance.json"} {
		writeCLIFile(t, filepath.Join(root, "release", name+suffix), "fixture", 0o600)
	}
	writeCLIFile(t, filepath.Join(root, "target-engine"), walkTargetEngine, 0o700)
	writeCLIFile(t, filepath.Join(root, "config", "release-update-path.json"), table, 0o600)
	writeCLIFile(t, filepath.Join(root, "hop-launcher"), walkHopLauncher, 0o700)
	writeCLIFile(t, filepath.Join(root, "scripts", "install-runtime-release.sh"), walkInstaller, 0o700)
	log := filepath.Join(root, "walk.log")
	environment = append(environment, "UPDATE_FOLLOWUP_SCENARIO="+scenario, "WALK_LOG="+log, "WALK_EXIT="+exit)
	return cliFixture, root, environment, runtimeRoot, log
}

const oneHopTable = `{"schemaVersion":1,"minimumSourceVersion":"0.1.0","boundaries":[{"anchor":"1.2.3","hop":"1.2.3"}]}`

func TestUpdateCommandWalksThroughTheHop(t *testing.T) {
	for _, test := range []struct {
		name, scenario, exit string
		code                 int
		continued            bool
	}{
		{name: "ready hop", scenario: "single", exit: "0", continued: true},
		{name: "continuation fails", scenario: "single", exit: "3", code: 3, continued: true},
		{name: "after activation repair", scenario: "automation", exit: "0", continued: true},
		{name: "activation repair fails", scenario: "drift", exit: "0", code: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			cliFixture, root, environment, runtimeRoot, log := newUpdatePathWalkFixture(t, test.scenario, test.exit, oneHopTable)
			arguments := []string{"update", "--version", "1.3.0", "--runtime-root", runtimeRoot, "--yes"}
			var stdout, stderr bytes.Buffer
			program := cliFixture.New(Options{RepositoryRoot: root, Environment: environment, Arguments: arguments,
				WorkingDir: root, Stdin: strings.NewReader(""), Prompt: &testkit.Prompt{}, Stdout: &stdout, Stderr: &stderr})
			code := program.Run(context.Background())
			output := stdout.String() + stderr.String()
			if code != test.code {
				t.Fatalf("code=%d want=%d\n%s", code, test.code, output)
			}
			if !strings.Contains(output, "Update path: v1.2.2 -> v1.2.3 -> v1.3.0, 2 steps") {
				t.Fatalf("plan did not name the path:\n%s", output)
			}
			if current, err := os.Readlink(filepath.Join(runtimeRoot, "current")); err != nil || current != "releases/1.2.3-f16d05ec6b29" {
				t.Fatalf("hop not active: %q, %v", current, err)
			}
			if repaired := strings.Contains(output, "Current release repair"); repaired != (test.scenario != "single") {
				t.Fatalf("activation repair ran=%t:\n%s", repaired, output)
			}
			if provisioned, err := os.ReadFile(log + ".provision"); err == nil || strings.Contains(output, "Profile synthetic") {
				t.Fatalf("the hop handled a pending profile: %q\n%s", provisioned, output)
			}
			recorded, err := os.ReadFile(log)
			if !test.continued {
				if err == nil {
					t.Fatalf("not-ready hop continued: %q", recorded)
				}
				if !strings.Contains(output, "update path v1.2.2 -> v1.2.3 -> v1.3.0, 2 steps is incomplete: v1.2.3 is not ready; next: yard update --version 1.3.0") {
					t.Fatalf("remaining path not reported:\n%s", output)
				}
				return
			}
			want := fmt.Sprintf("-Y default update --version 1.3.0 --runtime-root %s --yes\n1.2.2,1.2.3,1.3.0\n", runtimeRoot)
			if err != nil || string(recorded) != want {
				t.Fatalf("continuation = %q, %v; want %q\n%s", recorded, err, want, output)
			}
		})
	}
}

// An interrupted first hop leaves its journal unfinished. Updating to the
// target again resumes that exact journal, rather than replacing it, then
// continues; a plain update resumes it and suggests running again.
func TestUpdateCommandResumesAnInterruptedHop(t *testing.T) {
	const twoHopTable = `{"schemaVersion":1,"minimumSourceVersion":"0.1.0","boundaries":[{"anchor":"1.2.3","hop":"1.2.3"},{"anchor":"1.2.4","hop":"1.2.4"}]}`
	for _, plain := range []bool{false, true} {
		cliFixture, root, environment, runtimeRoot, log := newUpdatePathWalkFixture(t, "interrupt", "0", twoHopTable)
		run := func(arguments ...string) (int, string) {
			var stdout, stderr bytes.Buffer
			program := cliFixture.New(Options{RepositoryRoot: root, Environment: environment,
				Arguments:  append(append([]string{"update"}, arguments...), "--runtime-root", runtimeRoot, "--yes"),
				WorkingDir: root, Stdin: strings.NewReader(""), Prompt: &testkit.Prompt{}, Stdout: &stdout, Stderr: &stderr})
			return program.Run(context.Background()), stdout.String() + stderr.String()
		}
		code, output := run("--version", "1.3.0")
		if code == 0 || !strings.Contains(output, "update path v1.2.2 -> v1.2.3 -> v1.2.4 -> v1.3.0, 3 steps is incomplete: v1.2.3 is not ready; next: yard update --version 1.3.0") {
			t.Fatalf("interrupted hop: code=%d\n%s", code, output)
		}
		journalPath := filepath.Join(environmentValue(environment, "SUBYARD_CONFIG_HOME"), "release-transition", "v2", "journal.json")
		journal, err := releasetransition.ParseJournal(mustReadCLIFile(t, journalPath))
		if err != nil || journal.Checkpoint == releasetransition.JournalComplete || journal.Goal.Target != "1.2.3-f16d05ec6b29" {
			t.Fatalf("interrupted hop left journal %+v, %v", journal, err)
		}
		if _, err := os.Stat(log); err == nil {
			t.Fatal("interrupted hop continued")
		}
		if plain {
			code, output = run()
			if code != 0 || !strings.Contains(output, "Next: run yard update again to check for and install a newer release; an interrupted update path continues from here") {
				t.Fatalf("plain resume: code=%d\n%s", code, output)
			}
		} else {
			code, output = run("--version", "1.3.0")
			want := fmt.Sprintf("-Y default update --version 1.3.0 --runtime-root %s --yes\n1.2.2,1.2.3,1.2.4,1.3.0\n", runtimeRoot)
			if recorded, err := os.ReadFile(log); code != 0 || err != nil || string(recorded) != want {
				t.Fatalf("resume to target: code=%d continuation=%q, %v; want %q\n%s", code, recorded, err, want, output)
			}
		}
		resumed, err := releasetransition.ParseJournal(mustReadCLIFile(t, journalPath))
		if err != nil || resumed.Transaction != journal.Transaction || resumed.Checkpoint != releasetransition.JournalComplete {
			t.Fatalf("plain=%t did not complete the exact journal %s: %+v, %v\n%s", plain, journal.Transaction, resumed, err, output)
		}
	}
}

// finishFirstInstaller publishes the bundle's version with the follow-up engine.
const finishFirstInstaller = `#!/bin/sh
set -eu
while [ "$#" -gt 0 ]; do
  case "$1" in --runtime-root) root=$2; shift 2 ;; --bundle) bundle=$2; shift 2 ;; --publish-only) shift ;; *) shift ;; esac
done
version=$(basename "$(dirname "$bundle")")
destination="$root/releases/$version-f16d05ec6b29"
install -d -m 0700 "$destination/bin" "$destination/config"
sed "s/yard-engine 1\\.2\\.3/yard-engine $version/" "$UPDATE_FOLLOWUP_REPOSITORY/followup-engine" > "$destination/bin/yard-engine"
chmod 0700 "$destination/bin/yard-engine"
install -m 0600 "$UPDATE_FOLLOWUP_REPOSITORY/config/release-transition.json" "$destination/config/release-transition.json"
(cd "$destination"; sha256sum ./bin/yard-engine ./config/release-transition.json > runtime-files.sha256)
printf 'releases/%s-f16d05ec6b29\n' "$version"
`

// Below the minimum release a newer release never replaces an unfinished
// update, whether yard update, an offline update or the installer selects it.
// The commands the refusal prints work as printed: the first finishes the
// exact unfinished journal, and only the next ones start another update.
func TestUpdateBelowTheMinimumFinishesItsUnfinishedUpdateFirst(t *testing.T) {
	const installed, unfinished, newest = "0.26.0", "0.27.0", "1.3.0"
	cliFixture, root, environment, runtimeRoot := newUpdateFollowupFixture(t)
	writeCLIFile(t, filepath.Join(root, "scripts", "install-runtime-release.sh"), finishFirstInstaller, 0o700)
	engine := "#!/bin/sh\n[ \"${1:-}\" = --version ] || exit 64\nprintf 'yard-engine " + installed + "\\n'\n"
	source := filepath.Join(runtimeRoot, "releases", installed+"-aaaaaaaaaaaa")
	current := filepath.Join(runtimeRoot, "current")
	if err := errors.Join(os.Rename(filepath.Join(runtimeRoot, "releases", "release-old"), source), os.Remove(current),
		os.Symlink("releases/"+filepath.Base(source), current)); err != nil {
		t.Fatal(err)
	}
	writeCLIFile(t, filepath.Join(source, "bin", "yard-engine"), engine, 0o700)
	writeCLIFile(t, filepath.Join(source, "runtime-files.sha256"), fmt.Sprintf("%x  ./bin/yard-engine\n%x  ./config/release-transition.json\n",
		sha256.Sum256([]byte(engine)), sha256.Sum256([]byte(cliUpdateFixtureRegistry))), 0o600)
	original := http.DefaultTransport
	http.DefaultTransport = latestReleaseTransport{tag: "v" + newest}
	t.Cleanup(func() { http.DefaultTransport = original })
	environment = append(environment, "UPDATE_FOLLOWUP_SCENARIO=interrupt")
	run := func(extra []string, arguments ...string) (int, string) {
		t.Helper()
		for index, argument := range arguments {
			if argument == "--version" {
				serveFixtureRelease(t, root, arguments[index+1])
			}
		}
		var stdout, stderr bytes.Buffer
		program := cliFixture.New(Options{RepositoryRoot: root, Environment: append(slices.Clone(environment), extra...),
			Arguments:  append(slices.Clone(arguments), "--runtime-root", runtimeRoot, "--yes"),
			WorkingDir: root, Stdin: strings.NewReader(""), Prompt: &testkit.Prompt{}, Stdout: &stdout, Stderr: &stderr})
		return program.Run(context.Background()), stdout.String() + stderr.String()
	}
	journalPath := filepath.Join(environmentValue(environment, "SUBYARD_CONFIG_HOME"), "release-transition", "v2", "journal.json")
	journal := func() releasetransition.JournalRecord {
		t.Helper()
		journal, err := releasetransition.ParseJournal(mustReadCLIFile(t, journalPath))
		if err != nil {
			t.Fatal(err)
		}
		return journal
	}
	active := func() string {
		t.Helper()
		link, err := os.Readlink(current)
		if err != nil {
			t.Fatal(err)
		}
		version, _, _ := strings.Cut(strings.TrimPrefix(link, "releases/"), "-")
		return version
	}

	if code, output := run(nil, "update", "--version", unfinished); code == 0 || active() != unfinished ||
		journal().Checkpoint == releasetransition.JournalComplete {
		t.Fatalf("the first update was not interrupted after activation: code=%d\n%s", code, output)
	}
	interrupted, before, activeBefore := journal(), mustReadCLIFile(t, journalPath), active()
	serveFixtureRelease(t, root, newest)
	var printed string
	for name, selection := range map[string]struct {
		environment []string
		arguments   []string
	}{
		"explicit version": {nil, []string{"update", "--version", newest}},
		"check":            {nil, []string{"update", "--version", newest, "--check"}},
		"offline":          {nil, []string{"update", "--version", newest, "--offline"}},
		"installer":        {[]string{releaseruntime.BootstrapDraftInput + "=" + strings.Repeat("a", 64)}, []string{"update", "--version", newest, "--offline"}},
	} {
		code, output := run(selection.environment, selection.arguments...)
		_, next, found := strings.Cut(output, "an unfinished release transition must first be completed by the installed release that started it; next: ")
		next, _, _ = strings.Cut(next, "\n")
		if code == 0 || !found || printed != "" && next != printed {
			t.Fatalf("%s: code=%d next=%q earlier=%q\n%s", name, code, next, printed, output)
		}
		if !bytes.Equal(mustReadCLIFile(t, journalPath), before) || active() != activeBefore {
			t.Fatalf("%s changed the unfinished update", name)
		}
		printed = next
	}

	commands := strings.Split(printed, " && ")
	for index, command := range commands {
		arguments := strings.Fields(command)
		if len(arguments) < 2 || arguments[0] != "yard" {
			t.Fatalf("printed command %q in %q", command, printed)
		}
		code, output := run(nil, arguments[1:]...)
		if code != 0 || journal().Checkpoint != releasetransition.JournalComplete {
			t.Fatalf("printed command %d %q: code=%d\n%s", index, command, code, output)
		}
		if index == 0 && (journal().Transaction != interrupted.Transaction || active() != unfinished) {
			t.Fatalf("%q left journal %s and release %s, want the unfinished %s of %s\n%s",
				command, journal().Transaction, active(), interrupted.Transaction, unfinished, output)
		}
	}
	if active() != newest {
		t.Fatalf("%q ended on %s, want %s", printed, active(), newest)
	}
}

func serveFixtureRelease(t *testing.T, root, version string) {
	t.Helper()
	name := "subyard-" + version + "-linux-" + runtime.GOARCH + ".tar.gz"
	for _, suffix := range []string{"", ".sha256", ".manifest.json", ".provenance.json"} {
		writeCLIFile(t, filepath.Join(root, "release", name+suffix), "fixture", 0o600)
	}
}

func mustReadCLIFile(t *testing.T, path string) []byte {
	t.Helper()
	payload, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return payload
}
