package migration

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
)

func fakeGuestDocker(t *testing.T) []byte {
	t.Helper()
	content, err := os.ReadFile("testdata/openlit-fake-docker.py")
	if err != nil {
		t.Fatal(err)
	}
	return content
}

const (
	openLITImage   = "ghcr.io/openlit/openlit@sha256:94552ccd09379b5e2fec3c51c4fec1b41d88d6b56b0a5ccc895c116673884fa8"
	collectorImage = "otel/opentelemetry-collector-contrib@sha256:39923a8e431bd1f57be82411999d389fcfe40857492e4365456d97a4c1f74be6"
	clickhouseTag  = "clickhouse/clickhouse-server:24.4.1"
)

type guestFixture struct {
	root, bin, state string
}

func newGuestFixture(t *testing.T, docker map[string]any) guestFixture {
	t.Helper()
	fixture := guestFixture{root: testkit.TempDir(t), bin: testkit.TempDir(t), state: filepath.Join(testkit.TempDir(t), "docker.json")}
	testkit.WriteFile(t, filepath.Join(fixture.bin, "systemctl"), []byte("#!/bin/sh\nexit 0\n"), 0755)
	// The PATH holds only these tools, so a host Docker never answers.
	for _, name := range []string{"python3", "sh"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path, filepath.Join(fixture.bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	if docker != nil {
		testkit.WriteFile(t, filepath.Join(fixture.bin, "docker"), fakeGuestDocker(t), 0755)
		docker["log"] = []string{}
		content, err := json.Marshal(docker)
		if err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, fixture.state, content, 0644)
	}
	return fixture
}

func (fixture guestFixture) write(t *testing.T, path, content string) {
	t.Helper()
	path = filepath.Join(fixture.root, path)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, path, []byte(content), 0600)
}

func (fixture guestFixture) read(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(fixture.root, path))
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

// run executes the cleanup exactly as the guest receives it: on python3 stdin.
// allGuestGroups approves every group the cleanup knows.
var allGuestGroups = []string{"containers", "networks", "volumes", "images", "directories", "units", "agent-settings"}

func (fixture guestFixture) run(t *testing.T, action string, approved ...string) (int, string) {
	t.Helper()
	program, err := retiredGuestProgram("../..", "retired/openlit-guest-cleanup.py")
	if err != nil {
		t.Fatal(err)
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	arguments := []string{"-", action, "dev"}
	if action == "apply" {
		arguments = append(arguments, strings.Join(approved, ","))
	}
	command := exec.Command(python, arguments...)
	command.Stdin = strings.NewReader(string(program))
	command.Env = []string{"PATH=" + fixture.bin, "FAKE_DOCKER=" + fixture.state, "SUBYARD_GUEST_TEST_ROOT=" + fixture.root, "SUBYARD_GUEST_TEST_HOMES=/home/dev:/home/other"}
	output, err := command.CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return command.ProcessState.ExitCode(), string(output)
}

func (fixture guestFixture) docker(t *testing.T) map[string]any {
	t.Helper()
	var state map[string]any
	content, err := os.ReadFile(fixture.state)
	if err != nil || json.Unmarshal(content, &state) != nil {
		t.Fatal(err)
	}
	return state
}

func TestOpenLITGuestCleanupRemovesItsNamespaceOnly(t *testing.T) {
	container := func(id, project, image string) map[string]string {
		return map[string]string{"id": id, "project": project, "image": image}
	}
	fixture := newGuestFixture(t, map[string]any{
		"running": true,
		"containers": []map[string]string{
			container("c1", "subyard-openlit", "sha256:openlit"),
			container("c2", "subyard-openlit-traces-workaround", "sha256:collector"),
			container("c3", "my-openlit", "sha256:clickhouse"), // another namespace keeps its image in use
		},
		"networks": []map[string]string{{"id": "n1", "project": "subyard-openlit"}, {"id": "n2", "project": "my-openlit"}},
		"volumes":  []string{"subyard-openlit_clickhouse-data", "subyard-openlit_openlit-data", "my-openlit_data", "subyard-openlit-extra"},
		"images":   map[string]string{openLITImage: "sha256:openlit", collectorImage: "sha256:collector", clickhouseTag: "sha256:clickhouse", "ghcr.io/openlit/openlit-other:1": "sha256:other"},
	})
	fixture.write(t, "var/lib/subyard/openlit/marker", "subyard-openlit-v1\n")
	fixture.write(t, "var/lib/subyard/openlit/native.json", `{"schema":1,"agents":{"codex":{"exporter":{"present":true,"value":{"otlp-http":{"endpoint":"https://collector.example/v1/logs","protocol":"json"}},"managed":{"otlp-http":{"endpoint":"http://127.0.0.1:4318/v1/logs","protocol":"binary"}}}},"claude":{"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT":{"present":false,"value":null,"managed":"http://127.0.0.1:4318/v1/logs"}}}}`)
	fixture.write(t, "var/lib/subyard/openlit-traces-workaround/compose.yaml", "services: {}\n")
	fixture.write(t, "var/lib/subyard/openlit-other/keep", "")
	for _, name := range []string{"subyard-openlit.service", "subyard-openlit-trace-cutover.service", "subyard-openlit-trace-cutover.timer", "my-openlit.service"} {
		fixture.write(t, "etc/systemd/system/"+name, "[Unit]\n")
	}
	fixture.write(t, "home/dev/.codex/config.toml", `model = "fixture"

[otel]
log_user_prompt = false

[otel.exporter.otlp-http]
endpoint = "http://127.0.0.1:4318/v1/logs"
protocol = "binary"

[otel.metrics_exporter.otlp-http]
endpoint = "https://metrics.example/v1/metrics"
protocol = "binary"

[otel.trace_exporter.otlp-http]
endpoint = "http://127.0.0.1:4319/v1/traces"
protocol = "binary"
`)
	fixture.write(t, "home/dev/.claude/settings.json", `{"env": {"CLAUDE_CODE_ENABLE_TELEMETRY": "1", "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT": "http://127.0.0.1:4318/v1/logs", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT": "http://127.0.0.1:14318/v1/metrics"}, "model": "opus"}`)
	code, output := fixture.run(t, "assess")
	if code != retiredGuestPending || strings.Fields(output) == nil || !slices.Equal(strings.Fields(output), []string{"containers", "networks", "volumes", "images", "directories", "units", "agent-settings"}) {
		t.Fatalf("assess: %d %q", code, output)
	}
	for range 2 {
		if code, output := fixture.run(t, "apply", allGuestGroups...); code != 0 {
			t.Fatalf("apply: %d %s", code, output)
		}
	}
	if code, output := fixture.run(t, "assess"); code != 0 || output != "\n" {
		t.Fatalf("cleanup left work: %d %q", code, output)
	}
	docker := fixture.docker(t)
	if containers, _ := json.Marshal(docker["containers"]); string(containers) != `[{"id":"c3","image":"sha256:clickhouse","project":"my-openlit"}]` {
		t.Fatalf("containers: %s", containers)
	}
	if networks, _ := json.Marshal(docker["networks"]); string(networks) != `[{"id":"n2","project":"my-openlit"}]` {
		t.Fatalf("networks: %s", networks)
	}
	if volumes, _ := json.Marshal(docker["volumes"]); string(volumes) != `["my-openlit_data","subyard-openlit-extra"]` {
		t.Fatalf("volumes: %s", volumes)
	}
	// The ClickHouse image stays while a foreign container uses it; other repositories stay.
	if images, _ := json.Marshal(docker["images"]); string(images) != `{"clickhouse/clickhouse-server:24.4.1":"sha256:clickhouse","ghcr.io/openlit/openlit-other:1":"sha256:other"}` {
		t.Fatalf("images: %s", images)
	}
	for path, kept := range map[string]bool{"var/lib/subyard/openlit": false, "var/lib/subyard/openlit-traces-workaround": false, "var/lib/subyard/openlit-other": true, "etc/systemd/system/subyard-openlit.service": false, "etc/systemd/system/subyard-openlit-trace-cutover.timer": false, "etc/systemd/system/my-openlit.service": true} {
		if _, err := os.Lstat(filepath.Join(fixture.root, path)); (err == nil) != kept {
			t.Fatalf("%s kept=%v: %v", path, kept, err)
		}
	}
	// Exporters to the removed collector go or get their recorded original back;
	// exporters elsewhere and every other setting stay.
	if got := fixture.read(t, "home/dev/.codex/config.toml"); got != `model = "fixture"

[otel]
log_user_prompt = false

[otel.exporter.otlp-http]
endpoint = "https://collector.example/v1/logs"
protocol = "json"

[otel.metrics_exporter.otlp-http]
endpoint = "https://metrics.example/v1/metrics"
protocol = "binary"
` {
		t.Fatalf("codex: %s", got)
	}
	var claude map[string]any
	if err := json.Unmarshal([]byte(fixture.read(t, "home/dev/.claude/settings.json")), &claude); err != nil {
		t.Fatal(err)
	}
	if encoded, _ := json.Marshal(claude); string(encoded) != `{"env":{"CLAUDE_CODE_ENABLE_TELEMETRY":"1","OTEL_EXPORTER_OTLP_METRICS_ENDPOINT":"http://127.0.0.1:14318/v1/metrics"},"model":"opus"}` {
		t.Fatalf("claude: %s", encoded)
	}
	if info, err := os.Stat(filepath.Join(fixture.root, "home/dev/.codex/config.toml")); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("codex mode: %v %v", info, err)
	}
}

func TestOpenLITGuestCleanupWithoutDocker(t *testing.T) {
	fixture := newGuestFixture(t, nil)
	if code, output := fixture.run(t, "assess"); code != 0 {
		t.Fatalf("clean guest without Docker is pending: %d %s", code, output)
	}
	fixture.write(t, "var/lib/subyard/openlit/marker", "")
	if code, _ := fixture.run(t, "assess"); code != retiredGuestPending {
		t.Fatalf("state directory not pending: %d", code)
	}
	if code, output := fixture.run(t, "apply", allGuestGroups...); code != 0 {
		t.Fatalf("apply: %d %s", code, output)
	}
}

// A Docker CLI whose daemon does not answer cannot prove that nothing is left:
// cleanup stays unsettled and changes nothing.
func TestOpenLITGuestCleanupChangesNothingWhileDockerIsDown(t *testing.T) {
	fixture := newGuestFixture(t, map[string]any{"running": false, "containers": []any{}, "volumes": []any{}, "images": map[string]any{}})
	fixture.write(t, "var/lib/subyard/openlit/marker", "")
	fixture.write(t, "etc/systemd/system/subyard-openlit.service", "")
	for _, action := range []string{"assess", "apply"} {
		if code, _ := fixture.run(t, action, allGuestGroups...); code != 3 {
			t.Fatalf("%s with the daemon down: %d", action, code)
		}
	}
	for _, path := range []string{"var/lib/subyard/openlit/marker", "etc/systemd/system/subyard-openlit.service"} {
		fixture.read(t, path)
	}
}

func TestOpenLITGuestCleanupReportsARemovalThatFails(t *testing.T) {
	fixture := newGuestFixture(t, map[string]any{"running": true, "containers": []any{}, "volumes": []string{"subyard-openlit_openlit-data"}, "images": map[string]any{}})
	broken := strings.Replace(string(fakeGuestDocker(t)), "    state['volumes'].remove(args[2])", "    sys.exit(1)", 1)
	testkit.WriteFile(t, filepath.Join(fixture.bin, "docker"), []byte(broken), 0755)
	fixture.write(t, "var/lib/subyard/openlit/marker", "")
	if code, output := fixture.run(t, "apply", allGuestGroups...); code != 1 || !strings.Contains(output, "cannot remove volume subyard-openlit_openlit-data") {
		t.Fatalf("hidden failure: %d %s", code, output)
	}
	// The state stays for the retry.
	fixture.read(t, "var/lib/subyard/openlit/marker")
}

func TestRetiredGuestCleanupMapsAssessExitStatus(t *testing.T) {
	for _, test := range []struct {
		code   int
		stdout string
		groups []string
		kept   []string
		failed bool
	}{
		{0, "kept claude OTEL_LOGS_EXPORTER\nkept other x\nkept codex bad key\n", nil, []string{"claude OTEL_LOGS_EXPORTER"}, false},
		{retiredGuestPending, "units\nunits\nimages\n", []string{"units", "images"}, nil, false},
		{retiredGuestPending, "other\n", nil, nil, true},
		{1, "", nil, nil, true},
	} {
		incus := &testkit.Incus{ExecSteps: []testkit.IncusExecStep{{Result: ports.InstanceExecResult{ExitCode: test.code, Stdout: []byte(test.stdout)}}}}
		if test.code != 0 {
			incus.ExecSteps[0].Err = &ports.GuestExitError{Code: test.code}
		}
		executor := execOnly{incus}
		report, err := runRetiredGuestCleanup(context.Background(), executor, "../..", "retired/openlit-guest-cleanup.py", "p", "yard", "dev", "assess")
		if !slices.Equal(report.Groups, test.groups) || !slices.Equal(report.Kept, test.kept) || (err != nil) != test.failed {
			t.Fatalf("exit %d: report=%+v err=%v", test.code, report, err)
		}
	}
}

// execOnly reaches the scripted exec steps of the fake.
type execOnly struct{ incus *testkit.Incus }

func (executor execOnly) Exec(ctx context.Context, project, name string, request ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
	request.Command = append([]string{"env"}, request.Command...)
	return executor.incus.Exec(ctx, project, name, request)
}

// Settings the profile recorded as its own go back to their original while they
// still hold its value; a recorded setting someone changed stays and is reported.
func TestOpenLITGuestCleanupRestoresRecordedSettings(t *testing.T) {
	fixture := newGuestFixture(t, nil)
	fixture.write(t, "var/lib/subyard/openlit/native.json", `{"schema":1,"agents":{"claude":{
		"CLAUDE_CODE_ENABLE_TELEMETRY":{"present":false,"value":null,"managed":"1"},
		"OTEL_METRICS_EXPORTER":{"present":true,"value":"console","managed":"otlp"},
		"OTEL_LOGS_EXPORTER":{"present":false,"value":null,"managed":"otlp"},
		"OTEL_LOG_USER_PROMPTS":{"present":false,"value":null,"managed":"0","previous":["1"]}},
		"codex":{"log_user_prompt":{"present":false,"value":null,"managed":false}}}}`)
	fixture.write(t, "home/dev/.claude/settings.json", `{"env":{"CLAUDE_CODE_ENABLE_TELEMETRY":"1","OTEL_METRICS_EXPORTER":"otlp","OTEL_LOGS_EXPORTER":"none","OTEL_LOG_USER_PROMPTS":"1","OTHER":"x"}}`)
	fixture.write(t, "home/dev/.codex/config.toml", "[otel]\nlog_user_prompt = false\n")
	// The ledger describes the yard user's home only; another user's matching value stays.
	other := `{"env":{"CLAUDE_CODE_ENABLE_TELEMETRY":"1"}}`
	fixture.write(t, "home/other/.claude/settings.json", other)
	// A linked agent directory is never followed.
	fixture.write(t, "elsewhere/config.toml", "[otel.exporter.otlp-http]\nendpoint = \"http://127.0.0.1:4318/v1/logs\"\n")
	if err := os.Symlink(filepath.Join(fixture.root, "elsewhere"), filepath.Join(fixture.root, "home/other/.codex")); err != nil {
		t.Fatal(err)
	}
	code, output := fixture.run(t, "assess")
	if code != retiredGuestPending || !slices.Equal(strings.Fields(output), []string{"directories", "agent-settings", "kept", "claude", "OTEL_LOGS_EXPORTER", "refused", "codex"}) {
		t.Fatalf("assess: %d %q", code, output)
	}
	if code, output := fixture.run(t, "apply", allGuestGroups...); code != 0 {
		t.Fatalf("apply: %d %s", code, output)
	}
	if got := fixture.read(t, "home/dev/.claude/settings.json"); got != "{\n  \"env\": {\n    \"OTEL_METRICS_EXPORTER\": \"console\",\n    \"OTEL_LOGS_EXPORTER\": \"none\",\n    \"OTHER\": \"x\"\n  }\n}\n" {
		t.Fatalf("claude: %s", got)
	}
	if got := fixture.read(t, "home/dev/.codex/config.toml"); got != "" {
		t.Fatalf("codex: %q", got)
	}
	if fixture.read(t, "home/other/.claude/settings.json") != other || !strings.Contains(fixture.read(t, "elsewhere/config.toml"), "4318") {
		t.Fatal("cleanup changed settings outside the ledger's home")
	}
}

// The lane puts the fake in front of the guest's Docker: every call that is not
// the cleanup's own reaches the real one.
func TestOpenLITFakeDockerPassesOtherCallsThrough(t *testing.T) {
	fixture := newGuestFixture(t, map[string]any{"running": true, "containers": []any{}, "volumes": []any{}, "images": map[string]any{}})
	real := testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(real, "docker"), []byte("#!/bin/sh\necho \"real $*\"\n"), 0755)
	for args, want := range map[string]string{"container ls -a": "real container ls -a\n", "info --format {{.ID}}": "real info --format {{.ID}}\n", "volume ls -q": "\n"} {
		command := exec.Command(filepath.Join(fixture.bin, "docker"), strings.Fields(args)...)
		command.Env = []string{"PATH=" + fixture.bin + ":" + real, "FAKE_DOCKER=" + fixture.state}
		if output, err := command.CombinedOutput(); err != nil || string(output) != want {
			t.Fatalf("%s: %q %v", args, output, err)
		}
	}
}

// apply removes only what the plan approved and names what it left outside it;
// the state directory stays while settings it records are left for later.
func TestOpenLITGuestCleanupAppliesOnlyApprovedGroups(t *testing.T) {
	fixture := newGuestFixture(t, map[string]any{
		"running":    true,
		"containers": []map[string]string{{"id": "c1", "project": "subyard-openlit", "image": "sha256:openlit"}},
		"volumes":    []string{"subyard-openlit_openlit-data"},
		"images":     map[string]string{},
	})
	fixture.write(t, "var/lib/subyard/openlit/native.json", `{"schema":1,"agents":{"claude":{"OTEL_LOGS_EXPORTER":{"present":false,"value":null,"managed":"otlp"}}}}`)
	fixture.write(t, "home/dev/.claude/settings.json", `{"env":{"OTEL_LOGS_EXPORTER":"otlp"}}`)
	code, output := fixture.run(t, "apply", "volumes", "directories")
	if code != 0 || !slices.Equal(strings.Fields(output), []string{"containers", "agent-settings", "directories"}) {
		t.Fatalf("apply: %d %q", code, output)
	}
	docker := fixture.docker(t)
	if volumes, _ := json.Marshal(docker["volumes"]); string(volumes) != "[]" {
		t.Fatalf("approved volume kept: %s", volumes)
	}
	if containers, _ := json.Marshal(docker["containers"]); !strings.Contains(string(containers), "c1") {
		t.Fatalf("unapproved container removed: %s", containers)
	}
	fixture.read(t, "var/lib/subyard/openlit/native.json")
	if got := fixture.read(t, "home/dev/.claude/settings.json"); !strings.Contains(got, "OTEL_LOGS_EXPORTER") {
		t.Fatalf("unapproved settings changed: %s", got)
	}
	if code, _ := fixture.run(t, "apply", "unknown"); code != 0 {
		t.Fatalf("unknown approval changed exit: %d", code)
	}
}
