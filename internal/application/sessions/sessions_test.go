package sessions

import (
	"slices"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
)

func TestUsageAndShellExecArgumentsPreserveTypedBoundaries(t *testing.T) {
	yard := domain.Context{
		YardInstanceName: "yard", IncusProject: "subyard", DevUser: "dev", DevUID: 1000,
	}
	usageInput := []string{"daily", "--json", "space arg", "", "$(touch should-not-run)"}
	usage := usageArguments(yard, usageInput)
	wantPrefix := []string{
		"exec", "yard", "--project", "subyard",
		"--user", "1000", "--group", "1000",
		"--cwd", "/home/dev", "--env", "HOME=/home/dev", "--env", "USER=dev",
		"--", "/usr/local/bin/ccusage",
	}
	if len(usage) != len(wantPrefix)+len(usageInput) ||
		!slices.Equal(usage[:len(wantPrefix)], wantPrefix) ||
		!slices.Equal(usage[len(wantPrefix):], usageInput) {
		t.Fatalf("usage exec boundary drifted: %#v", usage)
	}

	devCommand := []string{"sh", "-lc", "printf '%s'", "space arg", "", "$(touch should-not-run)"}
	devShell := shellArguments(yard, false, "/srv/workspaces/demo/src", devCommand)
	for _, expected := range [][]string{
		{"--env", "SSH_AUTH_SOCK=/home/dev/.ssh/subyard-agent.sock"},
		{"--user", "0"}, {"--group", "0"}, {"--env", "HOME=/home/dev"},
		{"--cwd", "/srv/workspaces/demo/src"},
		{"--", "/usr/sbin/runuser", "-u", "dev", "--", "/bin/sh", "-c", `PATH="$HOME/.local/bin:$PATH"; export PATH; exec "$@"`, "sh"},
	} {
		if !containsSequence(devShell, expected) {
			t.Fatalf("dev shell omitted %#v: %#v", expected, devShell)
		}
	}
	devSuffix := devShell[len(devShell)-len(devCommand):]
	if !slices.Equal(devSuffix, devCommand) {
		t.Fatalf("dev shell changed command boundaries: got=%#v want=%#v", devSuffix, devCommand)
	}
	devInteractiveShell := shellArguments(yard, false, "/home/dev", nil)
	if !containsSequence(devInteractiveShell, []string{
		"-t", "--", "/usr/sbin/runuser", "-u", "dev", "--", "bash", "-l",
	}) {
		t.Fatalf("dev interactive shell omitted runuser: %#v", devInteractiveShell)
	}
	rootCommand := []string{"sh", "-lc", "printf '%s'", "space arg", "", "$(touch should-not-run)"}
	rootShell := shellArguments(yard, true, "/home/dev", rootCommand)
	for _, expected := range [][]string{
		{"--user", "0"}, {"--group", "0"}, {"--env", "HOME=/root"},
		{"--cwd", "/home/dev"}, {"--", "sh", "-lc"},
	} {
		if !containsSequence(rootShell, expected) {
			t.Fatalf("root shell omitted %#v: %#v", expected, rootShell)
		}
	}
	rootSuffix := rootShell[len(rootShell)-len(rootCommand):]
	if !slices.Equal(rootSuffix, rootCommand) {
		t.Fatalf("root shell changed command boundaries: got=%#v want=%#v", rootSuffix, rootCommand)
	}
}

func containsSequence(values, sequence []string) bool {
	if len(sequence) == 0 {
		return true
	}
	for index := 0; index+len(sequence) <= len(values); index++ {
		if slices.Equal(values[index:index+len(sequence)], sequence) {
			return true
		}
	}
	return false
}
