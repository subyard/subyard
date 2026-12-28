package setup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestDeveloperIdentityMarkerCreatesPrivateAuthorityWithoutReplacingConcurrentFile(t *testing.T) {
	root := testkit.TempDir(t)
	path := config.DeveloperIdentityMarkerPath(root, "default")
	content := []byte(`{"schema":1,"proof":"captured-private-completion-proof"}`)
	snapshot, err := createDeveloperIdentityMarker(root, path, config.PersistentFileSnapshot{}, content)
	if err != nil {
		t.Fatal(err)
	}
	if !snapshot.Exists || snapshot.Identity.Mode&0777 != 0600 || string(snapshot.Content) != string(content) {
		t.Fatal("marker publication lost exact private content or mode")
	}
	if _, err := createDeveloperIdentityMarker(root, path, config.PersistentFileSnapshot{}, []byte("foreign")); !errors.Is(err, config.ErrPersistentTargetStale) {
		t.Fatalf("concurrent marker was not protected: %v", err)
	}
	current, err := config.ReadPersistentFileSnapshot(root, path)
	if err != nil || string(current.Content) != string(content) || current.Identity != snapshot.Identity {
		t.Fatal("concurrent creation changed the published authority", err)
	}
	if err := config.RemovePersistentFileSnapshot(root, path, snapshot); err != nil {
		t.Fatal(err)
	}
}

func TestIdentityContinuationScope(t *testing.T) {
	approved := []domain.OperationStep{{ID: "init.stage.provision", Target: "project/yard", Decision: domain.StepConditional}}
	if err := IdentityContinuationScope(approved, approved); err != nil {
		t.Fatal(err)
	}
	if err := IdentityContinuationScope(approved, nil); err != nil {
		t.Fatal(err)
	}
	for _, changed := range []domain.OperationStep{{ID: "init.reset", Target: "project/yard"}, {ID: "init.stage.provision", Target: "foreign/yard"}} {
		if err := IdentityContinuationScope(approved, []domain.OperationStep{changed}); !errors.Is(err, domain.ErrPlanStale) {
			t.Fatalf("changed continuation admitted: %v", err)
		}
	}
}

func TestStoppedIdentityInspectionImportsPowerBeforePhysicalStart(t *testing.T) {
	for _, desired := range []string{"running", "stopped", "legacy"} {
		t.Run(desired, func(t *testing.T) {
			yard := domain.Context{YardName: "default", IncusProject: "project", YardInstanceName: "yard", IncusBridge: "incusbr0"}
			values := map[string]string{"volatile.uuid": "11111111-1111-1111-1111-111111111111", "foreign.retained": "exact"}
			wanted := desired
			if desired == "legacy" {
				wanted = "stopped"
			} else {
				for key, value := range map[string]string{"user.subyard.managed": "true", "user.subyard.name": "default", "user.subyard.bridge": "incusbr0", "user.subyard.initialized": "true", "user.subyard.desired_power": desired, "boot.autostart": "false"} {
					values[key] = value
				}
			}
			before := ports.InstanceInfo{Name: "yard", Status: "Stopped", Config: values}
			native := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"project/yard": before}}
			power := application.PowerService{Instances: native, Config: native}
			called := false
			expected, err := startIdentityInspectionPower(context.Background(), power, yard, before, func() error {
				called = true
				current := native.Instances["project/yard"]
				if current.Config["user.subyard.desired_power"] != wanted || current.Config["foreign.retained"] != "exact" {
					t.Fatal("boot imported post-start intent or changed foreign data")
				}
				current.Status = "Running"
				native.Instances["project/yard"] = current
				return nil
			})
			if err != nil || !called {
				t.Fatal(err)
			}
			actual := native.Instances["project/yard"]
			if identityInspectionInstanceBinding(actual) != identityInspectionInstanceBinding(expected) {
				t.Fatal("power import escaped expected native envelope")
			}
			actual.Config["foreign.retained"] = "changed"
			if identityInspectionInstanceBinding(actual) == identityInspectionInstanceBinding(expected) {
				t.Fatal("foreign native change accepted after boot")
			}
		})
	}
}

func TestIdentityInspectionPhysicalStartNeverProbesDesiredAccount(t *testing.T) {
	for _, marker := range []bool{false, true} {
		t.Run(fmt.Sprint(marker), func(t *testing.T) {
			root := testkit.TempDir(t)
			scripts := filepath.Join(root, "scripts")
			if err := os.MkdirAll(filepath.Join(scripts, "lib"), 0700); err != nil {
				t.Fatal(err)
			}
			guard, err := os.ReadFile("../../../scripts/lifecycle-guard.sh")
			if err != nil {
				t.Fatal(err)
			}
			testkit.WriteFile(t, filepath.Join(scripts, "lifecycle-guard.sh"), guard, 0700)
			power, err := os.ReadFile("../../../scripts/lib-power.sh")
			if err != nil {
				t.Fatal(err)
			}
			for name, body := range map[string]string{
				"lib/engine-context.sh": "subyard_require_engine_context() { :; }",
				"lib/ui.sh":             "info() { :; }; die() { exit 1; }",
				"lib-power.sh":          string(power) + "power_nm_prepare_reader() { :; }; power_start_guarded() { :; }",
				"lib/host.sh":           "incus_preflight() { :; }; incus_wait_yard_agent() { :; }",
				"lib/ssh-listener.sh":   "ssh_listener_restore() { :; }",
				"profile-services.sh":   "#!/bin/sh\nexit 91\n",
			} {
				testkit.WriteFile(t, filepath.Join(scripts, name), []byte(body+"\n"), 0700)
			}
			testkit.WriteFile(t, filepath.Join(root, "incus"), []byte("#!/bin/sh\n[ \"$1\" != list ] || echo yard,STOPPED\n"), 0700)
			yard := domain.Context{YardName: "default", IncusProject: "project", YardInstanceName: "yard", DevUser: "not-created-yet", DevUID: 1002}
			if marker {
				testkit.WriteFile(t, config.DeveloperIdentityMarkerPath(root, "default"), []byte(`{}`), 0600)
			}
			before := ports.InstanceInfo{Name: "yard", Status: "Stopped", Config: map[string]string{"volatile.uuid": "same"}}
			native := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"project/yard": before}}
			service := application.PowerService{Instances: native, Config: native}
			_, err = startIdentityInspectionPower(context.Background(), service, yard, before, func() error {
				command := exec.Command("bash", filepath.Join(scripts, "lifecycle-guard.sh"), "start", "--reconcile")
				command.Env = append(os.Environ(), "PATH="+root+":"+os.Getenv("PATH"), "DEV_USER="+yard.DevUser, "VM_CPU_WEIGHT=")
				return command.Run()
			})
			if err != nil {
				t.Fatal("inspection boot was blocked by profile readiness", err)
			}
		})
	}
}
