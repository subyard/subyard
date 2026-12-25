package reconcileruntime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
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

// accessGuest runs the developer's commands and accepts every other probe.
type accessGuest struct {
	*testkit.DeveloperGuest
	before func()
}

func (guest accessGuest) Exec(ctx context.Context, project, instance string, request ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
	if request.Command[0] != "/usr/sbin/runuser" {
		return ports.InstanceExecResult{}, nil
	}
	guest.before()
	return guest.DeveloperGuest.Exec(ctx, project, instance, request)
}

// A renewal that fails warns and lets init finish; the next run plans it again.
func TestReconcilerFinishesAfterAFailedAccessRenewal(t *testing.T) {
	root, runtime, incus := convergedSSHFixture(t)
	runtime.Yard.YardKind, runtime.Yard.DevUser = domain.YardVM, "dev"
	runtime.RepositoryRoot, runtime.Profiles = root, []profile.Definition{}
	incus.Reconcile.Instance.Status = "Running"
	incus.Reconcile.Instance.Devices = map[string]map[string]string{"eth0": {"ipv4.address": "10.0.0.2"}}
	incus.Reconcile.HostBridgeConfig = map[string]string{"ipv4.address": "10.7.0.1/24"}
	units, scripts := filepath.Join(root, "systemd"), filepath.Join(root, "scripts")
	guest := accessGuest{testkit.NewDeveloperGuest(t), func() {}}
	path := filepath.Join(guest.Home, ".ssh", "authorized_keys")
	for _, directory := range []string{units, scripts, filepath.Dir(path)} {
		if err := os.Mkdir(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	testkit.WriteFile(t, filepath.Join(units, "subyard-ssh-relay-2222.socket"), []byte("[Socket]\nListenStream=127.0.0.1:2222\nAccept=no\n"), 0o644)
	testkit.WriteFile(t, filepath.Join(units, "subyard-ssh-relay-2222.service"), []byte("[Service]\nExecStart=/usr/lib/systemd/systemd-socket-proxyd 10.0.0.2:22\n"), 0o644)
	for _, script := range []string{"07-ssh-access.sh", "ssh-agent-environment.sh", "ssh-client-alive.sh"} {
		testkit.WriteFile(t, filepath.Join(scripts, script), []byte("#!/bin/sh\nexit 0\n"), 0o700)
	}
	line := `from="10.0.0.1",no-agent-forwarding ` + accessTestKey + " subyard-access:laptop\n"
	testkit.WriteFile(t, path, []byte(line), 0o600)
	runtime.Environment = append(runtime.Environment, "SUBYARD_SSH_RELAY_UNIT_DIR="+units,
		fmt.Sprintf("SUBYARD_SSH_RELAY_EXPECTED_UID=%d", os.Geteuid()))
	var diagnostics bytes.Buffer
	runtime.Stdout, runtime.Stderr = &diagnostics, &diagnostics

	reconcile := func(ctx context.Context, guest accessGuest) error {
		t.Helper()
		runtime.Executor = guest
		reconciler := application.Reconciler{Runner: runtime, Stages: []application.ReconcileStage{{ID: ports.ReconcileStageSSH, Label: "SSH"}}}
		plan, err := reconciler.Plan(context.Background())
		if err != nil || plan.Pending() != 1 {
			t.Fatalf("the pending renewal is not drift: %+v %v", plan, err)
		}
		return reconciler.Apply(ctx, plan)
	}

	guest.Truncate = 10
	if err := reconcile(context.Background(), guest); err != nil || strings.Count(diagnostics.String(), "were not renewed") != 1 {
		t.Fatalf("err=%v diagnostics=%s", err, &diagnostics)
	}

	// Cancellation during the renewal stops init: the plan and the check
	// before apply read the file first.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelled, reads := guest, 0
	cancelled.before = func() {
		if reads++; reads == 3 {
			cancel()
		}
	}
	diagnostics.Reset()
	if err := reconcile(ctx, cancelled); !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "apply init stage") || diagnostics.Len() != 0 {
		t.Fatalf("err=%v diagnostics=%s", err, &diagnostics)
	}

	if err := reconcile(context.Background(), guest); err != nil || diagnostics.Len() != 0 {
		t.Fatalf("err=%v diagnostics=%s", err, &diagnostics)
	}
	if contents, _ := os.ReadFile(path); string(contents) != strings.Replace(line, "10.0.0.1", "10.7.0.1", 1) {
		t.Errorf("contents=%q", contents)
	}
	assertStage(t, runtime, "ssh", true, "renewed access")
}
