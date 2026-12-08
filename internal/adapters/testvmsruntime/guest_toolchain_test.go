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
	err := guard.run(ctx, "guest toolchain installation", true, func() error { return rt.ensureGuestTools(ctx, guard.vm) })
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
			script := strings.NewReplacer("/var/lib/subyard", subyard, "/var/lib/dpkg/updates", dpkg).Replace(guestToolchainInstall)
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
