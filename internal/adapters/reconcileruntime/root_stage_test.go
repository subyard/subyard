package reconcileruntime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

// rootStageFixture is a running container yard whose host facts need no root:
// NetworkManager is inactive and the check scripts report nothing to do.
type rootStageFixture struct {
	runtime  Runtime
	instance *ports.InstanceInfo
	policy   *stagedNetworkPolicyFixture
	calls    string
}

func newRootStageFixture(t *testing.T) *rootStageFixture {
	t.Helper()
	root := testkit.TempDir(t)
	fixture := &rootStageFixture{calls: filepath.Join(root, "calls"), policy: &stagedNetworkPolicyFixture{}}
	fixture.runtime.RepositoryRoot = root
	for _, directory := range []string{"bin", "scripts", "config", "config/profiles"} {
		if err := os.Mkdir(filepath.Join(root, directory), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", filepath.Join(root, "bin")+":"+os.Getenv("PATH"))
	fixture.tool(t, "bin/systemctl", "echo inactive")
	for _, script := range []string{"profile-services.sh", "install-keys-auto-sync.sh", "install-ssh-relay.sh", "install-power-reconciler.sh"} {
		fixture.tool(t, "scripts/"+script, `echo "$0 $1 ${SUBYARD_SUDO_PREAUTHORIZED:-0}" | sed 's|.*/||' >>`+strconv.Quote(fixture.calls))
	}
	incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{}, Reconcile: ports.ReconcileState{InstanceFound: true}}
	fixture.instance = &ports.InstanceInfo{Name: "yard", Project: "subyard", Status: "RUNNING", Config: map[string]string{},
		Devices: map[string]map[string]string{"eth0": {"ipv4.address": "10.0.0.2"}}}
	incus.Instances["subyard/yard"] = *fixture.instance
	incus.Reconcile.Instance = *fixture.instance
	fixture.runtime = Runtime{RepositoryRoot: root, Incus: incus, NetworkPolicy: fixture.policy,
		Environment: []string{"PATH=" + os.Getenv("PATH"), "SUBYARD_CONFIG_HOME=" + filepath.Join(root, "config")},
		Yard: domain.Context{YardName: "default", IncusProject: "subyard", YardInstanceName: "yard", YardKind: domain.YardContainer,
			SSHPort: 2222, Paths: domain.RuntimePaths{ConfigHome: filepath.Join(root, "config")}}}
	return fixture
}

func (fixture *rootStageFixture) tool(t *testing.T, name, script string) {
	t.Helper()
	testkit.WriteFile(t, filepath.Join(fixture.runtime.RepositoryRoot, name), []byte("#!/bin/bash\n"+script+"\n"), 0o700)
}

func (fixture *rootStageFixture) setInstance(change func(*ports.InstanceInfo)) {
	incus := fixture.runtime.Incus.(*testkit.Incus)
	change(fixture.instance)
	incus.Instances["subyard/yard"], incus.Reconcile.Instance = *fixture.instance, *fixture.instance
}

func TestStageRoot(t *testing.T) {
	networkManager := func(t *testing.T, f *rootStageFixture) { f.tool(t, "bin/systemctl", "echo active") }
	weight := func(_ *testing.T, f *rootStageFixture) {
		f.setInstance(func(i *ports.InstanceInfo) { i.Config["user.subyard.vm_cpu_weight"] = "200" })
	}
	vm := func(_ *testing.T, f *rootStageFixture) { f.runtime.Yard.YardKind = domain.YardVM }
	fails := func(script string, code int) func(*testing.T, *rootStageFixture) {
		return func(t *testing.T, f *rootStageFixture) { f.tool(t, "scripts/"+script, fmt.Sprintf("exit %d", code)) }
	}
	for _, test := range []struct {
		name  string
		stage ports.ReconcileStageID
		set   func(*testing.T, *rootStageFixture)
		want  string
	}{
		{"incus", ports.ReconcileStageIncus, nil, "install or configure Incus"},
		{"project", ports.ReconcileStageProject, nil, ""},
		{"network", ports.ReconcileStageNetwork, nil, "open the host network"},
		{"network policy", ports.ReconcileStageNetworkPolicy, nil, ""},
		{"network policy with root work", ports.ReconcileStageNetworkPolicy, func(_ *testing.T, f *rootStageFixture) {
			f.policy.stage = yardnetwork.StagePlan{Work: true, Root: "apply the host egress rules"}
		}, "apply the host egress rules"},
		{"instance", ports.ReconcileStageInstance, nil, ""},
		{"instance under NetworkManager", ports.ReconcileStageInstance, networkManager, "read NetworkManager's settings"},
		{"instance with a CPU weight", ports.ReconcileStageInstance, weight, "apply the VM CPU weight"},
		{"instance with unknown NetworkManager", ports.ReconcileStageInstance,
			func(t *testing.T, f *rootStageFixture) { f.tool(t, "bin/systemctl", "exit 4") }, "start the yard"},
		{"mounts", ports.ReconcileStageMounts, nil, "mount the yard's host directories"},
		{"provision", ports.ReconcileStageProvision, networkManager, ""},
		{"provision with a stale relay", ports.ReconcileStageProvision, func(t *testing.T, f *rootStageFixture) {
			vm(t, f)
			fails("install-ssh-relay.sh", 1)(t, f)
		}, "install the VM SSH relay"},
		{"test VMs of a running yard", ports.ReconcileStageTestVMs, networkManager, ""},
		{"nested test VMs", ports.ReconcileStageTestVMs, func(_ *testing.T, f *rootStageFixture) { f.runtime.Yard.NestedE2EVMs = true }, "test VM host service"},
		{"SSH of a container", ports.ReconcileStageSSH, fails("install-ssh-relay.sh", 1), ""},
		{"SSH of a VM with a current relay", ports.ReconcileStageSSH, vm, ""},
		{"profile services", ports.ReconcileStageProfileServices, nil, ""},
		{"profile services with root work", ports.ReconcileStageProfileServices, fails("profile-services.sh", 1), "change profile services"},
		{"profile services that fail to answer", ports.ReconcileStageProfileServices, fails("profile-services.sh", 2), "change profile services"},
		{"profile runtimes", ports.ReconcileStageProfileRuntimes, nil, ""},
		{"profile runtimes that cannot be read", ports.ReconcileStageProfileRuntimes, func(t *testing.T, f *rootStageFixture) {
			broken := filepath.Join(f.runtime.RepositoryRoot, "config/profiles/broken")
			if err := os.Mkdir(broken, 0o700); err != nil {
				t.Fatal(err)
			}
			testkit.WriteFile(t, filepath.Join(broken, "profile.json"), []byte("{"), 0o600)
		}, "refresh a profile runtime"},
		{"power", ports.ReconcileStagePower, nil, "install the host boot reconciler"},
		{"keys", ports.ReconcileStageKeys, nil, ""},
		{"keys without lingering", ports.ReconcileStageKeys, fails("install-keys-auto-sync.sh", 1), "keep your user services running"},
		{"finalize", ports.ReconcileStageFinalize, networkManager, "read NetworkManager's settings"},
		{"a stage without an entry", "future", nil, "apply init stage future"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newRootStageFixture(t)
			if test.set != nil {
				test.set(t, fixture)
			}
			got := fixture.runtime.StageRoot(context.Background(), test.stage)
			if (got == "") != (test.want == "") || !strings.Contains(got, test.want) {
				t.Fatalf("StageRoot(%s) = %q, want %q", test.stage, got, test.want)
			}
		})
	}
}

// A removal is asked about as a deselected profile, whatever the yard selects.
func TestProfileServiceRoot(t *testing.T) {
	fixture := newRootStageFixture(t)
	fixture.runtime.Environment = append(fixture.runtime.Environment, "ENVIRONMENT_PROFILES=sample")
	fixture.tool(t, "scripts/profile-services.sh", `[ "$*" = "--check-root sample" ] || exit 0
[ "$ENVIRONMENT_PROFILES" = sample ] || exit 1`)
	apply := fixture.runtime.ProfileServiceRoot(context.Background(), "sample", false)
	remove := fixture.runtime.ProfileServiceRoot(context.Background(), "sample", true)
	if apply != "" || remove == "" {
		t.Fatalf("apply = %q, remove = %q", apply, remove)
	}
}

// A root stage asks right before its script, also when nothing foresaw it, and a
// refusal leaves the script unrun.
func TestApplyStageAsksForRootRightBeforeItsWork(t *testing.T) {
	fixture := newRootStageFixture(t)
	var asked []string
	refusal := errors.New("not authorized")
	runtime := fixture.runtime.WithRootAuthorization(func(_ context.Context, why string) error {
		asked = append(asked, why)
		return refusal
	})
	calls := func() string {
		data, err := os.ReadFile(fixture.calls)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return string(data)
	}
	if err := runtime.ApplyStage(context.Background(), ports.ReconcileStageProfileServices); err != nil || len(asked) != 0 ||
		calls() != "profile-services.sh --check-root 0\nprofile-services.sh --yes 0\n" {
		t.Fatalf("a stage without root work asked: %v %v %q", err, asked, calls())
	}
	before := calls()
	if err := runtime.ApplyStage(context.Background(), ports.ReconcileStagePower); !errors.Is(err, refusal) || len(asked) != 1 || calls() != before {
		t.Fatalf("refused root work ran: %v %v %q", err, asked, calls())
	}
	refusal = nil
	if err := runtime.ApplyStage(context.Background(), ports.ReconcileStagePower); err != nil || len(asked) != 2 ||
		calls() != before+"install-power-reconciler.sh --yes 1\n" {
		t.Fatalf("authorized root work: %v %v %q", err, asked, calls())
	}
}

// Root work that StageRoot missed: the stage stops, authorize asks for it, and
// the stage runs again or ends as the typed refusal.
func TestUnforeseenRootWorkOfAStage(t *testing.T) {
	library, err := filepath.Abs("../../../scripts/lib-power.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, refusal := range []error{errors.New("not authorized"), nil} {
		fixture := newRootStageFixture(t)
		granted := strconv.Quote(fixture.calls + ".granted")
		fixture.tool(t, "bin/sudo", "[ -e "+granted+" ]")
		fixture.tool(t, "scripts/profile-services.sh", `[ "$1" = --yes ] || exit 0
. `+library+`
root_never_prompts || exit 9
root_ready "install a unit" || exit 1
echo installed >>`+strconv.Quote(fixture.calls))
		var asked []string
		runtime := fixture.runtime.WithRootAuthorization(func(_ context.Context, why string) error {
			asked = append(asked, why)
			if refusal == nil {
				testkit.WriteFile(t, fixture.calls+".granted", nil, 0o600)
			}
			return refusal
		})
		err := runtime.ApplyStage(context.Background(), ports.ReconcileStageProfileServices)
		calls, _ := os.ReadFile(fixture.calls)
		if !errors.Is(err, refusal) || (refusal == nil) != (string(calls) == "installed\n") || !slices.Equal(asked, []string{"install a unit"}) {
			t.Fatalf("refusal=%v: %v asked=%q calls=%q", refusal, err, asked, calls)
		}
	}
}

// Provisioning applies a policy that changed after its own stage.
func TestEnsureNetworkPolicyAsksForItsRootWork(t *testing.T) {
	fixture := newRootStageFixture(t)
	fixture.policy.stage = yardnetwork.StagePlan{Work: true, Root: "apply the VM CPU weight"}
	refusal := errors.New("not authorized")
	runtime := fixture.runtime.WithRootAuthorization(func(_ context.Context, why string) error {
		return fmt.Errorf("%s: %w", why, refusal)
	})
	if err := runtime.ensureNetworkPolicy(context.Background()); !errors.Is(err, refusal) || !strings.Contains(err.Error(), "CPU weight") {
		t.Fatalf("policy with root work applied without authorization: %v", err)
	}
}

// Host egress rules that drift inside another stage ask through the same path.
func TestEgressAsRootAsksFirst(t *testing.T) {
	applied := false
	refusal := errors.New("not authorized")
	service := &yardnetwork.Service{ApplyEgressAsRoot: func(context.Context) error { applied = true; return nil }}
	runtime := Runtime{NetworkPolicy: service}.WithRootAuthorization(func(context.Context, string) error { return refusal })
	guarded := runtime.NetworkPolicy.(*yardnetwork.Service)
	if err := guarded.ApplyEgressAsRoot(context.Background()); !errors.Is(err, refusal) || applied {
		t.Fatalf("egress rules changed without authorization: %v %t", err, applied)
	}
	refusal = nil
	if err := guarded.ApplyEgressAsRoot(context.Background()); err != nil || !applied {
		t.Fatalf("authorized egress rules: %v %t", err, applied)
	}
}

// The shipped relay script changes nothing, and needs no root, while the
// published units match; the unit directory and owner are the only test seams.
func TestSSHRelayScriptComparesItsUnitsFirst(t *testing.T) {
	fixture := newRootStageFixture(t)
	root := fixture.runtime.RepositoryRoot
	units := filepath.Join(root, "units")
	if err := os.Mkdir(units, 0o700); err != nil {
		t.Fatal(err)
	}
	source, err := filepath.Abs("../../../scripts")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(filepath.Join(root, "scripts/lib"), os.DirFS(filepath.Join(source, "lib"))); err != nil {
		t.Fatal(err)
	}
	power, err := os.ReadFile(filepath.Join(source, "lib-power.sh"))
	if err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(root, "scripts/lib-power.sh"), power, 0o600)
	script, err := os.ReadFile(filepath.Join(source, "install-ssh-relay.sh"))
	if err != nil {
		t.Fatal(err)
	}
	fixture.tool(t, "bin/proxyd", "")
	replaced := strings.NewReplacer("/etc/systemd/system/$unit", units+"/$unit", "= 0:644 ]", fmt.Sprintf("= %d:644 ]", os.Getuid()),
		"for candidate in ", "for candidate in "+filepath.Join(root, "bin/proxyd")+" ").Replace(string(script))
	testkit.WriteFile(t, filepath.Join(root, "scripts/install-ssh-relay.sh"), []byte(replaced), 0o700)
	fixture.tool(t, "bin/systemctl", "exit 0")
	fixture.tool(t, "bin/sudo", "echo asked >>"+strconv.Quote(fixture.calls)+"\nexit 1")
	fixture.runtime.Yard.YardKind = domain.YardVM
	fixture.runtime.Environment = append(fixture.runtime.Environment, "SUBYARD_ENGINE_CONTEXT=1", "SUBYARD_ENGINE_CONTEXT_SCHEMA=1", "SUBYARD_HOME="+root)
	for _, name := range []string{"SUBYARD_OPERATOR_HOME", "SUBYARD_CONFIG_DIR", "STORAGE_PATH", "HOST_BASE", "RESTRICTED_DISK_PATHS",
		"ACCESS_KIND", "YARD_KIND", "YARD_INSTANCE_NAME", "INCUS_PROJECT", "INCUS_BRIDGE", "SSH_HOST", "DEV_USER", "DEV_UID", "DEV_SUDO", "FORWARD_SSH_AGENT", "NESTED_E2E_VMS"} {
		fixture.runtime.Environment = append(fixture.runtime.Environment, name+"=x")
	}
	needsRoot := func() bool {
		return fixture.runtime.StageRoot(context.Background(), ports.ReconcileStageSSH) != ""
	}
	ensure := func() error {
		return fixture.runtime.runScript(context.Background(), nil, "install-ssh-relay.sh", "--ensure", "2222", "10.0.0.2")
	}
	if !needsRoot() {
		t.Fatal("a missing relay needs no root")
	}
	if err := ensure(); err == nil {
		t.Fatal("a missing relay was reported as installed")
	}
	if data, _ := os.ReadFile(fixture.calls); string(data) != "asked\n" {
		t.Fatalf("a missing relay did not ask for root: %q", data)
	}
	// The rendering of the script itself is the published unit.
	socket, service := filepath.Join(units, "subyard-ssh-relay-2222.socket"), filepath.Join(units, "subyard-ssh-relay-2222.service")
	currentSocket := "[Unit]\nDescription=Subyard VM SSH loopback relay on port 2222\n\n[Socket]\nListenStream=127.0.0.1:2222\nAccept=no\n\n[Install]\nWantedBy=sockets.target\n"
	testkit.WriteFile(t, socket, []byte(currentSocket), 0o644)
	current := "[Unit]\nDescription=Subyard VM SSH relay to 10.0.0.2:22\nAfter=network-online.target\n\n[Service]\nEnvironment=\"SUBYARD_RELAY_OWNER=" + root +
		"\"\nEnvironment=\"SUBYARD_RELAY_UID=" + strconv.Itoa(os.Getuid()) + "\"\nExecStart=" + filepath.Join(root, "bin/proxyd") +
		" 10.0.0.2:22\nNoNewPrivileges=yes\nPrivateTmp=yes\nProtectHome=yes\nProtectSystem=strict\nPrivateDevices=yes\nRestrictAddressFamilies=AF_INET AF_INET6\n"
	testkit.WriteFile(t, service, []byte(current), 0o644)
	if needsRoot() {
		t.Fatal("a current relay needs root")
	}
	if err := ensure(); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(fixture.calls); string(data) != "asked\n" {
		t.Fatalf("a current relay asked for root: %q", data)
	}
	for name, drift := range map[string]func(){
		"address": func() {
			testkit.WriteFile(t, service, []byte(strings.ReplaceAll(current, "10.0.0.2", "10.0.0.3")), 0o644)
		},
		"mode":    func() { testkit.WriteFile(t, service, []byte(current), 0o666) },
		"socket":  func() { testkit.WriteFile(t, socket, []byte("[Socket]\nListenStream=0.0.0.0:2222\n"), 0o644) },
		"stopped": func() { fixture.tool(t, "bin/systemctl", `[ "$1" != is-active ]`) },
	} {
		testkit.WriteFile(t, socket, []byte(currentSocket), 0o644)
		testkit.WriteFile(t, service, []byte(current), 0o644)
		fixture.tool(t, "bin/systemctl", "exit 0")
		drift()
		if !needsRoot() {
			t.Fatalf("a relay with another %s needs no root", name)
		}
	}
}
