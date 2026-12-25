package statusruntime

import (
	"context"
	"errors"
	"fmt"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/uninstall"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/resource"
)

func TestWriteSpaceCacheRetainsRenameErrorForDirectory(t *testing.T) {
	path := filepath.Join(testkit.TempDir(t), "space.cache")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	err := writeSpaceCache(path, "10G", time.Unix(123, 0))
	var rename *os.LinkError
	if !errors.As(err, &rename) || rename.New != path ||
		filepath.Dir(rename.Old) != filepath.Dir(path) || !strings.HasPrefix(filepath.Base(rename.Old), ".space-cache-") {
		t.Fatalf("cache write failure = %v", err)
	}
	want := (&os.LinkError{Op: "rename", Old: rename.Old, New: path, Err: syscall.EEXIST}).Error()
	if err.Error() != want {
		t.Fatalf("cache write error = %q, want %q", err, want)
	}
}

type securityStub struct{ state string }

func installationSpaceHome(t *testing.T) string {
	t.Helper()
	root := testkit.TempDir(t)
	installation := uninstall.Installation{Schema: 1, OperatorUID: uint32(os.Getuid()), DataHome: root, ConfigHome: filepath.Join(root, "config"), RuntimeRoot: filepath.Join(root, "runtime"), CacheRoot: filepath.Join(root, "releases")}
	body, err := uninstall.MarshalInstallation(installation)
	if err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(root, uninstall.ManifestName), body, 0600)
	return root
}

func (stub securityStub) CheckSecurity(context.Context, bool, bool) (string, error) {
	return stub.state, nil
}

type spaceExecutorStub struct {
	result ports.InstanceExecResult
	err    error
	calls  []ports.InstanceExecRequest
}

type statusExecutorFunc func(context.Context, string, string, ports.InstanceExecRequest) (ports.InstanceExecResult, error)

func (function statusExecutorFunc) Exec(
	ctx context.Context, project, instance string, request ports.InstanceExecRequest,
) (ports.InstanceExecResult, error) {
	return function(ctx, project, instance, request)
}

func (stub *spaceExecutorStub) Exec(
	_ context.Context,
	_, _ string,
	request ports.InstanceExecRequest,
) (ports.InstanceExecResult, error) {
	stub.calls = append(stub.calls, request)
	return stub.result, stub.err
}

func TestRuntimeReadsAndRefreshesSpaceSynchronously(t *testing.T) {
	root := installationSpaceHome(t)
	oldTime := time.Unix(100, 0)
	newTime := time.Unix(200, 0)
	cache := filepath.Join(root, "space-demo.cache")
	if err := writeSpaceCache(cache, "2G", oldTime); err != nil {
		t.Fatal(err)
	}
	executor := &spaceExecutorStub{result: ports.InstanceExecResult{Stdout: []byte("3G\n")}}
	runtime := Runtime{StatusContract: resource.StatusContract{Executor: executor}, Now: func() time.Time { return newTime }}
	yard := domain.Context{
		YardName: "demo", IncusProject: "subyard-demo", YardInstanceName: "yard-demo",
		Paths: domain.RuntimePaths{DataHome: root},
	}
	cached, ok := runtime.ReadSpace(yard)
	if !ok || cached.Figure != "2G" || !cached.MeasuredAt.Equal(oldTime) {
		t.Fatalf("cached measurement = %#v ok=%v", cached, ok)
	}
	refreshed, err := runtime.RefreshSpace(context.Background(), yard)
	if err != nil || refreshed.Figure != "3G" || !refreshed.MeasuredAt.Equal(newTime) {
		t.Fatalf("refreshed measurement = %#v err=%v", refreshed, err)
	}
	if len(executor.calls) != 1 || len(executor.calls[0].Command) != 3 ||
		executor.calls[0].Command[0] != "sh" || executor.calls[0].Command[1] != "-c" ||
		!strings.Contains(executor.calls[0].Command[2], "du -skx") ||
		!strings.Contains(executor.calls[0].Command[2], "/srv") {
		t.Fatalf("refresh command = %#v", executor.calls)
	}
	stored, ok := runtime.ReadSpace(yard)
	if !ok || stored != refreshed {
		t.Fatalf("stored measurement = %#v ok=%v, want %#v", stored, ok, refreshed)
	}
	executor.result = ports.InstanceExecResult{Stdout: []byte("1..2G\n")}
	if _, err := runtime.RefreshSpace(context.Background(), yard); err == nil {
		t.Fatal("refresh accepted an invalid measurement")
	}
	stored, ok = runtime.ReadSpace(yard)
	if !ok || stored != refreshed {
		t.Fatalf("invalid refresh changed cache: %#v ok=%v, want %#v", stored, ok, refreshed)
	}
}

func TestSpaceMeasureCommandFailsWhenDuFails(t *testing.T) {
	directory := testkit.TempDir(t)
	du := filepath.Join(directory, "du")
	testkit.WriteFile(t, du, []byte("#!/bin/sh\nprintf '9\\t/\\n'\nexit 1\n"), 0o700)
	command := exec.Command("sh", "-c", spaceMeasureCommand)
	command.Env = append(os.Environ(), "PATH="+directory+string(os.PathListSeparator)+os.Getenv("PATH"))
	output, err := command.CombinedOutput()
	if err == nil {
		t.Fatalf("measurement succeeded after du failure: %q", output)
	}
}

func TestSpaceMeasureCommandAddsMountedSrvSeparately(t *testing.T) {
	directory := testkit.TempDir(t)
	calls := filepath.Join(directory, "calls")
	testkit.WriteFile(t, filepath.Join(directory, "grep"), []byte("#!/bin/sh\nexit 0\n"), 0o700)
	statScript := "#!/bin/sh\ncase \"$*\" in */srv) printf '2\\n' ;; *) printf '1\\n' ;; esac\n"
	testkit.WriteFile(t, filepath.Join(directory, "stat"), []byte(statScript), 0o700)
	duScript := `#!/bin/sh
printf '%s\n' "$*" >>"$SPACE_CALLS"
printf '512\tpath\n'
`
	testkit.WriteFile(t, filepath.Join(directory, "du"), []byte(duScript), 0o700)
	command := exec.Command("sh", "-c", spaceMeasureCommand)
	command.Env = append(os.Environ(),
		"PATH="+directory+string(os.PathListSeparator)+os.Getenv("PATH"),
		"SPACE_CALLS="+calls,
	)
	output, err := command.CombinedOutput()
	if err != nil || string(output) != "1M\n" {
		t.Fatalf("measurement output=%q err=%v", output, err)
	}
	payload, err := os.ReadFile(calls)
	if err != nil || strings.Count(string(payload), "\n") != 2 ||
		!strings.Contains(string(payload), "/srv") {
		t.Fatalf("du calls=%q err=%v", payload, err)
	}
}

func TestSpaceMeasureCommandDoesNotDoubleCountSameDeviceSrv(t *testing.T) {
	directory := testkit.TempDir(t)
	calls := filepath.Join(directory, "calls")
	for name, script := range map[string]string{
		"grep": "#!/bin/sh\nexit 0\n",
		"stat": "#!/bin/sh\nprintf '1\\n'\n",
		"du":   "#!/bin/sh\nprintf '%s\\n' \"$*\" >>\"$SPACE_CALLS\"\nprintf '1024\\tpath\\n'\n",
	} {
		testkit.WriteFile(t, filepath.Join(directory, name), []byte(script), 0o700)
	}
	command := exec.Command("sh", "-c", spaceMeasureCommand)
	command.Env = append(os.Environ(),
		"PATH="+directory+string(os.PathListSeparator)+os.Getenv("PATH"),
		"SPACE_CALLS="+calls,
	)
	output, err := command.CombinedOutput()
	if err != nil || string(output) != "1M\n" {
		t.Fatalf("measurement output=%q err=%v", output, err)
	}
	payload, err := os.ReadFile(calls)
	if err != nil || strings.Count(string(payload), "\n") != 1 || strings.Contains(string(payload), "/srv") {
		t.Fatalf("du calls=%q err=%v", payload, err)
	}
}

func TestSpaceMeasureCommandExcludesOnlyVerifiedInnerIncusStorageAlias(t *testing.T) {
	directory := testkit.TempDir(t)
	calls := filepath.Join(directory, "calls")
	for name, script := range map[string]string{
		"grep": "#!/bin/sh\nexit 0\n",
		"stat": `#!/bin/sh
		case "$*" in
		  *"%d:%i /srv/incus-e2e/storage"|*"%d:%i /var/lib/incus/storage-pools/default") printf '7:11\n' ;;
		  */srv) printf '2\n' ;;
		  *) printf '1\n' ;;
		esac
`,
		"du": `#!/bin/sh
		printf '%s\n' "$*" >>"$SPACE_CALLS"
		printf '512\tpath\n'
`,
	} {
		testkit.WriteFile(t, filepath.Join(directory, name), []byte(script), 0o700)
	}
	output, err := runSpaceMeasureCommand(directory, calls)
	if err != nil || string(output) != "1M\n" {
		t.Fatalf("measurement output=%q err=%v", output, err)
	}
	payload, err := os.ReadFile(calls)
	lines := strings.Split(strings.TrimSpace(string(payload)), "\n")
	if err != nil || len(lines) != 2 || strings.Count(string(payload), "--exclude=") != 1 ||
		lines[0] != "-skx --exclude=/var/lib/incus/storage-pools/default /" ||
		lines[1] != "-skx /srv" {
		t.Fatalf("du calls=%q err=%v", payload, err)
	}
}

func TestSpaceMeasureCommandDoesNotExcludeUnverifiedInnerIncusStorageAlias(t *testing.T) {
	for _, test := range []struct {
		name       string
		statScript string
	}{
		{
			name:       "different identities",
			statScript: "#!/bin/sh\ncase \"$*\" in *'/srv/incus-e2e/storage') printf '7:11\\n' ;; *'/var/lib/incus/storage-pools/default') printf '7:12\\n' ;; */srv) printf '2\\n' ;; *) printf '1\\n' ;; esac\n",
		},
		{
			name:       "absent alias",
			statScript: "#!/bin/sh\ncase \"$*\" in *'/var/lib/incus/storage-pools/default') exit 1 ;; */srv) printf '2\\n' ;; *) printf '1\\n' ;; esac\n",
		},
		{
			name:       "absent source",
			statScript: "#!/bin/sh\ncase \"$*\" in *'/srv/incus-e2e/storage') exit 1 ;; */srv) printf '2\\n' ;; *) printf '1\\n' ;; esac\n",
		},
		{
			name:       "failed identity probe",
			statScript: "#!/bin/sh\ncase \"$*\" in *'%d:%i'*) exit 1 ;; */srv) printf '2\\n' ;; *) printf '1\\n' ;; esac\n",
		},
		{
			name:       "malformed identical identities",
			statScript: "#!/bin/sh\ncase \"$*\" in *'%d:%i'*) printf '1\\n' ;; */srv) printf '2\\n' ;; *) printf '1\\n' ;; esac\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory := testkit.TempDir(t)
			calls := filepath.Join(directory, "calls")
			for name, script := range map[string]string{
				"grep": "#!/bin/sh\nexit 0\n",
				"stat": test.statScript,
				"du":   "#!/bin/sh\nprintf '%s\\n' \"$*\" >>\"$SPACE_CALLS\"\nprintf '512\\tpath\\n'\n",
			} {
				testkit.WriteFile(t, filepath.Join(directory, name), []byte(script), 0o700)
			}
			output, err := runSpaceMeasureCommand(directory, calls)
			if err != nil || string(output) != "1M\n" {
				t.Fatalf("measurement output=%q err=%v", output, err)
			}
			payload, err := os.ReadFile(calls)
			if err != nil || strings.Count(string(payload), "\n") != 2 || strings.Contains(string(payload), "--exclude=") {
				t.Fatalf("du calls=%q err=%v", payload, err)
			}
		})
	}
}

func TestRuntimeUsesTheSameMeasurementCommandForSyncAndAsyncRefresh(t *testing.T) {
	root := installationSpaceHome(t)
	commandPath := filepath.Join(root, "async-command")
	executor := &spaceExecutorStub{result: ports.InstanceExecResult{Stdout: []byte("1G\n")}}
	yard := domain.Context{IncusProject: "subyard", YardInstanceName: "yard", Paths: domain.RuntimePaths{DataHome: root}}
	runtime := Runtime{StatusContract: resource.StatusContract{Executor: executor, Environment: fakeIncusEnvironment(t, `
		for argument do command=$argument; done
		printf '%s' "$command" >"$SPACE_COMMAND"
		printf '1G\n'
	`)}}
	if _, err := runtime.RefreshSpace(context.Background(), yard); err != nil {
		t.Fatal(err)
	}
	runtime.Environment["SPACE_COMMAND"] = commandPath
	cache := filepath.Join(root, "async-space.cache")
	if !runtime.startSpaceRefresh(yard, cache) {
		t.Fatal("async refresh did not start")
	}
	t.Cleanup(func() { waitSpaceCache(t, cache, "1G") })
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if payload, err := os.ReadFile(commandPath); err == nil {
			if got, want := string(payload), executor.calls[0].Command[2]; got != want {
				t.Fatalf("async measurement command = %q, want %q", got, want)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("async refresh did not execute the measurement command")
}

func runSpaceMeasureCommand(directory, calls string) ([]byte, error) {
	command := exec.Command("sh", "-c", spaceMeasureCommand)
	command.Env = append(os.Environ(),
		"PATH="+directory+string(os.PathListSeparator)+os.Getenv("PATH"),
		"SPACE_CALLS="+calls,
	)
	return command.CombinedOutput()
}

func TestValidSpaceFigureUsesStrictGrammar(t *testing.T) {
	for _, value := range []string{"0", "1G", "1.5GiB", "12MB"} {
		if !validSpaceFigure(value) {
			t.Errorf("validSpaceFigure(%q) = false", value)
		}
	}
	for _, value := range []string{"", ".", "1..2", "G", "1.5.2G", "1 GB", "-1G"} {
		if validSpaceFigure(value) {
			t.Errorf("validSpaceFigure(%q) = true", value)
		}
	}
}

func TestRuntimeStartsAndReusesAsyncSpaceRefresh(t *testing.T) {
	root := installationSpaceHome(t)
	environment := fakeIncusEnvironment(t, "printf '1.5G\\n'\n")
	yard := domain.Context{
		YardName: "default", IncusProject: "subyard", YardInstanceName: "yard",
		Paths: domain.RuntimePaths{DataHome: root},
	}
	facts, err := (Runtime{StatusContract: resource.StatusContract{Environment: environment, Security: securityStub{state: "live"}}}).ReadStatusFacts(context.Background(), yard, true)
	if err != nil || len(facts.Shared) != 0 || facts.Security != "live" ||
		facts.Space != "in-yard size unavailable — refresh started" {
		t.Fatalf("structured status result changed: %#v err=%v", facts, err)
	}
	cache := filepath.Join(root, "space.cache")
	waitSpaceCache(t, cache, "1.5G")
	facts, err = (Runtime{StatusContract: resource.StatusContract{Environment: environment}}).ReadStatusFacts(context.Background(), yard, true)
	if err != nil || !strings.HasPrefix(facts.Space, "1.5G  (in-yard rootfs, ") ||
		strings.Contains(facts.Space, "refresh started") {
		t.Fatalf("fresh native cache was not reused: %#v err=%v", facts, err)
	}
	facts, err = (Runtime{}).ReadStatusFacts(context.Background(), yard, false)
	if err != nil || facts.Space != "—  (yard stopped; on-host size: sudo du -sh "+root+")" {
		t.Fatalf("stopped status = %#v err=%v", facts, err)
	}
	if got := spaceCachePath(root, "default"); got != filepath.Join(root, "space.cache") {
		t.Fatalf("default yard cache path = %q", got)
	}
	if got := spaceCachePath(root, "demo"); got != filepath.Join(root, "space-demo.cache") {
		t.Fatalf("named yard cache path = %q", got)
	}
}

func TestSpaceRefreshPreservesCacheOnFailure(t *testing.T) {
	for name, body := range map[string]string{
		"executor failure": "exit 1\n",
		"invalid result":   "printf '1..2G\\n'\n",
	} {
		t.Run(name, func(t *testing.T) {
			cache := filepath.Join(testkit.TempDir(t), "space-demo.cache")
			measured := time.Unix(100, 0)
			if err := writeSpaceCache(cache, "2G", measured); err != nil {
				t.Fatal(err)
			}
			root := filepath.Dir(cache)
			generation, err := uninstall.CaptureRoot(root)
			if err != nil {
				t.Fatal(err)
			}
			_, release, err := uninstall.OwnerLock(context.Background(), root, nil)
			if err != nil {
				t.Fatal(err)
			}
			release()
			command := exec.Command("sh", "-c", spaceRefreshScript, "yard-space-refresh", cache, "subyard-demo", "yard-demo", uninstall.OwnerLockPath(root), fmt.Sprintf("%d:%d", generation.Entries[0].Device, generation.Entries[0].Inode), "0")
			command.Env = environment(fakeIncusEnvironment(t, body))
			if output, err := command.CombinedOutput(); err != nil {
				t.Fatalf("background refresh did not exit quietly: %s: %v", output, err)
			}
			figure, cachedAt := readSpaceCache(cache)
			if figure != "2G" || !cachedAt.Equal(measured) {
				t.Fatalf("failed refresh replaced valid cache: figure=%q measured=%s", figure, cachedAt)
			}
		})
	}
}

func TestRuntimeSkipsRefreshWhenCacheCannotBeWritten(t *testing.T) {
	root := testkit.TempDir(t)
	blocker := filepath.Join(root, "not-a-directory")
	testkit.WriteFile(t, blocker, []byte("fixture"), 0o600)
	facts, err := (Runtime{StatusContract: resource.StatusContract{Environment: fakeIncusEnvironment(t, "printf '1G\\n'\n")}}).
		ReadStatusFacts(context.Background(), domain.Context{
			YardName: "demo", IncusProject: "subyard-demo", YardInstanceName: "yard-demo",
			Paths: domain.RuntimePaths{DataHome: filepath.Join(blocker, "data")},
		}, true)
	if err != nil || facts.Space != "in-yard size unavailable" {
		t.Fatalf("unwritable cache started expensive refresh: facts=%#v err=%v", facts, err)
	}
}

func TestRuntimeProbesPreparedResources(t *testing.T) {
	root := testkit.TempDir(t)
	resources := filepath.Join(root, "config", "profiles", "demo", "resources")
	if err := os.MkdirAll(filepath.Join(resources, "service"), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(resources, "service.res"), []byte(
		"COMMAND=svc\nHANDLER=resources/service/handler.sh\nTITLE=Service\nDASHBOARD=\"https SERVICE_HOST SERVICE_PORT /ui/\"\nACTION=\"up up yard-change reversible\"\nACTION=\"down down yard-change reversible\"\n"), 0o600)
	handler := filepath.Join(resources, "service", "handler.sh")
	testkit.WriteFile(t, handler, []byte("#!/bin/sh\n[ \"$1\" = is-up ]\n"), 0o700)
	registry, err := resource.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	dataHome := filepath.Join(root, "data")
	if err := writeSpaceCache(filepath.Join(dataHome, "space.cache"), "1G", time.Now()); err != nil {
		t.Fatal(err)
	}
	facts, err := (Runtime{StatusContract: resource.StatusContract{Environment: map[string]string{
		"PATH": "/usr/bin:/bin", "SERVICE_HOST": "dashboard.example", "SERVICE_PORT": "8443",
	}, Resources: registry.Definitions(), Program: "yard", Security: securityStub{state: "live"}}}).ReadStatusFacts(context.Background(), domain.Context{
		IncusProject: "subyard", YardInstanceName: "yard",
		Paths: domain.RuntimePaths{DataHome: dataHome},
	}, true)
	if err != nil || len(facts.Shared) != 1 {
		t.Fatalf("resource status failed: %#v err=%v", facts, err)
	}
	status := facts.Shared[0]
	if status.Profile != "demo" || status.Name != "service" || status.State != "up" ||
		status.Hint != "yard svc down" || status.URL != "https://dashboard.example:8443/ui/" {
		t.Fatalf("unexpected resource status: %#v", status)
	}
}

func TestRuntimeNativeManagementStatus(t *testing.T) {
	root := testkit.TempDir(t)
	resources := filepath.Join(root, "config", "profiles", "sample", "resources")
	if err := os.MkdirAll(filepath.Join(resources, "service"), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(resources, "service.res"), []byte(
		"COMMAND=svc\nHANDLER=resources/service/handler.sh\nTITLE=Service\nMANAGEMENT=\"SampleApp SERVICE_HOST SERVICE_PORT operator\"\nACTION=\"up up yard-change reversible\"\nACTION=\"down down yard-change reversible\"\n"), 0o600)
	testkit.WriteFile(t, filepath.Join(resources, "service", "handler.sh"), []byte("#!/bin/sh\n[ \"$1\" = is-up ] && [ \"$SERVICE_UP\" = yes ]\n"), 0o700)
	registry, err := resource.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, host, port, up, hint string
	}{
		{"ipv4", "203.0.113.10", "2226", "yes", "Manage in SampleApp: operator@203.0.113.10:2226"},
		{"hostname", "service.example", "2226", "yes", "Manage in SampleApp: operator@service.example:2226"},
		{"ipv6", "2001:db8::1", "2226", "yes", "Manage in SampleApp: operator@[2001:db8::1]:2226"},
		{"missing host", "", "2226", "yes", "yard svc down"},
		{"unsafe host", "host@example", "2226", "yes", "yard svc down"},
		{"host newline", "host\nexample", "2226", "yes", "yard svc down"},
		{"missing port", "service.example", "", "yes", "yard svc down"},
		{"zero port", "service.example", "0", "yes", "yard svc down"},
		{"large port", "service.example", "65536", "yes", "yard svc down"},
		{"noncanonical port", "service.example", "02226", "yes", "yard svc down"},
		{"down", "service.example", "2226", "no", "yard svc up"},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime := Runtime{StatusContract: resource.StatusContract{Resources: registry.Definitions(), Environment: map[string]string{
				"PATH": "/usr/bin:/bin", "SERVICE_HOST": test.host, "SERVICE_PORT": test.port, "SERVICE_UP": test.up,
			}}}
			statuses := runtime.resourceStatus(context.Background(), true)
			if len(statuses) != 1 || statuses[0].Hint != test.hint || statuses[0].URL != "" {
				t.Fatalf("native management status = %#v", statuses)
			}
		})
	}
	runtime := Runtime{StatusContract: resource.StatusContract{Resources: registry.Definitions(), Environment: map[string]string{
		"PATH": "/usr/bin:/bin", "SERVICE_HOST": "service.example", "SERVICE_PORT": "2226", "SERVICE_UP": "yes",
	}}}
	runtime.Resources[0].Dashboard = &resource.DashboardContract{Scheme: "https", HostSetting: "SERVICE_HOST", PortSetting: "SERVICE_PORT", Path: "/ui/"}
	if status := runtime.resourceStatus(context.Background(), true)[0]; status.URL != "https://service.example:2226/ui/" {
		t.Fatalf("dashboard URL lost with native management: %#v", status)
	}
}

func TestRuntimeOwnerIngressEndpointStatus(t *testing.T) {
	root := testkit.TempDir(t)
	resources := filepath.Join(root, "config", "profiles", "sample", "resources")
	if err := os.MkdirAll(filepath.Join(resources, "service"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, proxy := range map[string]string{
		"tcp":     "sample-tcp SERVICE_IPV4 TCP_PORT SERVICE_INTERFACE tcp:guest:host-port owner-metadata-v1 owner-ipv4-tcp",
		"udp":     "sample-udp SERVICE_IPV4 UDP_PORT SERVICE_INTERFACE udp:guest:host-port owner-metadata-v1 owner-ipv4-udp",
		"tailnet": "sample-tailnet SERVICE_HOST TCP_PORT tcp:127.0.0.1:22 owner-metadata-v1 tailscale-only",
	} {
		testkit.WriteFile(t, filepath.Join(resources, name+".res"), []byte("COMMAND="+name+
			"\nHANDLER=resources/service/handler.sh\nTITLE=Service\nPROXY=\""+proxy+
			"\"\nACTION=\"up up public-ingress-change reversible\"\nACTION=\"down down public-ingress-change reversible\"\nBRINGUP=up\nSHUTDOWN=down\n"), 0o600)
	}
	testkit.WriteFile(t, filepath.Join(resources, "service", "handler.sh"), []byte("#!/bin/sh\n[ \"$1\" = is-up ] && [ \"$SERVICE_UP\" = yes ]\n"), 0o700)
	registry, err := resource.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, address, port, up string
		want                    map[string]string
	}{
		{"up", "203.0.113.5", "443", "yes", map[string]string{"tcp": "203.0.113.5:443/tcp", "udp": "203.0.113.5:51820/udp", "tailnet": ""}},
		{"down", "203.0.113.5", "443", "no", map[string]string{"tcp": "", "udp": "", "tailnet": ""}},
		{"unset address", "", "443", "yes", map[string]string{"tcp": "", "udp": "", "tailnet": ""}},
		{"wildcard address", "0.0.0.0", "443", "yes", map[string]string{"tcp": "", "udp": "", "tailnet": ""}},
		{"invalid port", "203.0.113.5", "0443", "yes", map[string]string{"tcp": "", "udp": "203.0.113.5:51820/udp", "tailnet": ""}},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime := Runtime{StatusContract: resource.StatusContract{Resources: registry.Definitions(), Environment: map[string]string{
				"PATH": "/usr/bin:/bin", "SERVICE_IPV4": test.address, "SERVICE_HOST": "100.64.0.1", "TCP_PORT": test.port,
				"UDP_PORT": "51820", "SERVICE_UP": test.up,
			}}}
			got := map[string]string{}
			for _, status := range runtime.resourceStatus(context.Background(), true) {
				got[status.Name] = status.Endpoint
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("endpoints = %v, want %v", got, test.want)
			}
		})
	}
}

func TestRuntimeReportsSelectedProfilesAndAgentsWithVerifiedDashboard(t *testing.T) {
	for _, route := range []struct{ host, marker string }{
		{"127.0.0.1", "v1:18080"},
		{"100.101.102.103", "v2:100.101.102.103:18080"},
	} {
		t.Run(route.host, func(t *testing.T) {
			root := testkit.TempDir(t)
			dataHome := filepath.Join(root, "data")
			if err := writeSpaceCache(filepath.Join(dataHome, "space.cache"), "1G", time.Now()); err != nil {
				t.Fatal(err)
			}
			executor := &spaceExecutorStub{result: ports.InstanceExecResult{ExitCode: 0}}
			incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
				"subyard/yard": {
					Name: "yard", Project: "subyard", Status: "Running",
					Config: map[string]string{"user.subyard.sample_dashboard": route.marker},
					Devices: map[string]map[string]string{"sample-dashboard": {
						"type": "proxy", "listen": "tcp:" + route.host + ":18080",
						"connect": "tcp:127.0.0.1:8764", "bind": "host",
					}},
				},
			}}
			facts, err := (Runtime{StatusContract: resource.StatusContract{Integrations: []profile.IntegrationDefinition{{Name: "sample-dashboard", Dashboard: &profile.IntegrationDashboard{Scheme: "http", Path: "/", PortSetting: "SAMPLE_DASHBOARD_PORT", GuestPort: 8764, ContainerRoute: &profile.IntegrationRoute{MarkerKey: "user.subyard.sample_dashboard", DeviceName: "sample-dashboard"}}}}, Environment: map[string]string{
				"ENVIRONMENT_PROFILES": "sample-api sample-runtime", "CODING_TOOL_INTEGRATIONS": "codex sample-dashboard",
				"AGENT_sample-dashboard_CHECK": "/usr/local/bin/sample-dashboard-check", "SAMPLE_DASHBOARD_PORT": "18080",
			}, Executor: executor, Incus: incus}}).ReadStatusFacts(context.Background(), domain.Context{
				YardName: "default", YardKind: domain.YardContainer,
				IncusProject: "subyard", YardInstanceName: "yard",
				Paths: domain.RuntimePaths{DataHome: dataHome},
			}, true)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(facts.Profiles, []string{"sample-api", "sample-runtime"}) {
				t.Fatalf("profiles = %#v", facts.Profiles)
			}
			wantAgents := []domain.AgentStatus{
				{Name: "codex", State: "rules-ok", Hint: "installed policy: commit/push prompt; home matcher ok; session approvals unverified"},
				{Name: "sample-dashboard", State: "up", URL: "http://" + route.host + ":18080/", DashboardPort: 18080, DashboardGuestPort: 8764, DashboardScheme: "http", DashboardPath: "/"},
			}
			if !reflect.DeepEqual(facts.Agents, wantAgents) {
				t.Fatalf("agents = %#v, want %#v", facts.Agents, wantAgents)
			}
			if len(executor.calls) != 2 || !slices.ContainsFunc(executor.calls, func(call ports.InstanceExecRequest) bool {
				return slices.Equal(call.Command, []string{"/usr/local/bin/sample-dashboard-check"})
			}) {
				t.Fatalf("integration dashboard probes = %#v", executor.calls)
			}
		})
	}
}

func TestRuntimeDoesNotPublishUnverifiedIntegrationDashboard(t *testing.T) {
	tests := []struct {
		name      string
		yardKind  domain.YardKind
		result    ports.InstanceExecResult
		execErr   error
		device    map[string]string
		marker    string
		port      string
		wantState string
	}{
		{
			name: "service down", result: ports.InstanceExecResult{ExitCode: 1},
			execErr: errors.New("instance exec exited with status 1"), wantState: "down",
		},
		{name: "probe failed", execErr: errors.New("transport failed"), wantState: "?"},
		{
			name: "container route divergent", result: ports.InstanceExecResult{ExitCode: 0},
			device: map[string]string{
				"type": "proxy", "listen": "tcp:127.0.0.1:18081",
				"connect": "tcp:127.0.0.1:8764", "bind": "host",
			}, wantState: "up",
		},
		{
			name: "container route pending", result: ports.InstanceExecResult{ExitCode: 0},
			device: map[string]string{
				"type": "proxy", "listen": "tcp:127.0.0.1:18080",
				"connect": "tcp:127.0.0.1:8764", "bind": "host",
			}, marker: "v1:pending:18080", wantState: "up",
		},
		{name: "vm needs tunnel", yardKind: domain.YardVM, result: ports.InstanceExecResult{ExitCode: 0}, wantState: "up"},
		{
			name: "privileged host port", result: ports.InstanceExecResult{ExitCode: 0}, port: "80",
			device: map[string]string{
				"type": "proxy", "listen": "tcp:127.0.0.1:80",
				"connect": "tcp:127.0.0.1:8764", "bind": "host",
			}, marker: "v1:80", wantState: "up",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			yardKind := test.yardKind
			if yardKind == "" {
				yardKind = domain.YardContainer
			}
			root := testkit.TempDir(t)
			if err := writeSpaceCache(filepath.Join(root, "space.cache"), "1G", time.Now()); err != nil {
				t.Fatal(err)
			}
			incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
				"subyard/yard": {Name: "yard", Project: "subyard", Status: "Running", Devices: map[string]map[string]string{}},
			}}
			if test.device != nil {
				incus.Instances["subyard/yard"].Devices["sample-dashboard"] = test.device
			}
			if test.marker != "" {
				instance := incus.Instances["subyard/yard"]
				instance.Config = map[string]string{
					"user.subyard.sample_dashboard": test.marker,
				}
				incus.Instances["subyard/yard"] = instance
			}
			port := test.port
			if port == "" {
				port = "18080"
			}
			facts, err := (Runtime{StatusContract: resource.StatusContract{Integrations: []profile.IntegrationDefinition{{Name: "sample-dashboard", Dashboard: &profile.IntegrationDashboard{Scheme: "http", Path: "/", PortSetting: "SAMPLE_DASHBOARD_PORT", GuestPort: 8764, ContainerRoute: &profile.IntegrationRoute{MarkerKey: "user.subyard.sample_dashboard", DeviceName: "sample-dashboard"}}}}, Environment: map[string]string{
				"CODING_TOOL_INTEGRATIONS": "sample-dashboard", "AGENT_sample-dashboard_CHECK": "/usr/local/bin/sample-dashboard-check", "SAMPLE_DASHBOARD_PORT": port,
			}, Executor: &spaceExecutorStub{result: test.result, err: test.execErr}, Incus: incus}}).ReadStatusFacts(context.Background(), domain.Context{
				YardKind: yardKind, IncusProject: "subyard", YardInstanceName: "yard",
				Paths: domain.RuntimePaths{DataHome: root},
			}, true)
			if err != nil {
				t.Fatal(err)
			}
			wantPort := 18080
			if test.port == "80" {
				wantPort = 0
			}
			if len(facts.Agents) != 1 || facts.Agents[0].State != test.wantState ||
				facts.Agents[0].URL != "" || facts.Agents[0].DashboardPort != wantPort {
				t.Fatalf("agent status = %#v", facts.Agents)
			}
		})
	}
}

func TestRuntimeBoundsProfileResourceProbe(t *testing.T) {
	root := testkit.TempDir(t)
	resources := filepath.Join(root, "config", "profiles", "demo", "resources")
	if err := os.MkdirAll(filepath.Join(resources, "service"), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(resources, "service.res"), []byte(
		"COMMAND=svc\nHANDLER=resources/service/handler.sh\nTITLE=Service\nACTION=\"up up yard-change reversible\"\nACTION=\"down down yard-change reversible\"\n"), 0o600)
	handler := filepath.Join(resources, "service", "handler.sh")
	testkit.WriteFile(t, handler, []byte("#!/bin/sh\nsleep 2\n"), 0o700)
	registry, err := resource.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	dataHome := filepath.Join(root, "data")
	if err := writeSpaceCache(filepath.Join(dataHome, "space.cache"), "1G", time.Now()); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	facts, err := (Runtime{StatusContract: resource.StatusContract{Environment: map[string]string{"PATH": "/usr/bin:/bin"}, Resources: registry.Definitions()}, ProbeTimeout: 20 * time.Millisecond}).ReadStatusFacts(context.Background(), domain.Context{
		Paths: domain.RuntimePaths{DataHome: dataHome},
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed > 200*time.Millisecond {
		t.Fatalf("profile probe exceeded its deadline: %s", elapsed)
	}
	if len(facts.Shared) != 1 || facts.Shared[0].State != "?" || facts.Shared[0].Hint != "" {
		t.Fatalf("timed out profile did not degrade independently: %#v", facts.Shared)
	}
}

func TestRuntimeRunsOnlyOneConcurrentSpaceRefresh(t *testing.T) {
	root := testkit.TempDir(t)
	calls := filepath.Join(root, "calls")
	environment := fakeIncusEnvironment(t, "printf 'x\\n' >>\"$SPACE_CALLS\"\nsleep 0.2\nprintf '3G\\n'\n")
	environment["SPACE_CALLS"] = calls
	runtime := Runtime{StatusContract: resource.StatusContract{Environment: environment}}
	yard := domain.Context{
		YardName: "demo", IncusProject: "subyard-demo", YardInstanceName: "yard-demo",
		Paths: domain.RuntimePaths{DataHome: root},
	}
	for range 3 {
		if _, err := runtime.ReadStatusFacts(context.Background(), yard, true); err != nil {
			t.Fatal(err)
		}
	}
	waitSpaceCache(t, filepath.Join(root, "space-demo.cache"), "3G")
	payload, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(payload), "\n"); got != 1 {
		t.Fatalf("concurrent status started %d expensive refreshes: %q", got, payload)
	}
}

func fakeIncusEnvironment(t *testing.T, body string) map[string]string {
	t.Helper()
	bin := filepath.Join(testkit.TempDir(t), "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(bin, "incus"), []byte("#!/bin/sh\nset -eu\n"+body), 0o700)
	return map[string]string{"PATH": bin + string(os.PathListSeparator) + os.Getenv("PATH")}
}

func waitSpaceCache(t *testing.T, path, want string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if figure, _ := readSpaceCache(path); figure == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	payload, err := os.ReadFile(path)
	t.Fatalf("space cache did not reach %q: payload=%q err=%v", want, payload, err)
}

func TestProfileDashboardStatusUsesOwnedReadinessAndExistingProjection(t *testing.T) {
	root := testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(root, "owner.sh"), []byte("#!/bin/sh\n[ \"$1\" = --check ] && [ \"$SUBYARD_PROFILE_SELECTED\" = 1 ] && [ \"$PROFILE_READY\" = 1 ]\n"), 0o700)
	declaration := profile.Definition{Name: "sample", Root: root, OwnerService: "owner.sh",
		Dashboard: &profile.IntegrationDashboard{Scheme: "http", Path: "/", PortSetting: "SAMPLE_PORT", GuestPort: 3000, ContainerRoute: &profile.IntegrationRoute{MarkerKey: "user.subyard.sample", DeviceName: "sample-dashboard"}}}
	yard := domain.Context{YardName: "demo", YardKind: domain.YardVM}
	runtime := Runtime{StatusContract: resource.StatusContract{Environment: map[string]string{"ENVIRONMENT_PROFILES": "sample", "SAMPLE_PORT": "22222", "PROFILE_READY": "1"}, Profiles: []profile.Definition{declaration}}}
	ready := runtime.profileDashboardStatus(context.Background(), yard, true)
	if len(ready) != 1 || ready[0].State != "up" || ready[0].URL != "http://127.0.0.1:22222/" {
		t.Fatalf("VM projection: %#v", ready)
	}
	runtime.Environment["PROFILE_READY"] = "0"
	pending := runtime.profileDashboardStatus(context.Background(), yard, true)
	if pending[0].URL != "" || pending[0].State != "down" {
		t.Fatal("pending profile exposed a working link")
	}
	// A native publication journal withholds the URL even if the readiness
	// adapter sees a route restored concurrently, before journal cancellation.
	yard.YardKind, yard.IncusProject, yard.YardInstanceName = domain.YardContainer, "fixture", "yard"
	runtime.Environment["PROFILE_READY"] = "1"
	runtime.Incus = &testkit.Incus{Instances: map[string]ports.InstanceInfo{"fixture/yard": {
		Config:  map[string]string{"user.subyard.sample": "v2:100.64.1.2:22222", "user.subyard.deferred_publication.sample-dashboard": "saved"},
		Devices: map[string]map[string]string{"sample-dashboard": {"type": "proxy", "bind": "host", "listen": "tcp:100.64.1.2:22222", "connect": "tcp:127.0.0.1:3000"}},
	}}}
	if got := runtime.profileDashboardStatus(context.Background(), yard, true); got[0].State != "down" || got[0].URL != "" {
		t.Fatal("deferred publication exposed a working profile link")
	}
	runtime.Environment["ENVIRONMENT_PROFILES"] = ""
	if got := runtime.profileDashboardStatus(context.Background(), yard, true); len(got) != 0 {
		t.Fatal("unselected profile exposed dashboard")
	}
}

func TestProfileDashboardCheckFailureDiagnostics(t *testing.T) {
	root := testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(root, "owner.sh"), []byte("#!/bin/sh\nprintf 'private-sentinel' >&2\nexit 7\n"), 0o700)
	runtime := Runtime{StatusContract: resource.StatusContract{Environment: map[string]string{"ENVIRONMENT_PROFILES": "sample"}, Profiles: []profile.Definition{{Name: "sample", Root: root, OwnerService: "owner.sh", Dashboard: &profile.IntegrationDashboard{}}}}}
	for _, category := range []string{"native-failure", "deadline", "cancelled", "unavailable"} {
		t.Run(category, func(t *testing.T) {
			ctx := context.Background()
			if category == "deadline" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, time.Now().Add(-time.Second))
				defer cancel()
			}
			if category == "cancelled" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			probeRuntime := runtime
			if category == "unavailable" {
				probeRuntime.Profiles = append([]profile.Definition(nil), runtime.Profiles...)
				probeRuntime.Profiles[0].OwnerService = "missing-private-sentinel"
			}
			status := probeRuntime.profileDashboardStatus(ctx, domain.Context{YardName: "fixture", YardKind: domain.YardVM}, true)
			if len(status) != 1 || status[0].State != "down" || status[0].URL != "" || !strings.Contains(status[0].Hint, "profile check reason="+category+" ") || !strings.Contains(status[0].Hint, "budget_ms=30000") || strings.Contains(status[0].Hint, "private-sentinel") || strings.Contains(status[0].Hint, root) {
				t.Fatalf("unsafe failure projection: %+v", status)
			}
			if category == "native-failure" && !strings.Contains(status[0].Hint, "native_exit=7 elapsed_ms=") {
				t.Fatalf("native exit omitted: %s", status[0].Hint)
			}
		})
	}
}

func TestProfileDashboardFullCheckMayExceedFormerFiveSeconds(t *testing.T) {
	t.Parallel()
	root := testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(root, "owner.sh"), []byte("#!/bin/sh\n[ \"$1\" = --check ] && [ \"$SUBYARD_PROFILE_SELECTED\" = 1 ] || exit 7\nprintf private-sentinel >&2\nexec sleep 5.2\n"), 0o700)
	runtime := Runtime{StatusContract: resource.StatusContract{Environment: map[string]string{"ENVIRONMENT_PROFILES": "sample", "PORT": "22222"}, Profiles: []profile.Definition{{Name: "sample", Root: root, OwnerService: "owner.sh", Dashboard: &profile.IntegrationDashboard{Scheme: "http", PortSetting: "PORT"}}}}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	got := runtime.profileDashboardStatus(ctx, domain.Context{YardKind: domain.YardVM}, true)
	if len(got) != 1 || got[0].State != "up" || got[0].URL != "http://127.0.0.1:22222" || strings.Contains(got[0].Hint, "private-sentinel") {
		t.Fatalf("full owner check was not verified: %+v", got)
	}
}

type dashboardBudgetDeadline struct {
	ports.Incus
	deadlines []time.Time
}

func (fake *dashboardBudgetDeadline) Instance(ctx context.Context, _, _ string) (ports.InstanceInfo, error) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return ports.InstanceInfo{}, errors.New("profile check has no deadline")
	}
	fake.deadlines = append(fake.deadlines, deadline)
	return ports.InstanceInfo{Config: map[string]string{"fixture.route": "v2:100.64.1.2:22222"}, Devices: map[string]map[string]string{"fixture-dashboard": {"type": "proxy", "bind": "host", "listen": "tcp:100.64.1.2:22222", "connect": "tcp:127.0.0.1:3000"}}}, nil
}
func TestProfileDashboardBudgetIsSharedAcrossSelectedProfiles(t *testing.T) {
	incus := &dashboardBudgetDeadline{}
	runtime := Runtime{StatusContract: resource.StatusContract{Environment: map[string]string{"ENVIRONMENT_PROFILES": "first second third", "PORT": "22222"}, Incus: incus}, ProbeTimeout: 2 * profile.ReadinessTimeout}
	for _, name := range []string{"first", "second", "third"} {
		runtime.Profiles = append(runtime.Profiles, profile.Definition{Name: name, Root: "/bin", OwnerService: "true", Dashboard: &profile.IntegrationDashboard{Scheme: "http", PortSetting: "PORT", GuestPort: 3000, ContainerRoute: &profile.IntegrationRoute{MarkerKey: "fixture.route", DeviceName: "fixture-dashboard"}}})
	}
	before := time.Now()
	got := runtime.profileDashboardStatus(context.Background(), domain.Context{YardKind: domain.YardContainer}, true)
	after := time.Now()
	if len(got) != 3 || len(incus.deadlines) != 3 {
		t.Fatal("selected profile checks or URL probes missing")
	}
	for i, row := range got {
		if row.State != "up" || row.URL != "http://100.64.1.2:22222" {
			t.Fatalf("profile owner check failed: %+v", row)
		}
		if !incus.deadlines[i].Equal(incus.deadlines[0]) {
			t.Fatal("selected profiles received separate readiness budgets")
		}
	}
	if incus.deadlines[0].Before(before.Add(profile.ReadinessTimeout)) || incus.deadlines[0].After(after.Add(profile.ReadinessTimeout)) {
		t.Fatal("shared phase used the wrong readiness duration")
	}
}

func TestProfileDashboardCancellationKillsDescendants(t *testing.T) {
	for _, reason := range []string{"deadline", "cancelled"} {
		t.Run(reason, func(t *testing.T) {
			root := testkit.TempDir(t)
			pidFile := filepath.Join(root, "child")
			testkit.WriteFile(t, filepath.Join(root, "owner.sh"), []byte("#!/bin/sh\nsleep 30 &\nprintf '%s\\n' \"$!\" > \"$CHILD_PID\"\nwait\n"), 0o700)
			runtime := Runtime{StatusContract: resource.StatusContract{Environment: map[string]string{"ENVIRONMENT_PROFILES": "sample", "CHILD_PID": pidFile}, Profiles: []profile.Definition{{Name: "sample", Root: root, OwnerService: "owner.sh", Dashboard: &profile.IntegrationDashboard{}}}}}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			result := make(chan []domain.SharedResourceStatus, 1)
			go func() { result <- runtime.profileDashboardStatus(ctx, domain.Context{YardKind: domain.YardVM}, true) }()
			var pid int
			for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
				if data, err := os.ReadFile(pidFile); err == nil {
					pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
					if pid > 0 {
						break
					}
				}
			}
			if pid <= 0 {
				t.Fatal("synthetic owner did not start its child")
			}
			process := func() []string {
				data, _ := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
				if last := strings.LastIndexByte(string(data), ')'); last >= 0 {
					return strings.Fields(string(data)[last+1:])
				}
				return nil
			}
			identity := process()
			if len(identity) <= 19 {
				t.Fatal("synthetic child identity unavailable")
			}
			t.Cleanup(func() {
				if current := process(); len(current) > 19 && current[19] == identity[19] {
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
			})
			if reason == "cancelled" {
				cancel()
			}
			select {
			case rows := <-result:
				if len(rows) != 1 || rows[0].State != "down" || rows[0].URL != "" || !strings.Contains(rows[0].Hint, "reason="+reason+" ") {
					t.Fatalf("cancellation projection: %+v", rows)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("shorter parent did not bound owner check")
			}
			for end := time.Now().Add(500 * time.Millisecond); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
				if current := process(); len(current) <= 19 || current[0] == "Z" || current[19] != identity[19] {
					return
				}
			}
			t.Fatal("read-only owner descendant survived cancellation")
		})
	}
}

// expiringParent is a parent context whose deadline arrives when the test
// expires it, so a slow owner check under load cannot exhaust it first.
type expiringParent struct {
	context.Context
	done chan struct{}
}

func (parent expiringParent) Done() <-chan struct{} { return parent.done }

func (parent expiringParent) Err() error {
	select {
	case <-parent.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

type dashboardURLDeadline struct {
	ports.Incus
	calls   int
	escaped bool
	expire  func()
}

func (fake *dashboardURLDeadline) Instance(ctx context.Context, _, _ string) (ports.InstanceInfo, error) {
	fake.calls++
	fake.expire()
	select {
	case <-ctx.Done():
		return ports.InstanceInfo{}, ctx.Err()
	case <-time.After(5 * time.Second):
		fake.escaped = true
		return ports.InstanceInfo{}, errors.New("URL verification outlived its parent")
	}
}

func TestProfileDashboardParentDeadlineAlsoGatesURLVerification(t *testing.T) {
	root := testkit.TempDir(t)
	marker := filepath.Join(root, "started")
	testkit.WriteFile(t, filepath.Join(root, "owner.sh"), []byte("#!/bin/sh\nprintf started > \"$MARKER\"\n"), 0o700)
	ctx := expiringParent{Context: context.Background(), done: make(chan struct{})}
	incus := &dashboardURLDeadline{expire: func() {
		if ctx.Err() == nil {
			close(ctx.done)
		}
	}}
	// Only the parent can end URL verification: the probe's own bound is far away.
	runtime := Runtime{StatusContract: resource.StatusContract{Environment: map[string]string{"ENVIRONMENT_PROFILES": "sample", "MARKER": marker}, Incus: incus, Profiles: []profile.Definition{{Name: "sample", Root: root, OwnerService: "owner.sh", Dashboard: &profile.IntegrationDashboard{ContainerRoute: &profile.IntegrationRoute{}}}}}, ProbeTimeout: time.Hour}
	got := runtime.profileDashboardStatus(ctx, domain.Context{YardKind: domain.YardContainer}, true)
	if len(got) != 1 || got[0].State != "down" || got[0].URL != "" || !strings.Contains(got[0].Hint, "reason=deadline ") || incus.calls != 1 || incus.escaped {
		t.Fatalf("URL verification escaped parent budget: %+v", got)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	got = runtime.profileDashboardStatus(ctx, domain.Context{YardKind: domain.YardContainer}, true)
	if len(got) != 1 || !strings.Contains(got[0].Hint, "reason=deadline ") || incus.calls != 1 {
		t.Fatal("expired phase ran another probe")
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("expired phase launched owner")
	}
	runtime.profileDashboardStatus(context.Background(), domain.Context{YardKind: domain.YardContainer}, false)
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("stopped yard launched owner")
	}
}

func TestQueuedNativeSpaceWriterDoesNotRecreateRemovedRoot(t *testing.T) {
	root := testkit.TempDir(t)
	generation, err := uninstall.CaptureRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	_, release, err := uninstall.OwnerLock(context.Background(), root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	command := exec.Command("/bin/sh", "-c", spaceRefreshScript, "queued-space", filepath.Join(root, "space.cache"), "fixture-project", "fixture-instance", uninstall.OwnerLockPath(root), fmt.Sprintf("%d:%d", generation.Entries[0].Device, generation.Entries[0].Inode), "0")
	if err = os.Remove(root); err != nil {
		t.Fatal(err)
	}
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("queued native writer: %v %s", err, output)
	}
	if _, err = os.Stat(root); !os.IsNotExist(err) {
		t.Fatal("queued status producer recreated removed root", err)
	}
}

func TestOldNativeSpaceWriterRefusesAdvancedEpochInRetainedRoot(t *testing.T) {
	root := installationSpaceHome(t)
	generation, err := uninstall.CaptureRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	_, release, err := uninstall.OwnerLock(context.Background(), root, nil)
	if err != nil {
		t.Fatal(err)
	}
	release()
	command := exec.Command("/bin/sh", "-c", spaceRefreshScript, "old-space", filepath.Join(root, "space.cache"), "fixture-project", "fixture-instance", uninstall.OwnerLockPath(root), fmt.Sprintf("%d:%d", generation.Entries[0].Device, generation.Entries[0].Inode), "0")
	command.Env = environment(fakeIncusEnvironment(t, "printf '2G\\n'\n"))
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("existing writer: %v %s", err, output)
	}
	if _, err := os.Stat(filepath.Join(root, "space.cache")); err != nil {
		t.Fatal("existing writer was not admitted", err)
	}
	if err := os.Remove(filepath.Join(root, "space.cache")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, uninstall.ManifestName)); err != nil {
		t.Fatal(err)
	}
	_, release, err = uninstall.OwnerLock(context.Background(), root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = uninstall.AdvanceOwnerEpoch(root, 0, 1); err != nil {
		release()
		t.Fatal(err)
	}
	release()
	command = exec.Command("/bin/sh", "-c", spaceRefreshScript, "old-space", filepath.Join(root, "space.cache"), "fixture-project", "fixture-instance", uninstall.OwnerLockPath(root), fmt.Sprintf("%d:%d", generation.Entries[0].Device, generation.Entries[0].Inode), "0")
	command.Env = environment(fakeIncusEnvironment(t, "printf '2G\\n'\n"))
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("old native writer: %v %s", err, output)
	}
	if _, err := os.Lstat(filepath.Join(root, "space.cache")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("old native writer published after full cleanup", err)
	}
}

func TestProfileAdvisoryStatusShowsConvergedWarningWithDeclaredRemediation(t *testing.T) {
	root := testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(root, "owner.sh"), []byte("#!/bin/sh\n[ \"$1\" = --check ] && [ \"$SUBYARD_PROFILE_DIAGNOSTICS\" = 1 ] || exit 3\n"+
		"[ -n \"$ADVISORY\" ] && printf 'subyard-profile-advisory-v1 %s\\n' \"$ADVISORY\" >&2\nexit \"${EXIT:-0}\"\n"), 0o700)
	runtime := Runtime{StatusContract: resource.StatusContract{Environment: map[string]string{"ENVIRONMENT_PROFILES": "sample", "ADVISORY": "storage-capacity"}, Profiles: []profile.Definition{{Name: "sample", Root: root, OwnerService: "owner.sh", Advisories: map[string]string{"storage-capacity": "inside the yard run cleanup"}}}}}
	yard := domain.Context{YardName: "demo", YardKind: domain.YardVM}
	want := []domain.SharedResourceStatus{{Profile: "sample", Name: "storage-capacity", State: "warning", Hint: "inside the yard run cleanup"}}
	if got := runtime.profileAdvisoryStatus(context.Background(), yard, true); !reflect.DeepEqual(got, want) {
		t.Fatalf("advisory: %#v", got)
	}
	for _, change := range []struct{ name, key, value string }{
		{"unconverged", "EXIT", "1"}, {"undeclared", "ADVISORY", "private-canary"}, {"unselected", "ENVIRONMENT_PROFILES", ""},
	} {
		environment := map[string]string{"ENVIRONMENT_PROFILES": "sample", "ADVISORY": "storage-capacity", change.key: change.value}
		runtime.Environment = environment
		if got := runtime.profileAdvisoryStatus(context.Background(), yard, true); len(got) != 0 {
			t.Fatalf("%s profile showed an advisory: %#v", change.name, got)
		}
	}
	if got := runtime.profileAdvisoryStatus(context.Background(), yard, false); len(got) != 0 {
		t.Fatal("stopped yard ran an advisory check")
	}
}

func TestDashboardProfileAdvisoryUsesOneProbe(t *testing.T) {
	root := testkit.TempDir(t)
	runs := filepath.Join(root, "runs")
	testkit.WriteFile(t, filepath.Join(root, "owner.sh"), []byte("#!/bin/sh\necho run >> \"$RUNS\"\nprintf 'subyard-profile-advisory-v1 storage-capacity\\n' >&2\n"), 0o700)
	runtime := Runtime{StatusContract: resource.StatusContract{Environment: map[string]string{"ENVIRONMENT_PROFILES": "sample", "SAMPLE_PORT": "22222", "RUNS": runs}, Profiles: []profile.Definition{{Name: "sample", Root: root, OwnerService: "owner.sh", Advisories: map[string]string{"storage-capacity": "run cleanup"},
		Dashboard: &profile.IntegrationDashboard{Scheme: "http", Path: "/", PortSetting: "SAMPLE_PORT"}}}}}
	yard := domain.Context{YardName: "demo", YardKind: domain.YardVM}
	got := append(runtime.profileDashboardStatus(context.Background(), yard, true), runtime.profileAdvisoryStatus(context.Background(), yard, true)...)
	calls, _ := os.ReadFile(runs)
	if len(got) != 2 || got[0].State != "up" || got[1] != (domain.SharedResourceStatus{Profile: "sample", Name: "storage-capacity", State: "warning", Hint: "run cleanup"}) || string(calls) != "run\n" {
		t.Fatalf("status %#v after probes %q", got, calls)
	}
}
