package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/testkit"
)

// goldenTools are the external tools every golden world shims. Each call is
// recorded as an effect, and none reaches the host.
var goldenTools = []string{"incus", "sudo", "systemctl", "loginctl", "journalctl", "ssh", "ssh-keygen", "ssh-add",
	"scp", "git", "nft", "ip", "tailscale", "code", "codex", "docker", "curl", "getent", "useradd", "usermod"}

// goldenWorld is the environment of one shape. Every world shims the tools,
// refuses adapter requests, keeps host paths below its fixture and writes
// the audit log. Without a name the world is the shipped checkout config
// with Incus absent; "incus" adds a fake Incus server with a managed yard
// instance that is running, "incus-stopped" one that is stopped; and
// "yard-pending" is a completed release whose named yard failed its runtime
// observation, so the gate admits only that yard's repair commands while
// the default yard stays open.
type goldenWorld struct {
	options  Options
	tokens   []goldenToken
	roots    []string
	auditLog string
	exec     *testkit.ExecFake
	server   *testkit.IncusServer
	incus    *testkit.Incus
	nested   *[]nestedCall
	// collapse marks a world whose temporary paths vary in length.
	collapse bool
	// calls counts prompt and adapter calls, so a mark orders them.
	calls atomic.Int32
}

// goldenHost pins the host facts that the CLI reads from the process rather
// than from its fixture: the audit side, which the process environment or
// /run/systemd/container sets, and the owner host ID, which defaults to the
// host name. It returns the environment assignment of the host ID.
func goldenHost(t *testing.T) string {
	t.Helper()
	t.Setenv("SUBYARD_SIDE", "host")
	return "SUBYARD_HOST_ID=golden-host"
}

// goldenToken names a temporary path in the goldens.
type goldenToken struct{ path, token string }

func newGoldenWorld(t *testing.T, world string) *goldenWorld {
	t.Helper()
	if world == "yard-pending" {
		// A Unix socket path must stay short whatever TMPDIR is.
		return newPendingGoldenWorld(t, testkit.SocketDir(t))
	}
	base := goldenBase(t)
	sockets := filepath.Join(base, "s")
	if err := os.Mkdir(sockets, 0o700); err != nil {
		t.Fatal(err)
	}
	fixture := newFixture(t, withBase(base), withCheckoutConfig(), withAudit(), withCommands(goldenTools...))
	host := filepath.Join(fixture.Root, "host")
	environment := append(slices.Clone(fixture.Environment), goldenHost(t), "HOST_BASE="+host, "RESTRICTED_DISK_PATHS="+host,
		"SUBYARD_POWER_LIBEXEC_DIR="+filepath.Join(host, "libexec"),
		"SUBYARD_POWER_RECONCILER_PATH="+filepath.Join(host, "libexec", "yard-boot-reconcile"),
		"SUBYARD_POWER_UNIT_PATH="+filepath.Join(host, "subyard-power-reconcile.service"))
	// The working directory is a small project, which sync copies.
	fixture.Write("project/README", "golden project\n", 0o644)
	result := &goldenWorld{
		exec: fixture.Exec(), roots: fixture.owned, auditLog: filepath.Join(fixture.DataHome, "logs", "yard.log"),
		tokens: []goldenToken{{fixture.Bin, "$BIN"}, {fixture.DataHome, "$DATA"}, {fixture.ConfigHome, "$CONFIG"},
			{fixture.Home, "$HOME"}, {fixture.Root, "$ROOT"}, {sockets, "$SOCKETS"}},
	}
	result.tokens = append(result.tokens, goldenToken{base, "$BASE"})
	shimGoldenTools(result.exec)
	switch world {
	case "", "existing-audit":
		if world == "existing-audit" {
			fixture.Write(filepath.Join(fixture.DataHome, "logs", "yard.log"), "", 0o600)
		}
		environment = append(environment, "SUBYARD_INCUS_SOCKET="+filepath.Join(sockets, "absent-incus.socket"))
	case "incus", "incus-stopped":
		server, err := testkit.NewIncusServer(sockets)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = server.Close() })
		status := "Running"
		if world == "incus-stopped" {
			status = "Stopped"
		}
		result.exec.On(testkit.Match{Tool: "incus", Prefix: []string{"list", "yard"}}, testkit.Reply{Stdout: "yard," + strings.ToUpper(status) + "\n"})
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
	result.options = Options{RepositoryRoot: fixture.Root, Environment: environment, WorkingDir: filepath.Join(fixture.Root, "project")}
	return result
}

// shimGoldenTools answers the tool calls whose failure would end a shape
// before its interesting part; any other call exits 127 and is recorded.
func shimGoldenTools(exec *testkit.ExecFake) {
	exec.AllowUnexpected()
	exec.On(testkit.Match{Tool: "systemctl", Prefix: []string{"is-active"}}, testkit.Reply{Stdout: "inactive\n", Exit: 3})
}

// newPendingGoldenWorld builds the "yard-pending" world on the yard failure
// scenario: both yards converge, then the named yard's runtime observation
// fails and the recorded readiness closes that yard only. Its CLI runs from
// the scenario checkout, not from a published release runtime with a source
// proof, so a repair stops at the gate's tooling-dir refusal and update at the
// checkout's missing release installer: the world pins the gate verdict and
// its audit order, not the repair steps behind it.
func newPendingGoldenWorld(t *testing.T, sockets string) *goldenWorld {
	t.Helper()
	scenario := newYardFailureScenario(t, true, true, "default", "named")
	inspect := scenario.replayReleaseEngine(t)
	if outcome := scenario.converge(t); outcome.Status != releasetransition.StatusReady {
		t.Fatalf("yard-pending baseline: %#v", outcome)
	}
	observeFailing(t, scenario, "named", true)
	recordReadiness(t, scenario, inspect)
	options := scenario.fixture.cli.options
	root := options.RepositoryRoot
	registry := filepath.Join(root, "config", "commands.registry")
	for _, line := range strings.Split(string(mustReadConfigFixture(t, filepath.Join(repositoryRoot(t), "config", "commands.registry"))), "\n") {
		if strings.HasPrefix(line, "cleanup|") {
			testkit.WriteFile(t, registry, append(mustReadConfigFixture(t, registry), line+"\n"...), 0o600)
		}
	}
	bin := testkit.TempDir(t)
	exec := testkit.NewExecFake(t, bin, goldenTools...)
	shimGoldenTools(exec)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	environment := slices.DeleteFunc(slices.Clone(options.Environment), func(assignment string) bool {
		return strings.HasPrefix(assignment, "SUBYARD_NO_AUDIT=") || strings.HasPrefix(assignment, "PATH=")
	})
	options.Environment = append(environment, goldenHost(t), "PATH="+os.Getenv("PATH"),
		"SUBYARD_INCUS_SOCKET="+filepath.Join(sockets, "absent-incus.socket"))
	integrations := &integrationRuntimeFixture{plan: reconcileruntime.IntegrationPlan{Fingerprint: strings.Repeat("c", 64), Scope: strings.Repeat("c", 64)}}
	options.IntegrationRuntime = func(config.Loaded) IntegrationRuntime { return integrations }
	incus, _ := options.Incus.(*testkit.Incus)
	return &goldenWorld{
		options: options, exec: exec, incus: incus, nested: &[]nestedCall{}, roots: []string{root}, collapse: true,
		auditLog: filepath.Join(environmentValue(options.Environment, "SUBYARD_HOME"), "logs", "yard.log"),
		tokens:   []goldenToken{{bin, "$BIN"}, {root, "$ROOT"}, {sockets, "$SOCKETS"}},
	}
}

// mark renders how many effects each recorder of the world holds, so an
// in-process prompt or adapter call pins its place among them; call#N is its
// place among the prompt and adapter calls. The order between effects of
// different recorders that no prompt or adapter call separates is not pinned.
func (world *goldenWorld) mark() string {
	lines := 0
	if log, err := os.ReadFile(world.auditLog); err == nil {
		lines = strings.Count(string(log), "\n")
	}
	marks := []string{fmt.Sprintf("call#%d", world.calls.Add(1)), fmt.Sprintf("audit#%d", lines), fmt.Sprintf("exec#%d", len(world.exec.Calls()))}
	if world.server != nil {
		marks = append(marks, fmt.Sprintf("incus-exec#%d", len(world.server.ExecCalls())),
			fmt.Sprintf("incus-power#%d", len(world.server.PowerCalls())), fmt.Sprintf("incus-config#%d", len(world.server.ConfigUpdates())))
	}
	if world.incus != nil {
		marks = append(marks, fmt.Sprintf("incus-exec#%d", len(world.incus.ExecCalls)),
			fmt.Sprintf("incus-power#%d", len(world.incus.PowerUpdates)), fmt.Sprintf("incus-config#%d", len(world.incus.ConfigUpdates)))
	}
	if world.nested != nil {
		marks = append(marks, fmt.Sprintf("nested#%d", len(*world.nested)))
	}
	return strings.Join(marks, " ")
}

// goldenPrompt records each confirmation with the world's mark and declines
// the first one.
type goldenPrompt struct {
	world   *goldenWorld
	answers testkit.Prompt
	seen    []string
}

func (prompt *goldenPrompt) Confirm(ctx context.Context, request domain.ConfirmationRequest) (bool, error) {
	prompt.seen = append(prompt.seen, fmt.Sprintf("prompt %q @ %s", request.Summary, prompt.world.mark()))
	return prompt.answers.Confirm(ctx, request)
}

// goldenAdapter records adapter requests, with the world's mark when it has
// one, and refuses each one.
type goldenAdapter struct {
	world    *goldenWorld
	mu       sync.Mutex
	requests []string
}

func (adapter *goldenAdapter) Run(_ context.Context, request domain.AdapterRequest, _ io.Reader) (domain.AdapterResult, string, error) {
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	line := fmt.Sprintf("adapter %s %s %q", request.Adapter, request.Action, request.Arguments)
	if adapter.world != nil {
		line += " @ " + adapter.world.mark()
	}
	adapter.requests = append(adapter.requests, line)
	return domain.AdapterResult{}, "", errors.New("golden adapter refuses host changes")
}

// goldenClock fixes the time that the CLI reads through its clock port.
var goldenClock = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func runGoldenShape(t *testing.T, shape runShape) string {
	t.Helper()
	world := newGoldenWorld(t, shape.world)
	before := snapshotGoldenFiles(t, world)
	var stdout, stderr bytes.Buffer
	prompt := &goldenPrompt{world: world, answers: testkit.Prompt{Answers: []bool{false}}}
	// Shell adapters run with the system PATH; the recording runner keeps
	// them and their host tools out of the golden world.
	adapter := &goldenAdapter{world: world}
	options := world.options
	options.Arguments, options.Program, options.Stdin, options.Stdout, options.Stderr = shape.args, "yard", strings.NewReader(""), &stdout, &stderr
	options.Clock, options.Prompt, options.AdapterRunner = testkit.NewManualClock(goldenClock), prompt, adapter
	program := mustNew(t, options)
	if world.nested != nil {
		program.nestedCommand = func(_ context.Context, arguments []string, _ io.Writer) int {
			*world.nested = append(*world.nested, nestedCall{arguments: slices.Clone(arguments)})
			return 0
		}
	}
	code := program.Run(context.Background())
	var out strings.Builder
	fmt.Fprintf(&out, "exit: %d\n", code)
	fmt.Fprintf(&out, "--- stdout\n%s", world.stream(stdout.String()))
	fmt.Fprintf(&out, "--- stderr\n%s", world.stream(stderr.String()))
	var effects strings.Builder
	for _, line := range append(prompt.seen, adapter.requests...) {
		fmt.Fprintln(&effects, line)
	}
	for _, call := range world.exec.Calls() {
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
	if incus := world.incus; incus != nil {
		for _, call := range incus.ExecCalls {
			fmt.Fprintf(&effects, "incus exec %s/%s %q\n", call.Project, call.Name, goldenArguments(call.Request.Command))
		}
		for _, update := range incus.PowerUpdates {
			fmt.Fprintf(&effects, "incus power %s/%s %s force=%v\n", update.Project, update.Name, update.Action, update.Force)
		}
		for _, update := range incus.ConfigUpdates {
			fmt.Fprintf(&effects, "incus config %s/%s %v\n", update.Project, update.Name, update.Values)
		}
	}
	if world.nested != nil {
		for _, call := range *world.nested {
			fmt.Fprintf(&effects, "nested %q\n", call.arguments)
		}
	}
	for _, change := range diffGoldenFiles(before, snapshotGoldenFiles(t, world)) {
		fmt.Fprintf(&effects, "file %s\n", goldenRandomName.ReplaceAllString(world.normalize(change), "RANDOM"))
	}
	fmt.Fprintf(&out, "--- effects\n%s", effects.String())
	out.WriteString("--- audit\n")
	if log, err := os.ReadFile(world.auditLog); err == nil {
		out.Write(log)
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return world.normalize(out.String())
}

// goldenArguments shortens an inline script argument to its first line and
// a digest of the whole script, so the goldens tell scripts apart without
// copying their source.
func goldenArguments(arguments []string) []string {
	shown := slices.Clone(arguments)
	for index, argument := range shown {
		if line, _, multiline := strings.Cut(strings.TrimPrefix(argument, "\n"), "\n"); multiline {
			shown[index] = fmt.Sprintf("%s ... [sha256:%.6x]", line, sha256.Sum256([]byte(argument)))
		}
	}
	return shown
}

// stream keeps output bytes. The checkout worlds live below a base of fixed
// length, so table columns that widen with their paths, or cut them, are the
// same on every host, and normalize replaces the base's random part. The
// yard-pending world keeps the scenario's own temporary root, whose length
// varies: its outputs that name it have runs of two or more spaces collapsed
// to two and do not pin column alignment.
func (world *goldenWorld) stream(text string) string {
	text = dropGoldenHostFacts(text)
	if !world.collapse || !slices.ContainsFunc(world.tokens, func(token goldenToken) bool { return strings.Contains(text, token.path) }) {
		return text
	}
	return goldenSpaces.ReplaceAllString(world.normalize(text), "  ")
}

// dropGoldenHostFacts removes the host preflight notices of the machine the
// test runs on, its CPU, devices, memory, storage, OS and NetworkManager,
// from text and JSON installation checks, and lowers their notice counts.
// The notices of the shimmed tools stay.
func dropGoldenHostFacts(text string) string {
	dropped := 0
	for _, pattern := range goldenHostFacts {
		text = pattern.ReplaceAllStringFunc(text, func(string) string {
			dropped++
			return ""
		})
	}
	if dropped == 0 {
		return text
	}
	text = strings.ReplaceAll(text, ",]", "]")
	return goldenNoticeCount.ReplaceAllStringFunc(text, func(match string) string {
		parts := goldenNoticeCount.FindStringSubmatch(match)
		count, _ := strconv.Atoi(parts[2])
		return parts[1] + strconv.Itoa(count-dropped) + parts[3]
	})
}

var (
	goldenHostFact  = `host\.preflight\.(?:os|cpu\.[^:"]+|kvm|nested\.[^:"]+|resources\.[^:"]+|storage|network-manager\.[^:"]+)`
	goldenHostFacts = []*regexp.Regexp{
		regexp.MustCompile(`(?m)^ *\[notice\] ` + goldenHostFact + `: .*\n *next: yard check --host\n`),
		regexp.MustCompile(`\{"id":"` + goldenHostFact + `","class":"notice"[^{}]*\},?`),
	}
	goldenNoticeCount = regexp.MustCompile(`(, |"notice":)(\d+)( notices|[,}])`)
)

var (
	// goldenRandomName matches the random part of a created file name.
	goldenRandomName = regexp.MustCompile(`[0-9a-f]{12,}`)
	goldenSpaces     = regexp.MustCompile(`  +`)
)

// goldenBase creates the base of a checkout world: /tmp/syg- and 12 random
// hex digits, a path of the same length whatever TMPDIR is, short enough for
// Unix sockets below it.
func goldenBase(t *testing.T) string {
	t.Helper()
	for range 8 {
		random := make([]byte, 6)
		if _, err := rand.Read(random); err != nil {
			t.Fatal(err)
		}
		path := fmt.Sprintf("/tmp/syg-%x", random)
		if err := os.Mkdir(path, 0o700); errors.Is(err, fs.ErrExist) {
			continue
		} else if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.RemoveAll(path); err != nil {
				t.Error(err)
			}
		})
		if err := os.Chmod(path, 0o700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	t.Fatal("could not create a golden base directory")
	return ""
}

// snapshotGoldenFiles maps each path below the world's roots, except the
// audit log and lock files, to its type, mode, size and mtime.
func snapshotGoldenFiles(t *testing.T, world *goldenWorld) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, root := range world.roots {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			name := entry.Name()
			if path == world.auditLog || strings.HasSuffix(name, ".lock") || name == "lock" {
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
	// "auto" resolves to two thirds of the host's CPUs, at most four.
	{regexp.MustCompile(`(E2E_VM_CPU +)[1-4]( +derived )`), "${1}N${2}"},
}

// normalize replaces the world's temporary paths, in the order of its
// tokens, and the values that differ per run.
func (world *goldenWorld) normalize(text string) string {
	for _, token := range world.tokens {
		text = strings.ReplaceAll(text, token.path, token.token)
	}
	for _, volatile := range goldenVolatile {
		text = volatile.pattern.ReplaceAllString(text, volatile.value)
	}
	return text
}
