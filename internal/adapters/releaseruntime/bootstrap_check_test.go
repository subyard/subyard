package releaseruntime

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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
	for _, tool := range []string{"bash", "python3", "jq", "sha256sum", "tar", "gzip", "rmdir", "flock", "curl", "id",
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

func (host installerHost) check(environment []string, arguments ...string) installerCheck {
	host.t.Helper()
	script, err := filepath.Abs("../../../dev/bootstrap-runtime.sh")
	if err != nil {
		host.t.Fatal(err)
	}
	before := host.files()
	command := exec.Command(filepath.Join(host.tools, "bash"), append([]string{script, "--check", "--json"}, arguments...)...)
	command.Env = append([]string{"PATH=" + host.tools, "HOME=" + host.home, "SHELL=/bin/bash", "TMPDIR=" + testkit.TempDir(host.t)}, environment...)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil || stderr.Len() != 0 {
		host.t.Fatalf("check = %v: %s%s", err, output, &stderr)
	}
	if after := host.files(); after != before {
		host.t.Fatalf("check changed the home:\n%s\nto\n%s", before, after)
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
	for _, tool := range []string{"python3", "jq", "curl"} {
		host.fake(tool, "")
	}
	bin := filepath.Join(host.home, "a \"b\"\\c\nd")
	report := host.check([]string{"YARD_BIN_DIR=" + bin}, "--version", "1.2.3")
	if report.SchemaVersion != 1 || report.Version == nil || *report.Version != "1.2.3" || report.Platform.OS != "linux" ||
		report.ExistingRuntime != nil || len(report.Changes) != 5 || len(report.Refusals) != 0 {
		t.Fatalf("report = %+v", report)
	}
	if !slices.Equal(report.MissingTools, []string{"python3", "jq", "curl"}) {
		t.Fatalf("missing tools = %v", report.MissingTools)
	}
	if data := filepath.Join(host.home, ".subyard"); report.Paths.Data != data || report.Paths.Runtime != filepath.Join(data, "runtime") ||
		report.Paths.Bin != bin || !slices.Contains(report.Paths.ShellFiles, filepath.Join(host.home, ".bashrc")) {
		t.Fatalf("paths = %+v", report.Paths)
	}
	// Files that the client delivered need no download.
	if report := host.check([]string{"YARD_RELEASE_BASE_URL=file:///delivered"}, "--version", "1.2.3"); slices.Contains(report.MissingTools, "curl") {
		t.Fatalf("missing tools = %v", report.MissingTools)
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
	for _, file := range []string{"yard", "yard-engine"} {
		testkit.WriteFile(t, filepath.Join(other, "releases", "0.9.0-a", "bin", file), nil, 0o700)
	}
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
