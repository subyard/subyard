package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/testkit"
)

const refusedGitRemote = "ssh://git@git.invalid/private-config.git"

func fakeRefusedConfigGit(t *testing.T, handler *rpcHandler) {
	t.Helper()
	directory := testkit.TempDir(t)
	ssh := filepath.Join(directory, "ssh")
	log := filepath.Join(directory, "prompts")
	writeConfigCommandFile(t, ssh, "#!/bin/sh\n"+
		"printf '%s,%s,%s,%s\\n' \"$SSH_ASKPASS_REQUIRE\" \"$GIT_ASKPASS\" \"$GIT_TERMINAL_PROMPT\" \"$(cut -d' ' -f6 /proc/$$/stat)\" >\"$SYNC_PROMPT_LOG\"\n"+
		"printf '%s https://git:example-password@git.invalid/private-config.git\\n' \"$SYNC_GIT_DIAGNOSTIC\" >&2\nexit 255\n", 0o700)
	handler.cli.env["GIT_SSH_COMMAND"] = ssh
	handler.cli.env["SYNC_PROMPT_LOG"] = log
	handler.cli.env["GIT_ASKPASS"], handler.cli.env["SSH_ASKPASS_REQUIRE"] = "asks", "force"
}

// configGitPromptLog reads the prompt settings and the session in which Git started SSH.
func configGitPromptLog(t *testing.T, path string) (settings string, session int, err error) {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		return "", 0, err
	}
	line := strings.TrimSpace(string(content))
	last := strings.LastIndex(line, ",")
	session, err = strconv.Atoi(line[last+1:])
	return line[:max(last, 0)], session, err
}

func ownSession(t *testing.T) int {
	t.Helper()
	session, err := unix.Getsid(0)
	if err != nil {
		t.Fatal(err)
	}
	return session
}

func expectConfigGitPlanRefusal(t *testing.T, handler *rpcHandler, id, class, diagnostic string, args ...string) {
	t.Helper()
	handler.cli.env["SYNC_GIT_DIAGNOSTIC"] = diagnostic
	_, err := receivePlan(t, handler, id, args...)
	settings, session, readErr := configGitPromptLog(t, handler.cli.env["SYNC_PROMPT_LOG"])
	if readErr != nil || settings != "never,,0" || session == ownSession(t) {
		t.Errorf("RPC Git can prompt: %q in session %d, %v", settings, session, readErr)
	}
	var fault *rpc.Error
	if !errors.As(err, &fault) {
		t.Fatalf("%v: expected RPC error, got %v", args, err)
	}
	if class == "other" {
		if len(fault.Data) != 0 || !strings.Contains(fault.Message, diagnostic) {
			t.Fatalf("expected untyped Git diagnostic, got %+v", fault)
		}
		return
	}
	data, _ := rpc.DecodeErrorData(fault)
	if len(data.Refusals) != 1 {
		t.Fatalf("%v: expected one typed refusal, got %+v (%v)", args, data, fault)
	}
	refusal := data.Refusals[0]
	if refusal.Source != rpc.RefusalSourceHost || refusal.Code != "config-git-"+class ||
		refusal.Text == "" || refusal.Next == "" || refusal.Repair != nil ||
		strings.Contains(refusal.Text+" "+refusal.Next, "example-password") ||
		strings.Contains(refusal.Text+" "+refusal.Next, "git.invalid") {
		t.Fatalf("%v: unexpected refusal %+v", args, refusal)
	}
}

func TestConfigGitPlanFetchRefusals(t *testing.T) {
	fixture, handler, checkout, _ := connectedConfigSource(t)
	fakeRefusedConfigGit(t, handler)
	runConfigSyncGit(t, checkout, "remote", "set-url", "origin", refusedGitRemote)
	home := handler.loaded.Context.Paths.ConfigHome
	record := configsync.SourceRecordPath(home)
	if err := os.Rename(record, record+".fixture"); err != nil {
		t.Fatal(err)
	}
	if err := configsync.RegisterSourceOrigin(home, checkout, refusedGitRemote); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ class, diagnostic string }{
		{"network", "Connection refused"},
		{"auth", "Permission denied (publickey)."},
		{"key-locked", "agent refused operation"},
		{"host-key", "Host key verification failed."},
		{"other", "unexpected upload-pack failure"},
	} {
		t.Run(test.class, func(t *testing.T) {
			expectConfigGitPlanRefusal(t, handler, test.class, test.class, test.diagnostic, "sync", "pull")
		})
	}
	t.Run("push", func(t *testing.T) {
		expectConfigGitPlanRefusal(t, handler, "push", "auth", "Permission denied (publickey).", "sync", "push")
	})
	t.Run("set", func(t *testing.T) {
		expectConfigGitPlanRefusal(t, handler, "set", "auth", "Permission denied (publickey).",
			"set", "GIT_USER_NAME", "Jane", "--scope", "shared", "--git", "--pull")
	})
	t.Run("terminal", func(t *testing.T) {
		environment := slices.Clone(fixture.Environment)
		for _, name := range []string{"GIT_SSH_COMMAND", "SYNC_PROMPT_LOG", "GIT_ASKPASS", "SSH_ASKPASS_REQUIRE"} {
			environment = append(environment, name+"="+handler.cli.env[name])
		}
		terminal := fixture.New(Options{Arguments: []string{"config", "sync", "pull"}, Environment: environment,
			Stdout: io.Discard, Stderr: io.Discard})
		if code := terminal.Run(context.Background()); code == 0 {
			t.Error("a pull from a refusing Git server succeeded")
		}
		settings, session, err := configGitPromptLog(t, handler.cli.env["SYNC_PROMPT_LOG"])
		if err != nil || settings != "force,asks,0" || session != ownSession(t) {
			t.Errorf("terminal Git lost its prompts: %q in session %d, %v", settings, session, err)
		}
	})
}

func TestConfigGitPlanCloneRefusal(t *testing.T) {
	program := newFixture(t, withCheckoutConfig()).New(Options{})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	handler := &rpcHandler{cli: program, loaded: loaded}
	t.Cleanup(handler.closePlans)
	fakeRefusedConfigGit(t, handler)
	expectConfigGitPlanRefusal(t, handler, "connect", "host-key", "Host key verification failed.",
		"sync", "connect", refusedGitRemote, "--host-id", "owner-a")
}
