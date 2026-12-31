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
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Subyard/Subyard/internal/guestconfig"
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
	hung          atomic.Int32
	tokens        map[string]string
}

func (guests *appliedGuests) Exec(ctx context.Context, project, instance string, request ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
	if instance == guests.hanging {
		guests.hung.Add(1)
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

// stoppingIncus answers that one instance runs only the first time.
type stoppingIncus struct {
	*testkit.Incus
	stopping string
	seen     atomic.Bool
}

func (incus *stoppingIncus) Instance(ctx context.Context, project, name string) (ports.InstanceInfo, error) {
	instance, err := incus.Incus.Instance(ctx, project, name)
	if name == incus.stopping && incus.seen.Swap(true) {
		instance.Status = "Stopped"
	}
	return instance, err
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
	fixture := newFixture(t, withCheckoutConfig(), withYards("away", "bare", "build", "files", "foreign", "gone", "halting", "mute", "odd", "partial", "slow", "work"))
	fixture.Write(filepath.Join(fixture.ConfigHome, "config.env"), "CODING_TOOL_INTEGRATIONS=\nENVIRONMENT_PROFILES=\nDEV_SUDO=prompt\n", 0o600)
	yard := func(name, content string) {
		fixture.Write(filepath.Join(fixture.ConfigHome, "yards", name, "config.env"), content, 0o600)
	}
	for index, name := range []string{"bare", "build", "foreign", "gone", "halting", "mute", "partial", "slow"} {
		yard(name, fmt.Sprintf("SSH_PORT=%d\n", 2310+index))
	}
	yard("away", "ACCESS_KIND=remote\nOWNER_ENDPOINT=other.example\nOWNER_YARD_NAME=default\n")
	yard("odd", "SSH_PORT=not-a-port\n")
	yard("files", "SSH_PORT=2321\nCODING_TOOL_INTEGRATIONS=codex opencode\n")
	yard("work", "SSH_PORT=2320\nDEV_SUDO=no\nSESSION_MEMORY_PERCENT=60\n")

	incus := &stoppingIncus{Incus: &testkit.Incus{Instances: map[string]ports.InstanceInfo{}}}
	guests := &appliedGuests{installedSettingsExecutor: installedSettingsExecutor{byInstance: map[string]installedSettingsExecutor{}}}
	program := fixture.New(Options{Incus: incus, Executor: guests, Stdout: io.Discard, Stderr: io.Discard})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	handler := &rpcHandler{cli: program, loaded: loaded}
	key := strings.Repeat("a", 64)
	secret, _ := hex.DecodeString(key)
	for _, name := range []string{"default", "bare", "build", "files", "foreign", "halting", "mute", "partial", "slow", "work"} {
		target, err := program.loadInventoryLoaded(name, loaded)
		if err != nil {
			t.Fatal(err)
		}
		instance := ports.InstanceInfo{Name: target.Context.YardInstanceName, Project: target.Context.IncusProject, Status: "Running", Config: map[string]string{}}
		guest := installedSettingsExecutor{selected: target.Integrations.Effective, settings: target.Catalog.IntegrationInitSettings(target.Environment),
			diagnostics: &ports.IntegrationDiagnosticEvidence{Key: key, Digests: target.Catalog.IntegrationDiagnosticDigests(target.Environment, secret, nil)}}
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
			guests.tokens = map[string]string{"/home/dev/.codex/rules/repo.rules": guestconfig.PayloadToken(rules),
				"/home/dev/.config/opencode/opencode.jsonc": guestconfig.PayloadToken([]byte("older"))}
		case "foreign":
			instance.Config["user.subyard.name"] = "other"
		case "default":
			instance.Config["user.subyard.preview_sha256"] = "installed"
			guest.guest = map[string]string{"WEB_PREVIEW_HOST_PORT": target.Environment["WEB_PREVIEW_HOST_PORT"], "SESSION_MEMORY_PERCENT": "", "SESSION_SWAP_PERCENT": ""}
		case "halting":
			incus.stopping = instance.Name
		case "partial":
			delete(guest.settings, "CCUSAGE_VERSION") // as a snapshot from before the setting
			guest.diagnostics = nil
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
			instance.Config["user.subyard.preview_sha256"] = "installed"
			guest.guest = map[string]string{"SESSION_MEMORY_PERCENT": "50", "SESSION_SWAP_PERCENT": ""}
		}
		incus.Instances[instance.Project+"/"+instance.Name] = instance
		guests.byInstance[instance.Name] = guest
	}

	var result ownerapi.SettingsApplied
	synctest.Test(t, func(t *testing.T) {
		guests.release = make(chan struct{})
		query := func() ownerapi.SettingsApplied {
			result, fault := handleSettings[ownerapi.SettingsApplied](t, handler, rpc.MethodSettingsApplied, `{}`)
			if fault != nil {
				t.Error(fault)
			}
			return result
		}
		first := make(chan ownerapi.SettingsApplied)
		go func() { first <- query() }()
		synctest.Wait()
		// A query that waits for the first one ends with its own deadline.
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if _, err := handler.Handle(ctx, rpc.Call{Method: rpc.MethodSettingsApplied}, nil); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != time.Second {
			t.Errorf("waiting query: %v after %s", err, time.Since(start))
		}
		result = <-first
		// The hanging read is not repeated, and the yard is read again after it.
		start = time.Now()
		slow := func(result ownerapi.SettingsApplied) string {
			return result.Yards[slices.IndexFunc(result.Yards, func(row ownerapi.AppliedYard) bool { return row.Yard == "slow" })].Reason
		}
		if reason := slow(query()); reason != ownerapi.AppliedTimedOut || guests.hung.Load() != 1 || time.Since(start) != 0 {
			t.Errorf("repeated query: %s, %d reads, %s", reason, guests.hung.Load(), time.Since(start))
		}
		close(guests.release)
		synctest.Wait()
		if reason := slow(query()); reason != ownerapi.AppliedReadFailed {
			t.Errorf("after the hanging read: %s", reason)
		}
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
		"gone": "missing", "halting": "stopped", "partial": "compared no-baseline", "odd": "unreadable configuration-invalid", "slow": "unreadable timed-out", "work": "compared"}; !reflect.DeepEqual(states, want) || !result.InventoryValid {
		t.Fatalf("states=%v inventoryValid=%t", states, result.InventoryValid)
	}
	if slices.Contains(result.Tracked, "SSH_PORT") {
		t.Errorf("SSH_PORT is not part of the comparison: %v", result.Tracked)
	}
	unselected := []string{"AGENT_claude_CONFIG", "AGENT_claude_PROVISION", "AGENT_codex_CONFIG", "AGENT_codex_PROVISION",
		"AGENT_codex_RULES", "AGENT_opencode_CONFIG", "AGENT_opencode_PROVISION", "AGENT_pi_CONFIG"}
	if row := rows["default"]; len(row.Differences) != 0 || !slices.Equal(row.Unknown, unselected) {
		t.Errorf("default=%+v", row)
	}
	// Neither a value filled from the desired settings nor a file's path is evidence.
	if row := rows["partial"]; len(row.Differences) != 0 || !slices.Contains(row.Unknown, "CCUSAGE_VERSION") || !slices.Contains(row.Unknown, "CCUSAGE_PROVISION") || slices.Contains(row.Unknown, "HOST_LINKS") {
		t.Errorf("partial=%+v", row)
	}
	if row := rows["bare"]; len(row.Differences) != 0 || !slices.Contains(row.Unknown, "HOST_LINKS") {
		t.Errorf("bare=%+v", row)
	}
	// Unread and unrecorded content stays unknown beside what was compared.
	if row := rows["files"]; !reflect.DeepEqual(row.Differences, []ownerapi.AppliedDifference{{Name: "AGENT_opencode_CONFIG"}}) ||
		slices.Contains(row.Unknown, "AGENT_codex_RULES") || slices.Contains(row.Unknown, "AGENT_codex_PROVISION") || !slices.Contains(row.Unknown, "AGENT_codex_CONFIG") {
		t.Errorf("files=%+v", row)
	}
	before, after, share, wanted := "prompt", "no", "50", "60"
	if want := []ownerapi.AppliedDifference{{Name: "DEV_SUDO", ValueAvailable: true, Installed: &before, Desired: &after}, {Name: "HOST_LINKS"},
		{Name: "SESSION_MEMORY_PERCENT", ValueAvailable: true, Installed: &share, Desired: &wanted}}; !reflect.DeepEqual(rows["work"].Differences, want) {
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
