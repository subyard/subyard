package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/adapters/hostruntime"
	"github.com/Subyard/Subyard/internal/testkit"
)

const startGuardSection = "[device-subyard]\nmatch-device=type:veth,driver:veth,interface-name:tap????????,interface-name:incusbr0\nmanaged=0\n"

// startNetworkManagerFixture is `yard start` of a stopped container through the production
// adapter and scripts, with an active NetworkManager whose configuration lies below etc.
type startNetworkManagerFixture struct {
	program *CLI
	incus   *testkit.Incus
	output  bytes.Buffer
	host    string // holds the NetworkManager directories
	bin     string
	power   string
}

func newStartNetworkManagerFixture(t *testing.T) *startNetworkManagerFixture {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root reads closed files")
	}
	fixture := newFixture(t)
	if err := os.CopyFS(filepath.Join(fixture.Root, "scripts"), os.DirFS(filepath.Join(repositoryRoot(t), "scripts"))); err != nil {
		t.Fatal(err)
	}
	start := &startNetworkManagerFixture{host: testkit.TempDir(t), bin: fixture.Bin, power: filepath.Join(fixture.Bin, "power")}
	for _, directory := range []string{"usr/lib", "run", "etc"} {
		if err := os.MkdirAll(filepath.Join(start.host, directory, "NetworkManager/conf.d"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	start.config(t, "etc/NetworkManager/NetworkManager.conf", "[main]\n")
	start.config(t, "etc/NetworkManager/conf.d/zz-subyard-unmanaged.conf", startGuardSection)
	testkit.WriteFile(t, start.power, []byte("STOPPED\n"), 0o600)
	tool := func(name, script string) {
		testkit.WriteFile(t, filepath.Join(fixture.Bin, name), []byte("#!/bin/sh\n"+script), 0o700)
	}
	tool("systemctl", "printf 'active\\n'\n")
	tool("nmcli", "printf 'incusbr0:unmanaged\\n'\n")
	tool("ip", "exit 0\n")
	tool("sudo", fmt.Sprintf(`printf '%%s\n' "$*" >> %q
[ -e %q ] && [ "$1" = -n ] || exit 1
shift; [ "$1" != -- ] || shift
FAKE_ROOT=1 exec "$@"
`, filepath.Join(fixture.Bin, "sudo.log"), filepath.Join(fixture.Bin, "sudo.granted")))
	tool("incus", fmt.Sprintf(`case "$1" in
  info|exec) ;;
  list) printf 'yard,'; cat %q ;;
  start) printf 'RUNNING\n' > %q ;;
  *) exit 90 ;;
esac
`, start.power, start.power))
	// Like NetworkManager without root: a closed drop-in fails, while a closed directory, old
	// main file or link target is skipped silently. Root reads everything.
	tool("NetworkManager", fmt.Sprintf(`[ "$*" = --print-config ] || exit 91
cd %q || exit 92
if [ "${FAKE_ROOT:-0}" = 1 ]; then chmod -R u+rwX .; fi
cat etc/NetworkManager/nm-system-settings.conf 2>/dev/null || cat etc/NetworkManager/NetworkManager.conf 2>/dev/null
for file in usr/lib/NetworkManager/conf.d/*.conf run/NetworkManager/conf.d/*.conf etc/NetworkManager/conf.d/*.conf; do
  [ ! -e "$file" ] || cat "$file" || exit 7
done
`, start.host))
	tool("engine", fmt.Sprintf(`case "$1" in
  _publications) ;;
  _nm-*) SUBYARD_TEST_NM_ROOT=%q exec %q "$@" ;;
  *) exit 90 ;;
esac
`, start.host, os.Args[0]))
	library := filepath.Join(fixture.Root, "scripts/lib-power.sh")
	body, err := os.ReadFile(library)
	if err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, library, append(body, []byte(fmt.Sprintf(
		"\nPATH=%q:$PATH\npower_nm_binary() { printf '%%s\\n' %q; }\npower_nm_guard_state() { printf 'loaded\\n'; }\n",
		fixture.Bin, filepath.Join(fixture.Bin, "NetworkManager")))...), 0o600)
	t.Setenv("PATH", fixture.Bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	start.incus = lifecycleIncus()
	start.incus.Instances["subyard/yard"].Config["user.subyard.disk_tmp"] = "v1"
	start.program = fixture.New(Options{
		Program: "yard", Arguments: []string{"start", "--yes"}, Environment: append(fixture.Environment, "PATH="+os.Getenv("PATH")),
		Stdin: strings.NewReader(""), Stdout: &start.output, Stderr: &start.output,
		Incus: filePowerOracle{Incus: start.incus, path: start.power}, NetworkPolicy: allowTestNetworkPolicy(),
		DispatcherPath: filepath.Join(fixture.Bin, "engine"),
	})
	start.program.effectiveUID = func() int { return 1000 }
	start.program.operatorTerminal = func() bool { return false }
	start.program.networkManager = hostruntime.NetworkManagerUserReader{
		Root: start.host, Binary: filepath.Join(fixture.Bin, "NetworkManager"),
	}
	return start
}

func (start *startNetworkManagerFixture) config(t *testing.T, path, content string) {
	t.Helper()
	testkit.WriteFile(t, filepath.Join(start.host, path), []byte(content), 0o600)
}

func (start *startNetworkManagerFixture) close(t *testing.T, path string) {
	t.Helper()
	full := filepath.Join(start.host, path)
	if err := os.Chmod(full, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(full, 0o700) })
}

func (start *startNetworkManagerFixture) run(t *testing.T) (started bool, sudo string) {
	t.Helper()
	code := start.program.Run(context.Background())
	state, err := os.ReadFile(start.power)
	if err != nil {
		t.Fatal(err)
	}
	started = string(state) == "RUNNING\n"
	if started != (code == 0) {
		t.Fatalf("start exit %d with power %s%s", code, state, start.output.String())
	}
	log, _ := os.ReadFile(filepath.Join(start.bin, "sudo.log"))
	return started, string(log)
}

func TestStartReadsOpenNetworkManagerSettingsWithoutRoot(t *testing.T) {
	start := newStartNetworkManagerFixture(t)
	if started, sudo := start.run(t); !started || sudo != "" {
		t.Fatalf("started=%t root requests=%q\n%s", started, sudo, start.output.String())
	}
}

// The completion of disk-backed /tmp restarts the yard as root after the start.
func TestStartThatCompletesDiskTmpAsksForRootFirst(t *testing.T) {
	start := newStartNetworkManagerFixture(t)
	delete(start.incus.Instances["subyard/yard"].Config, "user.subyard.disk_tmp")
	if started, sudo := start.run(t); started || sudo != "-n true\n" {
		t.Fatalf("started=%t root requests=%q\n%s", started, sudo, start.output.String())
	}
}

func TestStartRefusesForeignNetworkManagerSettingReadWithoutRoot(t *testing.T) {
	start := newStartNetworkManagerFixture(t)
	start.config(t, "run/NetworkManager/conf.d/foreign.conf", "[device-foreign]\nmatch-device=type:veth\nmanaged=1\n")
	if started, sudo := start.run(t); started || sudo != "" || !strings.Contains(start.output.String(), "device-foreign") {
		t.Fatalf("started=%t root requests=%q\n%s", started, sudo, start.output.String())
	}
}

func TestStartNeedsRootForClosedNetworkManagerSettings(t *testing.T) {
	for _, test := range []struct {
		name, path string
		prepare    func(*testing.T, *startNetworkManagerFixture)
	}{
		{"drop-in", "usr/lib/NetworkManager/conf.d/admin.conf", func(t *testing.T, start *startNetworkManagerFixture) {
			start.config(t, "usr/lib/NetworkManager/conf.d/admin.conf", "[main]\n")
			start.close(t, "usr/lib/NetworkManager/conf.d/admin.conf")
		}},
		{"old main file", "etc/NetworkManager/nm-system-settings.conf", func(t *testing.T, start *startNetworkManagerFixture) {
			start.config(t, "etc/NetworkManager/nm-system-settings.conf", "[main]\n")
			start.close(t, "etc/NetworkManager/nm-system-settings.conf")
		}},
		{"directory", "run/NetworkManager/conf.d", func(t *testing.T, start *startNetworkManagerFixture) {
			start.close(t, "run/NetworkManager/conf.d")
		}},
		{"link into a closed directory", "etc/NetworkManager/NetworkManager.conf", func(t *testing.T, start *startNetworkManagerFixture) {
			main := filepath.Join(start.host, "etc/NetworkManager/NetworkManager.conf")
			if err := os.Remove(main); err != nil {
				t.Fatal(err)
			}
			hidden := filepath.Join(start.host, "hidden")
			if err := os.Mkdir(hidden, 0o700); err != nil {
				t.Fatal(err)
			}
			start.config(t, "hidden/NetworkManager.conf", "[main]\n")
			if err := os.Symlink(filepath.Join(hidden, "NetworkManager.conf"), main); err != nil {
				t.Fatal(err)
			}
			start.close(t, "hidden")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			refused := newStartNetworkManagerFixture(t)
			test.prepare(t, refused)
			started, sudo := refused.run(t)
			output := refused.output.String()
			if started || sudo != "-n true\n" {
				t.Fatalf("started=%t root requests=%q\n%s", started, sudo, output)
			}
			for _, want := range []string{"NetworkManager's settings", filepath.Join(refused.host, test.path), "rerun 'yard start' in an operator terminal"} {
				if !strings.Contains(output, want) {
					t.Fatalf("refusal lacks %q:\n%s", want, output)
				}
			}
			granted := newStartNetworkManagerFixture(t)
			test.prepare(t, granted)
			testkit.WriteFile(t, filepath.Join(granted.bin, "sudo.granted"), nil, 0o600)
			if started, sudo := granted.run(t); !started || !strings.Contains(sudo, "NetworkManager --print-config") {
				t.Fatalf("started=%t root requests=%q\n%s", started, sudo, granted.output.String())
			}
		})
	}
}
