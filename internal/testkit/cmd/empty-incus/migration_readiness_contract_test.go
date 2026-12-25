package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/adapters/incusclient"
	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/migration"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestHistoryReadinessContract(t *testing.T) {
	root := testkit.TempDir(t)
	files := map[string][]byte{"config/skills/core/sample/SKILL.md": []byte("generic core skill\n")}
	for _, name := range []string{"scripts/refresh-agent-skills.sh", "config/skills/package.py", "config/skills/refresh.sh", "config/skills/deliver.py", "config/skills/probe.py"} {
		payload, err := os.ReadFile(filepath.Join("../../../..", name))
		if err != nil {
			t.Fatal(err)
		}
		files[name] = payload
	}
	expected := &historySkills{Files: map[string]string{}, User: "dev", Profiles: "", Coding: true}
	for name, payload := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, path, payload, 0o600)
		expected.Files[name] = fmt.Sprintf("%x", sha256.Sum256(payload))
	}
	expected.ProgramSHA256 = expected.Files["config/skills/probe.py"]
	control := filepath.Join(root, "control")
	value := historyControl{guestContract: guestContract{Skills: expected}, Source: filepath.Join(root, "source"), Guest: filepath.Join(root, "guest"), Destination: "/home/dev/.subyard-fixture/config.txt"}
	testkit.WriteFile(t, value.Source, []byte("desired\n"), 0o600)
	testkit.WriteFile(t, value.Guest, []byte("prior\n"), 0o600)
	server, err := testkit.NewIncusServer(testkit.SocketDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	server.SetExtensions("projects", "instances", "instance_all_projects", "storage", "network", "container_exec_user_group_cwd")
	server.SetInventory(map[string]map[string]any{"subyard": {"name": "subyard", "config": map[string]string{}}}, map[string]map[string]any{"subyard/yard": {"name": "yard", "status": "Running", "type": "container", "config": map[string]string{}, "devices": map[string]any{}}})
	respond := historyResponder(value, control)
	server.SetExecResponder(respond)
	client := incusclient.New(server.SocketPath)
	runtime := reconcileruntime.Runtime{RepositoryRoot: root, Incus: client, Executor: client, Integrations: []profile.IntegrationDefinition{}, Yard: domain.Context{IncusProject: "subyard", YardInstanceName: "yard", DevUser: "dev", DevUID: 1000}, Environment: []string{"ENVIRONMENT_PROFILES=", "ALLOWS_CODING_TOOLS=true", "CODING_TOOL_INTEGRATIONS="}}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for range 2 {
		ready, err := runtime.ConfigsConverged(ctx)
		if err != nil || !ready {
			t.Fatalf("readiness=%v err=%v", ready, err)
		}
	}
	calls := server.ExecCalls()
	if len(calls) != 2 {
		t.Fatalf("skills branch was not actually probed twice: %d calls", len(calls))
	}
	if len(calls[0].Command) != 4 || calls[0].Command[3] != string(files["config/skills/probe.py"]) {
		t.Fatal("actual producer omitted captured probe")
	}
	for _, suffix := range []string{".unexpected", ".effects.jsonl", ".failed", ".drift"} {
		if _, err := os.Stat(control + suffix); !os.IsNotExist(err) {
			t.Fatalf("readiness created %s: %v", suffix, err)
		}
	}
	// The same public readiness boundary must observe real config drift and
	// reach the skills probe only after the allowed fixture repair.
	runtime.Integrations = []profile.IntegrationDefinition{{SchemaVersion: 2, Name: "fixture", Artifacts: []profile.IntegrationArtifact{{ID: "config", Kind: "config", Source: "config.txt", Destination: ".subyard-fixture/config.txt", Format: "raw"}}}}
	packagePath := filepath.Join(root, "config/agents/fixture")
	if err := os.MkdirAll(packagePath, 0o700); err != nil {
		t.Fatal(err)
	}
	declaration, err := json.Marshal(runtime.Integrations[0])
	if err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(packagePath, "integration.json"), declaration, 0o600)
	testkit.WriteFile(t, filepath.Join(packagePath, "config.txt"), []byte("shipped\n"), 0o600)
	runtime.Integrations, err = profile.LoadIntegrations(root)
	if err != nil {
		t.Fatal(err)
	}
	runtime.Environment = []string{"ENVIRONMENT_PROFILES=", "ALLOWS_CODING_TOOLS=true", "CODING_TOOL_INTEGRATIONS=fixture", "AGENT_fixture_CONFIG=" + value.Source}
	for _, payload := range []string{"prior\n", "desired\n", "changed source\n"} {
		if payload == "changed source\n" {
			testkit.WriteFile(t, value.Source, []byte(payload), 0o600)
		} else {
			testkit.WriteFile(t, value.Guest, []byte(payload), 0o600)
		}
		ready, err := runtime.ConfigsConverged(ctx)
		if err != nil || ready != (payload == "desired\n") {
			t.Fatalf("config %q readiness=%v err=%v", payload, ready, err)
		}
	}
	guest, _ := os.ReadFile(value.Guest)
	if string(guest) != "desired\n" {
		t.Fatal("readiness mutated guest")
	}
	if len(server.ExecCalls()) != 6 {
		t.Fatalf("config readiness did not reach the skills probe after repair: %d calls", len(server.ExecCalls()))
	}
	for _, suffix := range []string{".unexpected", ".effects.jsonl", ".failed", ".drift"} {
		if _, err := os.Stat(control + suffix); !os.IsNotExist(err) {
			t.Fatalf("config readiness created %s: %v", suffix, err)
		}
	}
	// Mutants exercise the strict consumer independently of the real emitter.
	for _, mutation := range []string{"bytes", "missing", "extra", "settings", "program"} {
		t.Run(mutation, func(t *testing.T) {
			call := calls[0]
			call.Command = append([]string(nil), call.Command...)
			var input map[string]any
			if err := json.Unmarshal(call.Stdin, &input); err != nil {
				t.Fatal(err)
			}
			sources := input["files"].(map[string]any)
			switch mutation {
			case "bytes":
				sources["config/skills/deliver.py"] = "Zm9yZWlnbg=="
			case "missing":
				delete(sources, "config/skills/package.py")
			case "extra":
				sources["foreign"] = ""
			case "settings":
				input["profiles"] = "foreign"
			case "program":
				call.Command[3] += "\n# foreign"
			}
			call.Stdin, _ = json.Marshal(input)
			step := respond(call)
			code := step.ExitCode
			if step.AfterInput != nil {
				code = step.AfterInput(call)
			}
			if code != 99 {
				t.Fatalf("mutant accepted: %d", code)
			}
		})
	}
	guest, _ = os.ReadFile(value.Guest)
	if !bytes.Equal(guest, []byte("desired\n")) {
		t.Fatal("negative probes changed guest")
	}
}

func TestDiskTmpCheckFixtureRejectsOtherCommandsAndSources(t *testing.T) {
	payload := []byte("fixture policy source\n")
	respond := directOwnedResponder(fmt.Sprintf("%x", sha256.Sum256(payload)), guestContract{})
	call := testkit.IncusServerExecCall{Project: "subyard", Name: "yard", Command: []string{"sh", "-s", "--", "check"}, Stdin: payload}
	if step := respond(call); step.AfterInput == nil || step.AfterInput(call) != 0 {
		t.Fatal("exact read-only policy check refused")
	}
	for _, change := range []string{"project", "instance", "apply", "source", "empty-source"} {
		changed := call
		switch change {
		case "project":
			changed.Project = "foreign"
		case "instance":
			changed.Name = "foreign"
		case "apply":
			changed.Command = []string{"sh", "-s", "--", "apply"}
		case "source":
			changed.Stdin = []byte("other policy")
		case "empty-source":
			changed.Stdin = nil
		}
		step := respond(changed)
		if step.ExitCode != 99 && (step.AfterInput == nil || step.AfterInput(changed) != 99) {
			t.Fatalf("unapproved %s observation accepted", change)
		}
	}
}

func TestDirectOwnedObservationRequiresExactReadOnlyEmptyScope(t *testing.T) {
	reader := reconcileruntime.IntegrationInventoryReader()
	var err error
	respond := directOwnedResponder("unused-policy-digest", guestContract{})
	for _, change := range []string{"none", "observe-applied", "apply", "program", "developer", "foreign-path", "selected-integration"} {
		call := testkit.IncusServerExecCall{Project: "subyard", Name: "yard", Command: []string{"python3", "-B", "-c", reader, "observe"}}
		entries := []map[string]string{{"id": "_projects", "kind": "file", "path": "/usr/local/libexec/subyard/projects-changed"}, {"id": "_projects", "kind": "file", "path": "/etc/subyard/agent-project-hooks"}}
		developer := "dev"
		switch change {
		case "observe-applied", "apply":
			call.Command[4] = change
		case "program":
			call.Command[3] += "\n"
		case "developer":
			developer = "foreign"
		case "foreign-path":
			entries[0]["path"] = "/foreign"
		case "selected-integration":
			entries[0]["id"] = "foreign"
		}
		call.Stdin, err = json.Marshal(map[string]any{"home": "/home/dev", "developer": developer, "uid": 1000, "entries": entries})
		if err != nil {
			t.Fatal(err)
		}
		step := respond(call)
		code := step.ExitCode
		if step.AfterInput != nil {
			code = step.AfterInput(call)
		}
		if (code == 0) != (change == "none" || change == "observe-applied") {
			t.Fatalf("%s: exit %d", change, code)
		}
	}
}

func TestHistoryDiskTmpCompletionAndPolicyCheckContract(t *testing.T) {
	root := testkit.TempDir(t)
	payload, err := os.ReadFile("../../../../scripts/guest-disk-tmp.sh")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "scripts"), 0700); err != nil {
		t.Fatal(err)
	}
	policy := filepath.Join(root, "scripts/guest-disk-tmp.sh")
	testkit.WriteFile(t, policy, payload, 0600)
	var control historyControl
	declaration, _ := json.Marshal(map[string]string{"diskTmpCheckSHA256": fmt.Sprintf("%x", sha256.Sum256(payload))})
	if err := json.Unmarshal(declaration, &control); err != nil {
		t.Fatal(err)
	}
	server, err := testkit.NewIncusServer(testkit.SocketDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	server.SetExtensions("projects", "instances", "instance_all_projects", "storage", "network", "container_exec_user_group_cwd")
	config := map[string]string{"user.subyard.disk_tmp": "v1", "user.subyard.desired_power": "running"}
	server.SetInventory(map[string]map[string]any{"subyard": {"name": "subyard", "config": map[string]string{}}}, map[string]map[string]any{"subyard/yard": {"name": "yard", "status": "Running", "type": "container", "config": config, "expanded_config": config, "devices": map[string]any{}, "expanded_devices": map[string]any{}}})
	server.SetExecResponder(historyResponder(control, filepath.Join(root, "control")))
	client := incusclient.New(server.SocketPath)
	runtime := reconcileruntime.Runtime{RepositoryRoot: root, Incus: client, Executor: client, Yard: domain.Context{IncusProject: "subyard", YardInstanceName: "yard"}}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	// Completed migration work trusts the marker and never enters the guest.
	if err := migration.CompleteRegisteredDiskTmp(ctx, runtime, func(context.Context, string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if len(server.ExecCalls()) != 0 || len(server.PowerCalls()) != 0 {
		t.Fatal("completed migration invoked guest execution or lifecycle")
	}
	result, err := client.Exec(ctx, "subyard", "yard", ports.InstanceExecRequest{Command: []string{"sh", "-s", "--", "check"}, Stdin: payload})
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("exact read-only policy check refused: %#v %v", result, err)
	}
	for _, action := range []string{"apply", "assess", "wait-boot"} {
		result, err := client.Exec(ctx, "subyard", "yard", ports.InstanceExecRequest{Command: []string{"sh", "-s", "--", action}, Stdin: payload})
		if err == nil || result.ExitCode == 0 {
			t.Fatalf("unmodelled %s accepted: %#v %v", action, result, err)
		}
	}
	changed := append(append([]byte(nil), payload...), []byte("\n# changed source\n")...)
	testkit.WriteFile(t, policy, changed, 0600)
	// Post-apply provision verification sends the actual policy source and
	// names the refused check among the other unmet provision conditions.
	ready, err := runtime.VerifyStageWithDiagnostic(ctx, ports.ReconcileStageProvision)
	if ready || err == nil || !strings.Contains(err.Error(), "guest /tmp: guest exit 99 without a recognized reason") {
		t.Fatalf("altered policy accepted: %v", err)
	}
	calls := server.ExecCalls()
	if last := calls[len(calls)-1]; !slices.Equal(last.Command, []string{"sh", "-s", "--", "check"}) || !bytes.Equal(last.Stdin, changed) {
		t.Fatalf("verification did not check the actual policy source: %#v", last.Command)
	}
	if err := migration.CompleteRegisteredDiskTmp(ctx, runtime, func(context.Context, string) error { return nil }); err != nil {
		t.Fatalf("source change replayed completed migration: %v", err)
	}
	if len(server.ExecCalls()) != len(calls) || len(server.PowerCalls()) != 0 {
		t.Fatalf("policy probes/lifecycle calls: exec=%d power=%d", len(server.ExecCalls()), len(server.PowerCalls()))
	}
}

func TestDirectOwnedGuestModelsPersistAndSettingsBaseline(t *testing.T) {
	root := testkit.TempDir(t)
	control := filepath.Join(root, "control")
	persist := persistContract{PersistSHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("persist reader"))),
		PersistMappings: []reconcileruntime.PersistMapping{{Integration: "sample", Source: "/home/dev/.sample/sessions", Target: "/mnt/host/agent-sessions/sample/sessions"}}}
	respond := directOwnedResponder("unused-policy-digest", guestContract{persistContract: persist}, control)
	run := func(command []string, payload any) (testkit.IncusServerExecStep, int) {
		stdin, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		call := testkit.IncusServerExecCall{Project: "subyard", Name: "yard", Command: command, Stdin: stdin}
		step := respond(call)
		code := step.ExitCode
		if step.AfterInput != nil {
			code = step.AfterInput(call)
		}
		return step, code
	}
	observe := map[string]any{"yard": "default", "uid": 1000, "developer": "dev", "start": false,
		"mappings": []map[string]any{{"integration": "sample", "source": "/home/dev/.sample/sessions", "target": "/mnt/host/agent-sessions/sample/sessions", "selected": false}}}
	if _, code := run([]string{"python3", "-B", "-c", "persist reader", "observe"}, observe); code != 0 {
		t.Fatalf("exact persist observation refused: %d", code)
	}
	if _, code := run([]string{"python3", "-B", "-c", "persist reader", "apply"}, observe); code != 99 {
		t.Fatalf("persist apply accepted: %d", code)
	}
	if _, code := run([]string{"test", "!", "-e", "/var/lib/subyard/integrations/inventory.json"}, nil); code != 1 {
		t.Fatalf("owned inventory reported absent: %d", code)
	}
	reader := reconcileruntime.IntegrationInventoryReader()
	read := map[string]any{"home": "/home/dev", "uid": 1000, "developer": "dev", "entries": nil, "expected": "", "legacy": []string{}, "adopt": false, "persist": nil, "retain_pending_intent": true}
	step, code := run([]string{"python3", "-B", "-c", reader, "settings"}, read)
	if code != 0 || !bytes.Contains(step.Stdout, []byte(`"applied_settings":null`)) {
		t.Fatalf("initial settings read: %d %s", code, step.Stdout)
	}
	entries := []map[string]string{{"id": "_projects", "kind": "file", "path": "/usr/local/libexec/subyard/projects-changed"}, {"id": "_projects", "kind": "file", "path": "/etc/subyard/agent-project-hooks"}}
	capture := map[string]any{"home": "/home/dev", "uid": 1000, "developer": "dev", "entries": entries, "legacy": []string{}, "adopt": false, "expected": strings.Repeat("a", 64),
		"persist": map[string]string{}, "applied_settings": map[string]string{}, "diagnostics": map[string]any{"key": strings.Repeat("a", 64), "digests": map[string]string{}}}
	for _, change := range []string{"entries", "expected", "files", "unknown"} {
		changed := maps.Clone(capture)
		switch change {
		case "entries":
			changed["entries"] = entries[:1]
		case "expected":
			changed["expected"] = strings.Repeat("b", 64)
		case "files":
			changed["diagnostics"] = map[string]any{"key": strings.Repeat("a", 64), "digests": map[string]string{}, "files": map[string]any{"AGENT_sample_CONFIG": map[string]string{}}}
		case "unknown":
			changed["unknown"] = true
		}
		if _, code := run([]string{"python3", "-B", "-c", reader, "capture-settings"}, changed); code != 99 {
			t.Fatalf("changed %s capture accepted: %d", change, code)
		}
	}
	if _, code := run([]string{"python3", "-B", "-c", reader, "capture-settings"}, capture); code != 0 {
		t.Fatalf("exact settings capture refused: %d", code)
	}
	step, code = run([]string{"python3", "-B", "-c", reader, "settings"}, read)
	if code != 0 || !bytes.Contains(step.Stdout, []byte(`"applied_settings":{}`)) {
		t.Fatalf("captured baseline not read back: %d %s", code, step.Stdout)
	}
}

func TestObservedGuestAnswersAbsentInventoryAndQueuesNativeObservations(t *testing.T) {
	control := filepath.Join(testkit.TempDir(t), "control")
	respond := observedGuestResponder(guestContract{}, control)
	reader := reconcileruntime.IntegrationInventoryReader()
	read := map[string]any{"home": "/home/dev", "uid": 1000, "developer": "dev", "entries": nil, "expected": "", "legacy": []string{}, "adopt": false, "persist": nil}
	for mode, want := range map[string]string{"settings": `{"installed":false,"applied_settings":null,"diagnostics":null}`, "selection": `{"installed":false,"selected":[],"applied_settings":null,"diagnostics":null}`} {
		stdin, _ := json.Marshal(read)
		call := testkit.IncusServerExecCall{Project: "subyard", Name: "yard", Command: []string{"python3", "-B", "-c", reader, mode}, Stdin: stdin}
		step := respond(call)
		if step.Queued || string(step.Stdout) != want || step.AfterInput == nil || step.AfterInput(call) != 0 {
			t.Fatalf("%s read of an absent inventory: %s", mode, step.Stdout)
		}
		changed := maps.Clone(read)
		changed["adopt"] = true
		call.Stdin, _ = json.Marshal(changed)
		if step := respond(call); step.AfterInput == nil || step.AfterInput(call) != 99 {
			t.Fatalf("%s read with adoption accepted", mode)
		}
	}
	for _, command := range [][]string{{"python3", "-B", "-c", reader, "observe"}, {"python3", "-B", "-c", reader + "\n", "settings"}, {"sh", "-s", "--", "check"}} {
		if step := respond(testkit.IncusServerExecCall{Project: "subyard", Name: "yard", Command: command}); !step.Queued {
			t.Fatalf("native observation %q was not left to the queue", command[len(command)-1])
		}
	}
}
