package releaseruntime

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"

	"github.com/Subyard/Subyard/internal/testkit"
)

type installerCheck struct {
	SchemaVersion int
	Version       *string
	Platform      struct{ OS, Arch string }
	Paths         struct {
		Runtime, Data, Config, Cache, Bin string
		ShellFiles                        []string
	}
	Changes         []string
	ExistingRuntime *struct{ Release, Version string }
	MissingTools    []string
	Root            string
	Refusals        []struct{ Code, Text string }
}

// installerHost is a home and a PATH that holds only the tools a test gives it.
type installerHost struct {
	t           *testing.T
	home, tools string
}

func newInstallerHost(t *testing.T) installerHost {
	host := installerHost{t: t, home: testkit.TempDir(t), tools: testkit.TempDir(t)}
	for _, tool := range []string{"bash", "python3", "sha256sum", "tar", "gzip", "rmdir", "flock", "curl", "id",
		"stat", "uname", "readlink", "dirname", "basename", "grep", "awk", "sed", "mktemp", "rm", "cat"} {
		path, err := exec.LookPath(tool)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path, filepath.Join(host.tools, tool)); err != nil {
			t.Fatal(err)
		}
	}
	return host
}

// fake replaces tool with a shell script, or removes it when body is empty.
func (host installerHost) fake(tool, body string) {
	host.t.Helper()
	path := filepath.Join(host.tools, tool)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		host.t.Fatal(err)
	}
	if body != "" {
		testkit.WriteFile(host.t, path, []byte("#!"+filepath.Join(host.tools, "bash")+"\n"+body+"\n"), 0o700)
	}
}

// installer runs a shell command line that names the installer like a client does.
func (host installerHost) installer(line string, environment ...string) *exec.Cmd {
	host.t.Helper()
	script, err := filepath.Abs("../../../dev/bootstrap-runtime.sh")
	if err != nil {
		host.t.Fatal(err)
	}
	command := exec.Command(filepath.Join(host.tools, "bash"), "-c", line)
	command.Dir = testkit.TempDir(host.t)
	if err := os.Symlink(script, filepath.Join(command.Dir, "subyard-install.sh")); err != nil {
		host.t.Fatal(err)
	}
	command.Env = append([]string{"PATH=" + host.tools, "HOME=" + host.home, "SHELL=/bin/bash", "TMPDIR=" + testkit.TempDir(host.t)}, environment...)
	return command
}

func (host installerHost) check(environment []string, arguments ...string) installerCheck {
	host.t.Helper()
	return host.report("bash subyard-install.sh --check --json "+strings.Join(arguments, " "), environment...)
}

func (host installerHost) report(line string, environment ...string) installerCheck {
	host.t.Helper()
	before := host.files()
	command := host.installer(line, environment...)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil || stderr.Len() != 0 {
		host.t.Fatalf("check = %v: %s%s", err, output, &stderr)
	}
	if after := host.files(); after != before {
		host.t.Fatalf("check changed the home:\n%s\nto\n%s", before, after)
	}
	if !utf8.Valid(output) {
		host.t.Fatalf("the report is not UTF-8: %q", output)
	}
	var report installerCheck
	if err := json.Unmarshal(output, &report); err != nil {
		host.t.Fatalf("%v: %s", err, output)
	}
	return report
}

func (host installerHost) files() string {
	var list strings.Builder
	if err := filepath.WalkDir(host.home, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err == nil {
			list.WriteString(path + " " + info.Mode().String() + " " + info.ModTime().String() + "\n")
		}
		return err
	}); err != nil {
		host.t.Fatal(err)
	}
	return list.String()
}

func TestInstallerCheckOfAFreshHostNamesEveryMissingTool(t *testing.T) {
	host := newInstallerHost(t)
	// The report itself needs none of the tools that it can find missing.
	for _, tool := range []string{"python3", "curl"} {
		host.fake(tool, "")
	}
	bin := filepath.Join(host.home, "a \"b\"\\c\nd")
	report := host.check([]string{"YARD_BIN_DIR=" + bin}, "--version", "1.2.3")
	if report.SchemaVersion != 1 || report.Version == nil || *report.Version != "1.2.3" || report.Platform.OS != "linux" ||
		report.ExistingRuntime != nil || len(report.Changes) != 5 || len(report.Refusals) != 0 {
		t.Fatalf("report = %+v", report)
	}
	if !slices.Equal(report.MissingTools, []string{"python3", "curl"}) {
		t.Fatalf("missing tools = %v", report.MissingTools)
	}
	if data := filepath.Join(host.home, ".subyard"); report.Paths.Data != data || report.Paths.Runtime != filepath.Join(data, "runtime") ||
		report.Paths.Bin != bin || !slices.Contains(report.Paths.ShellFiles, filepath.Join(host.home, ".bashrc")) {
		t.Fatalf("paths = %+v", report.Paths)
	}
	// Bytes that are not UTF-8 keep the report readable.
	if report := host.check([]string{"YARD_BIN_DIR=" + host.home + "/caf\u00e9\xff"}, "--version", "1.2.3"); !strings.HasPrefix(report.Paths.Bin, host.home+"/caf") {
		t.Fatalf("bin = %q", report.Paths.Bin)
	}
	if report := host.check([]string{"YARD_BIN_DIR=" + host.home + "/caf\u00e9"}, "--version", "1.2.3"); report.Paths.Bin != host.home+"/caf\u00e9" {
		t.Fatalf("bin = %q", report.Paths.Bin)
	}
}

// The documented check of a client that delivers the release needs no curl.
func TestDocumentedClientCheckNeedsNoDownload(t *testing.T) {
	document, err := os.ReadFile("../../../docs/reference/release-publication.md")
	if err != nil {
		t.Fatal(err)
	}
	var command string
	for _, line := range strings.Split(string(document), "\n") {
		if strings.HasSuffix(line, " --check --json") {
			command = line
		}
	}
	host := newInstallerHost(t)
	host.fake("curl", "")
	report := host.report(strings.ReplaceAll(command, "VERSION", "1.2.3"))
	if len(report.MissingTools) != 0 || len(report.Refusals) != 0 || report.Version == nil || *report.Version != "1.2.3" {
		t.Fatalf("%s: %+v", command, report)
	}
}

func TestInterruptedInstallerExitsWithACode(t *testing.T) {
	for signal, code := range map[string]int{"INT": 130, "TERM": 143} {
		host := newInstallerHost(t)
		// The installer calls readlink before it has anything to clean up.
		host.fake("readlink", "kill -"+signal+" $PPID")
		command := host.installer("exec bash subyard-install.sh --version 1.2.3 --yes")
		output, err := command.CombinedOutput()
		if status, ok := command.ProcessState.Sys().(syscall.WaitStatus); !ok || !status.Exited() || status.ExitStatus() != code {
			t.Errorf("%s: %v: %s", signal, err, output)
		}
	}
}

func TestInstallerCheckReportsRootAccess(t *testing.T) {
	host := newInstallerHost(t)
	for _, test := range []struct{ name, sudo, id, want string }{
		{"no sudo", "", "", "unavailable"},
		{"password", "exit 1", "", "password"},
		{"open authorization", `[ "$*" = "-n true" ]`, "", "ready"},
		{"root", "", "echo 0", "ready"},
	} {
		host.fake("sudo", test.sudo)
		if test.id != "" {
			host.fake("id", test.id)
		}
		if report := host.check(nil, "--version", "1.2.3"); report.Root != test.want {
			t.Errorf("%s: root = %q, want %q", test.name, report.Root, test.want)
		}
	}
}

func TestInstallerCheckCollectsIndependentRefusals(t *testing.T) {
	host := newInstallerHost(t)
	runtimeRoot := filepath.Join(host.home, ".subyard", "runtime")
	other := filepath.Join(host.home, "other")
	for _, directory := range []string{runtimeRoot, filepath.Join(other, "releases", "0.9.0-a", "bin"), filepath.Join(host.home, ".local", "bin")} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeLauncherTree(t, filepath.Join(other, "releases", "0.9.0-a"), releaseLauncher)
	testkit.WriteFile(t, filepath.Join(other, "releases", "0.9.0-a", "bin", "yard-engine"), nil, 0o700)
	for link, target := range map[string]string{
		filepath.Join(runtimeRoot, "current"):             "releases/1.1.0-rc.1-abcdef",
		filepath.Join(other, "current"):                   "releases/0.9.0-a",
		filepath.Join(host.home, ".local", "bin", "yard"): filepath.Join(other, "releases", "0.9.0-a", "bin", "yard"),
		filepath.Join(host.home, ".local", "bin", "sy"):   filepath.Join(other, "releases", "0.9.0-a", "bin", "yard"),
		filepath.Join(host.home, "linked"):                "other",
	} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	if report := host.check(nil, "--version", "1.2.3", "--runtime-root", other); len(report.Refusals) != 0 ||
		report.ExistingRuntime == nil || report.ExistingRuntime.Release != "0.9.0-a" {
		t.Fatalf("report = %+v", report)
	}
	linked := filepath.Join(host.home, "linked")
	expectRefusals(t, host.check([]string{"YARD_RELEASE_CACHE=" + linked}, "--version", "1.2.3", "--runtime-root", linked),
		"unsafe-runtime-root", "unsafe-release-cache")
	if err := os.Chmod(filepath.Join(host.home, ".subyard"), 0o777); err != nil {
		t.Fatal(err)
	}
	host.fake("uname", `[ "$1" = -s ] && echo Plan9 || echo mips`)
	host.fake("curl", "echo 'curl: no network' >&2; exit 6")
	host.fake("sudo", "")
	report := host.check(nil)
	expectRefusals(t, report, "unsafe-data-directory", "unsupported-platform", "release-unresolved", "other-runtime")
	if text := report.Refusals[2].Text; !strings.Contains(text, "no network") || !strings.Contains(text, "could not resolve the stable release") {
		t.Fatalf("release refusal = %q", text)
	}
	if report.Version != nil || len(report.Changes) != 0 || report.Platform.OS != "Plan9" ||
		report.ExistingRuntime == nil || report.ExistingRuntime.Version != "1.1.0-rc.1" {
		t.Fatalf("report = %+v", report)
	}
}

func expectRefusals(t *testing.T, report installerCheck, want ...string) {
	t.Helper()
	var codes []string
	for _, refusal := range report.Refusals {
		codes = append(codes, refusal.Code)
	}
	if !slices.Equal(codes, want) {
		t.Fatalf("refusals = %+v, want %v", report.Refusals, want)
	}
}

const (
	releaseLauncher = "# Stable launcher for a release-installed native Go control-plane engine.\n"
	legacyLauncher  = "# thin dispatcher over scripts/\n"
)

// writeLauncherTree writes the files that mark a release or a source checkout.
func writeLauncherTree(t *testing.T, root, launcher string) {
	t.Helper()
	for path, content := range map[string]string{"bin/yard": launcher, "config/commands.registry": "", "completions/yard.bash": ""} {
		path = filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, path, []byte(content), 0o700)
	}
}

// A check whose facts are unknown reports nothing.
func TestInstallerCheckConcludesOnlyFromKnownFacts(t *testing.T) {
	setup := func(t *testing.T, tree, launcher string) (host installerHost, root string) {
		host = newInstallerHost(t)
		root = filepath.Join(host.home, tree)
		writeLauncherTree(t, root, launcher)
		bin := filepath.Join(host.home, ".local", "bin")
		if err := os.MkdirAll(bin, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"yard", "sy"} {
			if err := os.Symlink(filepath.Join(root, "bin", "yard"), filepath.Join(bin, name)); err != nil {
				t.Fatal(err)
			}
		}
		return host, root
	}
	invalidRecovery := func(t *testing.T, host installerHost) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(host.home, ".subyard", "recovery", "pre-go-source"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("recovery metadata does not depend on the runtime", func(t *testing.T) {
		host, root := setup(t, "other/releases/0.9.0-a", releaseLauncher)
		testkit.WriteFile(t, filepath.Join(root, "bin", "yard-engine"), nil, 0o700)
		if err := os.Symlink("releases/0.9.0-a", filepath.Join(host.home, "other", "current")); err != nil {
			t.Fatal(err)
		}
		invalidRecovery(t, host)
		// The metadata lies in the data directory, whichever runtime is selected.
		expectRefusals(t, host.check(nil, "--version", "1.2.3"), "other-runtime", "source-recovery-invalid")
		// A pending recovery needs the active release of the runtime that is still to be selected.
		recovery := filepath.Join(host.home, ".subyard", "recovery", "pre-go-source")
		source := filepath.Join(host.home, "source")
		if err := os.Mkdir(source, 0o700); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, filepath.Join(recovery, "source-install-manifest.json"), []byte(`{"schemaVersion":2,"dataHome":"`+
			filepath.Join(host.home, ".subyard")+`","configHome":"`+filepath.Join(host.home, ".config", "subyard")+`","sourceRoot":"`+source+`"}`), 0o600)
		testkit.WriteFile(t, filepath.Join(recovery, "transaction"), []byte("schema=1\nphase=prepared\nstep=none\n"), 0o600)
		expectRefusals(t, host.check(nil, "--version", "1.2.3"), "other-runtime")
		expectRefusals(t, host.check([]string{"YARD_BIN_DIR=" + filepath.Join(host.home, "empty")}, "--version", "1.2.3"), "unsupported-source")
		manifest := filepath.Join(recovery, "source-install-manifest.json")
		valid, err := os.ReadFile(manifest)
		if err != nil {
			t.Fatal(err)
		}
		for name, change := range map[string][2]string{
			"duplicate key": {`{`, `{"sourceRoot":"/other",`}, "text schema": {`:2`, `:"2"`}, "other data home": {`.subyard"`, `.other"`},
			"relative source": {`"sourceRoot":"/`, `"sourceRoot":"`}, "second document": {`"}`, `"}{}`},
		} {
			testkit.WriteFile(t, manifest, bytes.Replace(valid, []byte(change[0]), []byte(change[1]), 1), 0o600)
			if report := host.check(nil, "--version", "1.2.3"); len(report.Refusals) != 2 || report.Refusals[1].Code != "source-recovery-invalid" {
				t.Errorf("%s: refusals = %+v", name, report.Refusals)
			}
		}
		// Paths are UTF-8 in every locale.
		local := host
		local.home = filepath.Join(host.home, "Büro")
		if err := os.MkdirAll(filepath.Join(local.home, ".subyard"), 0o700); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, manifest, bytes.ReplaceAll(valid, []byte(host.home), []byte(local.home)), 0o600)
		if err := errors.Join(os.CopyFS(filepath.Join(local.home, ".subyard", "recovery"), os.DirFS(filepath.Dir(recovery))),
			os.Mkdir(filepath.Join(local.home, "source"), 0o700)); err != nil {
			t.Fatal(err)
		}
		expectRefusals(t, local.check([]string{"LC_ALL=C"}, "--version", "1.2.3"), "unsupported-source")
		testkit.WriteFile(t, manifest, valid, 0o600)
		// Without Python the record stays unread and proves nothing.
		host.fake("python3", "")
		expectRefusals(t, host.check(nil, "--version", "1.2.3"), "other-runtime")
	})
	t.Run("a newer release counts only in the runtime to install", func(t *testing.T) {
		host, root := setup(t, "other/releases/0.9.0-a", releaseLauncher)
		testkit.WriteFile(t, filepath.Join(root, "bin", "yard-engine"), nil, 0o700)
		host.fake("curl", `while [ "$1" != --dump-header ]; do shift; done
case "${*: -1}" in
  */releases/latest) printf 'HTTP/2 302\r\nLocation: https://github.com/Subyard/Subyard/releases/tag/v1.2.3\r\n\r\n' > "$2"; printf 302 ;;
  *) printf 'HTTP/2 200\r\n\r\n' > "$2"; printf 200 ;;
esac`)
		runtimeRoot := filepath.Join(host.home, ".subyard", "runtime")
		if err := os.MkdirAll(runtimeRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		for link, target := range map[string]string{
			filepath.Join(host.home, "other", "current"): "releases/0.9.0-a",
			filepath.Join(runtimeRoot, "current"):        "releases/1.3.0-b",
			filepath.Join(host.home, "linked"):           runtimeRoot,
		} {
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
		}
		expectRefusals(t, host.check(nil), "other-runtime")
		noEntrypoints := []string{"YARD_BIN_DIR=" + filepath.Join(host.home, "empty")}
		expectRefusals(t, host.check(noEntrypoints), "newer-release-installed")
		expectRefusals(t, host.check(noEntrypoints, "--runtime-root", filepath.Join(host.home, "linked")), "unsafe-runtime-root")
	})
	t.Run("invalid recovery proves no source", func(t *testing.T) {
		host, _ := setup(t, "checkout", releaseLauncher)
		expectRefusals(t, host.check(nil, "--version", "1.2.3"), "checkout-entrypoints")
		invalidRecovery(t, host)
		expectRefusals(t, host.check(nil, "--version", "1.2.3"), "source-recovery-invalid")
		if err := os.Chmod(filepath.Join(host.home, ".subyard"), 0o777); err != nil {
			t.Fatal(err)
		}
		expectRefusals(t, host.check(nil, "--version", "1.2.3"), "unsafe-data-directory")
	})
	t.Run("an unreadable transaction is invalid metadata", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads every file")
		}
		host := newInstallerHost(t)
		invalidRecovery(t, host)
		recovery := filepath.Join(host.home, ".subyard", "recovery", "pre-go-source")
		testkit.WriteFile(t, filepath.Join(recovery, "source-install-manifest.json"), []byte("{}"), 0o600)
		testkit.WriteFile(t, filepath.Join(recovery, "transaction"), []byte("schema=1\nphase=complete\nstep=complete\n"), 0o600)
		// Only a pending recovery needs the manifest's contents.
		if err := os.Chmod(filepath.Join(recovery, "source-install-manifest.json"), 0); err != nil {
			t.Fatal(err)
		}
		expectRefusals(t, host.check(nil, "--version", "1.2.3"))
		if err := os.Chmod(filepath.Join(recovery, "transaction"), 0); err != nil {
			t.Fatal(err)
		}
		expectRefusals(t, host.check(nil, "--version", "1.2.3"), "source-recovery-invalid")
	})
	t.Run("an unreadable runtime root shows no active release", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads every directory")
		}
		host, _ := setup(t, "checkout", legacyLauncher)
		expectRefusals(t, host.check(nil, "--version", "1.2.3"), "unsupported-source")
		// Outside the home, whose files the helper lists.
		closed := filepath.Join(testkit.TempDir(t), "closed")
		if err := os.Mkdir(closed, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(closed, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(closed, 0o700) })
		report := host.check(nil, "--version", "1.2.3", "--runtime-root", closed+"/runtime/deep")
		expectRefusals(t, report, "unsafe-runtime-root")
		if text := report.Refusals[0].Text; !strings.Contains(text, "cannot be read") {
			t.Fatalf("refusal = %q", text)
		}
	})
}
