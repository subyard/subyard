package cli

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/testkit"
)

// The golden Run matrix characterizes CLI.Run per command variant: exit code,
// stdout and stderr bytes, prompts, effects through the fakes (adapter
// requests, external tools and fake Incus calls, each in call order, then
// files created, changed or removed below the fixture) and audit records. A refactor that keeps behavior leaves every golden file
// unchanged; an intended change rewrites them with
//
//	go test ./internal/cli -run TestGolden -update
//
// and the diff of testdata/ shows the behavior change for review.
var updateGolden = flag.Bool("update", false, "rewrite the golden files in testdata/run and testdata/rpc")

// goldenRunShapes lists one command variant per line: an optional [world],
// then the arguments. Groups follow the first command token. Lines marked
// C2-QUIRK pin flag parsing that disagrees between the option parser and
// later raw-argument checks; a separate bug task fixes them, and that fix
// rewrites their goldens.
const goldenRunShapes = `
# global
-
--help
-l
frobnicate
-Y
@ghost status
-Y default version
--yes version
check
check --json
check --bogus
security --help
security
[incus] security
network --help
network status
network status --json
network link a b
network bogus
[incus] network status
init --help
init
init --yes
init --configs
init --reset
init --profile ghost
init --continue-legacy
init --adopt
init --bogus
[incus] init --yes
[incus] init --configs --yes
start --help
start
[incus] start --yes
[incus-stopped] start --yes
status
status --all
status --refresh
status --bogus
-Y default status
[incus] status
[incus] -Y default status
space
space --refresh
[incus] space --refresh
cleanup --help
cleanup
cleanup --soft
cleanup --hard
cleanup --soft --hard
[incus] cleanup --soft --yes
logs --help
logs --audit
logs --updates
logs --rpc
logs -n 5
[incus] logs -n 5
usage --help
usage
[incus] usage
keys --help
keys list
keys status
keys bogus
keys add
ssh-agent --help
ssh-agent status
ssh-agent status --json
ssh-agent lock
ssh-agent unlock
shell --help
shell
shell --root
[incus] shell
provision --help
provision -l
provision ghost
provision
[incus] provision --yes
service --help
service register svc
service bogus
test-vms --help
test-vms status
test-vms status --json
test-vms logs
test-vms refresh
stop --help
stop
stop --force
[incus] stop
[incus] stop --yes
[incus] stop --force --yes
[incus-stopped] stop --yes
teardown --help
teardown
teardown --keep-data
teardown --reset-config
# C2-QUIRK: --full is found again by raw argument checks that disable the audit and the state refresh.
teardown --full
teardown --keep-data --full
[incus] teardown --yes
sync --help
sync
[incus] sync --yes
bind --help
bind /nonexistent
clone --help
clone
clone https://example.invalid/repo.git
list
list --live
code --help
code ghost
codex --help
codex export --check
codex open
# C2-QUIRK: --check as the value of --config is no check for the parser, but skips the audit.
codex export --config --check
[incus] codex export --check
export --help
export ghost
remove --help
remove ghost
remove --soft ghost
up --help
up ghost
down ghost
info ghost
yards
yards --json
yards --verbose
[incus] yards
rename --help
rename newname --check
rename
host --help
host list
host add
host bogus
remote --help
remote list
remote add rem dev@example.invalid
remote remove ghost
update --help
update --check
update --check --json
update --version 9.9.9 --check
# C2-QUIRK: --check as the value of --version is no check for admission, but skips update history.
update --version --check
update --version 9.9.9
update --rollback
update --offline
update --force
update
migrate --help
migrate --check
migrate --check --json
migrate
version
version --help
integration --help
integration status
integration status --json
integration enable codex
integration disable codex
[incus] integration enable codex --yes
profile --help
profile list
profile list --json
profile status ghost
profile enable ghost
profile disable ghost
profile setup ghost
config --help
config fields
config show
config paths
config validate
config status
config set GIT_USER_NAME Fixture
config set --scope host GIT_USER_NAME Fixture
config set --scope yard --local SSH_PORT 2224
config set --scope yard --local SSH_PORT 2224 --yes
config set --scope yard --git SSH_PORT 2224
config unset GIT_USER_NAME
config unset --scope host GIT_USER_NAME
config import
config edit
config apply --check
config apply
config sync --check
config repair-alias
config reduce-selection
config repair-registration
config bogus
help
rpc
svc
_info
_authorize
_state
_project-state
_migrate paths
_migrate check
_release-transition
_vm-start-policy
_keys-exchange
_keys-auto-sync
_keys-init
`

type runShape struct {
	world string
	args  []string
}

// group names the golden file of a shape: its command, after global options.
func (shape runShape) group() string {
	for index := 0; index < len(shape.args); index++ {
		switch argument := shape.args[index]; {
		case argument == "-Y" || argument == "--yard":
			index++
		case strings.HasPrefix(argument, "@") || argument == "--yes" || argument == "-y":
		case strings.HasPrefix(argument, "-"):
			return "global"
		default:
			return argument
		}
	}
	return "global"
}

func (shape runShape) header() string {
	header := "=== "
	if shape.world != "" {
		header += "[" + shape.world + "] "
	}
	return header + strings.Join(shape.args, " ")
}

func parseRunShapes(t *testing.T) []runShape {
	t.Helper()
	var shapes []runShape
	seen := map[string]bool{}
	for _, line := range strings.Split(goldenRunShapes, "\n") {
		if line = strings.TrimSpace(line); line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		shape := runShape{}
		if strings.HasPrefix(fields[0], "[") {
			shape.world, fields = strings.Trim(fields[0], "[]"), fields[1:]
		}
		if len(fields) != 1 || fields[0] != "-" {
			shape.args = fields
		}
		if seen[shape.header()] {
			t.Fatalf("duplicate golden shape %q", line)
		}
		seen[shape.header()] = true
		shapes = append(shapes, shape)
	}
	return shapes
}

func TestGoldenRunMatrix(t *testing.T) {
	skipOnIncusHost(t)
	groups := map[string][]runShape{}
	var order []string
	for _, shape := range parseRunShapes(t) {
		if _, ok := groups[shape.group()]; !ok {
			order = append(order, shape.group())
		}
		groups[shape.group()] = append(groups[shape.group()], shape)
	}
	for _, group := range order {
		t.Run(group, func(t *testing.T) {
			var got []string
			for _, shape := range groups[group] {
				got = append(got, shape.header()+"\n"+runGoldenShape(t, shape))
			}
			compareGolden(t, filepath.Join("testdata", "run", group+".golden"), got)
		})
	}
}

// skipOnIncusHost skips on a host with the Incus administrator group: the
// lifecycle network check reads the host lock it guards, which the goldens
// record as absent.
func skipOnIncusHost(t *testing.T) {
	t.Helper()
	if _, err := user.LookupGroup("incus-admin"); err == nil {
		t.Skip("the golden world assumes a host without the incus-admin group")
	}
}

// compareGolden compares sections, each starting with its "=== " header line,
// with the golden file, or rewrites it under -update.
func compareGolden(t *testing.T, path string, sections []string) {
	t.Helper()
	got := strings.Join(sections, "\n")
	if *updateGolden {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, path, []byte(got), 0o644)
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v; rewrite the goldens with -update", err)
	}
	if string(raw) == got {
		return
	}
	want := map[string]string{}
	for _, section := range strings.Split("\n"+string(raw), "\n=== ")[1:] {
		header, _, _ := strings.Cut(section, "\n")
		want[header] = "=== " + section
	}
	for _, section := range sections {
		header, _, _ := strings.Cut(strings.TrimPrefix(section, "=== "), "\n")
		if previous, ok := want[header]; !ok {
			t.Errorf("%s: new shape %q has no golden", path, header)
		} else if strings.TrimSuffix(previous, "\n") != strings.TrimSuffix(section, "\n") {
			t.Errorf("%s: shape %q differs:\n--- want\n%s\n--- got\n%s", path, header, previous, section)
		}
		delete(want, header)
	}
	for header := range want {
		t.Errorf("%s: golden shape %q is no longer run", path, header)
	}
	if !t.Failed() {
		t.Errorf("%s: section separators differ; rewrite the goldens with -update", path)
	}
}

// goldenTools are the external tools every golden world shims. Each call is
// recorded as an effect, and none reaches the host.
var goldenTools = []string{"incus", "sudo", "systemctl", "loginctl", "journalctl", "ssh", "ssh-keygen", "ssh-add",
	"scp", "git", "nft", "ip", "tailscale", "code", "codex", "docker", "curl", "getent", "useradd", "usermod"}

// goldenWorld is the fixture of one shape: the shipped checkout config with
// audit, tools shimmed and host paths below the fixture. Without a world,
// Incus is absent; "incus" serves a managed yard instance that is running,
// "incus-stopped" one that is stopped.
type goldenWorld struct {
	fixture     *cliFixture
	environment []string
	server      *testkit.IncusServer
}

func newGoldenWorld(t *testing.T, world string) goldenWorld {
	t.Helper()
	fixture := newFixture(t, withCheckoutConfig(), withAudit(), withCommands(goldenTools...))
	fixture.Exec().AllowUnexpected()
	fixture.Exec().On(testkit.Match{Tool: "systemctl", Prefix: []string{"is-active"}}, testkit.Reply{Stdout: "inactive\n", Exit: 3})
	host := filepath.Join(fixture.Root, "host")
	environment := append(slices.Clone(fixture.Environment), "HOST_BASE="+host, "RESTRICTED_DISK_PATHS="+host,
		"SUBYARD_POWER_LIBEXEC_DIR="+filepath.Join(host, "libexec"),
		"SUBYARD_POWER_RECONCILER_PATH="+filepath.Join(host, "libexec", "yard-boot-reconcile"),
		"SUBYARD_POWER_UNIT_PATH="+filepath.Join(host, "subyard-power-reconcile.service"))
	// The working directory is a small project, which sync copies.
	fixture.Write("project/README", "golden project\n", 0o644)
	fixture.WorkingDir = filepath.Join(fixture.Root, "project")
	result := goldenWorld{fixture: fixture}
	switch world {
	case "":
		environment = append(environment, "SUBYARD_INCUS_SOCKET="+filepath.Join(fixture.Root, "absent-incus.socket"))
	case "incus", "incus-stopped":
		server, err := testkit.NewIncusServer(testkit.SocketDir(t))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = server.Close() })
		status := "Running"
		if world == "incus-stopped" {
			status = "Stopped"
		}
		fixture.Exec().On(testkit.Match{Tool: "incus", Prefix: []string{"list", "yard"}}, testkit.Reply{Stdout: "yard," + strings.ToUpper(status) + "\n"})
		server.SetProject("subyard", map[string]any{"name": "subyard", "config": map[string]string{"restricted": "true"}})
		config := map[string]string{"user.subyard.managed": "true", "user.subyard.initialized": "true", "user.subyard.desired_power": "running"}
		server.SetInstance("subyard", "yard", map[string]any{"name": "yard", "type": "container", "status": status, "config": config, "expanded_config": config})
		// A space measurement that never ages keeps detailed status from
		// starting its background refresh, whose Incus calls would race.
		fixture.Write(filepath.Join(fixture.DataHome, "space.cache"), "1.0G 4102444800\n")
		server.SetExecResponder(func(testkit.IncusServerExecCall) testkit.IncusServerExecStep { return testkit.IncusServerExecStep{} })
		environment = append(environment, "SUBYARD_INCUS_SOCKET="+server.SocketPath)
		result.server = server
	default:
		t.Fatalf("unknown golden world %q", world)
	}
	result.environment = environment
	return result
}

// goldenAdapter records adapter requests and refuses each one.
type goldenAdapter struct {
	mu       sync.Mutex
	requests []domain.AdapterRequest
}

func (adapter *goldenAdapter) Run(_ context.Context, request domain.AdapterRequest, _ io.Reader) (domain.AdapterResult, string, error) {
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	adapter.requests = append(adapter.requests, request)
	return domain.AdapterResult{}, "", errors.New("golden adapter refuses host changes")
}

// goldenClock fixes the time that the CLI reads through its clock port.
var goldenClock = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func runGoldenShape(t *testing.T, shape runShape) string {
	t.Helper()
	world := newGoldenWorld(t, shape.world)
	fixture := world.fixture
	before := snapshotGoldenFiles(t, fixture)
	var stdout, stderr bytes.Buffer
	prompt := &testkit.Prompt{Answers: []bool{false}}
	// Shell adapters run with the system PATH; the recording runner keeps
	// them and their host tools out of the golden world.
	adapter := &goldenAdapter{}
	code := fixture.New(Options{
		Arguments: shape.args, Environment: world.environment, Program: "yard",
		Stdin: strings.NewReader(""), Stdout: &stdout, Stderr: &stderr,
		Clock: testkit.NewManualClock(goldenClock), Prompt: prompt, AdapterRunner: adapter,
	}).Run(context.Background())
	var out strings.Builder
	fmt.Fprintf(&out, "exit: %d\n", code)
	fmt.Fprintf(&out, "--- stdout\n%s", goldenStream(stdout.String(), fixture))
	fmt.Fprintf(&out, "--- stderr\n%s", goldenStream(stderr.String(), fixture))
	var effects strings.Builder
	for _, seen := range prompt.Seen {
		fmt.Fprintf(&effects, "prompt %q\n", seen)
	}
	for _, request := range adapter.requests {
		fmt.Fprintf(&effects, "adapter %s %s %q\n", request.Adapter, request.Action, request.Arguments)
	}
	for _, call := range fixture.Exec().Calls() {
		fmt.Fprintf(&effects, "exec %s %q\n", call.Tool, goldenArguments(call.Args))
	}
	if server := world.server; server != nil {
		for _, call := range server.ExecCalls() {
			fmt.Fprintf(&effects, "incus exec %s/%s %q\n", call.Project, call.Name, goldenArguments(call.Command))
		}
		for _, call := range server.PowerCalls() {
			fmt.Fprintf(&effects, "incus power %s/%s %s force=%v\n", call.Project, call.Name, call.Action, call.Force)
		}
		for _, update := range server.ConfigUpdates() {
			fmt.Fprintf(&effects, "incus config %s/%s %v\n", update.Project, update.Name, update.Config)
		}
		for _, update := range server.ProjectUpdates() {
			fmt.Fprintf(&effects, "incus project %s %v\n", update.Name, update.Config)
		}
	}
	for _, change := range diffGoldenFiles(before, snapshotGoldenFiles(t, fixture)) {
		fmt.Fprintf(&effects, "file %s\n", goldenRandomName.ReplaceAllString(normalizeGolden(change, fixture), "RANDOM"))
	}
	fmt.Fprintf(&out, "--- effects\n%s", effects.String())
	out.WriteString("--- audit\n")
	if log, err := os.ReadFile(filepath.Join(fixture.DataHome, "logs", "yard.log")); err == nil {
		out.Write(log)
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return normalizeGolden(out.String(), fixture)
}

// goldenArguments shortens an inline script argument to its first line, so
// the goldens record which script runs without copying its source.
func goldenArguments(arguments []string) []string {
	shown := slices.Clone(arguments)
	for index, argument := range shown {
		if line, _, multiline := strings.Cut(strings.TrimPrefix(argument, "\n"), "\n"); multiline {
			shown[index] = line + " ..."
		}
	}
	return shown
}

// goldenStream keeps output bytes, except that table columns widen with the
// fixture's temporary paths: an output that names one has its runs of spaces
// collapsed and its truncated paths cut at the fixture token.
func goldenStream(text string, fixture *cliFixture) string {
	if !strings.Contains(text, fixture.Root) && !strings.Contains(text, fixture.Home) && !strings.Contains(text, fixture.Bin) {
		return text
	}
	text = goldenTruncatedPath.ReplaceAllString(normalizeGolden(text, fixture), "$1/...")
	return goldenSpaces.ReplaceAllString(text, "  ")
}

var (
	// goldenRandomName matches the random part of a created file name.
	goldenRandomName = regexp.MustCompile(`[0-9a-f]{12,}`)
	goldenSpaces     = regexp.MustCompile(`  +`)
	// goldenTruncatedPath is a fixture path that a column cut to its width.
	goldenTruncatedPath = regexp.MustCompile(`(\$[A-Z]+)/\S*\.\.\.`)
)

// snapshotGoldenFiles maps each path below the fixture's own directories,
// except the audit log and lock files, to its type, mode, size and mtime.
func snapshotGoldenFiles(t *testing.T, fixture *cliFixture) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, root := range fixture.owned {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			name := entry.Name()
			if path == filepath.Join(fixture.DataHome, "logs", "yard.log") || strings.HasSuffix(name, ".lock") || name == "lock" {
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			switch {
			case entry.IsDir():
				files[path] = fmt.Sprintf("dir %o", info.Mode().Perm())
			case info.Mode().IsRegular():
				files[path] = fmt.Sprintf("file %o %d %d", info.Mode().Perm(), info.Size(), info.ModTime().UnixNano())
			default:
				files[path] = info.Mode().Type().String()
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return files
}

// diffGoldenFiles lists created, changed and removed paths in path order;
// the filesystem keeps no order of the writes.
func diffGoldenFiles(before, after map[string]string) []string {
	var changes []string
	for path, state := range after {
		previous, existed := before[path]
		switch {
		case !existed:
			changes = append(changes, path+" created "+strings.Fields(state)[0])
		case previous != state:
			changes = append(changes, path+" changed")
		}
	}
	for path := range before {
		if _, ok := after[path]; !ok {
			changes = append(changes, path+" removed")
		}
	}
	slices.Sort(changes)
	return changes
}

var goldenVolatile = []struct {
	pattern *regexp.Regexp
	value   string
}{
	{regexp.MustCompile(`\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?(Z|[+-]\d\d:\d\d)`), "TIME"},
	{regexp.MustCompile(`pid=\d+`), "pid=PID"},
	{regexp.MustCompile(`op-[0-9a-f]{32}`), "op-ID"},
	// Digests over file metadata and archive headers that carry the host's
	// inode numbers, owner and modification times.
	{regexp.MustCompile(`fingerprint:[0-9a-f]{64}`), "fingerprint:DIGEST"},
	{regexp.MustCompile(`archive sha256 [0-9a-f]{64}`), "archive sha256 DIGEST"},
}

// normalizeGolden replaces the fixture's temporary directories and the
// values that differ per run.
func normalizeGolden(text string, fixture *cliFixture) string {
	for _, owned := range []struct{ path, token string }{
		{fixture.Bin, "$BIN"}, {fixture.DataHome, "$DATA"}, {fixture.ConfigHome, "$CONFIG"}, {fixture.Home, "$HOME"}, {fixture.Root, "$ROOT"},
	} {
		text = strings.ReplaceAll(text, owned.path, owned.token)
	}
	for _, owned := range fixture.owned {
		text = strings.ReplaceAll(text, owned, "$TMP")
	}
	for _, volatile := range goldenVolatile {
		text = volatile.pattern.ReplaceAllString(text, volatile.value)
	}
	return text
}
