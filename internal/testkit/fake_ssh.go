package testkit

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// fakeSSH is a synthetic OpenSSH client. A connection that cannot use
// an existing control master records one authentication, and the remote Git
// command runs locally against the fixture repository. Configuration probes
// report operator multiplexing or identities for matching remote commands.
// A master is a background process with OpenSSH's exact multiplexing title,
// listed in "$log.masters"; it reports its PID to a check request, and an exit
// request stops it unless the test stalls exits.
const fakeSSH = `#!/bin/sh
log="$SUBYARD_TEST_SSH_LOG"
control="" master="" operation="" printConfig="" host="" alive=""
while [ $# -gt 0 ]; do
	case "$1" in
	-G) printConfig=1; shift ;;
	-o)
		case "$2" in
		ControlPath=*) control="${2#ControlPath=}" ;;
		ControlMaster=*) master="${2#ControlMaster=}" ;;
		ServerAliveInterval=*) alive="${2#ServerAliveInterval=}" ;;
		esac
		shift 2 ;;
	-O) operation="$2"; shift 2 ;;
	-p|-l|-F|-i|-J|-S) shift 2 ;;
	-*) shift ;;
	*) host="$1"; shift; break ;;
	esac
done
requested="$control"
control=$(printf '%s' "$control" | sed 's/%C/connection/')
if [ -n "$printConfig" ]; then
	# SUBYARD_TEST_SSH_ALIASES lists ALIAS=HOSTNAME:IDENTITYFILE entries.
	resolved="$host" identity=""
	for entry in $SUBYARD_TEST_SSH_ALIASES; do
		case "$entry" in "$host="*) value=${entry#*=}; resolved=${value%%:*}; identity=${value#*:} ;; esac
	done
	printf 'host %s\nhostname %s\n' "$host" "$resolved"
	[ -n "$identity" ] && printf 'identityfile %s\n' "$identity"
	if [ -n "$requested" ]; then
		printf 'controlpath %s\n' "$(printf '%s' "$requested" | sed "s/%C/$resolved/")"
		exit 0
	fi
	printf 'probe %s %s\n' "$host" "${1%% *}" >>"$log"
	matched=""
	case "$1" in "$SUBYARD_TEST_SSH_MATCH_COMMAND"*) matched=1 ;; esac
	if [ -n "$matched" ] && [ -n "$SUBYARD_TEST_SSH_MATCH_CONTROLMASTER" ]; then
		printf 'controlmaster %s\n' "$SUBYARD_TEST_SSH_MATCH_CONTROLMASTER"
	else
		printf 'controlmaster %s\n' "${SUBYARD_TEST_SSH_CONTROLMASTER:-false}"
	fi
	printf 'serveraliveinterval %s\n' "${SUBYARD_TEST_SSH_ALIVE:-0}"
	if [ -n "$SUBYARD_TEST_SSH_CONTROLPATH" ]; then
		printf 'controlpath %s\n' "$SUBYARD_TEST_SSH_CONTROLPATH"
	fi
	if [ -n "$matched" ] && [ -n "$SUBYARD_TEST_SSH_MATCH_IDENTITY" ]; then
		printf 'identityfile %s\n' "$SUBYARD_TEST_SSH_MATCH_IDENTITY"
	fi
	exit 0
fi
if [ "$operation" = check ]; then
	[ -f "$log.masters" ] || exit 255
	while read -r pid path; do
		if [ "$path" = "$control" ]; then
			printf 'Master running (pid=%s)\r\n' "$pid" >&2
			exit 0
		fi
	done <"$log.masters"
	exit 255
fi
if [ -n "$operation" ]; then
	printf '%s %s %s\n' "$operation" "$host" "$control" >>"$log"
	if [ -n "$SUBYARD_TEST_SSH_STALL_EXIT" ]; then
		exec sleep 60
	fi
	while read -r pid path; do
		[ "$path" = "$control" ] && kill "$pid" 2>/dev/null
	done <"$log.masters"
	[ -n "$control" ] && rm -f "$control"
	exit 0
fi
if [ -n "$control" ] && [ -e "$control" ]; then
	printf 'reuse %s %s\n' "$host" "$control" >>"$log"
else
	printf 'auth %s %s\n' "$host" "$control" >>"$log"
	if [ -n "$control" ] && [ "$master" = auto ]; then
		python3 -c 'import socket, sys; socket.socket(socket.AF_UNIX).bind(sys.argv[1])' "$control"
		printf '%s\n' "$alive" >"$log.alive"
		bash -c 'exec -a "$0" sleep 3600' "ssh: $control [mux]" </dev/null >/dev/null 2>&1 &
		pid=$! tries=0
		# OpenSSH answers a check from a master that already has its title: on a loaded
		# runner the background shell can take longer than the client's title wait to exec.
		until [ "$(tr '\0' '\n' <"/proc/$pid/cmdline" 2>/dev/null | sed -n 1p)" = "ssh: $control [mux]" ] || [ "$tries" -ge 1000 ]; do
			sleep 0.01
			tries=$((tries + 1))
		done
		printf '%s %s\n' "$pid" "$control" >>"$log.masters"
	fi
fi
if [ -n "$SUBYARD_TEST_SSH_HOLD_STDERR" ]; then
	# A descendant that keeps the inherited standard error open.
	sleep 20 </dev/null >/dev/null &
	printf '%s\n' "$!" >>"$log.holders"
fi
exec sh -c "$*"
`

// SSHWatchdogRace keeps a race-built watchdog, this test binary re-run,
// from sleeping a second at exit (the race runtime's atexit_sleep_ms default).
const SSHWatchdogRace = "GORACE=atexit_sleep_ms=0"

// SSHMasters returns the live fake masters started since the fixture began.
func SSHMasters(t *testing.T, log string) []int {
	t.Helper()
	content, err := os.ReadFile(log + ".masters")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var live []int
	for _, line := range strings.Split(strings.TrimSpace(string(content)), "\n") {
		var pid int
		if _, err := fmt.Sscan(line, &pid); err != nil {
			continue
		}
		// A terminated master may remain a zombie (Z) until its new parent reaps it, and shows as dead (X) meanwhile.
		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if fields := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:])); err == nil && len(fields) != 0 && fields[0] != "Z" && fields[0] != "X" {
			t.Logf("master %d is in state %s", pid, fields[0])
			live = append(live, pid)
		}
	}
	return live
}

// WriteFakeSSH installs the fake client below a short directory.
func WriteFakeSSH(t *testing.T) (bin, ssh, log string) {
	t.Helper()
	tools := SocketDir(t)
	bin = filepath.Join(tools, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	ssh = filepath.Join(bin, "ssh")
	WriteFile(t, ssh, []byte(fakeSSH), 0o700)
	log = filepath.Join(tools, "ssh.log")
	// A failed test must not leave a fake master behind; stop each listed one
	// that still carries its own title.
	t.Cleanup(func() {
		content, _ := os.ReadFile(log + ".masters")
		for _, line := range strings.Split(strings.TrimSpace(string(content)), "\n") {
			var pid int
			var control string
			if _, err := fmt.Sscan(line, &pid, &control); err != nil {
				continue
			}
			cmdline, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
			if title, _, _ := bytes.Cut(cmdline, []byte{0}); string(title) == "ssh: "+control+" [mux]" {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	return bin, ssh, log
}

// StartSSHDecoys starts unrelated processes of this user that name the
// private directory, one with the exact master title of its socket.
// StartSSHDecoys starts processes that only look like a master of directory.
func StartSSHDecoys(t *testing.T, directory string) []*exec.Cmd {
	t.Helper()
	socket := filepath.Join(directory, "connection")
	decoys := []*exec.Cmd{
		exec.Command("sh", "-c", "sleep 60; :", socket),
		exec.Command("bash", "-c", `exec -a "$0" sleep 60`, "ssh: "+socket+" [mux]"),
	}
	for _, decoy := range decoys {
		if err := decoy.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = decoy.Process.Kill(); _ = decoy.Wait() })
	}
	return decoys
}

// AssertSSHDecoysRunning requires every decoy to have been left alone.
func AssertSSHDecoysRunning(t *testing.T, decoys []*exec.Cmd) {
	t.Helper()
	for _, decoy := range decoys {
		// An exited decoy stays a zombie until waited; require a running one.
		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", decoy.Process.Pid))
		if fields := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:])); err != nil || len(fields) == 0 || fields[0] == "Z" {
			t.Fatalf("unrelated process %v is not running: %v", decoy.Args, err)
		}
		cmdline, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", decoy.Process.Pid))
		if !bytes.Contains(cmdline, []byte(filepath.Dir(decoy.Args[len(decoy.Args)-1]))) {
			t.Fatalf("decoy %v does not name the private directory: %q", decoy.Args, cmdline)
		}
	}
}
