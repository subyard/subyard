package migration

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
)

// The fake Docker keeps its state in line files and logs every removal.
const fakeGuestDocker = `#!/bin/sh
state=$FAKE_DOCKER
drop() { grep -v -F -x -e "$2" "$state/$1" > "$state/$1.new" || true; mv "$state/$1.new" "$state/$1"; echo "$*" >> "$state/log"; }
case "$1 $2" in
  "info ") [ -f "$state/running" ] ;;
  "ps -a")
    if [ "$3" = -q ]; then id=${5#ancestor=}; grep -F " $id" "$state/ancestors" | cut -d' ' -f1
    else cat "$state/containers"; fi ;;
  "volume ls") cat "$state/volumes" ;;
  "volume rm") drop volumes "$3" ;;
  "image inspect") grep -F "$5 " "$state/images" | cut -d' ' -f2 | grep . ;;
  "image rm") line=$(grep -F "$3 " "$state/images") && drop images "$line" ;;
  "rm -f") line=$(grep -F "$3 " "$state/containers") && drop containers "$line" ;;
  *) exit 3 ;;
esac
`

func TestOpenLITGuestCleanupRemovesOnlyOwnedLeftovers(t *testing.T) {
	root, fake, bin := testkit.TempDir(t), testkit.TempDir(t), testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(bin, "docker"), []byte(fakeGuestDocker), 0755)
	testkit.WriteFile(t, filepath.Join(bin, "systemctl"), []byte("#!/bin/sh\necho \"systemctl $*\" >> \"$FAKE_DOCKER/log\"\n"), 0755)
	clickhouse := "clickhouse/clickhouse-server:24.4.1@sha256:2e6587b81a267c6152cf2112c3532516424d3eaa36f1b150d5b8847c0e3d5b01"
	collector := "otel/opentelemetry-collector-contrib:0.162.0@sha256:39923a8e431bd1f57be82411999d389fcfe40857492e4365456d97a4c1f74be6"
	files := map[string]string{
		"running":    "",
		"containers": "c1 /var/lib/subyard/openlit clickhouse\nc2 /var/lib/subyard/openlit openlit\nc3 /home/dev/other clickhouse\nc4 /var/lib/subyard/openlit extra\n",
		"volumes":    "subyard-openlit_clickhouse-data\nsubyard-openlit_openlit-data\nsubyard-openlit_extra\n",
		"images":     clickhouse + " sha256:ch\nclickhouse/clickhouse-server:24.4.1 sha256:ch\n" + collector + " sha256:otel\n",
		// A foreign container still uses the collector image.
		"ancestors": "c9 sha256:otel\n",
		"log":       "",
	}
	for name, content := range files {
		testkit.WriteFile(t, filepath.Join(fake, name), []byte(content), 0644)
	}
	state := filepath.Join(root, "var/lib/subyard/openlit")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(state, "marker"), []byte("subyard-openlit-v1\n"), 0600)
	units := filepath.Join(root, "etc/systemd/system")
	if err := os.MkdirAll(units, 0755); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(units, "subyard-openlit.service"), []byte("# Managed by Subyard OpenLIT profile.\n[Unit]\n"), 0644)
	testkit.WriteFile(t, filepath.Join(units, "subyard-openlit-trace-cutover.timer"), []byte("# Managed by Subyard OpenLIT profile.\n[Timer]\n"), 0644)
	testkit.WriteFile(t, filepath.Join(units, "subyard-openlit-trace-cutover.service"), []byte("# Operator copy.\n[Unit]\n"), 0644)
	run := func(action string) int {
		command := exec.Command("sh", "../../config/retired/openlit-guest-cleanup.sh", action)
		command.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "FAKE_DOCKER="+fake, "SUBYARD_GUEST_TEST_ROOT="+root)
		output, err := command.CombinedOutput()
		var exit *exec.ExitError
		if err != nil && !errors.As(err, &exit) {
			t.Fatal(err)
		}
		if command.ProcessState.ExitCode() != 0 && command.ProcessState.ExitCode() != retiredGuestPending {
			t.Fatalf("%s: exit %d: %s", action, command.ProcessState.ExitCode(), output)
		}
		return command.ProcessState.ExitCode()
	}
	if code := run("assess"); code != retiredGuestPending {
		t.Fatalf("owned leftovers not pending: %d", code)
	}
	run("apply")
	run("apply")
	if code := run("assess"); code != 0 {
		t.Fatalf("cleanup left owned work: %d", code)
	}
	read := func(name string) string {
		content, err := os.ReadFile(filepath.Join(fake, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(content)
	}
	if got := read("containers"); got != "c3 /home/dev/other clickhouse\nc4 /var/lib/subyard/openlit extra\n" {
		t.Fatalf("containers: %q", got)
	}
	if got := read("volumes"); got != "subyard-openlit_extra\n" {
		t.Fatalf("volumes: %q", got)
	}
	if got := read("images"); got != collector+" sha256:otel\n" {
		t.Fatalf("images: %q", got)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatalf("owned state remains: %v", err)
	}
	for name, kept := range map[string]bool{"subyard-openlit.service": false, "subyard-openlit-trace-cutover.timer": false, "subyard-openlit-trace-cutover.service": true} {
		if _, err := os.Stat(filepath.Join(units, name)); (err == nil) != kept {
			t.Fatalf("unit %s kept=%v: %v", name, kept, err)
		}
	}
	log := read("log")
	if !strings.Contains(log, "systemctl disable --now subyard-openlit.service") || strings.Contains(log, "disable --now subyard-openlit-trace-cutover.service") || strings.Count(log, "systemctl daemon-reload") != 1 {
		t.Fatalf("unit handling: %s", log)
	}
}

func TestOpenLITGuestCleanupWithoutLeftoversOrDocker(t *testing.T) {
	bin := testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(bin, "docker"), []byte("#!/bin/sh\nexit 1\n"), 0755)
	state := testkit.TempDir(t)
	if err := os.MkdirAll(filepath.Join(state, "var/lib/subyard/openlit"), 0700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(state, "var/lib/subyard/openlit/marker"), []byte("someone-else\n"), 0600)
	command := exec.Command("sh", "../../config/retired/openlit-guest-cleanup.sh", "assess")
	command.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "SUBYARD_GUEST_TEST_ROOT="+state)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("foreign state is pending: %v %s", err, output)
	}
}

func TestRetiredGuestCleanupMapsAssessExitStatus(t *testing.T) {
	for _, test := range []struct {
		code    int
		pending bool
		failed  bool
	}{{0, false, false}, {retiredGuestPending, true, false}, {1, false, true}} {
		incus := &testkit.Incus{ExecSteps: []testkit.IncusExecStep{{Result: ports.InstanceExecResult{ExitCode: test.code}}}}
		if test.code != 0 {
			incus.ExecSteps[0].Err = &ports.GuestExitError{Code: test.code}
		}
		pending, err := runRetiredGuestCleanup(context.Background(), incus, "../..", "retired/openlit-guest-cleanup.sh", "p", "yard", "assess")
		if pending != test.pending || (err != nil) != test.failed {
			t.Fatalf("exit %d: pending=%v err=%v", test.code, pending, err)
		}
		if call := incus.ExecCalls[0]; strings.Join(call.Request.Command, " ") != "sh -s -- assess" || !strings.Contains(string(call.Request.Stdin), "subyard-openlit-v1") {
			t.Fatalf("guest call: %+v", call)
		}
	}
}
