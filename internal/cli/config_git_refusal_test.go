package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
		"printf '%s,%s,%s\\n' \"$SSH_ASKPASS_REQUIRE\" \"$GIT_ASKPASS\" \"$GIT_TERMINAL_PROMPT\" >\"$SYNC_PROMPT_LOG\"\n"+
		"printf '%s https://git:example-password@git.invalid/private-config.git\\n' \"$SYNC_GIT_DIAGNOSTIC\" >&2\nexit 255\n", 0o700)
	handler.cli.env["GIT_SSH_COMMAND"] = ssh
	handler.cli.env["SYNC_PROMPT_LOG"] = log
	handler.cli.env["GIT_ASKPASS"], handler.cli.env["SSH_ASKPASS_REQUIRE"] = "asks", "force"
}

func expectConfigGitPlanRefusal(t *testing.T, handler *rpcHandler, id, class, diagnostic string, args ...string) {
	t.Helper()
	handler.cli.env["SYNC_GIT_DIAGNOSTIC"] = diagnostic
	_, err := receivePlan(t, handler, id, args...)
	prompts, readErr := os.ReadFile(handler.cli.env["SYNC_PROMPT_LOG"])
	if readErr != nil || string(prompts) != "never,,0\n" {
		t.Errorf("RPC Git prompt settings: %q, %v", prompts, readErr)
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
	_, handler, checkout, _ := connectedConfigSource(t)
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
