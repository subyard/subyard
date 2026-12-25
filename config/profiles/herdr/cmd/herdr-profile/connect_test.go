package main

import (
	"bytes"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/testkit"
)

const (
	yardObserved = `{"Core":{"ID":"yard-core"},"PID":42}`
	yardRows     = `{"yardRef":{"hostId":"Owner","yardName":"default"},"accessKind":"local","yardKind":"container","yardInstanceName":"yard","state":"RUNNING"}`
)

type connectFixture struct {
	connector
	root   string
	stdout bytes.Buffer
	stderr bytes.Buffer
}

func (fixture *connectFixture) write(t *testing.T, name, content string) {
	t.Helper()
	testkit.WriteFile(t, filepath.Join(fixture.root, name), []byte(content), 0o700)
}

// calls returns the recorded changes: hc machine additions and nested yard commands.
func (fixture *connectFixture) calls() string {
	data, _ := os.ReadFile(filepath.Join(fixture.root, "calls"))
	return string(data)
}

// newConnectFixture fakes hc, the ssh command into the yard and the yard
// command. The selected yard is the local default one.
func newConnectFixture(t *testing.T, machines string, running bool) *connectFixture {
	t.Helper()
	root := testkit.TempDir(t)
	fixture := &connectFixture{root: root}
	fixture.connector = connector{yard: filepath.Join(root, "yard"), home: root, incus: true, ssh: filepath.Join(root, "ssh"),
		sockets: []string{filepath.Join(root, "absent.sock")}, stdout: &fixture.stdout, stderr: &fixture.stderr}
	if err := os.MkdirAll(filepath.Join(root, ".local", "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Children must not see the selected yard's settings or the implied consent.
	clean := "#!/bin/sh\n[ -z \"${YARD_NAME:-}${ASSUME_YES:-}\" ] || { echo 'leaked environment' >&2; exit 99; }\n"
	fixture.write(t, ".local/bin/hc", clean+`case "$1 ${2-}" in
  '--version ') echo 'hc 0.1.23' ;;
  'machine ls') echo '{"machines":[`+machines+`]}' ;;
  'machine add') echo "hc $*" >> '`+root+`/calls'
    [ ! -e '`+root+`/refuse' ] || { echo '{"error":{"message":"not reachable","hint":"check ssh"}}' >&2; exit 1; } ;;
  *) exit 9 ;;
esac
`)
	fixture.write(t, "ssh", clean+"echo yard\necho '"+yardObserved+"'\n")
	fixture.write(t, "yard", clean+`if [ "$1" = yards ]; then cat '`+root+`/yards'; exit "$(cat '`+root+`/yards-rc')"; fi
echo "yard $*" >> '`+root+`/calls'
case "$*" in *broken*) exit 1 ;; *' shell -- true') : > '`+root+`/trusted' ;; esac
`)
	fixture.write(t, "yards", "["+yardRows+"]")
	fixture.write(t, "yards-rc", "0")
	if running {
		path := filepath.Join(testkit.SocketDir(t), "core.sock")
		listener, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { listener.Close() })
		fixture.sockets = append(fixture.sockets, path)
	}
	for name, value := range map[string]string{"PATH": "/usr/bin:/bin", "YARD_NAME": "default", "ACCESS_KIND": "local", "SSH_HOST": "yard", "ASSUME_YES": "1"} {
		t.Setenv(name, value)
	}
	return fixture
}

func TestConnectComparesWithExistingMachines(t *testing.T) {
	for name, test := range map[string]struct {
		machines string
		change   bool
		refused  bool
		text     []string
	}{
		"new":                                {`{"id":"other","name":"other","target":"elsewhere","via":false}`, true, false, []string{"Owner/default: ", "Herdr machine owner-default through SSH alias yard"}},
		"same Core under any name and route": {`{"id":"yard-core","name":"mine","target":"dev@host:6768","via":false}`, false, false, []string{"unchanged: already Herdr machine mine"}},
		"name of another target":             {`{"id":"other","name":"owner-default","target":"elsewhere","via":false}`, false, true, []string{"owner-default already connects to elsewhere", "hc machine rename owner-default"}},
		"recreated Core":                     {`{"id":"old","name":"owner-default","target":"yard","via":false}`, false, true, []string{"added for an earlier Core", "hc machine rm owner-default"}},
		"name and alias of two machines": {`{"id":"a","name":"owner-default","target":"elsewhere","via":false},{"id":"b","name":"old","target":"yard","via":false}`, false, true,
			[]string{"already connects to elsewhere", "hc machine rm old"}},
	} {
		t.Run(name, func(t *testing.T) {
			for _, check := range []bool{true, false} {
				fixture := newConnectFixture(t, test.machines, true)
				fixture.check = check
				err := fixture.connectSelected()
				text := fixture.stdout.String()
				if err != nil {
					text = err.Error()
				}
				if (err != nil) != test.refused {
					t.Fatalf("check=%v err=%v stdout=%s", check, err, text)
				}
				for _, want := range test.text {
					if !strings.Contains(text, want) {
						t.Errorf("check=%v: %q lacks %q", check, text, want)
					}
				}
				want := ""
				if test.change && !check {
					want = "hc machine add yard --name owner-default --json\n"
				}
				if fixture.calls() != want {
					t.Errorf("check=%v calls: %q", check, fixture.calls())
				}
			}
		})
	}
}

func TestConnectCheckDoesNotStartLocalCore(t *testing.T) {
	fixture := newConnectFixture(t, ``, false)
	fixture.check = true
	fixture.write(t, ".local/bin/hc", "#!/bin/sh\n[ \"$1\" = --version ] && echo 'hc 0.1.23' && exit\nexit 9\n")
	if err := fixture.connectSelected(); err != nil || !strings.Contains(fixture.stdout.String(), "existing machines are checked") {
		t.Fatalf("err=%v stdout=%s", err, fixture.stdout.String())
	}
}

// hc starts Core in the runtime directory, or in the state directory when the
// login has none.
func TestConnectCheckFindsLocalCoreOfAnyLogin(t *testing.T) {
	for name, path := range map[string]string{
		"runtime directory":    "run/herdr-core/default.sock",
		"no runtime directory": ".local/state/herdr-core/default/default.sock",
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newConnectFixture(t, `{"id":"yard-core","name":"mine","target":"yard","via":false}`, false)
			fixture.check = true
			// A socket path is limited to about 100 bytes.
			home := testkit.SocketDir(t)
			t.Setenv("XDG_RUNTIME_DIR", "")
			if name == "runtime directory" {
				t.Setenv("XDG_RUNTIME_DIR", filepath.Join(home, "run"))
			}
			// The computer that runs this test can have its own Core.
			fixture.sockets = slices.DeleteFunc(localCoreSockets(home), func(path string) bool { return strings.HasPrefix(path, "/run/user/") })
			socket := filepath.Join(home, path)
			if err := os.MkdirAll(filepath.Dir(socket), 0o700); err != nil {
				t.Fatal(err)
			}
			listener, err := net.Listen("unix", socket)
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			if err := fixture.connectSelected(); err != nil || !strings.Contains(fixture.stdout.String(), "unchanged: already Herdr machine mine") {
				t.Fatalf("err=%v stdout=%s", err, fixture.stdout.String())
			}
		})
	}
}

func TestConnectCollectsRefusals(t *testing.T) {
	for name, test := range map[string]struct{ ssh, state, want string }{
		"not installed": {"echo yard; exit 78", "RUNNING", "Herdr is not installed in the yard; run yard -Y long"},
		"Core stopped":  {"echo yard; echo null", "RUNNING", "Herdr Core is stopped in the yard; run yard -Y long"},
		"invalid":       {"echo yard; echo text", "RUNNING", "invalid Herdr Core status"},
		"incomplete":    {`echo yard; echo '{"PID":42}'`, "RUNNING", "incomplete Herdr Core status"},
		"unreachable":   {"echo refused >&2; exit 255", "RUNNING", "observe the yard's Herdr Core over SSH: refused"},
		"another host":  {"echo owner-host; exit 78", "RUNNING", `reaches "owner-host" instead of the yard`},
		"unknown state": {"exit 9", "UNKNOWN", "the yard's state is unknown, because Incus on its owner does not answer; see yard -Y long"},
		"stopped yard":  {"exit 9", "STOPPED", "the yard is STOPPED; run yard -Y long"},
		"disabled":      {"exit 9", "STOPPED", "the herdr profile is disabled in this yard; yard -Y long"},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newConnectFixture(t, ``, false)
			fixture.disabled = name == "disabled"
			fixture.write(t, "ssh", "#!/bin/sh\n"+test.ssh+"\n")
			row := strings.Replace(yardRows, "Owner", strings.Repeat("long", 10), 1)
			fixture.write(t, "yards", "["+strings.Replace(row, "RUNNING", test.state, 1)+"]")
			fixture.write(t, ".local/bin/hc", "#!/bin/sh\nexit 1\n")
			err := fixture.connectSelected()
			for _, want := range []string{test.want, "is not a Herdr machine name", "computer with Herdr Desktop"} {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("refusal lacks %q: %v", want, err)
				}
			}
			if fixture.calls() != "" {
				t.Errorf("calls: %s", fixture.calls())
			}
		})
	}
	// Core can still run until init applies a removed profile.
	fixture := newConnectFixture(t, ``, true)
	fixture.disabled = true
	if err := fixture.connectSelected(); err == nil || !strings.Contains(err.Error(), "profile is disabled") || fixture.calls() != "" {
		t.Fatalf("disabled profile: %v calls=%q", err, fixture.calls())
	}
	fixture = newConnectFixture(t, ``, true)
	fixture.write(t, "refuse", "")
	if err := fixture.connectSelected(); err == nil || !strings.Contains(err.Error(), "not reachable (check ssh)") {
		t.Fatalf("hc refusal: %v", err)
	}
}

// The yard command asks to trust an unknown key; --check only reports it.
func TestConnectLeavesKeyTrustToYard(t *testing.T) {
	for _, check := range []bool{true, false} {
		fixture := newConnectFixture(t, ``, true)
		fixture.check = check
		fixture.write(t, "ssh", "#!/bin/sh\n[ -e '"+fixture.root+"/trusted' ] || { echo 'Host key verification failed.' >&2; exit 255; }\necho yard\necho '"+yardObserved+"'\n")
		err := fixture.connectSelected()
		want := "yard -Y Owner/default shell -- true\nhc machine add yard --name owner-default --json\n"
		if check {
			want = ""
		}
		if (err != nil) != check || fixture.calls() != want {
			t.Fatalf("check=%v err=%v calls=%q", check, err, fixture.calls())
		}
	}
}

// ownerReply is the answer of an owner's yard rpc --stdio.
func ownerReply(t *testing.T, hostID string) string {
	t.Helper()
	var reply bytes.Buffer
	codec := rpc.NewCodec(bytes.NewReader(nil), &reply)
	for _, response := range []rpc.Response{
		{Version: rpc.ProtocolVersion, Type: "response", ID: "negotiate", Result: map[string]any{"capabilities": []string{ownerinventory.Capability}}},
		{Version: rpc.ProtocolVersion, Type: "response", ID: "inventory", Result: domain.OwnerInventory{Schema: domain.OwnerInventorySchema, HostID: hostID, ObservedAt: time.Now()}},
	} {
		if err := codec.Write(response); err != nil {
			t.Fatal(err)
		}
	}
	return reply.String()
}

// The list names an owner's address only for a stored owner connection, which
// yard remote add does not create, and an owner can have several addresses.
func TestConnectSelectsRemoteYardByIdentity(t *testing.T) {
	remote := func(host string) string {
		return strings.NewReplacer("Owner", host, `"local"`, `"remote"`).Replace(yardRows)
	}
	newFixture := func(t *testing.T) *connectFixture {
		fixture := newConnectFixture(t, ``, true)
		fixture.write(t, "yards", "["+yardRows+","+remote("other")+","+remote("server")+"]")
		fixture.write(t, "owner-reply", ownerReply(t, "server"))
		fixture.write(t, "owner", `#!/bin/sh
[ -z "${YARD_NAME:-}" ] && [ "$1 $2" = "server-ssh --" ] && [ "$5" = "'exec yard rpc --stdio'" ] && cat '`+fixture.root+`/owner-reply'
`)
		for name, value := range map[string]string{"YARD_NAME": "alias", "ACCESS_KIND": "remote", "OWNER_ENDPOINT": "server-ssh", "OWNER_YARD_NAME": "", "SSH_HOST": "yard-server",
			"SUBYARD_RESOURCE_SESSION_TRANSPORT": `["` + filepath.Join(fixture.root, "owner") + `","server-ssh","--","bash","-lc","wire"]`} {
			t.Setenv(name, value)
		}
		return fixture
	}
	t.Run("connected", func(t *testing.T) {
		fixture := newFixture(t)
		if err := fixture.connectSelected(); err != nil || fixture.calls() != "hc machine add yard-server --name server-default --json\n" {
			t.Fatalf("err=%v calls=%q", err, fixture.calls())
		}
	})
	for name, test := range map[string]struct{ file, content, want string }{
		"missing route": {"ssh", "#!/bin/sh\necho 'ssh: Could not resolve hostname yard-server: Name or service not known' >&2; exit 255\n", "yard remote add NAME server-ssh --yard default"},
		"stopped Core":  {"ssh", "#!/bin/sh\necho yard; echo null\n", "or its herdr profile is disabled"},
		"silent owner":  {"owner", "#!/bin/sh\necho unreachable >&2; exit 255\n", "identify the owner of the selected yard"},
		"unlisted yard": {"yards", "[" + yardRows + "," + remote("other") + "]", "not in the current yard list"},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newFixture(t)
			fixture.write(t, test.file, test.content)
			if err := fixture.connectSelected(); err == nil || !strings.Contains(err.Error(), test.want) || fixture.calls() != "" {
				t.Fatalf("err=%v calls=%q", err, fixture.calls())
			}
		})
	}
}

func TestConnectAllContinuesPastFailures(t *testing.T) {
	rename := func(name, from, to string) string {
		return strings.NewReplacer("default", name, from, to).Replace(yardRows)
	}
	rows := []string{rename("broken", "", ""), rename("vm", `"container"`, `"vm"`), rename("absent", "RUNNING", "NOT_CREATED"),
		rename("service", `"state"`, `"role":"infrastructure-service","state"`), yardRows}
	fixture := newConnectFixture(t, ``, true)
	fixture.write(t, "yards", "["+strings.Join(rows, ",")+"]")
	fixture.check = true
	if err := fixture.connectAll(); err == nil {
		t.Fatal("a failed yard was not reported")
	}
	if fixture.calls() != "yard -Y Owner/broken herdr connect --check\nyard -Y Owner/default herdr connect --check\n" {
		t.Errorf("calls: %s", fixture.calls())
	}
	for _, want := range []string{"Owner/vm: skipped: Herdr supports container yards only", "Owner/absent: skipped: yard is not created", "Owner/service: skipped"} {
		if !strings.Contains(fixture.stdout.String(), want) {
			t.Errorf("stdout lacks %q: %s", want, fixture.stdout.String())
		}
	}
	// An owner missing from the list fails the command without stopping the rest.
	fixture = newConnectFixture(t, ``, true)
	fixture.write(t, "yards-rc", "1")
	if err := fixture.connectAll(); err == nil || fixture.calls() != "yard -Y Owner/default herdr connect\n" {
		t.Fatalf("err=%v calls=%q", err, fixture.calls())
	}
}

// Every computer lists its default yard, also one that only controls remote
// yards. Only one without Incus and without a yard's identity record surely
// has no yard; any other unknown state stays a failure.
func TestConnectAllSkipsLocalYardThatCannotExist(t *testing.T) {
	for name, test := range map[string]struct {
		incus, recorded bool
	}{
		"controller only":       {false, false},
		"Incus does not answer": {true, false},
		"Incus was removed":     {false, true},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newConnectFixture(t, ``, true)
			fixture.configHome, fixture.incus = filepath.Join(fixture.root, "config"), test.incus
			remote := strings.NewReplacer("Owner", "server", `"local"`, `"remote"`).Replace(yardRows)
			fixture.write(t, "yards", "["+strings.Replace(yardRows, "RUNNING", "UNKNOWN", 1)+","+remote+"]")
			if test.recorded {
				path := config.YardIdentityPath(fixture.configHome, "default")
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				testkit.WriteFile(t, path, []byte(`{"schema":1,"id":"01234567-89ab-4cde-8f01-23456789abcd"}`), 0o600)
			}
			err := fixture.connectAll()
			calls := "yard -Y server/default herdr connect\n"
			skipped := !test.incus && !test.recorded
			if !skipped {
				calls = "yard -Y Owner/default herdr connect\n" + calls
			}
			if err != nil || fixture.calls() != calls || skipped != strings.Contains(fixture.stdout.String(), "Owner/default: skipped: this computer has no Incus and no yard of its own") {
				t.Fatalf("err=%v calls=%q stdout=%s", err, fixture.calls(), fixture.stdout.String())
			}
			// Only a yard that exists can be started or get the profile.
			fixture.disabled = true
			if err := fixture.connectSelected(); err == nil || skipped != strings.HasSuffix(err.Error(), "no yard of its own; select a yard with -Y HOST/YARD, or use --all") {
				t.Fatalf("selected: %v", err)
			}
		})
	}
}

// Clients read from the descriptor what the handler and connect enforce.
func TestDescriptorDeclaresHerdrClient(t *testing.T) {
	registry, err := resource.Load("../../../../..")
	if err != nil {
		t.Fatal(err)
	}
	herdr, ok := registry.Lookup("herdr")
	if !ok || herdr.Client == nil || herdr.Client.Kind != resource.ClientSSHMachine || herdr.Client.NameLimit != machineNameLimit ||
		!slices.Equal(herdr.Kinds, []domain.YardKind{domain.YardContainer}) ||
		!slices.Equal(herdr.PlanVerbs, []string{"up", "sync", "update", "restart", "down"}) {
		t.Fatalf("definition=%+v client=%+v", herdr, herdr.Client)
	}
}
