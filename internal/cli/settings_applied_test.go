package cli

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/Subyard/Subyard/internal/adapters/configmaterial"
	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/ownerapi"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/testkit"
)

// appliedGuests answers the installed-state reads of each instance. The guest
// of hanging answers nothing until released, whatever its caller's deadline;
// that of mute fails at once.
// Raw config files hold the content of tokens.
type appliedGuests struct {
	installedSettingsExecutor
	hanging, mute string
	release       chan struct{}
	tokens        map[string]string
}

func (guests *appliedGuests) Exec(ctx context.Context, project, instance string, request ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
	if instance == guests.hanging {
		<-guests.release
		return ports.InstanceExecResult{}, errors.New("released")
	}
	if instance == guests.mute {
		return ports.InstanceExecResult{}, errors.New("the guest agent does not answer")
	}
	if payload, ok := testkit.GuestTokenObservation(request.Command, func(destination string) string { return guests.tokens[destination] }); ok {
		return ports.InstanceExecResult{Stdout: payload}, nil
	}
	return guests.installedSettingsExecutor.Exec(ctx, project, instance, request)
}

func handleSettings[Result any](t *testing.T, handler *rpcHandler, method, params string) (Result, *rpc.Error) {
	t.Helper()
	value, err := handler.Handle(context.Background(), rpc.Call{Method: method, Params: json.RawMessage(params)}, nil)
	result, _ := value.(Result)
	var fault *rpc.Error
	if err != nil && !errors.As(err, &fault) {
		t.Fatal(err)
	}
	return result, fault
}

func TestSettingsAppliedComparesEveryLocalYardIndependently(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig(), withYards("away", "bare", "build", "files", "foreign", "gone", "mute", "odd", "slow", "work"))
	fixture.Write(filepath.Join(fixture.ConfigHome, "config.env"), "CODING_TOOL_INTEGRATIONS=\nENVIRONMENT_PROFILES=\nDEV_SUDO=prompt\n", 0o600)
	yard := func(name, content string) {
		fixture.Write(filepath.Join(fixture.ConfigHome, "yards", name, "config.env"), content, 0o600)
	}
	for index, name := range []string{"bare", "build", "foreign", "gone", "mute", "slow"} {
		yard(name, fmt.Sprintf("SSH_PORT=%d\n", 2310+index))
	}
	yard("away", "ACCESS_KIND=remote\nOWNER_ENDPOINT=other.example\nOWNER_YARD_NAME=default\n")
	yard("odd", "SSH_PORT=not-a-port\n")
	yard("files", "SSH_PORT=2321\nCODING_TOOL_INTEGRATIONS=codex opencode\n")
	yard("work", "SSH_PORT=2320\nDEV_SUDO=no\n")

	incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{}}
	guests := &appliedGuests{installedSettingsExecutor: installedSettingsExecutor{byInstance: map[string]installedSettingsExecutor{}}}
	program := fixture.New(Options{Incus: incus, Executor: guests, Stdout: io.Discard, Stderr: io.Discard})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	handler := &rpcHandler{cli: program, loaded: loaded}
	key := strings.Repeat("a", 64)
	secret, _ := hex.DecodeString(key)
	for _, name := range []string{"default", "bare", "build", "files", "foreign", "mute", "slow", "work"} {
		target, err := program.loadInventoryLoaded(name, loaded)
		if err != nil {
			t.Fatal(err)
		}
		instance := ports.InstanceInfo{Name: target.Context.YardInstanceName, Project: target.Context.IncusProject, Status: "Running", Config: map[string]string{}}
		guest := installedSettingsExecutor{selected: target.Integrations.Effective, settings: target.Catalog.IntegrationInitSettings(target.Environment),
			diagnostics: &reconcileruntime.IntegrationDiagnosticEvidence{Key: key, Digests: target.Catalog.IntegrationDiagnosticDigests(target.Environment, secret, nil)}}
		switch name {
		case "bare":
			guest.settings, guest.diagnostics = nil, nil
		case "build":
			instance.Status = "Stopped"
		case "files":
			rules, err := os.ReadFile(target.Environment["AGENT_codex_RULES"])
			if err != nil {
				t.Fatal(err)
			}
			guests.tokens = map[string]string{"/home/dev/.codex/rules/repo.rules": configmaterial.PayloadToken(rules),
				"/home/dev/.config/opencode/opencode.jsonc": configmaterial.PayloadToken([]byte("older"))}
		case "foreign":
			instance.Config["user.subyard.name"] = "other"
		case "mute":
			guests.mute = instance.Name
		case "slow":
			guests.hanging = instance.Name
		case "work":
			delete(guest.settings, "DEV_SUDO") // as a snapshot records prompt
			var links strings.Builder
			for index := range 400 {
				fmt.Fprintf(&links, ".link-%d:/mnt/host/link-%d\n", index, index)
			}
			guest.settings["HOST_LINKS"] = links.String()
		}
		incus.Instances[instance.Project+"/"+instance.Name] = instance
		guests.byInstance[instance.Name] = guest
	}

	var result ownerapi.SettingsApplied
	synctest.Test(t, func(t *testing.T) {
		guests.release = make(chan struct{})
		var fault *rpc.Error
		result, fault = handleSettings[ownerapi.SettingsApplied](t, handler, rpc.MethodSettingsApplied, `{}`)
		if fault != nil {
			t.Fatal(fault)
		}
		close(guests.release)
	})
	requireRPCSchema(t, "settings-applied.schema.json", result)
	states := map[string]string{}
	rows := map[string]ownerapi.AppliedYard{}
	for _, row := range result.Yards {
		rows[row.Yard] = row
		states[row.Yard] = strings.TrimSuffix(row.State+" "+row.Reason, " ")
		if row.State != ownerapi.AppliedCompared && (len(row.Differences) != 0 || !slices.Equal(row.Unknown, result.Tracked)) {
			t.Errorf("%s was not compared and must leave every tracked setting unknown: %+v", row.Yard, row)
		}
	}
	if want := map[string]string{"default": "compared", "bare": "compared no-baseline", "build": "stopped", "files": "compared", "mute": "unreadable read-failed", "foreign": "unreadable foreign-instance",
		"gone": "missing", "odd": "unreadable configuration-invalid", "slow": "unreadable timed-out", "work": "compared"}; !reflect.DeepEqual(states, want) || !result.InventoryValid {
		t.Fatalf("states=%v inventoryValid=%t", states, result.InventoryValid)
	}
	if slices.Contains(result.Tracked, "SSH_PORT") {
		t.Errorf("SSH_PORT is not part of the comparison: %v", result.Tracked)
	}
	if row := rows["default"]; len(row.Differences) != 0 || slices.Contains(row.Unknown, "DEV_SUDO") || !slices.Contains(row.Unknown, "WEB_PREVIEW_HOST_PORT") {
		t.Errorf("default=%+v", row)
	}
	if row := rows["bare"]; len(row.Differences) != 0 || !slices.Contains(row.Unknown, "HOST_LINKS") {
		t.Errorf("bare=%+v", row)
	}
	// Unread and unrecorded content stays unknown beside what was compared.
	if row := rows["files"]; !reflect.DeepEqual(row.Differences, []ownerapi.AppliedDifference{{Name: "AGENT_opencode_CONFIG"}}) ||
		slices.Contains(row.Unknown, "AGENT_codex_RULES") || slices.Contains(row.Unknown, "AGENT_codex_PROVISION") || !slices.Contains(row.Unknown, "AGENT_codex_CONFIG") {
		t.Errorf("files=%+v", row)
	}
	before, after := "prompt", "no"
	if want := []ownerapi.AppliedDifference{{Name: "DEV_SUDO", ValueAvailable: true, Installed: &before, Desired: &after}, {Name: "HOST_LINKS"}}; !reflect.DeepEqual(rows["work"].Differences, want) {
		payload, _ := json.Marshal(rows["work"])
		t.Errorf("work=%.2000s", payload)
	}
}

func TestSettingsAppliedAnswersWithoutASessionConfiguration(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig(), withYards("default"))
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards/default/config.env"), "SSH_PORT=not-a-port\n", 0o600)
	capabilities, results := rpcSessionResults(t, fixture, map[string]string{rpc.MethodSettingsApplied: "settings-applied.schema.json"})
	if slices.Contains(capabilities, rpc.CapabilitySettingsListYardV1) {
		t.Fatalf("a session without settings.list offers its parameter: %v", capabilities)
	}
	var result ownerapi.SettingsApplied
	if err := json.Unmarshal(results[rpc.MethodSettingsApplied], &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Yards) != 1 || result.Yards[0].Reason != ownerapi.AppliedConfigurationInvalid || !slices.Contains(result.Yards[0].Unknown, "DEV_SUDO") {
		t.Fatalf("result=%+v", result)
	}
}

func TestSettingsListAnswersForAnotherLocalYard(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig(), withYards("away", "odd", "work"))
	for name, content := range map[string]string{
		"away": "ACCESS_KIND=remote\nOWNER_ENDPOINT=other.example\nOWNER_YARD_NAME=default\n", "odd": "SSH_PORT=not-a-port\n", "work": "SSH_PORT=2301\n",
	} {
		fixture.Write(filepath.Join(fixture.ConfigHome, "yards", name, "config.env"), content, 0o600)
	}
	program := fixture.New(Options{Stdout: io.Discard, Stderr: io.Discard})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	handler := &rpcHandler{cli: program, loaded: loaded}
	for params, want := range map[string][2]string{`{}`: {"default", "2222"}, `{"yard":"default"}`: {"default", "2222"}, `{"yard":"work"}`: {"work", "2301"}} {
		result, fault := handleSettings[ownerapi.SettingsList](t, handler, rpc.MethodSettingsList, params)
		if fault != nil || result.YardName != want[0] {
			t.Fatalf("%s: yard=%s fault=%v", params, result.YardName, fault)
		}
		index := slices.IndexFunc(result.Settings, func(setting ownerapi.Setting) bool { return setting.Name == "SSH_PORT" })
		if index < 0 || *result.Settings[index].Value != want[1] {
			t.Fatalf("%s: SSH_PORT is not %s", params, want[1])
		}
	}
	for params, want := range map[string]rpc.ErrorCode{`{"yard":"away"}`: rpc.CodeRemoteOwnerRequired, `{"yard":"odd"}`: rpc.CodeOwnerConfigurationInvalid,
		`{"yard":"nowhere"}`: rpc.CodeInvalidParams, `{"yard":"../work"}`: rpc.CodeInvalidParams, `{"yard":""}`: rpc.CodeInvalidParams} {
		if _, fault := handleSettings[ownerapi.SettingsList](t, handler, rpc.MethodSettingsList, params); fault == nil || fault.Code != want {
			t.Errorf("%s: fault=%v, want %s", params, fault, want)
		}
	}
}
