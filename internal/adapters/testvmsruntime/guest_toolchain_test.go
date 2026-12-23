package testvmsruntime

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/testkit"
)

func TestProvisionPairRechecksToolchainAfterProbeDisconnect(t *testing.T) {
	f := newBrokerPoolFixture(t, 1)
	child := f.prepareSlot(1, fixturePublicKey(t))
	cfg := child.Config
	spec, err := cfg.EnvironmentSpec(EnvironmentPair)
	brokerMust(t, err)
	spec.Count = 1
	child.Config = cfg.withEnvironment(spec)
	child.allocation = &LeaseIdentity{SlotID: "slot-001", ResourceGeneration: 1, LeaseEpoch: 1}
	f.incus.accounts[cfg.AgentUser] = cfg.AgentHome
	testkit.WriteFile(t, cfg.keyPath(), []byte("fixture worker identity"), 0o600)
	testkit.WriteFile(t, cfg.keyRevision(), nil, 0o600)
	vm := cfg.vm(1)
	brokerMust(t, child.initVM(f.ctx, vm))
	instance := f.incus.projects[cfg.Project].instances[vm]
	instance.status, instance.ip = "RUNNING", "192.0.2.11"

	probes, lockedChecks, smokeChecks := 0, 0, 0
	f.incus.handler = func(name string, args, env []string, stdin io.Reader) ([]byte, []byte, error) {
		switch name {
		case "ssh-keyscan":
			return []byte(instance.ip + " " + f.incus.hostKey + "\n"), nil, nil
		case "ssh":
			smokeChecks++
			return nil, nil, nil
		case "incus":
			if args[0] == "exec" {
				command := args[slices.Index(args, "--")+1:]
				joined := strings.Join(command, " ")
				switch {
				case slices.Contains(command, guestToolchainCheck):
					probes++
					if probes == 1 {
						return nil, nil, &CommandError{Name: "incus", ExitCode: 255, Message: "connection reset by peer"}
					}
					return nil, nil, nil
				case slices.Contains(command, guestToolchainInstall):
					testkit.CheckGuestProgramSize(t, "guest toolchain install", command[len(command)-1])
					lockedChecks++
					return nil, nil, nil // The reconnected guest already has the toolchain.
				case strings.HasSuffix(joined, "passwd --status dev"):
					return []byte("dev P fixture\n"), nil, nil
				case strings.HasSuffix(joined, "sshd -T"):
					return []byte("passwordauthentication no\n"), nil, nil
				case strings.Contains(joined, "cloud-init status --wait"):
					return []byte(`{"status":"done"}`), nil, nil
				case joined == "true", slices.Contains(command, guestExecStatus):
					return nil, nil, nil
				}
			}
		}
		return f.incus.run(name, args, env, stdin)
	}
	if err := child.provisionPair(f.ctx); err != nil {
		t.Fatalf("provisioning failed after one transient toolchain probe: %v", err)
	}
	if probes != 1 || lockedChecks != 1 || smokeChecks != 1 {
		t.Fatalf("probes=%d locked rechecks=%d SSH smoke checks=%d, want one each", probes, lockedChecks, smokeChecks)
	}
}

func TestGuestToolchainDoesNotRerunGuestExit255(t *testing.T) {
	sshAttempts, reconnects := 0, 0
	runner := &fakeRunner{handler: func(_ string, args, _ []string, _ io.Reader) ([]byte, []byte, error) {
		switch command := strings.Join(args, " "); {
		case strings.HasSuffix(command, "cat /proc/sys/kernel/random/boot_id"):
			return []byte("6d1075af-ec8b-451e-a3bb-c6f24fe577b3\n"), nil, nil
		case strings.HasSuffix(command, "passwd --status dev"):
			return []byte("dev P 2026-08-06 0 99999 7 -1\n"), nil, nil
		case strings.Contains(command, "sshd -t\n"):
			sshAttempts++
			if sshAttempts == 1 {
				// Run the actual exec wrapper with a guest policy failure in place of sshd.
				guest := slices.Clone(args[slices.Index(args, "--")+1:])
				guest[len(guest)-1] = "printf 'sshd: invalid configuration\\n' >&2; exit 255"
				return (ProcessRunner{}).Run(context.Background(), guest[0], guest[1:], nil, nil)
			}
		case strings.HasSuffix(command, "sshd -T"):
			return []byte("passwordauthentication no\n"), nil, nil
		}
		return nil, nil, nil
	}}
	rt := &Runtime{Config: fixtureConfig(t), Runner: runner, Stdout: io.Discard, Now: time.Now}
	guard := guestResetGuard{runtime: rt, vm: "e2e-vm-1", events: &vmEventLog{}, recordReconnect: func(error) error {
		reconnects++
		return nil
	}}
	ctx := context.Background()
	err := guard.run(ctx, "guest toolchain installation", true, func() error { return rt.ensureGuestTools(ctx, guard.vm, true) })
	var native *CommandError
	if sshAttempts != 1 || reconnects != 0 || !errors.As(err, &native) || native.ExitCode == 255 ||
		!strings.Contains(native.Message, "sshd: invalid configuration") ||
		!strings.Contains(native.Message, "guest command exited with status 255") {
		t.Fatalf("guest failure was lost: SSH attempts=%d reconnects=%d err=%v", sshAttempts, reconnects, err)
	}
}

func TestGuestToolchainSerializesOverlappingInstalls(t *testing.T) {
	flock, err := exec.LookPath("flock")
	if err != nil {
		t.Fatal(err)
	}
	for _, interrupted := range []bool{false, true} {
		name := "reuse completed revision"
		if interrupted {
			name = "repair interrupted dpkg"
		}
		t.Run(name, func(t *testing.T) {
			root := testkit.TempDir(t)
			bin, subyard, dpkg := filepath.Join(root, "bin"), filepath.Join(root, "subyard"), filepath.Join(root, "dpkg")
			for _, dir := range []string{bin, dpkg} {
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			for _, tool := range []string{"git", "curl", "jq", "rg", "go", "make", "shellcheck", "sshd", "sudo", "sg", "zsh"} {
				testkit.WriteFile(t, filepath.Join(bin, tool), []byte("#!/bin/sh\nexit 0\n"), 0o700)
			}
			testkit.WriteFile(t, filepath.Join(bin, "flock"), []byte(`#!/bin/sh -eu
if [ "$ATTEMPT" = second ]; then
  if "$REAL_FLOCK" -n "$@"; then
    printf 'install lock was free while apt was running\n' >&2
    exit 1
  fi
  touch "$FIXTURE/waiting"
fi
exec "$REAL_FLOCK" "$@"
`), 0o700)
			testkit.WriteFile(t, filepath.Join(bin, "apt-get"), []byte(`#!/bin/sh -eu
test ! -e "$FIXTURE/dpkg/0000" || exit 100
case " $* " in
  *' update '*) printf '%s update\n' "$ATTEMPT" >> "$FIXTURE/calls" ;;
  *' install '*)
    printf '%s install\n' "$ATTEMPT" >> "$FIXTURE/calls"
    if [ "$ATTEMPT" = first ]; then
      touch "$FIXTURE/installing"
      while [ ! -e "$FIXTURE/release" ]; do sleep 0.02; done
      if [ "$INTERRUPTED" = yes ]; then
        touch "$FIXTURE/dpkg/0000"
        exit 100
      fi
    fi ;;
esac
`), 0o700)
			testkit.WriteFile(t, filepath.Join(bin, "dpkg"), []byte(`#!/bin/sh -eu
test "$*" = '--force-confdef --force-confold --configure -a'
test "$DEBIAN_FRONTEND" = noninteractive
if "$REAL_FLOCK" -n "$FIXTURE/subyard/.e2e-toolchain.lock" true; then
  printf 'dpkg repair ran without the install lock\n' >&2
  exit 1
fi
mv "$FIXTURE/dpkg/0000" "$FIXTURE/repaired"
printf '%s repair\n' "$ATTEMPT" >> "$FIXTURE/calls"
`), 0o700)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			script := strings.NewReplacer("/var/lib/subyard", subyard, "/var/lib/dpkg/updates", dpkg,
				"/etc/apt/sources.list.d/ubuntu.sources", filepath.Join(root, "ubuntu.sources")).Replace(guestToolchainInstall)
			command := guestToolchainCommand(script, 15*time.Second, time.Second)
			environment := []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "FIXTURE=" + root, "REAL_FLOCK=" + flock,
				"DEPENDENCY_REVISION=" + guestDependencyRevision, "INTERRUPTED=no"}
			if interrupted {
				environment[len(environment)-1] = "INTERRUPTED=yes"
			}
			start := func(attempt string) <-chan error {
				result := make(chan error, 1)
				go func() {
					_, _, err := (ProcessRunner{}).Run(ctx, command[0], command[1:], append(slices.Clone(environment), "ATTEMPT="+attempt), nil)
					result <- err
				}()
				return result
			}
			waitFor := func(name string, result <-chan error) {
				for {
					if _, err := os.Stat(filepath.Join(root, name)); err == nil {
						return
					}
					select {
					case err := <-result:
						t.Fatalf("installer exited before %s: %v", name, err)
					case <-ctx.Done():
						t.Fatalf("installer never reached %s", name)
					case <-time.After(10 * time.Millisecond):
					}
				}
			}
			first := start("first")
			waitFor("installing", first)
			second := start("second")
			waitFor("waiting", second)
			testkit.WriteFile(t, filepath.Join(root, "release"), nil, 0o600)
			wantCalls := "first update\nfirst install\n"
			firstErr := <-first
			if interrupted {
				var native *CommandError
				if !errors.As(firstErr, &native) || native.ExitCode != 100 {
					t.Fatalf("fixture did not leave an interrupted install: %v", firstErr)
				}
				wantCalls += "second repair\nsecond update\nsecond install\n"
			} else if firstErr != nil {
				t.Fatal(firstErr)
			}
			if err := <-second; err != nil {
				t.Fatal(err)
			}
			calls, err := os.ReadFile(filepath.Join(root, "calls"))
			if err != nil || string(calls) != wantCalls {
				t.Fatalf("package calls = %q, want %q (err=%v)", calls, wantCalls, err)
			}
			marker, err := os.ReadFile(filepath.Join(subyard, "e2e-dependencies.revision"))
			if err != nil || string(marker) != guestDependencyRevision+"\n" {
				t.Fatalf("completed revision = %q (err=%v)", marker, err)
			}
		})
	}
}

func TestGuestToolchainAddsUbuntuSecurityFallback(t *testing.T) {
	const stock = "Types: deb\nURIs: http://archive.ubuntu.com/ubuntu/\nSuites: noble noble-updates noble-backports\n\n" +
		"Types: deb\nURIs: http://security.ubuntu.com/ubuntu/\nSuites: noble-security\n"
	const fallback = "Types: deb\nURIs: http://archive.ubuntu.com/ubuntu/\nSuites: noble noble-updates noble-backports\n\n" +
		"Types: deb\nURIs: http://security.ubuntu.com/ubuntu/ http://archive.ubuntu.com/ubuntu/\nSuites: noble-security\n"
	const custom = "Types: deb\nURIs: http://mirror.example/ubuntu/\nSuites: noble-security\n"
	for _, test := range []struct{ name, before, after string }{
		{"stock", stock, fallback},
		{"without trailing slash", strings.Replace(stock, "ubuntu.com/ubuntu/\nSuites: noble-security", "ubuntu.com/ubuntu\nSuites: noble-security", 1), fallback},
		{"already added", fallback, fallback},
		{"other mirror", custom, custom},
		{"missing", "", ""},
		{"symlink", stock, stock},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory := testkit.TempDir(t)
			sources := filepath.Join(directory, "ubuntu.sources")
			if test.before != "" {
				target := sources
				if test.name == "symlink" {
					target = filepath.Join(directory, "target.sources")
					if err := os.Symlink(target, sources); err != nil {
						t.Fatal(err)
					}
				}
				testkit.WriteFile(t, target, []byte(test.before), 0o644)
			}
			before, _ := os.Lstat(sources)
			script := strings.ReplaceAll(guestUbuntuSecurityFallback, "/etc/apt/sources.list.d/ubuntu.sources", sources)
			if output, err := exec.Command("sh", "-eu", "-c", script).CombinedOutput(); err != nil {
				t.Fatalf("fallback failed: %v: %s", err, output)
			}
			got, err := os.ReadFile(sources)
			if test.before == "" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("fallback created %s (err=%v)", sources, err)
				}
				return
			}
			if err != nil || string(got) != test.after {
				t.Fatalf("sources = %q, want %q (err=%v)", got, test.after, err)
			}
			// A file the fallback leaves alone keeps its inode, and a symlink stays a symlink.
			after, err := os.Lstat(sources)
			if err != nil || (test.before == test.after && !os.SameFile(before, after)) ||
				before.Mode().Type() != after.Mode().Type() {
				t.Fatalf("fallback replaced %s (err=%v)", sources, err)
			}
		})
	}
	fallbackAt := strings.Index(guestToolchainInstall, guestUbuntuSecurityFallback)
	if fallbackAt < 0 || fallbackAt > strings.Index(guestToolchainInstall, " update -qq") {
		t.Fatal("toolchain install must add the security fallback before apt-get update")
	}
}
