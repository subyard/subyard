package teardown

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/uninstall"
)

func TestFullTeardownOwnsLeftoverConfigurationRecords(t *testing.T) {
	const root = "/config-home"
	namespaces, scoped, err := fullRootNamespaces(root, uninstall.Installation{ConfigHome: root}, &Execution{}, nil)
	if err != nil || !scoped {
		t.Fatalf("namespaces scoped=%v err=%v", scoped, err)
	}
	legacy, _ := filepath.Rel(root, filepath.Dir(LegacyRecordPath(domain.Context{YardName: "default", Paths: domain.RuntimePaths{ConfigHome: root}})))
	for _, owned := range []string{"release-transition-replaced-journals", "activation-pending", legacy} {
		if !slices.Contains(namespaces, owned) {
			t.Fatalf("%s is not part of the removal: %v", owned, namespaces)
		}
	}
}

func TestFullTeardownRetiresOnlyOwnedIdentityAuthority(t *testing.T) {
	for _, scenario := range []string{"remove", "changed", "foreign-uuid", "foreign-scope", "unsafe-mode"} {
		t.Run(scenario, func(t *testing.T) {
			root := testkit.TempDir(t)
			uuid := "11111111-1111-1111-1111-111111111111"
			yard := uninstall.RecoveryYard{Context: domain.Context{YardName: "owned", IncusProject: "project", YardInstanceName: "instance"}, Snapshot: &uninstall.TeardownSnapshot{State: ports.ReconcileState{InstanceFound: true, Instance: ports.InstanceInfo{Config: map[string]string{"volatile.uuid": uuid}}}}}
			proof := map[string]any{"yard": map[string]any{"name": "owned", "project": "project", "instance": "instance", "uuid": uuid}}
			if scenario == "foreign-uuid" {
				proof["yard"].(map[string]any)["uuid"] = "22222222-2222-2222-2222-222222222222"
			}
			if scenario == "foreign-scope" {
				proof["yard"].(map[string]any)["project"] = "foreign"
			}
			body, _ := json.Marshal(proof)
			marker := config.DeveloperIdentityMarker{Schema: 1, Yard: "owned", Inputs: strings.Repeat("a", 64), Identity: appoperation.StateDigest(proof), Release: strings.Repeat("b", 64), Proof: string(body)}
			body, _ = json.Marshal(marker)
			path := config.DeveloperIdentityMarkerPath(root, "owned")
			mode := os.FileMode(0600)
			if scenario == "unsafe-mode" {
				mode = 0644
			}
			testkit.WriteFile(t, path, body, mode)
			if scenario == "unsafe-mode" {
				// Another hard link keeps the broader marker from being repaired.
				if err := os.Link(path, filepath.Join(root, "marker-alias")); err != nil {
					t.Fatal(err)
				}
			}
			hint := config.AppliedIdentityHint{Schema: 1, Yard: "owned", UUID: uuid, Source: strings.Repeat("a", 64), Release: strings.Repeat("b", 64), User: "developer", UID: 1001}
			if err := config.PublishAppliedIdentityHint(root, hint, config.PersistentFileSnapshot{}); err != nil {
				t.Fatal(err)
			}
			foreign := []string{filepath.Join(root, "foreign-data"), config.DeveloperIdentityMarkerPath(root, "foreign")}
			for _, sentinel := range foreign {
				testkit.WriteFile(t, sentinel, []byte("foreign retained bytes"), 0600)
			}
			execution := &Execution{RecoveryPlan: uninstall.RecoveryPlan{Yards: []uninstall.RecoveryYard{yard}}}
			namespaces, scoped, err := fullRootNamespaces(root, uninstall.Installation{ConfigHome: root}, execution, nil)
			if strings.HasPrefix(scenario, "foreign-") || scenario == "unsafe-mode" {
				if err == nil {
					t.Fatal("unsafe removal marker admitted")
				}
				return
			}
			if err != nil || !scoped {
				t.Fatal("owned removal assessment", err)
			}
			tree, err := uninstall.CaptureScoped(root, namespaces, nil)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "changed" {
				testkit.WriteFile(t, path, []byte("concurrent winner"), 0600)
				if err := tree.Remove(); err == nil {
					t.Fatal("changed removal authority accepted")
				}
				if got, err := os.ReadFile(path); err != nil || string(got) != "concurrent winner" {
					t.Fatal("changed marker removed", err)
				}
			} else {
				if err := tree.Remove(); err != nil {
					t.Fatal(err)
				}
				if err := tree.VerifyRemoved(); err != nil {
					t.Fatal(err)
				}
				for _, removed := range []string{path, config.AppliedIdentityHintPath(root, "owned")} {
					if _, err := os.Stat(removed); !errors.Is(err, os.ErrNotExist) {
						t.Fatal("owned identity state survived full removal", removed, err)
					}
				}
			}
			for _, sentinel := range foreign {
				if got, err := os.ReadFile(sentinel); err != nil || string(got) != "foreign retained bytes" {
					t.Fatal("foreign adjacent state changed", sentinel, err)
				}
			}
		})
	}
}

func TestTeardownLegacySourceInventoryRetainsExactShellPaths(t *testing.T) {
	for _, kind := range []string{"same", "different", "foreign-record"} {
		t.Run(kind, func(t *testing.T) {
			root := testkit.TempDir(t)
			data := filepath.Join(root, "data")
			configHome := filepath.Join(root, "config")
			runtime := filepath.Join(root, "custom-runtime")
			rc := filepath.Join(root, "profile")
			login := rc
			if kind == "different" {
				login = filepath.Join(root, "login")
			}
			values := map[string]string{"data-home": data, "config-home": configHome, "bin-dir": filepath.Join(root, "bin"), "runtime-launcher": filepath.Join(runtime, "current/bin/yard"), "rc.path": rc, "login-rc.path": login}
			if kind == "foreign-record" {
				values["config-home"] = filepath.Join(root, "another-installation")
			}
			directory := filepath.Join(data, "recovery/pre-go-source")
			if err := os.MkdirAll(directory, 0700); err != nil {
				t.Fatal(err)
			}
			for name, value := range values {
				testkit.WriteFile(t, filepath.Join(directory, name), []byte(value+"\n"), 0600)
			}
			service := &Service{RepositoryRoot: filepath.Join(root, "source")}
			saved, err := service.discoverLegacyInstallation(config.Loaded{Context: domain.Context{Paths: domain.RuntimePaths{DataHome: data, ConfigHome: configHome, OperatorHome: root}}})
			if kind == "foreign-record" {
				if err == nil {
					t.Fatal("foreign recorded configuration root adopted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			expected := []string{rc}
			if kind == "different" {
				expected = append(expected, login)
			}
			if saved.RuntimeRoot != runtime || appoperation.StateDigest(saved.ShellFiles) != appoperation.StateDigest(expected) {
				t.Fatal("legacy source inventory changed exact paths", saved.RuntimeRoot, saved.ShellFiles)
			}
		})
	}
}
