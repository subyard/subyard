package reconcileruntime

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
)

const accessTestKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAICMyujHwHFcy7F/zOH4cIsCT0btUDwKdjhF17Us5EXAG"

// After the bridge address changed, the SSH stage moves the added keys to the
// new address and leaves every other line as it is.
func TestSSHStageRenewsAccessOfAVMYard(t *testing.T) {
	root := testkit.TempDir(t)
	if err := os.Mkdir(filepath.Join(root, "scripts"), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(root, "scripts", "07-ssh-access.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o700)
	guest := testkit.NewDeveloperGuest(t)
	path := filepath.Join(guest.Home, ".ssh", "authorized_keys")
	if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	byHand := `from="10.0.0.1",no-agent-forwarding ` + accessTestKey + " by hand\n"
	line := `from="10.0.0.1",no-agent-forwarding ` + accessTestKey + " subyard-access:laptop\n"
	testkit.WriteFile(t, path, []byte(byHand+line), 0o600)
	var diagnostics bytes.Buffer
	runtime := Runtime{
		RepositoryRoot: root, Executor: guest, Stderr: &diagnostics, Stdout: &diagnostics,
		Yard: domain.Context{YardKind: domain.YardVM, YardInstanceName: "yard", IncusProject: "subyard", DevUser: "dev"},
		Incus: &testkit.Incus{Reconcile: ports.ReconcileState{InstanceFound: true,
			HostBridgeConfig: map[string]string{"ipv4.address": "10.7.0.1/24"}}},
	}
	if err := runtime.ApplyStage(context.Background(), ports.ReconcileStageSSH); err != nil {
		t.Fatalf("%v %s", err, &diagnostics)
	}
	want := byHand + strings.Replace(line, "10.0.0.1", "10.7.0.1", 1)
	if contents, _ := os.ReadFile(path); string(contents) != want {
		t.Errorf("contents=%q", contents)
	}

	// A failed write leaves the file and does not stop init.
	testkit.WriteFile(t, path, []byte(byHand+line), 0o600)
	guest.Truncate = 10
	if err := runtime.ApplyStage(context.Background(), ports.ReconcileStageSSH); err != nil || !strings.Contains(diagnostics.String(), "were not renewed") {
		t.Errorf("err=%v diagnostics=%s", err, &diagnostics)
	}
	if contents, _ := os.ReadFile(path); string(contents) != byHand+line {
		t.Errorf("contents=%q", contents)
	}
	diagnostics.Reset()

	// A file that access refuses to follow does not stop init.
	if err := os.Rename(path, path+".real"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path+".real", path); err != nil {
		t.Fatal(err)
	}
	if err := runtime.ApplyStage(context.Background(), ports.ReconcileStageSSH); err != nil || !strings.Contains(diagnostics.String(), "were not renewed") {
		t.Errorf("err=%v diagnostics=%s", err, &diagnostics)
	}
}
