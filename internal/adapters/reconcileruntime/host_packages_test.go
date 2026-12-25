package reconcileruntime

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
)

func hostTools(t *testing.T, tools ...string) string {
	t.Helper()
	bin := testkit.TempDir(t)
	for _, tool := range tools {
		testkit.WriteFile(t, filepath.Join(bin, tool), []byte("#!/bin/sh\nexit 0\n"), 0o700)
	}
	return "PATH=" + bin
}

// A minimal host is drift of the Incus stage.
func TestMissingHostPackagesReopenTheIncusStage(t *testing.T) {
	runtime := Runtime{
		Incus: &testkit.Incus{ServerInfo: ports.ServerInfo{Version: "6.0.6"},
			Reconcile: ports.ReconcileState{HostPoolFound: true, HostNetworkFound: true}},
		ACLToolsAvailable: func() (bool, error) { return true, nil },
	}
	all := []string{"incus", "jq", "git", "curl"}
	runtime.Environment = []string{hostTools(t, all...)}
	assertStage(t, runtime, "incus", true, "complete host")
	for _, missing := range all[1:] {
		runtime.Environment = []string{hostTools(t, slices.DeleteFunc(slices.Clone(all), func(tool string) bool { return tool == missing })...)}
		assertStage(t, runtime, "incus", false, "host without "+missing)
	}
	if os.Getuid() == 0 {
		return // Root needs no ACL entry.
	}
	runtime.Environment = []string{hostTools(t, all...)}
	runtime.ACLToolsAvailable = func() (bool, error) { return false, nil }
	if packages, err := runtime.IncusStagePackages(); err != nil || !slices.Equal(packages, []string{"acl"}) {
		t.Fatalf("host without ACL tools: packages %v, %v", packages, err)
	}
}

// The release gate observes the key runtime before every changing command, also
// before the init that installs jq. The receipts are those of older releases.
func TestInstalledKeyRuntimeIsObservedWithoutJQ(t *testing.T) {
	repository, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(testkit.TempDir(t), "opérateur")
	units, tools := filepath.Join(root, ".config/systemd/user"), filepath.Join(root, "tools/bin")
	for _, directory := range []string{units, tools, filepath.Join(root, "runtime/current/bin")} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	dispatcher := filepath.Join(root, "runtime/current/bin/yard")
	testkit.WriteFile(t, dispatcher, []byte("#!/bin/sh\n"), 0o700)
	digests := map[string]string{}
	for name, output := range map[string]string{"age": "v1.0.0", "age-keygen": "v1.0.0", "sops": "sops 2.0.0"} {
		payload := []byte("#!/bin/sh\necho '" + output + "'\n")
		testkit.WriteFile(t, filepath.Join(tools, name), payload, 0o755)
		digests[name] = fmt.Sprintf("%x", sha256.Sum256(payload))
	}
	archive := strings.Repeat("a", 64)
	testkit.WriteFile(t, filepath.Join(tools, ".subyard-native-tools.json"), []byte(fmt.Sprintf(`{
  "schema": 1,
  "age": "1.0.0",
  "sops": "2.0.0",
  "age_archive": "%s",
  "sops_archive": "%s",
  "age_binary": "%s",
  "keygen_binary": "%s",
  "sops_binary": "%s"
}
`, archive, archive, digests["age"], digests["age-keygen"], digests["sops"])), 0o600)
	receipt := filepath.Join(units, ".subyard-keys-sync.json")
	runtime := Runtime{RepositoryRoot: repository,
		Yard: domain.Context{Paths: domain.RuntimePaths{DataHome: root, OperatorHome: root, ConfigHome: root}},
		Environment: []string{pathWithout(t, "jq"), "HOME=" + root, "SUBYARD_KEYS_TOOLS_DIR=" + filepath.Dir(tools), "YARD_RUNTIME_ROOT=" + filepath.Join(root, "runtime"), "SUBYARD_KEYS_SYSTEMD_SKIP_ENABLE=1",
			"SUBYARD_AGE_VERSION=1.0.0", "SUBYARD_SOPS_VERSION=2.0.0",
			"SUBYARD_AGE_SHA256_AMD64=" + archive, "SUBYARD_AGE_SHA256_ARM64=" + archive,
			"SUBYARD_SOPS_SHA256_AMD64=" + archive, "SUBYARD_SOPS_SHA256_ARM64=" + archive}}
	for name, value := range map[string]string{"SUBYARD_ENGINE_CONTEXT": "1", "SUBYARD_ENGINE_CONTEXT_SCHEMA": "1",
		"SUBYARD_OPERATOR_HOME": root, "SUBYARD_CONFIG_DIR": filepath.Join(repository, "config"), "SUBYARD_CONFIG_HOME": root, "SUBYARD_HOME": root,
		"STORAGE_PATH": root, "HOST_BASE": root, "RESTRICTED_DISK_PATHS": root, "ACCESS_KIND": "local", "YARD_KIND": "container",
		"YARD_INSTANCE_NAME": "yard", "INCUS_PROJECT": "subyard", "INCUS_BRIDGE": "br", "SSH_HOST": "yard", "DEV_USER": "dev", "DEV_UID": "1000",
		"DEV_SUDO": "no", "FORWARD_SSH_AGENT": "0", "NESTED_E2E_VMS": "0"} {
		runtime.Environment = append(runtime.Environment, name+"="+value)
	}
	if err := runtime.runScript(context.Background(), os.Stderr, "install-keys-auto-sync.sh", "--yes"); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, receipt, []byte("{\n  \"schema\": 1,\n  \"yard\": \""+dispatcher+"\"\n}\n"), 0o600)
	state, err := runtime.ObserveInstalledRuntime(context.Background(), "key-tools-runtime")
	if err != nil || state.State != ports.RuntimeStateCurrent {
		t.Fatalf("installed key runtime without jq: %+v, %v", state, err)
	}
	testkit.WriteFile(t, receipt, []byte("{}\n"), 0o600)
	if _, err := runtime.ObserveInstalledRuntime(context.Background(), "key-tools-runtime"); err == nil || !strings.Contains(err.Error(), "not owned by Subyard") {
		t.Fatalf("foreign receipt: %v", err)
	}
}

// pathWithout is the PATH of this host without one tool.
func pathWithout(t *testing.T, missing string) string {
	t.Helper()
	bin := testkit.TempDir(t)
	for _, directory := range filepath.SplitList(os.Getenv("PATH")) {
		entries, _ := os.ReadDir(directory)
		for _, entry := range entries {
			if entry.Name() != missing {
				_ = os.Symlink(filepath.Join(directory, entry.Name()), filepath.Join(bin, entry.Name()))
			}
		}
	}
	return "PATH=" + bin
}

// Init may plan the runtime of an existing yard only because its Incus stage
// installs jq first.
func TestProfileRuntimeWithoutJQWaitsForThePendingIncusStage(t *testing.T) {
	runtime := profileRuntimeFixtureAt(t, testkit.TempDir(t), "#!/bin/sh\njq -n 1\n")
	runtime.Environment = []string{hostTools(t)}
	var missing *MissingHostToolError
	if _, err := runtime.PrepareProfileRuntimes(context.Background(), false, false); !errors.As(err, &missing) {
		t.Fatalf("converged Incus stage: %v", err)
	}
	current := profileRuntimeFixtureAt(t, testkit.TempDir(t), "#!/bin/sh\necho '{\"state\":\"absent\",\"actual\":\"\",\"desired\":\"\"}'\n")
	current.Environment = runtime.Environment
	if _, err := current.PrepareProfileRuntimes(context.Background(), false, false); err != nil {
		t.Fatalf("handler that needs no jq: %v", err)
	}
	plan, err := runtime.PrepareProfileRuntimes(context.Background(), true, false)
	if err != nil {
		t.Fatal(err)
	}
	if steps := plan.OperationSteps("project/yard"); len(steps) != 1 || steps[0].Decision != domain.StepConditional {
		t.Fatalf("steps = %+v", steps)
	}
}

func TestOnlyAMissingCommandIsBlamedOnJQ(t *testing.T) {
	without := strings.TrimPrefix(hostTools(t), "PATH=")
	for stderr, blamed := range map[string]bool{
		"/x/handler.sh: line 12: jq: command not found\n":            true,
		"/x/handler.sh: 12: jq: not found\n":                         true,
		"/x/handler.sh: ligne 12 : jq : commande introuvable\n":      true,
		"warning\n/x/handler.sh: line 3: jq: command not found\nx\n": true,
		"jq: error (at <stdin>:1): Cannot index number\n":            false,
		"foreign files need jq\n":                                    false,
		"/x/handler.sh: line 12: incus: command not found\n":         false,
	} {
		if err := MissingJQFailure(without, []byte(stderr)); (err != nil) != blamed {
			t.Errorf("%q: %v", stderr, err)
		}
	}
	if err := MissingJQFailure(strings.TrimPrefix(hostTools(t, "jq"), "PATH="), []byte("x: line 1: jq: command not found\n")); err != nil {
		t.Errorf("host with jq, guest without: %v", err)
	}
}
