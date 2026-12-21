package architecture

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestProductionDoesNotImportTestkit(t *testing.T) {
	root := filepath.Clean(filepath.Join("..", ".."))
	walkGoFiles(t, root, func(path string, file *ast.File) {
		if strings.Contains(path, string(filepath.Separator)+"testkit"+string(filepath.Separator)) {
			return
		}
		for _, imported := range imports(file) {
			if strings.HasSuffix(imported, "/internal/testkit") {
				t.Errorf("production file imports testkit: %s", path)
			}
		}
	})
}

func TestDomainAndPortsHaveNoPlatformDependencies(t *testing.T) {
	root := filepath.Clean(filepath.Join("..", ".."))
	for _, packageName := range []string{"domain", "ports", "application", "credential", "releasegate"} {
		directory := filepath.Join(root, "internal", packageName)
		if _, err := os.Stat(directory); err != nil {
			continue
		}
		walkGoFiles(t, directory, func(path string, file *ast.File) {
			for _, imported := range imports(file) {
				if strings.Contains(imported, "lxc/incus") || imported == "os/exec" ||
					strings.Contains(imported, "/internal/adapters/") ||
					strings.Contains(imported, "/internal/testkit") {
					t.Errorf("platform dependency %q in %s", imported, path)
				}
			}
		})
	}
}

// The operation lifecycle, the release gate verdict and the port
// constructors sit below presentation: none of them imports the CLI.
func TestLowerLayersDoNotImportTheCLI(t *testing.T) {
	root := filepath.Clean(filepath.Join("..", ".."))
	for _, packageName := range []string{"application", "command", "domain", "ports", "releasegate", "wiring"} {
		walkGoFiles(t, filepath.Join(root, "internal", packageName), func(path string, file *ast.File) {
			for _, imported := range imports(file) {
				if strings.HasSuffix(imported, "/internal/cli") || strings.Contains(imported, "/internal/cli/") {
					t.Errorf("%s imports the CLI package %q", path, imported)
				}
			}
		})
	}
}

// While the CLI still asks wiring for its native ports, only the CLI and the
// commands may import wiring: no other package reaches adapters through it.
func TestOnlyTheCLIAndCommandsImportWiring(t *testing.T) {
	root := filepath.Clean(filepath.Join("..", ".."))
	walkGoFiles(t, root, func(path string, file *ast.File) {
		name, err := filepath.Rel(root, path)
		if err != nil {
			t.Fatal(err)
		}
		name = filepath.ToSlash(name)
		if strings.HasPrefix(name, "internal/cli/") || strings.HasPrefix(name, "cmd/") {
			return
		}
		if slices.Contains(imports(file), "github.com/Subyard/Subyard/internal/wiring") {
			t.Errorf("%s imports internal/wiring; only internal/cli and cmd may", name)
		}
	})
}

// The CLI may keep, but not grow, its direct adapter imports: orchestration
// moves to internal/application. Remove an entry when its import goes away.
var cliAdapterImports = map[string][]string{
	"activation_selection_repair.go":    {"releaseruntime"},
	"applied_identity_hint.go":          {"reconcileruntime"},
	"check.go":                          {"hostruntime"},
	"cleanup_hard.go":                   {"reconcileruntime"},
	"client_integrations.go":            {"codexdesktop"},
	"client_projects.go":                {"transport"},
	"cli.go":                            {"hostruntime", "releaseruntime", "shelladapter", "statusruntime"},
	"config_alias_repair.go":            {"releaseruntime"},
	"config_apply_gate.go":              {"releaseruntime"},
	"config_command.go":                 {"configmaterial"},
	"config_diagnostics.go":             {"reconcileruntime"},
	"config_prepared.go":                {"configmaterial"},
	"disk_tmp.go":                       {"reconcileruntime"},
	"host_rename_source.go":             {"releaseruntime"},
	"init_adoption.go":                  {"reconcileruntime"},
	"init_developer_identity.go":        {"reconcileruntime"},
	"init.go":                           {"reconcileruntime"},
	"init_identity_inspection.go":       {"reconcileruntime"},
	"init_legacy_continuation.go":       {"reconcileruntime", "releaseruntime"},
	"init_observations.go":              {"incusclient", "reconcileruntime"},
	"init_profile_provision.go":         {"hostruntime"},
	"init_profiles.go":                  {"credentialruntime"},
	"init_profiles_sync.go":             {"credentialruntime"},
	"init_registration.go":              {"reconcileruntime"},
	"init_steps.go":                     {"reconcileruntime"},
	"installation_check.go":             {"hostruntime", "releaseruntime", "transport"},
	"installation.go":                   {"releaseruntime"},
	"integrations.go":                   {"reconcileruntime", "statusruntime"},
	"invocation.go":                     {"releaseruntime", "transport"},
	"keys.go":                           {"credentialruntime"},
	"lifecycle_steps.go":                {"reconcileruntime", "sshagentruntime"},
	"migrate.go":                        {"releaseruntime"},
	"network_commands.go":               {"hostruntime", "networkruntime"},
	"owner_inventory.go":                {"transport"},
	"prepared_command.go":               {"hostruntime", "reconcileruntime", "remotecontrol"},
	"profile_activation.go":             {"reconcileruntime"},
	"project_export_plan.go":            {"projectruntime"},
	"project_remote_plan.go":            {"reconcileruntime"},
	"provision_endpoint.go":             {"hostruntime"},
	"registered_yard_migration.go":      {"reconcileruntime"},
	"release_configuration.go":          {"reconcileruntime"},
	"release_pending_init.go":           {"reconcileruntime"},
	"release_source_activation.go":      {"reconcileruntime"},
	"release_transition.go":             {"hostruntime", "reconcileruntime", "releaseruntime"},
	"remote_operation.go":               {"transport"},
	"resource_bootstrap.go":             {"reconcileruntime"},
	"resource_ingress.go":               {"hostruntime"},
	"security.go":                       {"securityruntime"},
	"service_recreation.go":             {"reconcileruntime"},
	"space.go":                          {"statusruntime"},
	"ssh_agent.go":                      {"sshagentruntime"},
	"ssh_trust.go":                      {"remotecontrol", "transport"},
	"status_release.go":                 {"releaseruntime", "transport"},
	"teardown_full_apply.go":            {"sshagentruntime"},
	"teardown_full.go":                  {"incusclient", "releaseruntime", "sshagentruntime"},
	"teardown_full_legacy_ownership.go": {"releaseruntime"},
	"teardown.go":                       {"reconcileruntime", "sshagentruntime"},
	"test_vms.go":                       {"testvmsruntime"},
	"update.go":                         {"hostruntime", "releaseruntime"},
	"update_path.go":                    {"releaseruntime"},
	"yard_rename_adoption.go":           {"credentialruntime"},
	"yard_rename.go":                    {"credentialruntime", "networkruntime", "sshagentruntime"},
	"yard_scoped_gate.go":               {"releaseruntime"},
	"yard_state.go":                     {"statusruntime"},
}

func TestCLIAdapterImportsOnlyShrink(t *testing.T) {
	root := filepath.Clean(filepath.Join("..", ".."))
	const prefix = "github.com/Subyard/Subyard/internal/adapters/"
	actual := map[string][]string{}
	walkGoFiles(t, filepath.Join(root, "internal", "cli"), func(path string, file *ast.File) {
		name, err := filepath.Rel(filepath.Join(root, "internal", "cli"), path)
		if err != nil {
			t.Fatal(err)
		}
		for _, imported := range imports(file) {
			if adapter, ok := strings.CutPrefix(imported, prefix); ok && !slices.Contains(actual[name], adapter) {
				actual[name] = append(actual[name], adapter)
			}
		}
	})
	for _, name := range slices.Sorted(maps.Keys(actual)) {
		for _, adapter := range actual[name] {
			if !slices.Contains(cliAdapterImports[name], adapter) {
				t.Errorf("internal/cli/%s imports adapter %s; keep new adapter use out of the CLI", name, adapter)
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(cliAdapterImports)) {
		for _, adapter := range cliAdapterImports[name] {
			if !slices.Contains(actual[name], adapter) {
				t.Errorf("internal/cli/%s no longer imports adapter %s; remove it from the allowlist", name, adapter)
			}
		}
	}
}

// Test VMs stay in core as an explicit exception; no new core code may reach
// their runtime adapter. See docs/reference/decisions-and-glossary.md.
func TestTestVMsRuntimeImportersArePinned(t *testing.T) {
	root := filepath.Clean(filepath.Join("..", ".."))
	expected := []string{
		"cmd/yard/main.go",
		"internal/adapters/reconcileruntime/extras.go",
		"internal/adapters/reconcileruntime/legacy_continuation.go",
		"internal/adapters/reconcileruntime/runtime.go",
		"internal/cli/test_vms.go",
	}
	var actual []string
	walkGoFiles(t, root, func(path string, file *ast.File) {
		if slices.Contains(imports(file), "github.com/Subyard/Subyard/internal/adapters/testvmsruntime") {
			name, err := filepath.Rel(root, path)
			if err != nil {
				t.Fatal(err)
			}
			actual = append(actual, filepath.ToSlash(name))
		}
	})
	slices.Sort(actual)
	if !slices.Equal(actual, expected) {
		t.Errorf("production importers of testvmsruntime = %v, want %v", actual, expected)
	}
}

func walkGoFiles(t *testing.T, root string, visit func(string, *ast.File)) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			switch entry.Name() {
			case ".build", ".git", "private", "temp":
				if path != root {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		visit(path, file)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func imports(file *ast.File) []string {
	result := make([]string, 0, len(file.Imports))
	for _, specification := range file.Imports {
		path, err := strconv.Unquote(specification.Path.Value)
		if err == nil {
			result = append(result, path)
		}
	}
	return result
}
