package testvmsruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/testkit"
)

func TestFacadeRequestedShape(t *testing.T) {
	key := fixturePublicKey(t)
	cfg := Config{CPU: 4, Memory: "4GiB", Disk: "20GiB", MaxCPU: 16, MaxMemory: "12GiB", MaxDisk: "100GiB"}
	for _, tc := range []struct {
		name, request, reason string
		cpu                   int
		memory, disk          string
		refusals              []string
	}{
		{name: "defaults", request: "subyard-pair slot-001 1", cpu: 4, memory: "4GiB", disk: "20GiB"},
		{name: "cpu only", request: "subyard-pair slot-001 1 - - 16", cpu: 16, memory: "4GiB", disk: "20GiB"},
		{name: "memory only", request: "subyard-pair slot-001 2 - - - 12GiB", cpu: 4, memory: "12GiB", disk: "20GiB"},
		{name: "full shape", request: "android-test slot-001 1 64GiB ubuntu-24.04 12 10240MiB", cpu: 12, memory: "10240MiB", disk: "64GiB"},
		{name: "cpu below one", request: "subyard-pair slot-001 1 - - 0", reason: "invalid_shape", refusals: []string{"cpu must be 1-16 per VM"}},
		{name: "cpu above ceiling", request: "subyard-pair slot-001 1 - - 17", reason: "invalid_shape", refusals: []string{"cpu must be 1-16 per VM"}},
		{name: "cpu not canonical", request: "subyard-pair slot-001 1 - - 08", reason: "invalid_shape", refusals: []string{"cpu must be 1-16 per VM"}},
		{name: "memory below type default", request: "android-test slot-001 1 - - - 4GiB", reason: "invalid_shape", refusals: []string{"memory must be 8GiB-12GiB per VM (E2E_VM_MAX_MEMORY)"}},
		{name: "memory above ceiling", request: "subyard-pair slot-001 1 - - - 13GiB", reason: "invalid_shape", refusals: []string{"memory must be 4GiB-12GiB"}},
		{name: "container shape", request: "system-container slot-001 1 - - 2", reason: "invalid_shape", refusals: []string{"system-container accepts no custom cpu, memory or disk"}},
		{
			name: "every refusal", request: "android-test slot-001 2 5GiB ubuntu-99 99 64GiB", reason: "invalid_vm_count",
			refusals: []string{"unsupported VM count", "cpu must be 1-16 per VM", "memory must be 8GiB-12GiB", "disk must be 40GiB-100GiB", "image must be"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := LeaseStore{Path: filepath.Join(testkit.TempDir(t), "leases.json"), SlotCount: 1}
			var output bytes.Buffer
			called := false
			facade := Facade{Store: store, Output: &output, Shape: cfg.WithShape,
				EnvironmentSpec: func(name string) (EnvironmentSpec, error) { return cfg.environmentSpecForArch(name, "amd64") },
				OnAcquire: func(_ context.Context, grant LeaseGrant, _ string) (LeaseGrant, error) {
					called = true
					return grant, nil
				}}
			fields := strings.Fields(tc.request)
			command := "acquire-v3 " + fields[0] + " client SHA256:key yard Project run tests " + key + " " + strings.Join(fields[1:], " ")
			if err := facade.Run(command); err != nil {
				t.Fatal(err)
			}
			var response facadeResponse
			if err := json.Unmarshal(output.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if tc.reason != "" {
				if called || response.Code != "invalid_request" || response.Reason != tc.reason || response.Grant != nil {
					t.Fatalf("invalid shape reached acquisition: %s", output.String())
				}
				for _, refusal := range tc.refusals {
					if !strings.Contains(response.Message, refusal) {
						t.Fatalf("refusal %q missing from %q", refusal, response.Message)
					}
				}
				if got := strings.Count(response.Message, "; ") + 1; got != len(tc.refusals) {
					t.Fatalf("got %d refusals, want %d: %q", got, len(tc.refusals), response.Message)
				}
				if _, err := os.Stat(store.Path); !os.IsNotExist(err) {
					t.Fatal("invalid shape mutated lease state")
				}
				return
			}
			spec := response.Grant.Environment
			if !called || spec.CPU != tc.cpu || spec.Memory != tc.memory || spec.Disk != tc.disk {
				t.Fatalf("shape was not granted: %s", output.String())
			}
			slot, err := storeSlot(store, "slot-001")
			if err != nil || slot.Environment == nil || *slot.Environment != *spec {
				t.Fatalf("granted shape was not persisted: %+v, %v", slot.Environment, err)
			}
			// Admission and the guest limits follow the granted shape.
			child := cfg.withEnvironment(*spec)
			if child.CPU != tc.cpu || child.Memory != tc.memory || child.Disk != tc.disk ||
				!slices.Contains(child.instanceSettings(), "limits.cpu="+strconv.Itoa(tc.cpu)) {
				t.Fatalf("guest config ignored the shape: %+v", child)
			}
			memory, disk := environmentCommitment(*spec, 0)
			wantMemory, _ := sizeMiB(tc.memory)
			wantDisk, _ := sizeMiB(tc.disk)
			if memory != uint64(spec.Count*wantMemory)<<20 || disk != uint64(spec.Count*wantDisk)<<20 {
				t.Fatalf("admission commitment ignored the shape: %d %d", memory, disk)
			}
		})
	}
}

func TestShapeCeilingsConfig(t *testing.T) {
	cfg, err := ConfigFromValues(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxCPU != runtime.NumCPU() || cfg.MaxMemory != "12GiB" || cfg.MaxDisk != "100GiB" {
		t.Fatalf("default ceilings: %d %s %s", cfg.MaxCPU, cfg.MaxMemory, cfg.MaxDisk)
	}
	cfg, err = ConfigFromValues(map[string]string{"E2E_VM_MAX_CPU": "6", "E2E_VM_MAX_MEMORY": "24GiB", "E2E_VM_MAX_DISK": "200GiB"})
	if err != nil || cfg.MaxCPU != 6 || cfg.MaxMemory != "24GiB" || cfg.MaxDisk != "200GiB" {
		t.Fatalf("configured ceilings: %+v, %v", cfg, err)
	}
	for name, value := range map[string]string{"E2E_VM_MAX_CPU": "0", "E2E_VM_MAX_MEMORY": "12G", "E2E_VM_MAX_DISK": "lots"} {
		if _, err := ConfigFromValues(map[string]string{name: value}); err == nil {
			t.Fatalf("invalid %s=%s accepted", name, value)
		}
	}
	// Status advertises the capability that gates the new request fields.
	var output bytes.Buffer
	store := LeaseStore{Path: filepath.Join(testkit.TempDir(t), "leases.json"), SlotCount: 1}
	if err := (Facade{Store: store, Output: &output}).Run("status"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), `"`+ShapeCapability+`"`) {
		t.Fatalf("status lacks %s: %s", ShapeCapability, output.String())
	}
}
