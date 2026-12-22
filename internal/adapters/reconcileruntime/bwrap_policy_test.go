package reconcileruntime

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/testkit"
)

// bubblewrapPolicyFixture returns a fixture root and the policy program bound to it. The
// program takes the root as its last argument, after the boot loader.
func bubblewrapPolicyFixture(t *testing.T) (string, string) {
	t.Helper()
	root := testkit.TempDir(t)
	for _, dir := range []string{"records", "systemd/wants", "apparmor/policy/profiles", "run"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(root, dir), 0755); err != nil {
			t.Fatal(err)
		}
	}
	return root, bubblewrapFixtureScript(t, bubblewrapPolicy, "$8")
}

func bubblewrapFixtureScript(t *testing.T, program, root string) string {
	t.Helper()
	// Use ordinary files for the AppArmor and systemd endpoints. Keep the real
	// ownership checks, pending cleanup, publication and post-publication check.
	const lock = "if [ \"$mode\" != observe ]; then\n  exec"
	if !strings.Contains(program, lock) {
		t.Fatal("fixture cannot intercept the policy's system commands")
	}
	return strings.NewReplacer(
		"policy_parent=/opt/subyard", "fixture="+root+"\npolicy_parent=$fixture/payload",
		"record_parent=/var/lib/subyard", "record_parent=$fixture/records",
		"/etc/systemd/system/multi-user.target.wants", "$fixture/systemd/wants",
		"/etc/systemd/system", "$fixture/systemd",
		"/opt/subyard/codex", "$fixture/payload/codex",
		"/etc/apparmor.d/", "$fixture/admin/",
		"/sys/kernel/security/apparmor", "$fixture/apparmor",
		"/proc/sys/kernel/apparmor_restrict_unprivileged_userns", `"$fixture/restricted"`,
		"/run/subyard-bwrap-apparmor.lock", `"$fixture/run/lock"`,
		"/usr/bin/bwrap", `"$fixture/bwrap"`,
		"/usr/bin/socat", `"$fixture/socat"`,
		`"0:0:$2"`, fmt.Sprintf(`"%d:%d:$2"`, os.Getuid(), os.Getgid()),
		lock, `systemctl() {
  case "$1" in
    show) printf '%s\n' "$fixture/systemd" ;;
    enable) ln -s "$unit" "$link" ;;
    daemon-reload) : ;;
    *) return 1 ;;
  esac
}
compile_policy() {
  printf 'profile bwrap\n' > "$1/bwrap"
  printf 'profile unpriv_bwrap\n' > "$1/unpriv_bwrap"
}
load_missing() {
  cmp -s "$record" <(cd "$policy" && sha256sum "${names[@]}")
  touch "$fixture/loaded"
}
runuser() {
  printf '%s\n' "$*" > "$fixture/probed"
  test -f "$fixture/loaded"
}
apt-get() { printf 'unexpected apt-get\n' >&2; return 1; }

if [ "$mode" != observe ]; then
  exec`,
	).Replace(program)
}

func TestBubblewrapPolicySkipsUnusedFreshPolicy(t *testing.T) {
	root, script := bubblewrapPolicyFixture(t)
	testkit.WriteFile(t, filepath.Join(root, "restricted"), []byte("1\n"), 0644)
	testkit.WriteFile(t, filepath.Join(root, "apparmor/.ns_level"), []byte("0\n"), 0644)
	for _, installed := range []bool{false, true} {
		if installed {
			testkit.WriteFile(t, filepath.Join(root, "bwrap"), nil, 0755)
		}
		for _, mode := range []string{"observe", "apply"} {
			command := exec.Command("bash", "-c", script, "subyard", mode, "on", "dev", "0", "container", "0", bubblewrapLoader, root)
			command.Env = append(os.Environ(), "BASH_ENV=/dev/null")
			output, err := command.CombinedOutput()
			if err != nil || len(output) != 0 {
				t.Fatalf("%s with Bubblewrap installed=%t: %v\n%s", mode, installed, err, output)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(root, "probed")); !os.IsNotExist(err) {
		t.Fatalf("unexpected Bubblewrap probe: %v", err)
	}
	command := exec.Command("bash", "-c", script, "subyard", "apply", "on", "dev", "0", "container", "1", bubblewrapLoader, root)
	command.Env = append(os.Environ(), "BASH_ENV=/dev/null")
	output, err := command.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "AppArmor is not in a yard policy namespace") ||
		!strings.Contains(string(output), "the yard cannot load AppArmor profiles") {
		t.Fatalf("selected Bubblewrap did not report both namespace and load endpoint refusals: %v\n%s", err, output)
	}
	if _, err := os.Stat(filepath.Join(root, "payload")); !os.IsNotExist(err) {
		t.Fatalf("policy directory after refusal: %v", err)
	}
}

func TestBubblewrapPolicyCollectsLegacyAndFreshRefusals(t *testing.T) {
	root, script := bubblewrapPolicyFixture(t)
	testkit.WriteFile(t, filepath.Join(root, "restricted"), []byte("1\n"), 0644)
	testkit.WriteFile(t, filepath.Join(root, "apparmor/.ns_level"), []byte("0\n"), 0644)
	testkit.WriteFile(t, filepath.Join(root, "bwrap"), nil, 0755)
	legacy := filepath.Join(root, "payload/codex/apparmor")
	if err := os.MkdirAll(legacy, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "payload"), 0755); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"legacy policy at " + legacy + " has no ownership record",
		"AppArmor is not in a yard policy namespace",
		"the yard cannot load AppArmor profiles",
	}
	for _, mode := range []string{"observe", "apply"} {
		command := exec.Command("bash", "-c", script, "subyard", mode, "on", "dev", "1", "container", "1", bubblewrapLoader, root)
		command.Env = append(os.Environ(), "BASH_ENV=/dev/null")
		output, err := command.CombinedOutput()
		lines := strings.Split(strings.TrimSpace(string(output)), "\n")
		if err == nil || len(lines) != len(want) {
			t.Fatalf("%s did not report all refusals: %v\n%s", mode, err, output)
		}
		for i, refusal := range want {
			if !strings.HasPrefix(lines[i], "Bubblewrap AppArmor: "+refusal+".") {
				t.Fatalf("%s refusal %d: %q, want %q", mode, i+1, lines[i], refusal)
			}
		}
	}
	for _, path := range []string{"records/bwrap-apparmor-ownership", "records/bwrap-apparmor-ownership.pending",
		"payload/bwrap-apparmor", "systemd/subyard-bwrap-apparmor.service", "loaded"} {
		if _, err := os.Lstat(filepath.Join(root, path)); !os.IsNotExist(err) {
			t.Fatalf("unexpected policy change at %s: %v", path, err)
		}
	}
	if _, err := os.Stat(legacy); err != nil {
		t.Fatalf("legacy policy was not preserved: %v", err)
	}
}

func TestBubblewrapPolicyResumesPendingRecordWithoutDirectory(t *testing.T) {
	root, script := bubblewrapPolicyFixture(t)
	const receipt = "records/bwrap-apparmor-ownership"
	testkit.WriteFile(t, filepath.Join(root, receipt+".pending"), []byte(fmt.Sprintf("%064d  unpriv_bwrap\n%064d  bwrap\n", 0, 0)), 0644)
	for _, path := range []string{"apparmor/.ns_level", "restricted", "apparmor/.load"} {
		testkit.WriteFile(t, filepath.Join(root, path), []byte("1\n"), 0644)
	}
	testkit.WriteFile(t, filepath.Join(root, "bwrap"), nil, 0755)
	command := exec.Command("bash", "-c", script, "subyard", "apply", "on", "dev", "0", "container", "1", bubblewrapLoader, root)
	command.Env = append(os.Environ(), "BASH_ENV=/dev/null")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("first retry failed: %v\n%s", err, output)
	}
	if _, err := os.Stat(filepath.Join(root, receipt+".pending")); !os.IsNotExist(err) {
		t.Fatalf("pending record after retry: %v", err)
	}
	unit := filepath.Join(root, "systemd", "subyard-bwrap-apparmor.service")
	if link, err := os.Readlink(filepath.Join(root, "systemd", "wants", filepath.Base(unit))); err != nil || link != unit {
		t.Fatalf("boot registration after retry: %q, %v", link, err)
	}
}

// Releases 0.31.0 through 0.40.1 verify the installed boot loader against this exact text.
func TestBubblewrapLoaderIsFrozen(t *testing.T) {
	const want = "37921306ad86a2a8e14f87a4a78a2b7065688358d332df40d2289e2f9adba850"
	if got := fmt.Sprintf("%x", sha256.Sum256([]byte(bubblewrapLoader))); got != want {
		t.Fatalf("boot loader hash is %s, want %s: a changed loader needs a declared rollback boundary", got, want)
	}
}

func TestBubblewrapPolicyInstallsFrozenLoader(t *testing.T) {
	for _, tc := range []struct{ name, loader string }{{"shipped", bubblewrapLoader}, {"empty", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			root, script := bubblewrapPolicyFixture(t)
			for _, path := range []string{"apparmor/.ns_level", "restricted", "apparmor/.load"} {
				testkit.WriteFile(t, filepath.Join(root, path), []byte("1\n"), 0644)
			}
			testkit.WriteFile(t, filepath.Join(root, "bwrap"), nil, 0755)
			run := func(program string, args ...string) (string, error) {
				command := exec.Command("bash", append([]string{"-c", program, "subyard"}, args...)...)
				command.Env = append(os.Environ(), "BASH_ENV=/dev/null")
				output, err := command.CombinedOutput()
				return string(output), err
			}
			output, err := run(script, "apply", "on", "dev", "0", "container", "1", tc.loader, root)
			if tc.loader == "" {
				if err == nil {
					t.Fatalf("an empty loader was accepted: %s", output)
				}
				for _, dir := range []string{"payload", "records", "systemd/wants"} {
					if entries, err := os.ReadDir(filepath.Join(root, dir)); err != nil || len(entries) != 0 {
						t.Fatalf("an empty loader left %v in %s: %v", entries, dir, err)
					}
				}
				if _, err := os.Lstat(filepath.Join(root, "systemd/subyard-bwrap-apparmor.service")); !os.IsNotExist(err) {
					t.Fatalf("an empty loader published the unit: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("install: %v\n%s", err, output)
			}
			installed, err := os.ReadFile(filepath.Join(root, "payload/bwrap-apparmor/load"))
			if err != nil || string(installed) != bubblewrapLoader {
				t.Fatalf("installed boot loader differs from the shipped one: %v", err)
			}
			probe, err := os.ReadFile(filepath.Join(root, "probed"))
			if want := "-u dev -- " + filepath.Join(root, "bwrap") + " --unshare-user --unshare-net --ro-bind /usr /usr" +
				" --ro-bind /lib /lib --ro-bind-try /lib64 /lib64 --chdir / -- /usr/bin/true\n"; err != nil || string(probe) != want {
				t.Fatalf("probe ran as %q, want %q: %v", probe, want, err)
			}
			if output, err := run(script, "observe", "on", "dev", "0", "container", "1", tc.loader, root); err != nil {
				t.Fatalf("observe refused the installed policy: %v\n%s", err, output)
			}
			// At boot the frozen loader itself verifies the files, record and unit written above.
			if err := os.Remove(filepath.Join(root, "loaded")); err != nil {
				t.Fatal(err)
			}
			if output, err := run(bubblewrapFixtureScript(t, bubblewrapLoader, "$2"), "boot", root); err != nil {
				t.Fatalf("the boot loader refused the installed policy: %v\n%s", err, output)
			}
			if _, err := os.Stat(filepath.Join(root, "loaded")); err != nil {
				t.Fatalf("the boot loader loaded no profiles: %v", err)
			}
		})
	}
}

// Bubblewrap remounts every mount below a bound directory and fails when one disappears.
// A logout unmounts /run/user/UID and removes the directory, which detaches the mount in
// every namespace. The frozen loader's probe binds / and proves that the churn is effective.
func TestBubblewrapProbeIgnoresDisappearingMounts(t *testing.T) {
	if _, err := os.Stat("/usr/bin/bwrap"); err != nil {
		t.Skip("bubblewrap is not installed")
	}
	if err := exec.Command("unshare", "--user", "--map-root-user", "--mount",
		"/usr/bin/bwrap", "--unshare-user", "--unshare-net", "--ro-bind", "/usr", "/usr", "--ro-bind", "/lib", "/lib",
		"--ro-bind-try", "/lib64", "/lib64", "/usr/bin/true").Run(); err != nil {
		t.Skipf("user namespaces are unavailable: %v", err)
	}
	probe := func(program string) string {
		_, body, found := strings.Cut(program, "\nprobe() {\n")
		body, _, closed := strings.Cut(body, "\n}\n")
		if !found || !closed {
			t.Fatal("probe definition is missing")
		}
		return body
	}
	script := `set -u
dev_user=dev
runuser() { shift 3; "$@"; }
probe() {
` + probe(bubblewrapPolicy) + `
}
control() {
` + probe(bubblewrapLoader) + `
}
( while [ ! -e "$1/stop" ]; do mkdir "$1/mount"; mount -t tmpfs tmpfs "$1/mount"; umount "$1/mount"; rmdir "$1/mount"; done ) &
failed=0 controls=0 runs=0
while [ "$controls" -lt 10 ] && [ "$runs" -lt 5000 ]; do
  runs=$((runs + 1))
  control 2>/dev/null || controls=$((controls + 1))
  probe || failed=$((failed + 1))
done
touch "$1/stop"
wait
printf 'runs=%s controls=%s failed=%s\n' "$runs" "$controls" "$failed"
[ "$controls" = 10 ] && [ "$failed" = 0 ]`
	output, err := exec.Command("unshare", "--user", "--map-root-user", "--mount",
		"bash", "-c", script, "subyard", testkit.TempDir(t)).CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, output)
	}
	t.Logf("%s", output)
}

func TestBubblewrapPolicyExtractsDistributionParser(t *testing.T) {
	functions, _, found := strings.Cut(bubblewrapPolicy, "\ncompile_policy()")
	if !found {
		t.Fatal("policy compiler definition is missing")
	}
	for _, tc := range []struct{ name, path string }{
		{"Ubuntu 24.04", "sbin/apparmor_parser"},
		{"Debian 13", "usr/sbin/apparmor_parser"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := testkit.TempDir(t)
			root := filepath.Join(dir, "package")
			for _, subdir := range []string{"DEBIAN", filepath.Dir(tc.path)} {
				path := filepath.Join(root, subdir)
				if err := os.MkdirAll(path, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			testkit.WriteFile(t, filepath.Join(root, "DEBIAN/control"),
				[]byte("Package: apparmor\nVersion: 1\nArchitecture: all\nMaintainer: Test <test@example.invalid>\nDescription: policy fixture\n"), 0o644)
			const parser = "#!/bin/sh\nexit 0\n"
			testkit.WriteFile(t, filepath.Join(root, tc.path), []byte(parser), 0o755)
			archive := filepath.Join(dir, "apparmor.deb")
			if output, err := exec.Command("dpkg-deb", "--build", "--root-owner-group", root, archive).CombinedOutput(); err != nil {
				t.Fatalf("build package: %v\n%s", err, output)
			}
			output, err := exec.Command("bash", "-c", functions+"\nextract_parser \"$2\"", "subyard", "observe", archive).CombinedOutput()
			if err != nil || string(output) != parser {
				t.Fatalf("extract %s: %v\n%s", tc.path, err, output)
			}
		})
	}
}
