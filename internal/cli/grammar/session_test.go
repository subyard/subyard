package grammar

import (
	"slices"
	"testing"
	"time"
)

func TestNativeLogArgumentsAreBounded(t *testing.T) {
	arguments, help, err := ParseLogs([]string{"-n", "25", "docker"})
	if err != nil || help || !slices.Equal(arguments,
		[]string{"journalctl", "-n", "25", "-u", "docker", "--no-pager"}) {
		t.Fatalf("unexpected log arguments: %#v help=%v err=%v", arguments, help, err)
	}
	if _, _, err := ParseLogs([]string{"-n", "0"}); err == nil {
		t.Fatal("logs accepted an invalid line count")
	}
}

func TestParseShellArguments(t *testing.T) {
	shell, err := ParseShell(
		[]string{"--root", "Demo", "--", "sh", "-lc", "pwd"},
	)
	if err != nil || !shell.Root || shell.Help || shell.Selector != "Demo" ||
		!slices.Equal(shell.Command, []string{"sh", "-lc", "pwd"}) {
		t.Fatalf("unexpected shell parse: %+v err=%v", shell, err)
	}
	if _, err := ParseShell([]string{"one", "two"}); err == nil {
		t.Fatal("multiple project selectors were accepted")
	}
}

func TestParseUsageKeepsTheReportArguments(t *testing.T) {
	usageInput := []string{"daily", "--json", "space arg", "", "$(touch should-not-run)"}
	filtered, help := ParseUsage(append([]string{"--yes"}, usageInput...))
	if help || !slices.Equal(filtered, usageInput) {
		t.Fatalf("usage arguments changed during parsing: %#v help=%v", filtered, help)
	}
	if filtered, help := ParseUsage([]string{"daily", "--help", "ignored"}); !help || filtered != nil {
		t.Fatalf("usage help was not terminal: %#v help=%v", filtered, help)
	}
}

func TestSSHAgentArgumentBoundaries(t *testing.T) {
	for _, args := range [][]string{
		{"unlock"}, {"unlock", "--key", "key"}, {"unlock", "--ttl", "2h"},
		{"unlock", "--key", "key", "--ttl", "0"},
		{"unlock", "--key", "key", "--ttl", "-1s"},
		{"unlock", "--key", "key", "--ttl", "1.5s"},
		{"unlock", "--key", "key", "--ttl", "0d"},
		{"unlock", "--key", "key", "--ttl", "-1d"},
		{"unlock", "--key", "key", "--ttl", "1.5d"},
		{"unlock", "--key", "key", "--ttl", "999999999999999999999d"},
		{"unlock", "--key", "key", "--ttl", "24856d"},
		{"unlock", "--key", "key", "--ttl", "1d2h"},
		{"unlock", "--key", "key", "--ttl", "2147483648s"},
		{"unlock", "--key", "key", "--ttl", "2h", "--ttl", "3h"},
		{"status", "unlock"}, {"status", "--key", "key"}, {"lock", "--ttl", "1h"},
		{"lock", "--json"}, {"unlock", "--key", "--ttl", "2h"},
	} {
		if _, err := ParseSSHAgent(args); err == nil {
			t.Fatalf("accepted invalid arguments %q", args)
		}
	}
	got, err := ParseSSHAgent([]string{"--yes", "unlock", "--key", "key with spaces", "--ttl", "2h"})
	if err != nil || got.Key != "key with spaces" || got.TTL != 2*time.Hour || !got.Yes {
		t.Fatalf("got=%+v err=%v", got, err)
	}
	for value, want := range map[string]time.Duration{
		"25h": 25 * time.Hour, "336h": 14 * 24 * time.Hour,
		"14d": 14 * 24 * time.Hour, "365d": 365 * 24 * time.Hour,
		"8760h": 365 * 24 * time.Hour, "2147483647s": 2147483647 * time.Second,
		"24855d": 24855 * 24 * time.Hour,
	} {
		got, err := ParseSSHAgent([]string{"unlock", "--key", "key", "--ttl", value})
		if err != nil || got.TTL != want {
			t.Errorf("TTL %q: got=%s want=%s err=%v", value, got.TTL, want, err)
		}
	}
}
