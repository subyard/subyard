package reconcileruntime

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Subyard/Subyard/internal/childwork"
	"github.com/Subyard/Subyard/internal/testkit"
)

// passwordSudo has no cached credential: only `sudo -v` creates one, after it
// read a password from the terminal, which stops a background process.
const passwordSudo = `#!/bin/bash
if [ "$1" = -v ]; then
  printf 'password: ' >/dev/tty
  read -r password </dev/tty || exit 1
  echo "asked $password" >> "$FIXTURE/log"
  : > "$FIXTURE/credential"
  exit
fi
[ "$1" = -n ] && [ -e "$FIXTURE/credential" ] || exit 1
shift
[ "$1" != -- ] || shift
"$@"
`

// The step runs below timeout, in a process group of its own, as an owner
// service started by a profile's runtime does.
const rootStep = `#!/bin/bash
timeout 30 bash -c '
  . "$LIBRARY/ui.sh"
  . "$LIBRARY/host.sh"
  host_sudo bash -c "echo first >> \"$FIXTURE/log\"" && host_sudo bash -c "echo second >> \"$FIXTURE/log\""'
`

func TestProfileServiceAsksForThePasswordInTheForeground(t *testing.T) {
	if fixture := os.Getenv("SUBYARD_TEST_PASSWORD_FIXTURE"); fixture != "" {
		ctx, stop := childwork.NotifyContext(context.Background())
		defer stop()
		runtime := Runtime{RepositoryRoot: fixture, Stderr: os.Stderr, Environment: []string{
			"PATH=" + fixture + ":/usr/bin:/bin", "FIXTURE=" + fixture, "LIBRARY=" + os.Getenv("LIBRARY")}}
		err := runtime.ApplyProfileService(ctx, "sample", nil)
		if foreground, readErr := unix.IoctlGetInt(0, unix.TIOCGPGRP); readErr != nil || foreground != syscall.Getpgrp() {
			t.Fatalf("the terminal was not returned: %d %v", foreground, readErr)
		}
		if errors.Is(err, context.Canceled) {
			t.Skip("interrupted")
		}
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	library, err := filepath.Abs("../../../scripts/lib")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ name, keys, log, result string }{
		{"password", "secret\n", "asked secret\nfirst\nsecond\n", "--- PASS"},
		{"suspend is ignored", "\x1asecret\n", "asked secret\nfirst\nsecond\n", "--- PASS"},
		{"interrupt", "\x03", "", "--- SKIP"},
	} {
		t.Run(test.name, func(t *testing.T) {
			master, terminal := openTerminal(t)
			fixture := testkit.TempDir(t)
			if err := os.Mkdir(filepath.Join(fixture, "scripts"), 0o700); err != nil {
				t.Fatal(err)
			}
			testkit.WriteFile(t, filepath.Join(fixture, "sudo"), []byte(passwordSudo), 0o700)
			testkit.WriteFile(t, filepath.Join(fixture, "scripts/profile-services.sh"), []byte(rootStep), 0o700)
			go func() {
				var seen strings.Builder
				for block := make([]byte, 256); !strings.Contains(seen.String(), "password: "); {
					count, err := master.Read(block)
					if err != nil {
						return
					}
					seen.Write(block[:count])
				}
				_, _ = master.WriteString(test.keys)
				_, _ = io.Copy(io.Discard, master)
			}()
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			helper := exec.CommandContext(ctx, os.Args[0], "-test.v", "-test.run=^TestProfileServiceAsksForThePasswordInTheForeground$")
			helper.Env = append(os.Environ(), "SUBYARD_TEST_PASSWORD_FIXTURE="+fixture, "LIBRARY="+library)
			helper.Stdin = terminal
			helper.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
			helper.WaitDelay = time.Second
			output, err := helper.CombinedOutput()
			if err != nil || !strings.Contains(string(output), test.result) {
				t.Fatalf("%v\n%s", err, output)
			}
			if log, _ := os.ReadFile(filepath.Join(fixture, "log")); string(log) != test.log {
				t.Fatalf("steps = %q\n%s", log, output)
			}
		})
	}
}
