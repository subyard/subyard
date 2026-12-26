package reconcileruntime

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Subyard/Subyard/internal/adapters/configmaterial"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/guestconfig"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
)

// Linux refuses a single argument longer than 128 KiB, counting its NUL.
// The threshold leaves room to move a grown program to stdin or compress it
// before the limit breaks setup.
const (
	guestArgumentLimit     = 128 * 1024
	guestArgumentThreshold = guestArgumentLimit / 4 * 3
)

func checkGuestProgramSize(t *testing.T, command []string, positions ...int) {
	t.Helper()
	for _, index := range positions {
		if index >= len(command) || command[index] == "" {
			t.Fatalf("guest command has no program at argv[%d]", index)
		}
		size := len(command[index]) + 1
		t.Logf("argv[%d]: %d bytes, %d%% of the limit", index, size, size*100/guestArgumentLimit)
		if size > guestArgumentThreshold {
			t.Errorf("guest program in argv[%d] is %d bytes, above the %d-byte threshold (Linux limit %d): send it or its embedded data on stdin, or compress it",
				index, size, guestArgumentThreshold, guestArgumentLimit)
		}
	}
}

// TestGuestProgramSizes measures the programs assembled from embedded files,
// as the production code passes them to the guest.
func TestGuestProgramSizes(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	guest := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
		"example/yard": {Status: "Running", Config: map[string]string{"user.subyard.preview_sha256": "fixture"}},
	}}
	runtime := Runtime{RepositoryRoot: root, Executor: guest, Incus: guest,
		Yard: domain.Context{DevUser: "dev", DevUID: 1000, IncusProject: "example", YardInstanceName: "yard"},
	}
	check := func(name string, run func(), extra ...int) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			guest.ExecCalls = nil
			run()
			if len(guest.ExecCalls) != 1 {
				t.Fatalf("got %d guest calls, want 1", len(guest.ExecCalls))
			}
			checkGuestProgramSize(t, guest.ExecCalls[0].Request.Command, append([]int{3}, extra...)...)
		})
	}
	// The fake records the command and returns a transport error. The size
	// contract ends when the request reaches the executor.
	check("developer identity", func() { _, _ = runtime.identityNative(ctx, "observe", nil) })
	check("guest facts", func() { _, _ = runtime.guestFactsCheck(ctx) })
	check("applied developer identity", func() { _, _ = runtime.appliedGuestIdentity(ctx) })
	check("applied profile selection", func() { _, _, _ = runtime.AppliedEnvironmentProfiles(ctx) })
	check("applied profile recorder", func() { _ = runtime.RecordAppliedProfile(ctx, "example", true) })
	check("installed settings projection", func() { _, _ = runtime.installedReleaseProjection(ctx, "core-guest-runtime") })
	check("integration persistence", func() { _, _ = runtime.runPersist(ctx, "observe", nil, nil) })
	check("integration inventory", func() { _, _ = runtime.integrationInventory(ctx, "observe", nil, "") })
	check("project metadata", func() { _, _ = runtime.metadataRequest(ctx, "observe", nil) })
	check("agent skills", func() { _, _ = runtime.agentSkillsConverged(ctx, []string{"config/skills/probe.py"}) })
	check("integration services", func() { _, _, _ = runtime.integrationServices(ctx, "observe") }, 7, 13)

	// Adoption interpolates all matching shipped templates into the Python argv.
	owners, err := os.ReadDir(filepath.Join(root, "config", "agents"))
	if err != nil {
		t.Fatal(err)
	}
	for _, owner := range owners {
		path, err := runtime.legacyIntegrationConfigDirectory(owner.Name())
		if err != nil {
			t.Fatal(err)
		}
		if path == "" {
			continue
		}
		for _, format := range []string{"json", "toml"} {
			payload := []byte("{}")
			if format == "toml" {
				payload = nil
			}
			check("adopt "+owner.Name()+" "+format, func() {
				file := guestConfigFile{integration: owner.Name(), ownedFormat: format, destination: "/home/dev/config." + format}
				_, _ = runtime.observeIntegrationConfigFile(ctx, configmaterial.ModeAssessAdopt, file, payload)
			})
		}
	}

	for _, format := range []string{"json", "toml"} {
		t.Run(format+" materialization", func(t *testing.T) {
			payload := []byte("{}")
			if format == "toml" {
				payload = nil
			}
			request, err := configmaterial.Request(format, configmaterial.ModeObserve, "dev", "/home/dev/config."+format, 1000, payload)
			if err != nil {
				t.Fatal(err)
			}
			checkGuestProgramSize(t, request.Command, 3)
		})
	}
	t.Run("compare and write", func(t *testing.T) {
		request, err := configmaterial.RawRequest("dev", "/home/dev/config", 1000, nil, guestconfig.TokenAbsent)
		if err != nil {
			t.Fatal(err)
		}
		checkGuestProgramSize(t, request.Command, 3)
	})
	check("raw token observation", func() {
		_, _ = configmaterial.Observe(ctx, guest, runtime.Yard, []guestconfig.Desired{{Destination: "/home/dev/config"}})
	})
}
