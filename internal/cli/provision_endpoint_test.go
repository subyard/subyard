package cli

import (
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/testkit"
)

func provisionEndpointFixture(t *testing.T) (*CLI, config.Loaded, string, *testkit.ScriptedAdapter) {
	t.Helper()
	cliFixture := newFixture(t)
	root, environment := cliFixture.Root, cliFixture.Environment
	writeProvisionProfile(t, root, "sample")
	yardFile := filepath.Join(root, "state", "yards", "vpn", "config.env")
	if err := os.MkdirAll(filepath.Dir(yardFile), 0o700); err != nil {
		t.Fatal(err)
	}
	writeCLIFile(t, yardFile, "YARD_KIND=vm\nENVIRONMENT_PROFILES=sample\nRESOURCE_RELAY_PORT=42000\n", 0o600)
	directory := filepath.Join(root, "config", "profiles", "sample", "resources")
	if err := os.MkdirAll(filepath.Join(directory, "relay"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeCLIFile(t, filepath.Join(directory, "relay.res"), `COMMAND=relay
HANDLER=resources/relay/handler.sh
TITLE="Sample relay"
PROXY="sample-relay RESOURCE_RELAY_IPV4 RESOURCE_RELAY_PORT RESOURCE_RELAY_INTERFACE udp:guest:41999 owner-metadata-v1 owner-ipv4-udp"
ACTION="up up public-ingress-change reversible"
ACTION="down down public-ingress-change reversible"
BRINGUP=up
SHUTDOWN=down
`, 0o600)
	writeCLIFile(t, filepath.Join(directory, "relay", "handler.sh"), "#!/bin/sh\nexit 70\n", 0o700)
	incus := lifecycleIncus()
	runner := &testkit.ScriptedAdapter{}
	program := cliFixture.New(Options{RepositoryRoot: root, Program: "yard", Environment: environment, Incus: incus, AdapterRunner: runner})
	loaded, err := program.loadContext("vpn")
	if err != nil {
		t.Fatal(err)
	}
	instance := incus.Instances["subyard/yard"]
	instance.Name, instance.Project, instance.Type, instance.Status = loaded.Context.YardInstanceName, loaded.Context.IncusProject, domain.YardVM, "Running"
	instance.Config["user.subyard.name"] = "vpn"
	instance.Config["user.subyard.desired_power"] = "running"
	incus.Instances[instance.Project+"/"+instance.Name] = instance
	program.provisionEndpointAddresses = func() ([]resource.OwnerIPv4, error) {
		return []resource.OwnerIPv4{{Interface: "eth0", Address: netip.MustParseAddr("8.8.8.8")}}, nil
	}
	return program, loaded, yardFile, runner
}

func TestProvisionEndpointRPCConsentAndStaleChecks(t *testing.T) {
	for _, scenario := range []string{"apply", "registered source", "decline", "provision failed", "address changed", "config changed", "ingress appeared", "unmigrated source appeared"} {
		t.Run(scenario, func(t *testing.T) {
			program, loaded, path, runner := provisionEndpointFixture(t)
			program.options.InitPlatform = convergedProvisionInit(t, program.options.RepositoryRoot)
			addresses, _ := program.provisionEndpointAddresses()
			program.provisionEndpointAddresses = func() ([]resource.OwnerIPv4, error) { return addresses, nil }
			before, _ := os.ReadFile(path)
			for range 4 {
				runner.Steps = append(runner.Steps, testkit.AdapterStep{Result: domain.AdapterResult{Schema: 1, OperationID: "endpoint", Status: "ok"}, Stderr: "converged\n"})
			}
			if scenario == "provision failed" {
				for index := range 3 {
					runner.Steps[index].Stderr = "changed\n"
				}
				runner.Steps[3].Result.Status = "error"
			}
			handler := &rpcHandler{cli: program, loaded: loaded, plans: make(map[string]*preparedCommand)}
			emit := func(string, any) (uint64, error) { return 1, nil }
			if _, err := handler.Handle(context.Background(), rpc.Call{ID: "plan", OperationID: "endpoint", Method: "operation.plan", Params: json.RawMessage(`{"command":"provision","arguments":["sample"]}`)}, emit); err != nil {
				t.Fatal(err)
			}
			observed, _ := os.ReadFile(path)
			if string(observed) != string(before) {
				t.Fatal("assessment wrote configuration")
			}
			for _, prepared := range handler.plans {
				if prepared.Plan.Assessment == nil || !prepared.Plan.Assessment.Changed || !strings.Contains(strings.Join(prepared.Plan.Assessment.Consequences, "\n"), "RESOURCE_RELAY_IPV4=8.8.8.8") {
					t.Fatalf("missing endpoint assessment: %+v", prepared.Plan.Assessment)
				}
			}
			switch scenario {
			case "decline":
				_, err := handler.Handle(context.Background(), rpc.Call{ID: "execute", OperationID: "endpoint", Method: "operation.execute", Params: json.RawMessage(`{"confirmed":false}`)}, emit)
				if err == nil {
					t.Fatal("unconfirmed endpoint plan executed")
				}
				got, _ := os.ReadFile(path)
				if string(got) != string(before) || len(runner.Requests) != 1 {
					t.Fatal("declined plan mutated configuration or provisioned")
				}
				return
			case "address changed":
				addresses = nil
			case "config changed":
				writeCLIFile(t, path, string(before)+"RESOURCE_RELAY_INTERFACE=eth1\n", 0o600)
			case "ingress appeared":
				incus := program.options.Incus.(*testkit.Incus)
				instance := incus.Instances[loaded.Context.IncusProject+"/"+loaded.Context.YardInstanceName]
				instance.Config["user.subyard.resource.sample-relay"] = "foreign"
			case "registered source":
				if err := configsync.RegisterSourceOrigin(loaded.Context.Paths.ConfigHome, testkit.TempDir(t), ""); err != nil {
					t.Fatal(err)
				}
			case "unmigrated source appeared":
				writeUnmigratedSettingsManifest(t, loaded.Context.Paths.ConfigHome)
			}
			expected, _ := os.ReadFile(path)
			_, err := handler.Handle(context.Background(), rpc.Call{ID: "execute", OperationID: "endpoint", Method: "operation.execute", Params: json.RawMessage(`{"confirmed":true}`)}, emit)
			if scenario == "apply" || scenario == "registered source" {
				if err != nil {
					t.Fatal(err)
				}
				fresh, err := program.loadContext("vpn")
				if err != nil {
					t.Fatal(err)
				}
				if fresh.Environment["RESOURCE_RELAY_IPV4"] != "8.8.8.8" || fresh.Environment["RESOURCE_RELAY_INTERFACE"] != "eth0" || fresh.Environment["RESOURCE_RELAY_PORT"] != "42000" {
					t.Fatal("endpoint configuration was not preserved/published")
				}
				plan, _, err := program.profileService().PrepareProvisionEndpoint(fresh, []string{"sample"}, func() ([]resource.OwnerIPv4, error) { t.Fatal("rediscovered explicit endpoint"); return nil, nil }, nil)
				if err != nil || plan != nil {
					t.Fatalf("repeat changed endpoint: %v", err)
				}
			} else {
				if err == nil {
					t.Fatal("stale endpoint plan applied")
				}
				got, _ := os.ReadFile(path)
				if string(got) != string(expected) {
					t.Fatal("stale plan changed configuration")
				}
			}
			for _, request := range runner.Requests {
				if request.Action != "profile-check" && !(scenario == "provision failed" && request.Action == "profile") {
					t.Fatalf("endpoint provisioning unexpectedly mutated guest: %+v", request)
				}
			}
		})
	}
}

func TestProvisionEndpointAmbiguousAndUnselectedRemainUnchanged(t *testing.T) {
	program, loaded, _, _ := provisionEndpointFixture(t)
	for _, profiles := range [][]string{{"sample"}, {"other"}} {
		plan, notes, err := program.profileService().PrepareProvisionEndpoint(loaded, profiles, func() ([]resource.OwnerIPv4, error) { return nil, nil }, nil)
		if err != nil || plan != nil {
			t.Fatalf("unexpected plan: %+v, %v", plan, err)
		}
		if (len(notes) == 1) != (profiles[0] == "sample") {
			t.Fatalf("notes=%v", notes)
		}
	}
}

func TestProvisionEndpointCreatesBoundedGitOnlyYardOverride(t *testing.T) {
	program, loaded, path, _ := provisionEndpointFixture(t)
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// The endpoint's owner-local port is intentionally outside Git settings.
	content = []byte(strings.ReplaceAll(string(content), "RESOURCE_RELAY_PORT=42000\n", ""))
	program.baseEnv["RESOURCE_RELAY_PORT"] = "42000"
	gitPath := filepath.Join(loaded.Context.Paths.ConfigHome, config.GitSettingsRelativePath, "yards/vpn/config.env")
	if err := os.MkdirAll(filepath.Dir(gitPath), 0o700); err != nil {
		t.Fatal(err)
	}
	writeCLIFile(t, gitPath, string(content), 0o600)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := configsync.RegisterSourceOrigin(loaded.Context.Paths.ConfigHome, testkit.TempDir(t), ""); err != nil {
		t.Fatal(err)
	}
	loaded, err = program.loadContext("vpn")
	if err != nil {
		t.Fatal(err)
	}
	plan, _, err := program.profileService().PrepareProvisionEndpoint(loaded, []string{"sample"}, program.provisionEndpointAddresses, nil)
	if err != nil || plan == nil {
		t.Fatalf("endpoint plan=%v, %v", plan, err)
	}
	if err := plan.Apply(context.Background(), program.profileService()); err != nil {
		t.Fatal(err)
	}
	local, err := os.ReadFile(path)
	if err != nil || string(local) != "RESOURCE_RELAY_INTERFACE='eth0'\nRESOURCE_RELAY_IPV4='8.8.8.8'\n" {
		t.Fatalf("local endpoint adopted unrelated settings: %q, %v", local, err)
	}
	cached, err := os.ReadFile(gitPath)
	if err != nil || string(cached) != string(content) {
		t.Fatalf("Git fallback changed: %q, %v", cached, err)
	}
}
