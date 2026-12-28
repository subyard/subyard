package profile

import (
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func TestMetadataOwnsNestedSemanticValues(t *testing.T) {
	declaration := Definition{SchemaVersion: 1, Name: "synthetic", Disabled: true, DisabledWhen: map[string]string{"OFF": "1"}, Settings: []Setting{{Name: "SYNTHETIC", Type: "string", Scopes: []string{"shipped"}, Application: "yard-init", Default: stringPointer("original")}}, Runtime: &RuntimeHook{ActivationID: "synthetic", Handler: "runtime.sh"}}
	metadata, err := declaration.Metadata()
	if err != nil {
		t.Fatal(err)
	}
	declaration.Disabled = false
	declaration.DisabledWhen["OFF"] = "2"
	declaration.Settings[0].Scopes[0] = "yard"
	*declaration.Settings[0].Default = "changed"
	declaration.Runtime.Handler = "../escape"
	data, err := metadata.Data()
	if err != nil {
		t.Fatal(err)
	}
	if !data.Disabled || !metadata.definition().Clone().Disabled || data.DisabledWhen["OFF"] != "1" || *data.Settings[0].Default != "original" || data.Runtime.Handler != "runtime.sh" {
		t.Fatal("metadata aliases package data")
	}
	data.Disabled = false
	data.DisabledWhen["OFF"] = "3"
	*data.Settings[0].Default = "consumer changed"
	again, err := metadata.Data()
	if err != nil || !again.Disabled || again.DisabledWhen["OFF"] != "1" || *again.Settings[0].Default != "original" {
		t.Fatal("metadata aliases consumer snapshot")
	}
	for _, typ := range []reflect.Type{reflect.TypeOf(MetadataData{}), reflect.TypeOf(IntegrationMetadataData{})} {
		if _, exists := typ.FieldByName("Root"); exists {
			t.Fatal("semantic metadata exposes a native root")
		}
	}
}

func TestFullCleanupMetadataRoundTripOwnsEnvironment(t *testing.T) {
	metadata, err := Decode("synthetic", []byte(`{"schema_version":1,"lifecycle_only":true,"full_cleanup":"missing-inspect.sh","full_cleanup_environment":["FIXTURE_ROOT"],"managed_paths":[{"root":"data","path":"routes/{yard}"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	data, err := metadata.Data()
	if err != nil || !data.LifecycleOnly || data.FullCleanup != "missing-inspect.sh" {
		t.Fatalf("cleanup metadata lost: %#v, %v", data, err)
	}
	data.FullCleanupEnvironment[0] = "CHANGED"
	data.ManagedPaths[0].Path = "changed"
	definition := metadata.definition()
	if !definition.LifecycleOnly || definition.FullCleanupEnvironment[0] != "FIXTURE_ROOT" || definition.ManagedPaths[0].Path != "routes/{yard}" || definition.Selected("default", map[string]string{"ENVIRONMENT_PROFILES": "synthetic"}) {
		t.Fatal("cleanup ownership was lost or aliased")
	}
	definition.FullCleanupEnvironment[0] = "MUTATED"
	definition.ManagedPaths[0].Path = "mutated"
	again, _ := metadata.Data()
	if again.FullCleanupEnvironment[0] != "FIXTURE_ROOT" || again.ManagedPaths[0].Path != "routes/{yard}" {
		t.Fatal("native definition aliases semantic metadata")
	}
	for _, invalid := range []string{
		`{"schema_version":1,"lifecycle_only":true}`,
		`{"schema_version":1,"lifecycle_only":true,"full_cleanup":"inspect.sh","default_yards":["default"]}`,
		`{"schema_version":1,"lifecycle_only":true,"full_cleanup":"inspect.sh","setup":{}}`,
		`{"schema_version":1,"lifecycle_only":true,"full_cleanup":"inspect.sh","managed_paths":[{"root":"data","path":"../escape"}]}`,
		`{"schema_version":1,"lifecycle_only":true,"full_cleanup":"inspect.sh","managed_paths":[{"root":"foreign","path":"routes/{yard}"}]}`,
		`{"schema_version":1,"lifecycle_only":true,"full_cleanup":"inspect.sh","managed_paths":[{"root":"data","path":"routes/{unknown}"}]}`,
		`{"schema_version":1,"full_cleanup":"../escape"}`,
		`{"schema_version":1,"full_cleanup_environment":["FIXTURE_ROOT"]}`,
		`{"schema_version":1,"full_cleanup":"inspect.sh","full_cleanup_environment":["FIXTURE_ROOT","FIXTURE_ROOT"]}`,
		`{"schema_version":1,"full_cleanup":"inspect.sh","full_cleanup_environment":["unsafe-name"]}`,
	} {
		if _, err := Decode("synthetic", []byte(invalid)); err == nil {
			t.Fatalf("unsafe cleanup semantic declaration accepted: %s", invalid)
		}
	}
}

func TestIntegrationMetadataDoesNotRequireDeclaredFiles(t *testing.T) {
	metadata, err := DecodeIntegration("synthetic", []byte(`{"schema_version":1,"provision":"missing.sh","lifecycle":{"handler":"missing-handler.sh","source_files":["missing.data"],"instance_config_keys":["user.subyard.synthetic"],"instance_devices":["synthetic"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	data, err := metadata.Data()
	if err != nil {
		t.Fatal(err)
	}
	data.Lifecycle.SourceFiles[0] = "changed"
	data.Lifecycle.InstanceDevices[0] = "changed"
	again, err := metadata.Data()
	if err != nil || again.Lifecycle.SourceFiles[0] != "missing.data" || again.Lifecycle.InstanceDevices[0] != "synthetic" {
		t.Fatal("integration metadata aliases consumers")
	}
	for _, invalid := range []string{`{"schema_version":1} {}`, `{"schema_version":1,"lifecycle":{"handler":"handler.sh","source_files":["../escape"]}}`} {
		if _, err := DecodeIntegration("synthetic", []byte(invalid)); err == nil {
			t.Fatal("unsafe semantic input accepted")
		}
	}
	if err := ValidateMetadata(nil, []IntegrationMetadata{metadata, metadata}); err == nil {
		t.Fatal("native ownership collision accepted")
	}
}

func TestMetadataPreservesDashboardAndRetirementOwnership(t *testing.T) {
	metadata, err := Decode("synthetic", []byte(`{"schema_version":1,"owner_service":"missing-owner.sh","runtime":{"activation_id":"synthetic","handler":"missing-runtime.sh"},"settings":[{"name":"SAMPLE_PORT","type":"port","scopes":["yard"],"application":"yard-init","minimum":1024,"maximum":65535,"host_listener":true}],"dashboard":{"scheme":"http","path":"/","port_setting":"SAMPLE_PORT","guest_port":3000,"container_route":{"marker_key":"user.subyard.sample","device_name":"sample-dashboard"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	data, _ := metadata.Data()
	data.Dashboard.ContainerRoute.DeviceName = "consumer-changed"
	if metadata.definition().Dashboard.ContainerRoute.DeviceName != "sample-dashboard" {
		t.Fatal("profile dashboard ownership was lost or aliased")
	}
	retired, err := DecodeIntegration("synthetic", []byte(`{"schema_version":1,"retired":true,"retired_settings":["OLD_PORT"],"retired_routes":[{"marker_key":"user.subyard.old","device_name":"old-dashboard","guest_port":3000}],"lifecycle":{"handler":"missing-retire.py","instance_config_keys":["user.subyard.old"],"instance_devices":["old-dashboard"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	old, _ := retired.Data()
	old.RetiredSettings[0] = "CHANGED"
	old.RetiredRoutes[0].DeviceName = "consumer-changed"
	definition := retired.definition()
	if !definition.Retired || definition.RetiredSettings[0] != "OLD_PORT" || definition.RetiredRoutes[0].DeviceName != "old-dashboard" {
		t.Fatal("retirement cleanup ownership was lost or aliased")
	}
	active, err := DecodeIntegration("synthetic", []byte(`{"schema_version":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateMetadata(nil, []IntegrationMetadata{retired, active}); err == nil {
		t.Fatal("active and retired metadata with the same name accepted")
	}
	for _, invalid := range []string{
		`{"schema_version":1,"retired":true,"provision":"active.sh","lifecycle":{"handler":"retire.py"}}`,
		`{"schema_version":1,"retired":true,"retired_routes":[{"marker_key":"user.subyard.foreign","device_name":"foreign","guest_port":3000}],"lifecycle":{"handler":"retire.py"}}`,
	} {
		if _, err := DecodeIntegration("synthetic", []byte(invalid)); err == nil {
			t.Fatal("retired metadata gained active or foreign authority")
		}
	}
}

func TestRetirementNoticeRequiresRetiredPackageAndBoundedText(t *testing.T) {
	declaration := func(retired, notice string) []byte {
		return []byte(`{"schema_version":1,` + retired + `"lifecycle":{"handler":"hook.py","instance_config_keys":[],"instance_devices":[],"retirement_notice":` + strconv.Quote(notice) + `}}`)
	}
	if _, err := DecodeIntegration("synthetic", declaration(`"retired":true,`, "remove synthetic state")); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string][]byte{
		"active":   declaration("", "remove synthetic state"),
		"long":     declaration(`"retired":true,`, strings.Repeat("x", 441)),
		"control":  declaration(`"retired":true,`, "remove\nstate"),
		"trimming": declaration(`"retired":true,`, " remove state"),
	} {
		if _, err := DecodeIntegration("synthetic", content); err == nil {
			t.Fatalf("%s retirement notice accepted", name)
		}
	}
}

func TestRetiredMetadataNeedsNoCleanupLifecycle(t *testing.T) {
	metadata, err := DecodeIntegration("removed", []byte(`{"schema_version":1,"retired":true,"retired_settings":["REMOVED_PORT","AGENT_removed_COMMAND"]}`))
	if err != nil {
		t.Fatal(err)
	}
	data, err := metadata.Data()
	if err != nil || !data.Retired || data.Lifecycle != nil || len(data.RetiredSettings) != 2 {
		t.Fatalf("retired inputs lost: %+v %v", data, err)
	}
	if err := ValidateMetadata(nil, []IntegrationMetadata{metadata}); err != nil {
		t.Fatal(err)
	}
}

func TestFailureScopeIsYardOnlyOnYardLocalOwners(t *testing.T) {
	runtime := func(scope, extra string) []byte {
		return []byte(`{"schema_version":1,` + extra + `"runtime":{"activation_id":"synthetic-runtime","handler":"runtime.sh"` + scope + `}}`)
	}
	for _, valid := range [][]byte{runtime(``, ``), runtime(`,"failure_scope":"yard"`, ``)} {
		if _, err := Decode("synthetic", valid); err != nil {
			t.Fatalf("%s: %v", valid, err)
		}
	}
	metadata, err := Decode("synthetic", runtime(`,"failure_scope":"yard"`, ``))
	if err != nil || metadata.definition().Runtime.FailureScope != FailureScopeYard {
		t.Fatalf("declared scope was lost: %v", err)
	}
	for _, invalid := range [][]byte{
		runtime(`,"failure_scope":"installation"`, ``),
		runtime(`,"failure_scope":"Yard"`, ``),
		runtime(`,"custody":true,"failure_scope":"yard"`, ``),
		runtime(`,"failure_scope":"yard"`, `"owner_service":"owner.sh",`),
	} {
		if _, err := Decode("synthetic", invalid); err == nil {
			t.Fatalf("always-blocking runtime declared a yard failure scope: %s", invalid)
		}
	}
	if _, err := DecodeIntegration("synthetic", []byte(`{"schema_version":1,"lifecycle":{"handler":"hook.py","failure_scope":"yard"}}`)); err == nil {
		t.Fatal("integration lifecycle accepted an undeclared failure scope")
	}
}

func TestIntegrationMetadataOwnsApprovalSources(t *testing.T) {
	metadata, err := DecodeIntegration("synthetic", []byte(`{"schema_version":2,"provision":"missing.sh","artifacts":[{"id":"config","kind":"config","source":"base.json","approval_sources":{"git":"git.json","sudo":"sudo.json"},"destination":".synthetic/config.json","format":"destination"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	data, err := metadata.Data()
	if err != nil || len(data.Artifacts) != 1 || data.Artifacts[0].ApprovalSources["sudo"] != "sudo.json" {
		t.Fatalf("approval sources lost: %#v, %v", data.Artifacts, err)
	}
	data.Artifacts[0].ApprovalSources["sudo"] = "consumer.json"
	definition := metadata.definition()
	definition.Artifacts[0].ApprovalSources["git"] = "definition.json"
	clone := definition.Clone()
	clone.Artifacts[0].ApprovalSources["git"] = "clone.json"
	again, err := metadata.Data()
	if err != nil || again.Artifacts[0].ApprovalSources["sudo"] != "sudo.json" || again.Artifacts[0].ApprovalSources["git"] != "git.json" ||
		definition.Artifacts[0].ApprovalSources["git"] != "definition.json" {
		t.Fatalf("approval sources alias another copy: %#v", again.Artifacts[0].ApprovalSources)
	}
}

func TestIntegrationApprovalSourcesValidation(t *testing.T) {
	for _, gates := range []string{"git", "sudo", "git sudo"} {
		for _, source := range []string{"policy.json", "../policy.json", "/policy.json", "", "policy\n.json"} {
			artifact := IntegrationArtifact{ID: "config", Kind: "config", Source: "base.json", Destination: ".sample/config", Format: "destination", ApprovalSources: map[string]string{gates: source}}
			_, err := (IntegrationDefinition{SchemaVersion: 2, Name: "sample", Artifacts: []IntegrationArtifact{artifact}}).Metadata()
			if valid := source == "policy.json"; (err == nil) != valid {
				t.Fatalf("gates=%q source=%q: valid=%v, err=%v", gates, source, valid, err)
			}
		}
	}
	for _, gates := range []string{"", "sudo git", "git  sudo", "git sudo other", "other", "git\nsudo"} {
		_, err := DecodeIntegration("sample", []byte(`{"schema_version":2,"artifacts":[{"id":"config","kind":"config","source":"base.json","approval_sources":{`+strconv.Quote(gates)+`:"policy.json"},"destination":".sample/config","format":"destination"}]}`))
		if err == nil {
			t.Fatalf("unsupported approval gates accepted: %q", gates)
		}
	}
}

// Published releases through 0.32.0 declare host instruction copies. Rollback
// preparation decodes those target declarations: exactly their three retired
// shapes are dropped, and the kind is otherwise unsupported.
func TestDecodeIntegrationDropsRetiredInstructionArtifacts(t *testing.T) {
	declaration := func(instructions string) []byte {
		return []byte(`{"schema_version":2,"artifacts":[{"id":"config","kind":"config","source":"base.json","destination":".sample/config","format":"raw"},` + instructions + `]}`)
	}
	for setting, destination := range map[string]string{"HOST_CLAUDE_MD": ".claude/CLAUDE.md", "HOST_CODEX_AGENTS_MD": ".codex/AGENTS.md", "HOST_OPENCODE_AGENTS_MD": ".config/opencode/AGENTS.md"} {
		metadata, err := DecodeIntegration("sample", declaration(`{"id":"instructions","label":"Sample instructions","kind":"instructions","source_setting":"`+setting+`","destination":"`+destination+`","format":"raw"}`))
		if err != nil {
			t.Fatal(err)
		}
		data, err := metadata.Data()
		if err != nil || len(data.Artifacts) != 1 || data.Artifacts[0].ID != "config" {
			t.Fatalf("retired instruction artifact kept: %#v %v", data.Artifacts, err)
		}
	}
	for _, instructions := range []string{
		`{"id":"instructions","kind":"instructions","source":"AGENTS.md","destination":".codex/AGENTS.md","format":"raw"}`,
		`{"id":"instructions","kind":"instructions","source_setting":"HOST_CODEX_AGENTS_MD","destination":".codex/AGENTS.md","format":"destination"}`,
		`{"id":"notes","kind":"instructions","source_setting":"HOST_CODEX_AGENTS_MD","destination":".codex/AGENTS.md","format":"raw"}`,
		`{"id":"instructions","kind":"instructions","source_setting":"HOST_SAMPLE_MD","destination":".sample/AGENTS.md","format":"raw"}`,
		`{"id":"instructions","kind":"instructions","source_setting":"HOST_CLAUDE_MD","destination":".codex/AGENTS.md","format":"raw"}`,
	} {
		if _, err := DecodeIntegration("sample", declaration(instructions)); err == nil {
			t.Fatalf("instruction artifact accepted: %s", instructions)
		}
	}
}

func TestRuntimeFormatsDeclareOnePreparedEarlierFormat(t *testing.T) {
	runtime := func(fields string) []byte {
		return []byte(`{"schema_version":1,"runtime":{"activation_id":"synthetic-runtime","handler":"runtime.sh"` + fields + `}}`)
	}
	for fields, want := range map[string][2]RuntimeFormat{
		``:                                     {1, 0},
		`,"format":2`:                          {2, 0},
		`,"format":2,"prepares_rollback_to":1`: {2, 1},
		`,"format":4,"prepares_rollback_to":3`: {4, 3},
	} {
		metadata, err := Decode("synthetic", runtime(fields))
		if err != nil {
			t.Fatalf("%s: %v", fields, err)
		}
		hook := metadata.definition().Runtime
		if got := [2]RuntimeFormat{hook.EffectiveFormat(), hook.PreparesRollbackTo}; got != want {
			t.Fatalf("%s: formats %v, want %v", fields, got, want)
		}
	}
	for _, fields := range []string{
		`,"format":-1`, `,"prepares_rollback_to":-1`, `,"format":0`, `,"format":null`, `,"format":1.5`,
		`,"format":2,"prepares_rollback_to":0`, `,"format":2,"prepares_rollback_to":null`,
		`,"prepares_rollback_to":1`, `,"prepares_rollback_to":3`, `,"format":2,"prepares_rollback_to":2`, `,"format":2,"prepares_rollback_to":3`,
		`,"format":"2"`, `,"migrates_from":1`, `,"format":2,"migrates_from":2`,
	} {
		if _, err := Decode("synthetic", runtime(fields)); err == nil {
			t.Fatalf("invalid runtime formats were accepted: %s", fields)
		}
	}
}

// The openclaw declaration of 0.36.0-0.42.1. An update or a rollback loads it
// with the current code.
func TestPublishedOpenclawDeclarationIsRead(t *testing.T) {
	published := `{
  "schema_version": 1,
  "credential_import_exclusions": [["/srv/staging/", "/creds/"]],
  "consumers": [
    {"id": "staging-env", "zone": "*", "path": "staging/{zone}.env", "format": "file", "stop_handler": "consumer-stop.sh"},
    {"id": "qa-secrets", "zone": "*", "path": "qa-pool/secrets.env", "format": "file", "stop_handler": "consumer-stop.sh"}
  ]
}`
	metadata, err := Decode("openclaw", []byte(published))
	if err != nil {
		t.Fatal(err)
	}
	want := []Consumer{{ID: "staging-env", Zone: "*", Path: "staging/{zone}.env", Format: "file"}, {ID: "qa-secrets", Zone: "*", Path: "qa-pool/secrets.env", Format: "file"}}
	if definition := metadata.definition(); definition.Name != "openclaw" || !reflect.DeepEqual(definition.Consumers, want) {
		t.Fatalf("definition = %+v", definition)
	}
	if _, err := Decode("private", []byte(published)); err == nil || !strings.Contains(err.Error(), "credential_import_exclusions") {
		t.Fatalf("another profile with a removed field: %v", err)
	}
	if _, err := Decode("openclaw", []byte(`{"schema_version":1,"unknown":true}`)); err == nil {
		t.Fatal("an unknown openclaw field was accepted")
	}
}
