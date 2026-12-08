package reconcileruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/previewroute"
	"github.com/Subyard/Subyard/internal/safefs"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestInstalledRuntimeAbsentAndStoppedSkipGuestAndKeysBootstrap(t *testing.T) {
	for _, state := range []string{"absent", "Stopped", "Running"} {
		t.Run(state, func(t *testing.T) {
			root := testkit.TempDir(t)
			incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{}}
			if state != "absent" {
				incus.Instances["p/i"] = ports.InstanceInfo{Status: state}
			}
			runtime := Runtime{Incus: incus, Executor: incus, Yard: domain.Context{IncusProject: "p", YardInstanceName: "i", Paths: domain.RuntimePaths{DataHome: root, OperatorHome: root}}}
			guest, err := runtime.ObserveInstalledRuntime(context.Background(), "core-guest-runtime")
			wanted := ports.RuntimeStateAbsent
			if state == "Stopped" {
				wanted = ports.RuntimeStateDeferred
			}
			if err != nil || guest.State != wanted || len(incus.ExecCalls) != 0 {
				t.Fatalf("unexpected installation effects: %#v %v calls=%#v", guest, err, incus.ExecCalls)
			}
			if err := runtime.ApplyInstalledRuntime(context.Background(), "core-guest-runtime", "test", testRuntimeOldDigest, testRuntimeNewDigest); !errors.Is(err, domain.ErrPlanStale) {
				t.Fatalf("unavailable apply = %v", err)
			}
		})
	}
}

func TestInstalledGuestMarkerWithMissingHelperIsStaleAndRejectsChangedAssessment(t *testing.T) {
	previewLoopbackFixture(t)
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	private := testkit.TempDir(t)
	incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"p/i": {Status: "Running", Config: map[string]string{"user.subyard.preview_sha256": "owned"}}}}
	prepare := func(payload string) {
		incus.ExecSteps = []testkit.IncusExecStep{
			{Result: ports.InstanceExecResult{Stdout: []byte(payload)}},
			{Result: ports.InstanceExecResult{ExitCode: 1}, Err: errors.New("fixture helper missing")},
		}
	}
	runtime := Runtime{RepositoryRoot: root, Incus: incus, Executor: incus, Environment: []string{"ALLOWS_CODING_TOOLS=false"}, Yard: domain.Context{IncusProject: "p", YardInstanceName: "i", Paths: domain.RuntimePaths{DataHome: private, OperatorHome: private}}}
	prepare("managed helper absent\n")
	guest, err := runtime.ObserveInstalledRuntime(context.Background(), "core-guest-runtime")
	if err != nil || guest.State != ports.RuntimeStateStale {
		t.Fatalf("missing owned helper hidden: %#v %v", guest, err)
	}
	prepare("changed managed helper\n")
	if err := runtime.ApplyInstalledRuntime(context.Background(), "core-guest-runtime", "op", guest.Actual, guest.Desired); !errors.Is(err, domain.ErrPlanStale) {
		t.Fatalf("changed helper authorized: %v", err)
	}
	if len(incus.ExecCalls) != 4 {
		t.Fatalf("stale apply performed extra effects: %v", incus.ExecCalls)
	}
	if !strings.Contains(incus.ExecCalls[0].Request.Command[3], "stat") {
		t.Fatal("actual identity did not inspect installed artifacts")
	}
}

func TestInstalledGuestRefreshWaitsForAgentAfterPreviewNetworkApply(t *testing.T) {
	previewLoopbackFixture(t)
	root := testkit.TempDir(t)
	routePrepared, agentReady := filepath.Join(root, "route-prepared"), filepath.Join(root, "agent-ready")
	for name, payload := range map[string]string{
		"config/preview/subyard-preview":             "preview",
		"config/agents/ccusage/provision.sh":         "usage",
		"scripts/prepare-preview-route.sh":           "#!/bin/sh\nset -eu\n[ \"$1\" = 127.0.0.1 ]\n: > \"$ROUTE_PREPARED\"\n",
		"scripts/refresh-installed-guest-runtime.sh": "#!/bin/sh\nset -eu\n[ -f \"$AGENT_READY\" ]\n",
	} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, path, []byte(payload), 0o755)
	}
	local := map[string]string{previewroute.Key: "obsolete"}
	incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"p/i": {
		Type: domain.YardVM, Status: "Running", LocalConfig: local,
		Config: map[string]string{"user.subyard.preview_sha256": "owned"},
	}}}
	policy := &networkPolicyFixture{}
	executor := &vmAgentFixture{Incus: incus, probe: func(_ context.Context, call int) error {
		if len(policy.ensured) != 1 {
			t.Fatalf("guest agent probed before network policy apply: %+v", policy.ensured)
		}
		if _, err := os.Stat(routePrepared); err != nil {
			t.Fatalf("guest agent probed before preview route preparation: %v", err)
		}
		if call == 1 {
			delete(local, previewroute.Key) // The host-side route removal has converged.
			return errors.New("VM agent isn't currently running")
		}
		testkit.WriteFile(t, agentReady, nil, 0o600)
		return nil
	}}
	runtime := Runtime{RepositoryRoot: root, Incus: incus, Executor: executor, NetworkPolicy: policy,
		Environment: []string{"ALLOWS_CODING_TOOLS=false", "ROUTE_PREPARED=" + routePrepared, "AGENT_READY=" + agentReady},
		Yard:        domain.Context{YardKind: domain.YardVM, IncusProject: "p", YardInstanceName: "i"},
	}
	ctx := context.Background()
	incus.ExecSteps = make([]testkit.IncusExecStep, 2)
	before, err := runtime.ObserveInstalledRuntime(ctx, "core-guest-runtime")
	if err != nil || before.State != ports.RuntimeStateStale {
		t.Fatalf("preview drift: observation=%+v error=%v", before, err)
	}
	incus.ExecSteps = make([]testkit.IncusExecStep, 4)
	if err := runtime.ApplyInstalledRuntime(ctx, "core-guest-runtime", "test", before.Actual, before.Desired); err != nil {
		t.Fatal(err)
	}
	if executor.probes != 2 {
		t.Fatalf("refresh used %d agent probes, want offline then ready", executor.probes)
	}
}

func TestInstalledGuestCCUsageDriftRefreshAndNativeFailures(t *testing.T) {
	previewLoopbackFixture(t)
	root := testkit.TempDir(t)
	marker := filepath.Join(root, "refreshed")
	for name, payload := range map[string]string{
		"config/preview/subyard-preview":             "preview",
		"config/agents/ccusage/provision.sh":         "usage",
		"scripts/refresh-installed-guest-runtime.sh": "#!/bin/sh\nset -eu\n[ \"$1\" = --yes ]\nprintf refreshed >> \"$REFRESH_MARKER\"\n",
	} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, path, []byte(payload), 0o755)
	}
	incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"p/i": {Status: "Running", Config: map[string]string{"user.subyard.ccusage_version": "owned"}}}}
	policy := &networkPolicyFixture{}
	runtime := Runtime{RepositoryRoot: root, Incus: incus, Executor: incus, NetworkPolicy: policy,
		Environment: []string{"ALLOWS_CODING_TOOLS=true", "REFRESH_MARKER=" + marker},
		Yard:        domain.Context{IncusProject: "p", YardInstanceName: "i"}}
	steps := func(files string, result ports.InstanceExecResult, err error) []testkit.IncusExecStep {
		return []testkit.IncusExecStep{
			{Result: ports.InstanceExecResult{Stdout: []byte(files)}},
			{}, // preview is current; only the usage check reports drift
			{Result: result, Err: err},
		}
	}
	drift := func(files string) []testkit.IncusExecStep {
		return steps(files, ports.InstanceExecResult{Stdout: []byte("ccusage-stale\n")}, nil)
	}
	current := ports.InstanceExecResult{Stdout: []byte("ccusage-current\n")}
	ctx := context.Background()
	incus.ExecSteps = drift("legacy binary without receipt")
	before, err := runtime.ObserveInstalledRuntime(ctx, "core-guest-runtime")
	if err != nil || before.State != ports.RuntimeStateStale {
		t.Fatalf("completed usage drift unavailable: %#v %v", before, err)
	}
	check := incus.ExecCalls[len(incus.ExecCalls)-1].Request.Command
	for _, code := range []int{0, 1, 2, 127} {
		command := exec.Command(check[0], check[1:]...)
		command.Stdin = strings.NewReader("test \"$1\" = --check || exit 99\nprintf 'inner output\\n'\nexit " + strconv.Itoa(code) + "\n")
		output, err := command.Output()
		expected := "ccusage-current\n"
		if code == 1 {
			expected = "ccusage-stale\n"
		}
		if code <= 1 {
			if err != nil || string(output) != expected {
				t.Fatalf("completed check %d: %q %v", code, output, err)
			}
		} else {
			var failure *exec.ExitError
			if !errors.As(err, &failure) || failure.ExitCode() != code || len(output) != 0 {
				t.Fatalf("failed check %d: %q %v", code, output, err)
			}
		}
	}
	incus.ExecSteps = drift("changed legacy binary")
	if err := runtime.ApplyInstalledRuntime(ctx, "core-guest-runtime", "op", before.Actual, before.Desired); !errors.Is(err, domain.ErrPlanStale) {
		t.Fatalf("changed usage assessment authorized: %v", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) || len(policy.ensured) != 0 {
		t.Fatal("stale assessment refreshed helpers or networking")
	}
	incus.ExecSteps = append(drift("legacy binary without receipt"), steps("verified binary and receipt", current, nil)...)
	if err := runtime.ApplyInstalledRuntime(ctx, "core-guest-runtime", "op", before.Actual, before.Desired); err != nil {
		t.Fatal(err)
	}
	incus.ExecSteps = steps("verified binary and receipt", current, nil)
	after, err := runtime.ObserveInstalledRuntime(ctx, "core-guest-runtime")
	if err != nil || after.State != ports.RuntimeStateCurrent || after.Desired != before.Desired {
		t.Fatalf("usage refresh not verified: %#v %v", after, err)
	}
	incus.ExecSteps = steps("verified binary and receipt", current, nil)
	if err := runtime.ApplyInstalledRuntime(ctx, "core-guest-runtime", "op", before.Actual, before.Desired); err != nil {
		t.Fatal(err)
	}
	if payload, err := os.ReadFile(marker); err != nil || string(payload) != "refreshed" {
		t.Fatalf("refresh was skipped or repeated: %q %v", payload, err)
	}
	for _, scenario := range []struct {
		name string
		code int
		err  error
		out  string
	}{
		{"transport", 0, errors.New("transport unavailable"), ""},
		{"operation-error-with-exit-one", 1, errors.New("wait for instance command failed"), "ccusage-stale\n"},
		{"other-exit", 2, errors.New("instance command exited with status 2"), ""},
		{"nonzero-without-error", 2, nil, "ccusage-stale\n"},
		{"missing-result", 0, nil, ""},
		{"unexpected-output", 0, nil, "unexpected\nccusage-stale\n"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			incus.ExecSteps = steps("files", ports.InstanceExecResult{ExitCode: scenario.code, Stdout: []byte(scenario.out)}, scenario.err)
			if _, err := runtime.ObserveInstalledRuntime(ctx, "core-guest-runtime"); err == nil {
				t.Fatal("failed usage observation reported readiness")
			}
		})
	}
}

func TestInstalledReleaseReadinessUsesAppliedInitSettings(t *testing.T) {
	previewLoopbackFixture(t)
	root := testkit.TempDir(t)
	for _, path := range []string{"config/preview/subyard-preview", "config/agents/ccusage/provision.sh", "scripts/refresh-installed-guest-runtime.sh", guestFactsSource} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0o700); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, filepath.Join(root, path), []byte("fixture"), 0o644)
	}
	settings := map[string]string{"WEB_PREVIEW_HOST_PORT": "8765", "CCUSAGE_VERSION": "1.0.0", "CCUSAGE_SHA256_AMD64": strings.Repeat("a", 64), "CCUSAGE_SHA256_ARM64": strings.Repeat("b", 64), "ENVIRONMENT_PROFILES": "", "ALLOWS_CODING_TOOLS": "true", "DEV_USER": "dev"}
	projection, _ := json.Marshal(settings)
	for name := range settings {
		t.Run(name, func(t *testing.T) {
			incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"p/i": {Status: "Running", Config: map[string]string{"user.subyard.ccusage_version": "owned"}}}}
			runtime := Runtime{RepositoryRoot: root, Incus: incus, Executor: incus, Yard: domain.Context{IncusProject: "p", YardInstanceName: "i"}}
			for key, value := range settings {
				if key == name {
					value = "new-desired-value"
				}
				runtime.Environment = append(runtime.Environment, key+"="+value)
			}
			steps := func(stale bool) []testkit.IncusExecStep {
				preview := ports.InstanceExecResult{}
				var previewErr error
				if stale {
					preview.ExitCode = 1
					previewErr = errors.New("fixture helper stale")
				}
				return []testkit.IncusExecStep{{Result: ports.InstanceExecResult{Stdout: projection}}, {}, {Result: preview, Err: previewErr}, {Result: ports.InstanceExecResult{Stdout: []byte("ccusage-current\n")}}, {}}
			}
			incus.ExecSteps = steps(false)
			observed, err := projectedReleaseFixture(t, runtime).ObserveInstalledRuntime(context.Background(), "core-guest-runtime")
			if err != nil || observed.State != ports.RuntimeStateCurrent {
				t.Fatalf("pending %s blocked release readiness: %#v %v", name, observed, err)
			}
			usage := incus.ExecCalls[3].Request.Environment
			if usage["CCUSAGE_VERSION"] != settings["CCUSAGE_VERSION"] || usage["CCUSAGE_SHA256_AMD64"] != settings["CCUSAGE_SHA256_AMD64"] {
				t.Fatal("release observation used desired pins")
			}
			incus.ExecSteps = steps(true)
			observed, err = projectedReleaseFixture(t, runtime).ObserveInstalledRuntime(context.Background(), "core-guest-runtime")
			if err != nil || observed.State != ports.RuntimeStateStale {
				t.Fatalf("applied configuration hid stale release helper: %#v %v", observed, err)
			}
		})
	}
}

func TestInstalledReleaseKeyReadinessUsesAppliedPins(t *testing.T) {
	root := testkit.TempDir(t)
	for _, directory := range []string{"scripts", "config/systemd", "tools/bin"} {
		if err := os.MkdirAll(filepath.Join(root, directory), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	settings := map[string]string{"SUBYARD_AGE_VERSION": "1.0.0", "SUBYARD_SOPS_VERSION": "2.0.0", "SUBYARD_AGE_SHA256_AMD64": strings.Repeat("a", 64), "SUBYARD_AGE_SHA256_ARM64": strings.Repeat("a", 64), "SUBYARD_SOPS_SHA256_AMD64": strings.Repeat("b", 64), "SUBYARD_SOPS_SHA256_ARM64": strings.Repeat("b", 64)}
	script := "#!/bin/sh\nset -eu\n"
	for name, value := range settings {
		script += "[ \"$" + name + "\" = '" + value + "' ]\n"
	}
	for name, payload := range map[string]string{"scripts/install-key-tools.sh": script, "scripts/install-keys-auto-sync.sh": "fixture", "config/systemd/subyard-keys-sync.service.in": "fixture", "config/systemd/subyard-keys-sync.timer.in": "fixture"} {
		testkit.WriteFile(t, filepath.Join(root, name), []byte(payload), 0o755)
	}
	receipt := filepath.Join(root, "tools/bin/.subyard-native-tools.json")
	payload, _ := json.Marshal(map[string]any{"schema": 1, "age": "1.0.0", "sops": "2.0.0", "age_archive": strings.Repeat("a", 64), "sops_archive": strings.Repeat("b", 64)})
	testkit.WriteFile(t, receipt, payload, 0o600)
	for name := range settings {
		t.Run(name, func(t *testing.T) {
			runtime := Runtime{RepositoryRoot: root, Yard: domain.Context{Paths: domain.RuntimePaths{DataHome: root, OperatorHome: root}}, Environment: []string{"SUBYARD_KEYS_TOOLS_DIR=" + filepath.Join(root, "tools")}}
			for key, value := range settings {
				if key == name {
					value = "3.0.0"
					if strings.Contains(key, "SHA256") {
						value = strings.Repeat("c", 64)
					}
				}
				runtime.Environment = append(runtime.Environment, key+"="+value)
			}
			ordinary, err := runtime.ObserveInstalledRuntime(context.Background(), "key-tools-runtime")
			if err != nil || ordinary.State != ports.RuntimeStateStale {
				t.Fatalf("desired pin did not remain pending: %#v %v", ordinary, err)
			}
			release, err := projectedReleaseFixture(t, runtime).ObserveInstalledRuntime(context.Background(), "key-tools-runtime")
			if err != nil || release.State != ports.RuntimeStateCurrent {
				t.Fatalf("pending desired pin blocked release readiness: %#v %v", release, err)
			}
		})
	}
}

func TestInstalledKeyLeavesPreserveAbsentToolsAndTimer(t *testing.T) {
	root := testkit.TempDir(t)
	runtime := Runtime{Yard: domain.Context{Paths: domain.RuntimePaths{DataHome: root, OperatorHome: root}}}
	if len(runtime.installedKeyLeaves()) != 0 {
		t.Fatal("empty installation acquired leaves")
	}
	tool := filepath.Join(root, "tools/bin/age")
	if err := os.MkdirAll(filepath.Dir(tool), 0700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, tool, []byte("public tool"), 0755)
	if wanted := []string{"install-key-tools.sh"}; !reflect.DeepEqual(runtime.installedKeyLeaves(), wanted) {
		t.Fatalf("tools bootstrap timer: %v", runtime.installedKeyLeaves())
	}
	unit := filepath.Join(root, ".config/systemd/user/subyard-keys-sync.timer")
	if err := os.MkdirAll(filepath.Dir(unit), 0700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, unit, []byte("timer"), 0644)
	if wanted := []string{"install-key-tools.sh", "install-keys-auto-sync.sh"}; !reflect.DeepEqual(runtime.installedKeyLeaves(), wanted) {
		t.Fatalf("installed leaves = %v", runtime.installedKeyLeaves())
	}
}

func TestInstalledRuntimeFileIdentityBindsAtomicReplacement(t *testing.T) {
	path := filepath.Join(testkit.TempDir(t), "helper")
	testkit.WriteFile(t, path, []byte("public executable"), 0755)
	original, err := installedRuntimeFile(path)
	if err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, path, []byte("changed executable"), 0755)
	changed, err := installedRuntimeFile(path)
	if err != nil || installedRuntimeDigest(original) == installedRuntimeDigest(changed) {
		t.Fatalf("changed public helper not bound: %v", err)
	}
}

func TestInstalledHostKeyRuntimeDoesNotRequireIncus(t *testing.T) {
	root := testkit.TempDir(t)
	for _, path := range []string{"scripts/install-key-tools.sh", "scripts/install-keys-auto-sync.sh", "config/systemd/subyard-keys-sync.service.in", "config/systemd/subyard-keys-sync.timer.in"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0700); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, filepath.Join(root, path), []byte("#!/bin/sh\nexit 1\n"), 0700)
	}
	if err := os.MkdirAll(filepath.Join(root, "tools/bin"), 0700); err != nil {
		t.Fatal(err)
	}
	runtime := Runtime{RepositoryRoot: root, Yard: domain.Context{Paths: domain.RuntimePaths{DataHome: root, OperatorHome: root}}}
	presence, err := runtime.InstalledRuntimePresence(context.Background(), "key-tools-runtime")
	if err != nil || !presence.KeyTools || presence.KeyTimer {
		t.Fatalf("host applicability needs guest: %#v %v", presence, err)
	}
	state, err := runtime.ObserveInstalledRuntime(context.Background(), "key-tools-runtime")
	if err != nil || state.State != ports.RuntimeStateStale {
		t.Fatalf("host tools skipped without guest: %#v %v", state, err)
	}
}

func TestInstalledStoppedGuestPresenceIsConservativeAndBound(t *testing.T) {
	incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"p/i": {Status: "Stopped"}}}
	runtime := Runtime{Incus: incus, Executor: incus, Yard: domain.Context{IncusProject: "p", YardInstanceName: "i"}}
	before, err := runtime.InstalledRuntimePresence(context.Background(), "core-guest-runtime")
	if err != nil || !before.Preview || !before.CCUsage || len(incus.ExecCalls) != 0 {
		t.Fatalf("stopped unknown markers treated as absent or woken: %#v %v", before, err)
	}
	incus.Instances["p/i"] = ports.InstanceInfo{Status: "Stopped", Config: map[string]string{"user.subyard.preview_sha256": "changed-owned-marker"}}
	after, err := runtime.InstalledRuntimePresence(context.Background(), "core-guest-runtime")
	if err != nil || before.Actual == after.Actual {
		t.Fatalf("stopped marker metadata not bound: %v", err)
	}
	for _, state := range []string{"Running", "Stopped"} {
		incus.Instances["p/i"] = ports.InstanceInfo{Status: state, Config: map[string]string{"user.subyard.name": "foreign", "user.subyard.preview_sha256": "installed"}}
		_, err := runtime.ObserveInstalledRuntime(context.Background(), "core-guest-runtime")
		if err == nil || !strings.Contains(err.Error(), "belongs to yard foreign") || len(incus.ExecCalls) != 0 {
			t.Fatalf("foreign guest inspected: %v", err)
		}
	}

}

func projectedReleaseFixture(t *testing.T, runtime Runtime) Runtime {
	t.Helper()
	settings, err := runtime.InstalledReleaseSettings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	environment := runtimeEnvironment(runtime.Environment)
	for name, value := range settings {
		environment[name] = value
	}
	runtime.Environment = nil
	for name, value := range environment {
		runtime.Environment = append(runtime.Environment, name+"="+value)
	}
	return runtime
}

// An update gives an initialized classic ledger its post-quantum identity
// through the key tools activation: it is stale until the identity exists.
// classicKeyLedger returns a runtime whose key ledger a release before
// post-quantum writes created, and installs keygen as its age-keygen.
func classicKeyLedger(t *testing.T, environment ...string) (Runtime, string, func(string)) {
	t.Helper()
	repository, root := testkit.TempDir(t), testkit.TempDir(t)
	for _, name := range []string{"scripts/install-key-tools.sh", "scripts/install-keys-auto-sync.sh", "config/systemd/subyard-keys-sync.service.in", "config/systemd/subyard-keys-sync.timer.in"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(repository, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, filepath.Join(repository, name), []byte("#!/bin/sh\nexit 0\n"), 0o755)
	}
	bin := filepath.Join(root, "tools", "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(bin, "sops"), []byte("#!/bin/sh\nexit 1\n"), 0o755)
	// keygen installs an age-keygen whose -pq key has recipient pq; "fail"
	// makes key generation fail while -y still derives recipients.
	keygen := func(pq string) {
		generate := `printf 'FAKE:%s\n' "$recipient"`
		if pq == "fail" {
			generate = `echo "age-keygen: no entropy" >&2; exit 1`
		}
		testkit.WriteFile(t, filepath.Join(bin, "age-keygen"), []byte(`#!/bin/sh
set -eu
case "$1" in
  -pq) shift; recipient='`+pq+`' ;;
  *) recipient=age1fixture ;;
esac
case "${1:-}" in
  -o) printf 'FAKE:%s\n' "$recipient" > "$2" ;;
  -y) sed -n 's/^FAKE://p' "$2" ;;
  *) `+generate+` ;;
esac
`), 0o755)
	}
	keygen("age1fixture")
	runtime := Runtime{RepositoryRoot: repository, Stderr: io.Discard, Yard: domain.Context{YardName: "default", Paths: domain.RuntimePaths{
		DataHome: root, OperatorHome: root, ConfigHome: filepath.Join(root, "config"), HostBase: filepath.Join(root, "host"),
	}}, Environment: append([]string{"SUBYARD_KEYS_TOOLS_DIR=" + filepath.Join(root, "tools"), "PATH=" + os.Getenv("PATH")}, environment...)}
	credentials, err := runtime.credentialRuntime()
	if err != nil {
		t.Fatal(err)
	}
	if err := credentials.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	if pending, err := credentials.PQIdentityPending(); err != nil || !pending {
		t.Fatalf("classic ledger pending = %v %v", pending, err)
	}
	return runtime, filepath.Join(root, "config", "keys"), keygen
}

func TestInstalledKeyRuntimeCreatesThePostQuantumIdentity(t *testing.T) {
	runtime, keys, keygen := classicKeyLedger(t)
	keygen(testkit.SyntheticPQRecipient("update"))
	stale, err := runtime.ObserveInstalledRuntime(context.Background(), "key-tools-runtime")
	if err != nil || stale.State != ports.RuntimeStateStale {
		t.Fatalf("a classic ledger without its PQ identity is current: %#v %v", stale, err)
	}
	if err := runtime.ApplyInstalledRuntime(context.Background(), "key-tools-runtime", "op-pq", stale.Actual, stale.Desired); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(keys, "identity", "age-pq.txt")); err != nil {
		t.Fatalf("the activation did not create age-pq.txt: %v", err)
	}
	current, err := runtime.ObserveInstalledRuntime(context.Background(), "key-tools-runtime")
	if err != nil || current.State != ports.RuntimeStateCurrent {
		t.Fatalf("activation did not converge: %#v %v", current, err)
	}
}

func TestInstalledKeyRuntimeCompletesWhenThePostQuantumIdentityFails(t *testing.T) {
	t.Run("key generation fails: warned, update completes, next update retries", func(t *testing.T) {
		runtime, keys, keygen := classicKeyLedger(t)
		keygen("fail")
		var stderr bytes.Buffer
		runtime.Stderr = &stderr
		stale, err := runtime.ObserveInstalledRuntime(context.Background(), "key-tools-runtime")
		if err != nil || stale.State != ports.RuntimeStateStale {
			t.Fatalf("observe = %#v %v", stale, err)
		}
		if err := runtime.ApplyInstalledRuntime(context.Background(), "key-tools-runtime", "op-pq", stale.Actual, stale.Desired); err != nil {
			t.Fatalf("a failed PQ identity blocked the update: %v", err)
		}
		if !strings.Contains(stderr.String(), "[warn] the post-quantum age identity was not created: generate post-quantum age identity") ||
			!strings.Contains(stderr.String(), "until yard init creates it") {
			t.Fatalf("warning = %q", stderr.String())
		}
		if _, err := os.Lstat(filepath.Join(keys, "identity", "age-pq.txt")); !os.IsNotExist(err) {
			t.Fatalf("age-pq.txt after a failed generation: %v", err)
		}
		again, err := runtime.ObserveInstalledRuntime(context.Background(), "key-tools-runtime")
		if err != nil || again.State != ports.RuntimeStateStale {
			t.Fatalf("a creatable identity is no longer retried: %#v %v", again, err)
		}
	})
	t.Run("refused key file: not stale, no error", func(t *testing.T) {
		runtime, keys, keygen := classicKeyLedger(t)
		keygen(testkit.SyntheticPQRecipient("update"))
		for name, prepare := range map[string]func(string){
			"group-readable": func(path string) {
				testkit.WriteFile(t, path, []byte("FAKE:"+testkit.SyntheticPQRecipient("update")+"\n"), 0o640)
			},
			"classic key": func(path string) { testkit.WriteFile(t, path, []byte("FAKE:age1fixture\n"), 0o600) },
			"symlink": func(path string) {
				target := filepath.Join(filepath.Dir(path), "elsewhere")
				testkit.WriteFile(t, target, []byte("FAKE:"+testkit.SyntheticPQRecipient("update")+"\n"), 0o600)
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			},
		} {
			path := filepath.Join(keys, "identity", "age-pq.txt")
			if err := os.RemoveAll(path); err != nil {
				t.Fatal(err)
			}
			prepare(path)
			observed, err := runtime.ObserveInstalledRuntime(context.Background(), "key-tools-runtime")
			if err != nil || observed.State != ports.RuntimeStateCurrent {
				t.Fatalf("%s: a key file creation refuses keeps the update stale: %#v %v", name, observed, err)
			}
		}
	})
	t.Run("unreadable identity: observation succeeds", func(t *testing.T) {
		runtime, keys, _ := classicKeyLedger(t)
		testkit.WriteFile(t, filepath.Join(keys, "identity.json"), []byte("{"), 0o600)
		if observed, err := runtime.ObserveInstalledRuntime(context.Background(), "key-tools-runtime"); err != nil || observed.State != ports.RuntimeStateCurrent {
			t.Fatalf("a failed PQ read failed the observation: %#v %v", observed, err)
		}
	})
	t.Run("held ledger lock: bounded wait, update completes", func(t *testing.T) {
		runtime, keys, keygen := classicKeyLedger(t, "SUBYARD_KEYS_PEER_LOCK_SECONDS=1")
		keygen(testkit.SyntheticPQRecipient("update"))
		var stderr bytes.Buffer
		runtime.Stderr = &stderr
		lock, err := safefs.Lock(context.Background(), filepath.Join(keys, "ledger.lock"), false, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Release()
		stale, err := runtime.ObserveInstalledRuntime(context.Background(), "key-tools-runtime")
		if err != nil || stale.State != ports.RuntimeStateStale {
			t.Fatalf("observe = %#v %v", stale, err)
		}
		started := time.Now()
		if err := runtime.ApplyInstalledRuntime(context.Background(), "key-tools-runtime", "op-pq", stale.Actual, stale.Desired); err != nil {
			t.Fatalf("a held ledger lock blocked the update: %v", err)
		}
		if elapsed := time.Since(started); elapsed > 5*time.Second {
			t.Fatalf("the activation waited %s for the ledger lock", elapsed)
		}
		if !strings.Contains(stderr.String(), "credential ledger is busy") {
			t.Fatalf("warning = %q", stderr.String())
		}
	})
}
