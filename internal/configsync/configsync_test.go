package configsync

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestVersionedConfigSyncAppliesOnlyTypedSelectedHostSettings(t *testing.T) {
	fixture := newSyncFixture(t, "owner-a")
	fixture.writeSource("shared/config.env", "YARD_IMAGE=images:debian/13\n")
	fixture.writeSource("hosts/owner-a/config.env", "DEV_UID=2233\n")
	fixture.writeSource("hosts/owner-a/yards/demo/config.env", "DEV_UID=2234\n")
	fixture.writeSource(
		"hosts/owner-a/yards/demo/overrides/agents/codex/rules/repo.rules",
		"allow\n",
	)
	fixture.commit("initial")
	writeSyncTestFile(t, filepath.Join(fixture.configHome, "secrets", "sentinel"), "secret\n", 0o600)
	writeSyncTestFile(t, filepath.Join(fixture.configHome, "keys", "sentinel"), "ledger\n", 0o600)
	writeSyncTestFile(t, filepath.Join(fixture.configHome, "generated", "sentinel"), "consumer\n", 0o600)
	writeSyncTestFile(t, filepath.Join(fixture.configHome, "projects", "sentinel"), "state\n", 0o600)
	writeSyncTestFile(t, filepath.Join(fixture.configHome, "tools", "sentinel"), "tool\n", 0o600)
	writeSyncTestFile(t, filepath.Join(fixture.configHome, "desired_power"), "running\n", 0o600)
	dataHome := filepath.Join(fixture.operatorHome, ".subyard")
	for path, content := range map[string]string{
		"ssh/known_hosts": "trust\n", "logs/sentinel": "log\n",
		"exports/sentinel": "export\n", "storage/sentinel": "storage\n",
	} {
		writeSyncTestFile(t, filepath.Join(dataHome, path), content, 0o600)
	}

	plan, err := BuildPlan(fixture.options(false))
	if err != nil {
		t.Fatal(err)
	}
	if !plan.InitializeHostID || !plan.NeedsConfirmation() || len(plan.Changes) != 4 {
		t.Fatalf("unexpected initial plan: %#v", plan)
	}
	if _, err := os.Lstat(fixture.configHome + "/config.env"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only planning wrote live configuration: %v", err)
	}
	if err := Apply(plan); err != nil {
		t.Fatal(err)
	}
	assertSyncTestFile(t, filepath.Join(fixture.configHome, "host-id"), "owner-a\n", 0o600)
	assertSyncTestFile(t, filepath.Join(fixture.configHome, config.GitSettingsRelativePath, "config.env"), "DEV_UID=2233\n", 0o600)
	assertSyncTestFile(t,
		filepath.Join(fixture.configHome, config.GitSettingsRelativePath, "overrides", "shared", "config.env"),
		"YARD_IMAGE=images:debian/13\n", 0o600)
	assertSyncTestFile(t,
		filepath.Join(fixture.configHome, config.GitSettingsRelativePath, "yards", "demo", "config.env"),
		"DEV_UID=2234\n", 0o600)
	assertSyncTestFile(t,
		filepath.Join(fixture.configHome, config.GitSettingsRelativePath, "yards", "demo", "overrides", "agents", "codex", "rules", "repo.rules"),
		"allow\n", 0o644)
	for _, sentinel := range []struct {
		path, content string
	}{
		{"secrets/sentinel", "secret\n"},
		{"keys/sentinel", "ledger\n"},
		{"generated/sentinel", "consumer\n"},
		{"projects/sentinel", "state\n"},
		{"tools/sentinel", "tool\n"},
		{"desired_power", "running\n"},
	} {
		assertSyncTestFile(t, filepath.Join(fixture.configHome, sentinel.path), sentinel.content, 0o600)
	}
	for path, content := range map[string]string{
		"ssh/known_hosts": "trust\n", "logs/sentinel": "log\n",
		"exports/sentinel": "export\n", "storage/sentinel": "storage\n",
	} {
		assertSyncTestFile(t, filepath.Join(dataHome, path), content, 0o600)
	}
	converged, err := BuildPlan(fixture.options(false))
	if err != nil {
		t.Fatal(err)
	}
	if converged.NeedsApply() || converged.NeedsConfirmation() {
		t.Fatalf("sync did not converge: %#v", converged)
	}
}

func TestVersionedConfigSyncRefusesCompetingLocalRegistrations(t *testing.T) {
	fixture := newSyncFixture(t, "owner-a")
	fixture.commit("manifest only")
	nested := filepath.Join(fixture.configHome, "yards/default/config.env")
	flat := filepath.Join(fixture.configHome, "yards/default.env")
	writeSyncTestFile(t, nested, "GIT_USER_NAME=Jane\n", 0o600)
	writeSyncTestFile(t, flat, "GIT_USER_EMAIL=jane@example.invalid\n", 0o600)
	_, err := BuildPlan(fixture.options(false))
	var conflict *config.SettingsFileConflict
	if !errors.As(err, &conflict) || conflict.First != nested || conflict.Second != flat {
		t.Fatalf("sync registration conflict = %v", err)
	}
}

func TestVersionedConfigSyncAllowsOptionalSharedAndSelectedHostScopes(t *testing.T) {
	t.Run("manifest-only preserves unmanaged live settings", func(t *testing.T) {
		fixture := newSyncFixture(t, "owner-a")
		fixture.commit("manifest only")
		writeSyncTestFile(
			t, filepath.Join(fixture.configHome, "config.env"), "DEV_UID=2299\n", 0o600,
		)

		plan, err := BuildPlan(fixture.options(false))
		if err != nil {
			t.Fatal(err)
		}
		if !plan.InitializeHostID || len(plan.Changes) != 0 {
			t.Fatalf("unexpected manifest-only plan: %#v", plan)
		}
		if err := Apply(plan); err != nil {
			t.Fatal(err)
		}
		assertSyncTestFile(
			t, filepath.Join(fixture.configHome, "config.env"), "DEV_UID=2299\n", 0o600,
		)
		assertSyncTestFile(t, HostIDPath(fixture.configHome), "owner-a\n", 0o600)
	})

	t.Run("shared-only without hosts", func(t *testing.T) {
		fixture := newSyncFixture(t, "owner-a")
		fixture.writeSource("shared/config.env", "YARD_IMAGE=images:debian/13\n")
		fixture.commit("shared only")

		plan, err := BuildPlan(fixture.options(false))
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.Changes) != 1 ||
			plan.Changes[0].Path != gitSettingsPath("overrides/shared/config.env") {
			t.Fatalf("unexpected shared-only plan: %#v", plan.Changes)
		}
		if err := Apply(plan); err != nil {
			t.Fatal(err)
		}
		assertSyncTestFile(
			t, filepath.Join(fixture.configHome, config.GitSettingsRelativePath, "overrides", "shared", "config.env"),
			"YARD_IMAGE=images:debian/13\n", 0o600,
		)
	})

	t.Run("host without scalar settings", func(t *testing.T) {
		fixture := newSyncFixture(t, "owner-a")
		fixture.writeSource(
			"hosts/owner-a/overrides/agents/codex/rules/repo.rules", "allow\n",
		)
		fixture.writeSource(
			"hosts/owner-a/yards/demo/config.env", "DEV_UID=2234\n",
		)
		fixture.commit("host overlays without host config")

		plan, err := BuildPlan(fixture.options(false))
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.Changes) != 2 {
			t.Fatalf("unexpected host overlay plan: %#v", plan.Changes)
		}
		if err := Apply(plan); err != nil {
			t.Fatal(err)
		}
		assertSyncTestFile(
			t,
			filepath.Join(
				fixture.configHome, config.GitSettingsRelativePath, "overrides", "host", "agents", "codex", "rules",
				"repo.rules",
			),
			"allow\n", 0o644,
		)
		assertSyncTestFile(
			t, filepath.Join(fixture.configHome, config.GitSettingsRelativePath, "yards", "demo", "config.env"),
			"DEV_UID=2234\n", 0o600,
		)
	})

	t.Run("other host is neither applied nor inspected", func(t *testing.T) {
		fixture := newSyncFixture(t, "owner-a")
		fixture.writeSource("hosts/owner-b/config.env", "DEV_UID=3233\n")
		fixture.commit("other host only")
		fixture.writeSource("hosts/owner-b/config.env", "DEV_UID=3299\n")

		plan, err := BuildPlan(fixture.options(false))
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.Changes) != 0 {
			t.Fatalf("other host entered selected plan: %#v", plan.Changes)
		}
		if err := Apply(plan); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(filepath.Join(fixture.configHome, "config.env")); !errors.Is(
			err, os.ErrNotExist,
		) {
			t.Fatalf("other host settings reached live configuration: %v", err)
		}
	})
}

func TestVersionedConfigSyncKeepsPreviousScalarApplicationModes(t *testing.T) {
	fixture := newSyncFixture(t, "owner-a")
	const sourcePath = "shared/config.env"
	cachePath := gitSettingsPath("overrides/shared/config.env")
	planWithModes := func(action string, want ...config.SettingApplication) Plan {
		t.Helper()
		plan, err := BuildPlan(fixture.options(false))
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.Changes) != 1 || plan.Changes[0].Path != cachePath || plan.Changes[0].Action != action ||
			!slices.Equal(plan.Changes[0].Applications, want) {
			t.Fatalf("plan changes = %#v, want %s %s with modes %v", plan.Changes, action, cachePath, want)
		}
		return plan
	}
	fixture.writeSource(sourcePath, "YARD_IMAGE=images:debian/13\n")
	fixture.commit("init-owned shared setting")
	if err := Apply(planWithModes("add", config.SettingYardInit)); err != nil {
		t.Fatal(err)
	}
	fixture.writeSource(sourcePath, "E2E_VM_CPU=3\n")
	fixture.commit("replace init-owned setting")
	if err := Apply(planWithModes("update", config.SettingNextCommand, config.SettingYardInit)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(fixture.source, sourcePath)); err != nil {
		t.Fatal(err)
	}
	fixture.commit("drop shared scalar file")
	planWithModes("delete", config.SettingNextCommand)
	if err := os.Remove(filepath.Join(fixture.configHome, cachePath)); err != nil {
		t.Fatal(err)
	}
	planWithModes("record-deleted", config.SettingYardInit)
}

func TestVersionedConfigSyncPlansScalarApplicationModesFromLiveBytes(t *testing.T) {
	const sourcePath = "shared/config.env"
	const next = "E2E_VM_CPU=3\n"
	const init = "YARD_IMAGE=images:debian/13\n"
	nextMode := []config.SettingApplication{config.SettingNextCommand}
	bothModes := []config.SettingApplication{config.SettingNextCommand, config.SettingYardInit}
	for _, test := range []struct {
		action, managed, live string
		adopt                 bool
		want                  []config.SettingApplication
	}{
		{action: "add", want: nextMode},
		{action: "adopt", live: next, adopt: true, want: nextMode},
		{action: "adopt-update", live: init, adopt: true, want: bothModes},
		{action: "restore-missing", managed: init, want: nextMode},
		{action: "restore-drift", managed: next, live: init, want: bothModes},
		{action: "record-converged", managed: init, live: next, want: nextMode},
	} {
		t.Run(test.action, func(t *testing.T) {
			fixture := newSyncFixture(t, "owner-a")
			cachePath := gitSettingsPath("overrides/shared/config.env")
			cache := filepath.Join(fixture.configHome, cachePath)
			if test.managed != "" {
				fixture.writeSource(sourcePath, test.managed)
				fixture.commit("initial managed settings")
				plan, err := BuildPlan(fixture.options(false))
				if err != nil {
					t.Fatal(err)
				}
				if err := Apply(plan); err != nil {
					t.Fatal(err)
				}
				if test.live == "" {
					if err := os.Remove(cache); err != nil {
						t.Fatal(err)
					}
				}
			}
			if test.live != "" {
				writeSyncTestFile(t, cache, test.live, 0o600)
			}
			if test.managed != next {
				fixture.writeSource(sourcePath, next)
				fixture.commit("desired shared settings")
			}
			plan, err := BuildPlan(fixture.options(test.adopt))
			if err != nil {
				t.Fatal(err)
			}
			if len(plan.Changes) != 1 || plan.Changes[0].Path != cachePath || plan.Changes[0].Action != test.action ||
				!slices.Equal(plan.Changes[0].Applications, test.want) {
				t.Fatalf("plan changes = %#v, want %s %s with modes %v", plan.Changes, test.action, cachePath, test.want)
			}
		})
	}
}

func TestScalarApplicationModesUseInitForUnparseableLiveBytes(t *testing.T) {
	path := gitSettingsPath("overrides/shared/config.env")
	incoming := []config.SettingApplication{config.SettingNextCommand}
	got := applicationsWithPrevious(config.Catalog{}, nil, path, []byte("YARD_IMAGE='unterminated\n"), incoming)
	want := []config.SettingApplication{config.SettingNextCommand, config.SettingYardInit}
	if !slices.Equal(got, want) {
		t.Fatalf("applications = %v, want %v", got, want)
	}
}

func TestVersionedConfigSyncPreservesUnmanagedDefaultYardSettings(t *testing.T) {
	fixture := newSyncFixture(t, "owner-a")
	fixture.writeSource("hosts/owner-a/config.env", "DEV_UID=2233\n")
	fixture.commit("host setting")
	defaultSettings := filepath.Join(fixture.configHome, "yards", "default", "config.env")
	writeSyncTestFile(t, defaultSettings, "ENVIRONMENT_PROFILES=synthetic\n", 0o600)

	plan, err := BuildPlan(fixture.options(false))
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range plan.Changes {
		if change.Path == "yards/default/config.env" {
			t.Fatalf("unmanaged default-yard settings entered the sync plan: %#v", change)
		}
	}
	if err := Apply(plan); err != nil {
		t.Fatal(err)
	}
	assertSyncTestFile(t, defaultSettings, "ENVIRONMENT_PROFILES=synthetic\n", 0o600)
}

func TestVersionedConfigSyncManagesOptionalDefaultYardSettings(t *testing.T) {
	fixture := newSyncFixture(t, "owner-a")
	fixture.writeSource(
		"hosts/owner-a/yards/default/config.env", "ENVIRONMENT_PROFILES=synthetic\n",
	)
	fixture.commit("default yard setting")

	plan, err := BuildPlan(fixture.options(false))
	if err != nil {
		t.Fatal(err)
	}
	if err := Apply(plan); err != nil {
		t.Fatal(err)
	}
	defaultSettings := filepath.Join(fixture.configHome, config.GitSettingsRelativePath, "yards", "default", "config.env")
	assertSyncTestFile(t, defaultSettings, "ENVIRONMENT_PROFILES=synthetic\n", 0o600)

	if err := os.Remove(filepath.Join(fixture.source, "hosts", "owner-a", "yards", "default", "config.env")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(fixture.source, "hosts", "owner-a", "yards", "default")); err != nil {
		t.Fatal(err)
	}
	fixture.commit("remove default yard setting")
	options := fixture.options(false)
	options.YardInUse = func(yard string) (string, bool, error) {
		t.Fatalf("default scalar removal checked runtime yard use for %q", yard)
		return "", false, nil
	}
	removal, err := BuildPlan(options)
	if err != nil {
		t.Fatal(err)
	}
	if err := Apply(removal); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(defaultSettings); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("managed default-yard settings were not deleted: %v", err)
	}
}

// Settings and file settings that this release does not know, such as a
// newer release's, are kept unchanged in the cache and read by no
// application; their names may be shown, their values never.
func TestVersionedConfigSyncKeepsSettingsOfNewerReleases(t *testing.T) {
	fixture := newSyncFixture(t, "owner-a")
	fixture.writeSource("hosts/owner-a/config.env", "DEV_UID=2233\nFUTURE_SETTING='future value'\n")
	fixture.writeSource("hosts/owner-a/overrides/agents/future/config.json", "{\"future\": true}\n")
	// A marker word in an unknown path is no secret; only content is checked.
	fixture.writeSource("hosts/owner-a/overrides/agents/future/secret-policy.json", "{}\n")
	fixture.commit("newer release settings")
	writeSyncTestFile(t, filepath.Join(fixture.configHome, "yards", "default", "config.env"), "FUTURE_LOCAL=1\n", 0o600)
	plan, err := BuildPlan(fixture.options(false))
	if err != nil {
		t.Fatal(err)
	}
	asset := gitSettingsPath("overrides/host/agents/future/config.json")
	for _, change := range plan.Changes {
		if change.Path == asset && len(change.Applications) != 0 {
			t.Fatalf("unknown file setting is read by %v", change.Applications)
		}
	}
	if err := Apply(plan); err != nil {
		t.Fatal(err)
	}
	assertSyncTestFile(t, filepath.Join(fixture.configHome, asset), "{\"future\": true}\n", 0o644)
	assertSyncTestFile(t, filepath.Join(fixture.configHome, gitSettingsPath("config.env")), "DEV_UID=2233\nFUTURE_SETTING='future value'\n", 0o600)
	loaded, err := config.Load(config.LoadOptions{RepositoryRoot: fixture.root, OperatorHome: fixture.operatorHome,
		Environment: map[string]string{"SUBYARD_CONFIG_HOME": fixture.configHome, "SUBYARD_HOME": filepath.Join(fixture.operatorHome, ".subyard"), "SUBYARD_HOST_ID": fixture.hostID}})
	if err != nil {
		t.Fatal(err)
	}
	var notices []string
	for _, assignment := range loaded.IgnoredAssignments() {
		notices = append(notices, string(assignment.Unknown)+" "+assignment.Name)
	}
	if want := []string{"unknown-file future/config.json", "unknown-file future/secret-policy.json", "unknown-setting FUTURE_LOCAL", "unknown-setting FUTURE_SETTING"}; !slices.Equal(notices, want) {
		t.Fatalf("notices = %q, want %q", notices, want)
	}
	// The next plan of the same source, with the manifest naming the
	// unknown file, changes nothing.
	again, err := BuildPlan(fixture.options(false))
	if err != nil || len(again.Changes) != 0 {
		t.Fatalf("replanned changes = %#v %v", again.Changes, err)
	}
}

func TestVersionedConfigSyncKeepsOptionalScopeValidationFailClosed(t *testing.T) {
	for _, test := range []struct {
		name  string
		write func(*syncFixture)
		want  string
	}{
		{
			name: "selected host is a file",
			write: func(fixture *syncFixture) {
				fixture.writeSource("hosts/owner-a", "not a directory\n")
			},
			want: "real source directory",
		},
		{
			name: "selected host has an unknown child",
			write: func(fixture *syncFixture) {
				fixture.writeSource("hosts/owner-a/unknown.env", "DEV_UID=2233\n")
			},
			want: "unexpected source path",
		},
		{
			name: "yard entry has no scalar definition",
			write: func(fixture *syncFixture) {
				fixture.writeSource(
					"hosts/owner-a/yards/demo/overrides/agents/codex/rules/repo.rules",
					"allow\n",
				)
			},
			want: "yard demo has no config.env definition",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newSyncFixture(t, "owner-a")
			test.write(fixture)
			fixture.commit("malformed selected host")
			if _, err := BuildPlan(fixture.options(false)); err == nil ||
				!strings.Contains(err.Error(), test.want) {
				t.Fatalf("wanted %q rejection, got %v", test.want, err)
			}
		})
	}

	t.Run("untracked selected host appearance", func(t *testing.T) {
		fixture := newSyncFixture(t, "owner-a")
		fixture.commit("manifest only")
		fixture.writeSource("hosts/owner-a/config.env", "DEV_UID=2233\n")
		if _, err := BuildPlan(fixture.options(false)); err == nil ||
			!strings.Contains(err.Error(), "changes in managed paths") {
			t.Fatalf("untracked selected host was accepted: %v", err)
		}
	})

	t.Run("dirty shared scope", func(t *testing.T) {
		fixture := newSyncFixture(t, "owner-a")
		fixture.writeSource("shared/config.env", "YARD_IMAGE=images:debian/13\n")
		fixture.commit("shared only")
		fixture.writeSource("shared/config.env", "YARD_IMAGE=images:ubuntu/24.04\n")
		if _, err := BuildPlan(fixture.options(false)); err == nil ||
			!strings.Contains(err.Error(), "changes in managed paths") {
			t.Fatalf("dirty shared scope was accepted: %v", err)
		}
	})
}

func TestVersionedConfigSyncRejectsDirtyUnknownSecretAndLocalOnlySource(t *testing.T) {
	for _, test := range []struct {
		name, content, want string
	}{
		{"unknown secret-like", "FUTURE_TOKEN=password=not-config\n", "secret material"},
		{"secret-like", "YARD_IMAGE=password=not-config\n", "secret material"},
		{"local-only", "STORAGE_PATH=/srv/private\n", "local-only"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newSyncFixture(t, "owner-a")
			fixture.writeSource("hosts/owner-a/config.env", test.content)
			fixture.commit("invalid")
			if _, err := BuildPlan(fixture.options(false)); err == nil ||
				!strings.Contains(err.Error(), test.want) {
				t.Fatalf("wanted %q rejection, got %v", test.want, err)
			}
		})
	}

	fixture := newSyncFixture(t, "owner-a")
	fixture.writeSource("hosts/owner-a/config.env", "DEV_UID=2233\n")
	fixture.commit("clean")
	fixture.writeSource("hosts/owner-a/config.env", "DEV_UID=2234\n")
	if _, err := BuildPlan(fixture.options(false)); err == nil ||
		!strings.Contains(err.Error(), "changes in managed paths") {
		t.Fatalf("dirty source was accepted: %v", err)
	}

	fileFixture := newSyncFixture(t, "owner-a")
	fileFixture.writeSource("hosts/owner-a/config.env", "")
	fileFixture.writeSource(
		"hosts/owner-a/overrides/agents/codex/config.toml",
		"api_key=\"must-not-be-versioned\"\n",
	)
	fileFixture.commit("secret file setting")
	if _, err := BuildPlan(fileFixture.options(false)); err == nil ||
		!strings.Contains(err.Error(), "secret material") {
		t.Fatalf("secret-like file setting was accepted: %v", err)
	}

	invalid := newSyncFixture(t, "owner-a")
	invalid.writeSource("shared/config.env", "E2E_VM_CPU=invalid\n")
	invalid.writeSource("hosts/owner-a/config.env", "GIT_USER_EMAIL=$PRIVATE_INPUT_MARKER\nDEV_SUDO=invalid\nAGENT_codex_RULES=/tmp/rules\n")
	invalid.commit("independent source refusals")
	writeSyncTestFile(t, filepath.Join(invalid.configHome, "yards/default/config.env"), "SSH_PORT=invalid\n", 0o600)
	writeSyncTestFile(t, filepath.Join(invalid.configHome, "yards/neighbor.env"), "GIT_USER_NAME=$PRIVATE_INPUT_MARKER\n", 0o600)
	_, err := BuildPlan(invalid.options(false))
	if err == nil || strings.Contains(err.Error(), "PRIVATE_INPUT_MARKER") {
		t.Fatalf("invalid inputs accepted or exposed: %v", err)
	}
	for _, want := range []string{
		"shared/config.env:1: E2E_VM_CPU", "hosts/owner-a/config.env:1: GIT_USER_EMAIL",
		"hosts/owner-a/config.env:2: DEV_SUDO", "hosts/owner-a/config.env:3: AGENT_codex_RULES",
		"yards/default/config.env:1: SSH_PORT", "yards/neighbor.env:1: GIT_USER_NAME",
		"invalid value; must be one of yes, no, prompt", "store file settings under overrides/agents",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
}

func TestVersionedConfigSyncRequiresCacheAdoptionAndRestoresCacheDrift(t *testing.T) {
	fixture := newSyncFixture(t, "owner-a")
	fixture.writeSource("hosts/owner-a/config.env", "DEV_UID=2233\n")
	fixture.commit("initial")
	writeSyncTestFile(t, filepath.Join(fixture.configHome, config.GitSettingsRelativePath, "config.env"), "DEV_UID=2233\n", 0o600)

	if _, err := BuildPlan(fixture.options(false)); err == nil ||
		!strings.Contains(err.Error(), "--adopt") {
		t.Fatalf("unmanaged target did not require adoption: %v", err)
	}
	adopted, err := BuildPlan(fixture.options(true))
	if err != nil {
		t.Fatal(err)
	}
	if len(adopted.Changes) != 1 || adopted.Changes[0].Action != "adopt" {
		t.Fatalf("unexpected adoption plan: %#v", adopted.Changes)
	}
	if err := Apply(adopted); err != nil {
		t.Fatal(err)
	}
	writeSyncTestFile(t, filepath.Join(fixture.configHome, config.GitSettingsRelativePath, "config.env"), "DEV_UID=2299\n", 0o600)
	drift, err := BuildPlan(fixture.options(false))
	if err != nil {
		t.Fatal(err)
	}
	if len(drift.Changes) != 1 || drift.Changes[0].Action != "restore-drift" {
		t.Fatalf("managed drift was not explicit: %#v", drift.Changes)
	}
	if err := Apply(drift); err != nil {
		t.Fatal(err)
	}
	assertSyncTestFile(t, filepath.Join(fixture.configHome, config.GitSettingsRelativePath, "config.env"), "DEV_UID=2233\n", 0o600)
}

func TestVersionedConfigSyncGuardsYardDeletionAndKeepsSameNameHostScoped(t *testing.T) {
	fixture := newSyncFixture(t, "owner-a")
	fixture.writeSource("hosts/owner-a/config.env", "DEV_UID=2233\n")
	fixture.writeSource("hosts/owner-a/yards/demo/config.env", "DEV_UID=2234\n")
	fixture.writeSource("hosts/owner-b/config.env", "DEV_UID=3233\n")
	fixture.writeSource("hosts/owner-b/yards/demo/config.env", "DEV_UID=3234\n")
	fixture.commit("two hosts")
	ownerA, err := BuildPlan(fixture.options(false))
	if err != nil {
		t.Fatal(err)
	}
	if err := Apply(ownerA); err != nil {
		t.Fatal(err)
	}

	secondHome := filepath.Join(testkit.TempDir(t), "config")
	second := fixture.options(false)
	second.ConfigHome = secondHome
	second.Environment = map[string]string{
		"SUBYARD_CONFIG_HOME": secondHome,
		"SUBYARD_CONFIG_DIR":  fixture.configDir,
		"SUBYARD_HOME":        filepath.Join(filepath.Dir(secondHome), "data"),
		"SUBYARD_HOST_ID":     "owner-b",
	}
	ownerB, err := BuildPlan(second)
	if err != nil {
		t.Fatal(err)
	}
	if ownerA.HostID == ownerB.HostID {
		t.Fatal("two owner hosts collapsed into one identity")
	}
	if err := Apply(ownerB); err != nil {
		t.Fatal(err)
	}
	assertSyncTestFile(t,
		filepath.Join(fixture.configHome, config.GitSettingsRelativePath, "yards", "demo", "config.env"),
		"DEV_UID=2234\n", 0o600)
	assertSyncTestFile(t,
		filepath.Join(secondHome, config.GitSettingsRelativePath, "yards", "demo", "config.env"),
		"DEV_UID=3234\n", 0o600)

	if err := os.Remove(filepath.Join(fixture.source, "hosts", "owner-a", "yards", "demo", "config.env")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(fixture.source, "hosts", "owner-a", "yards", "demo", "overrides")); err != nil &&
		!errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(fixture.source, "hosts", "owner-a", "yards", "demo")); err != nil {
		t.Fatal(err)
	}
	fixture.commit("remove owner-a demo")
	blocked := fixture.options(false)
	blocked.YardInUse = func(string) (string, bool, error) {
		return "project state exists", true, nil
	}
	if _, err := BuildPlan(blocked); err == nil ||
		!strings.Contains(err.Error(), "project state exists") {
		t.Fatalf("in-use yard deletion was accepted: %v", err)
	}
	deletion, err := BuildPlan(fixture.options(false))
	if err != nil {
		t.Fatal(err)
	}
	if len(deletion.Changes) != 1 || deletion.Changes[0].Action != "delete" {
		t.Fatalf("unexpected deletion plan: %#v", deletion.Changes)
	}
	if err := Apply(deletion); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(fixture.configHome, config.GitSettingsRelativePath, "yards", "demo", "config.env")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("managed yard definition was not deleted: %v", err)
	}
}

func TestVersionedConfigSyncSafelyRemovesSelectedHostSubtree(t *testing.T) {
	t.Run("managed host and yard paths", func(t *testing.T) {
		fixture := newSyncFixture(t, "owner-a")
		fixture.writeSource("hosts/owner-a/config.env", "DEV_UID=2233\n")
		fixture.writeSource("hosts/owner-a/yards/demo/config.env", "DEV_UID=2234\n")
		fixture.commit("selected host")
		initial, err := BuildPlan(fixture.options(false))
		if err != nil {
			t.Fatal(err)
		}
		if err := Apply(initial); err != nil {
			t.Fatal(err)
		}

		if err := os.RemoveAll(filepath.Join(fixture.source, "hosts", "owner-a")); err != nil {
			t.Fatal(err)
		}
		fixture.commit("remove selected host")
		blocked := fixture.options(false)
		blocked.YardInUse = func(string) (string, bool, error) {
			return "project state exists", true, nil
		}
		if _, err := BuildPlan(blocked); err == nil ||
			!strings.Contains(err.Error(), "project state exists") {
			t.Fatalf("in-use host subtree deletion was accepted: %v", err)
		}

		plan, err := BuildPlan(fixture.options(false))
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.Changes) != 2 {
			t.Fatalf("unexpected host subtree deletion plan: %#v", plan.Changes)
		}
		for _, change := range plan.Changes {
			if change.Action != "delete" {
				t.Fatalf("host subtree deletion was not explicit: %#v", plan.Changes)
			}
		}
		if err := Apply(plan); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{
			"config.env", filepath.Join("yards", "demo", "config.env"),
		} {
			if _, err := os.Lstat(filepath.Join(fixture.configHome, config.GitSettingsRelativePath, path)); !errors.Is(
				err, os.ErrNotExist,
			) {
				t.Fatalf("managed path %s survived host subtree deletion: %v", path, err)
			}
		}
	})

	t.Run("managed local drift", func(t *testing.T) {
		fixture := newSyncFixture(t, "owner-a")
		fixture.writeSource("hosts/owner-a/config.env", "DEV_UID=2233\n")
		fixture.commit("selected host")
		initial, err := BuildPlan(fixture.options(false))
		if err != nil {
			t.Fatal(err)
		}
		if err := Apply(initial); err != nil {
			t.Fatal(err)
		}
		writeSyncTestFile(
			t, filepath.Join(fixture.configHome, config.GitSettingsRelativePath, "config.env"), "DEV_UID=2299\n", 0o600,
		)
		if err := os.RemoveAll(filepath.Join(fixture.source, "hosts", "owner-a")); err != nil {
			t.Fatal(err)
		}
		fixture.commit("remove selected host")
		if _, err := BuildPlan(fixture.options(false)); err == nil ||
			!strings.Contains(err.Error(), "local drift and cannot be deleted") {
			t.Fatalf("drifted managed host settings were deleted: %v", err)
		}
	})
}

func TestVersionedConfigSyncGuardsMissingManagedYardDefinition(t *testing.T) {
	fixture := newSyncFixture(t, "owner-a")
	fixture.writeSource("hosts/owner-a/config.env", "DEV_UID=2233\n")
	fixture.writeSource("hosts/owner-a/yards/demo/config.env", "DEV_UID=2234\n")
	fixture.commit("initial")
	initial, err := BuildPlan(fixture.options(false))
	if err != nil {
		t.Fatal(err)
	}
	if err := Apply(initial); err != nil {
		t.Fatal(err)
	}
	sourceYard := filepath.Join(fixture.source, "hosts", "owner-a", "yards", "demo")
	if err := os.RemoveAll(sourceYard); err != nil {
		t.Fatal(err)
	}
	fixture.commit("remove demo")
	liveDefinition := filepath.Join(fixture.configHome, config.GitSettingsRelativePath, "yards", "demo", "config.env")
	if err := os.Remove(liveDefinition); err != nil {
		t.Fatal(err)
	}
	blocked := fixture.options(false)
	blocked.YardInUse = func(string) (string, bool, error) {
		return "managed Incus yard exists", true, nil
	}
	if _, err := BuildPlan(blocked); err == nil ||
		!strings.Contains(err.Error(), "managed Incus yard exists") {
		t.Fatalf("missing in-use yard definition was forgotten: %v", err)
	}
	plan, err := BuildPlan(fixture.options(false))
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Changes) != 1 || plan.Changes[0].Action != "record-deleted" {
		t.Fatalf("missing managed path was not explicit in the plan: %#v", plan.Changes)
	}
	if err := Apply(plan); err != nil {
		t.Fatal(err)
	}
	converged, err := BuildPlan(fixture.options(false))
	if err != nil || converged.NeedsApply() {
		t.Fatalf("record-deleted plan did not converge: %#v %v", converged, err)
	}
}

func TestVersionedConfigSyncRecoversInterruptedApply(t *testing.T) {
	configHome := filepath.Join(testkit.TempDir(t), "config")
	if err := ensureConfigurationRoot(configHome); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(configHome, "config.env")
	writeSyncTestFile(t, target, "DEV_UID=2299\n", 0o600)
	tx := transaction{
		SchemaVersion: 1, ID: "1-aaaaaaaaaaaaaaaa", Phase: "applying",
		PlanDigest: strings.Repeat("a", 64), NewManifestDigest: strings.Repeat("b", 64),
		Applied: 1, Entries: []transactionEntry{{
			Path: "config.env", Action: "update", Existed: true,
			BeforeDigest: digestBytes([]byte("DEV_UID=2233\n")),
			AfterDigest:  digestBytes([]byte("DEV_UID=2299\n")),
			BeforeMode:   0o600, AfterMode: 0o600,
		}},
	}
	backup := filepath.Join(
		configHome, ".sync", "transactions", tx.ID, "backup", "config.env",
	)
	if err := writeFileDurable(configHome, backup, []byte("DEV_UID=2233\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeTransaction(configHome, tx); err != nil {
		t.Fatal(err)
	}
	if err := Recover(configHome); err != nil {
		t.Fatal(err)
	}
	assertSyncTestFile(t, target, "DEV_UID=2233\n", 0o600)
	if _, err := os.Lstat(TransactionPath(configHome)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("transaction journal survived recovery: %v", err)
	}
}

func TestVersionedConfigSyncRejectsStaleSourcePlan(t *testing.T) {
	fixture := newSyncFixture(t, "owner-a")
	fixture.writeSource("hosts/owner-a/config.env", "DEV_UID=2233\n")
	fixture.commit("initial")
	plan, err := BuildPlan(fixture.options(false))
	if err != nil {
		t.Fatal(err)
	}
	fixture.writeSource("hosts/owner-a/config.env", "DEV_UID=2234\n")
	fixture.commit("change after preview")
	if err := Apply(plan); !errors.Is(err, ErrPlanStale) {
		t.Fatalf("stale source plan was not identified: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(fixture.configHome, "config.env")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale plan changed live configuration: %v", err)
	}
	if _, err := os.Lstat(HostIDPath(fixture.configHome)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale plan initialized host identity: %v", err)
	}
}

func TestVersionedConfigSyncSourceFilesystemBoundary(t *testing.T) {
	t.Run("symlink", func(t *testing.T) {
		fixture := newSyncFixture(t, "owner-a")
		external := filepath.Join(testkit.TempDir(t), "config.env")
		writeSyncTestFile(t, external, "DEV_UID=2233\n", 0o600)
		target := filepath.Join(fixture.source, "hosts", "owner-a", "config.env")
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(external, target); err != nil {
			t.Fatal(err)
		}
		fixture.commit("symlink")
		if _, err := BuildPlan(fixture.options(false)); err == nil ||
			(!strings.Contains(err.Error(), "regular non-symlink") &&
				!strings.Contains(err.Error(), "real regular file")) {
			t.Fatalf("source symlink was accepted: %v", err)
		} else if diagnostic, ok := config.OwnerSourceDiagnostic(err); !ok || !strings.Contains(diagnostic, "observed type=L") || !strings.Contains(diagnostic, "config.env") || strings.Contains(err.Error(), fixture.source) {
			t.Fatal("source safety facts lost or public path exposed", diagnostic, err)
		}
	})

	t.Run("hardlink", func(t *testing.T) {
		fixture := newSyncFixture(t, "owner-a")
		external := filepath.Join(testkit.TempDir(t), "config.env")
		writeSyncTestFile(t, external, "DEV_UID=2233\n", 0o600)
		target := filepath.Join(fixture.source, "hosts", "owner-a", "config.env")
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(external, target); err != nil {
			t.Fatal(err)
		}
		fixture.commit("hardlink")
		if _, err := BuildPlan(fixture.options(false)); err == nil ||
			!strings.Contains(err.Error(), "hard-linked") {
			t.Fatalf("source hard link was accepted: %v", err)
		} else if diagnostic, ok := config.OwnerSourceDiagnostic(err); !ok || !strings.Contains(diagnostic, "links=2") || !strings.Contains(diagnostic, "config.env") || strings.Contains(err.Error(), fixture.source) {
			t.Fatal("source safety facts lost or public path exposed", diagnostic, err)
		}
	})

	t.Run("executable", func(t *testing.T) {
		fixture := newSyncFixture(t, "owner-a")
		fixture.writeSource("hosts/owner-a/config.env", "DEV_UID=2233\n")
		path := filepath.Join(fixture.source, "hosts", "owner-a", "config.env")
		if err := os.Chmod(path, 0o700); err != nil {
			t.Fatal(err)
		}
		fixture.commit("executable")
		// The executable bit follows Git core.fileMode and umask; it is not a safety fact.
		if _, err := BuildPlan(fixture.options(false)); err != nil {
			t.Fatalf("executable source setting was refused: %v", err)
		}
	})

	t.Run("group-writable", func(t *testing.T) {
		fixture := newSyncFixture(t, "owner-a")
		fixture.writeSource("hosts/owner-a/config.env", "DEV_UID=2233\n")
		fixture.commit("initial")
		path := filepath.Join(fixture.source, "hosts", "owner-a", "config.env")
		if err := os.Chmod(path, 0o620); err != nil {
			t.Fatal(err)
		}
		if _, err := BuildPlan(fixture.options(false)); err == nil ||
			!strings.Contains(err.Error(), "group/world writable") {
			t.Fatalf("group-writable source setting was accepted: %v", err)
		}
	})

	t.Run("ignored-untracked", func(t *testing.T) {
		fixture := newSyncFixture(t, "owner-a")
		fixture.writeSource("hosts/owner-a/config.env", "DEV_UID=2233\n")
		fixture.writeSource(".gitignore", "hosts/owner-a/ignored.env\n")
		fixture.commit("ignore rule")
		fixture.writeSource("hosts/owner-a/ignored.env", "DEV_UID=2299\n")
		if _, err := BuildPlan(fixture.options(false)); err == nil ||
			!strings.Contains(err.Error(), "ignored untracked") {
			t.Fatalf("ignored managed-path source was accepted: %v", err)
		}
	})

	t.Run("forbidden-role", func(t *testing.T) {
		fixture := newSyncFixture(t, "owner-a")
		fixture.writeSource("hosts/owner-a/config.env", "DEV_UID=2233\n")
		fixture.writeSource("projects/runtime.json", "{}\n")
		fixture.commit("forbidden role")
		if _, err := BuildPlan(fixture.options(false)); err == nil ||
			!strings.Contains(err.Error(), "forbidden top-level") {
			t.Fatalf("forbidden source role was accepted: %v", err)
		}
	})
}

func TestVersionedConfigSyncRejectsLiveSymlinkAncestor(t *testing.T) {
	fixture := newSyncFixture(t, "owner-a")
	fixture.writeSource("shared/config.env", "YARD_IMAGE=images:debian/13\n")
	fixture.writeSource("hosts/owner-a/config.env", "DEV_UID=2233\n")
	fixture.commit("initial")
	if err := os.MkdirAll(fixture.configHome, 0o700); err != nil {
		t.Fatal(err)
	}
	external := filepath.Join(testkit.TempDir(t), "external-overrides")
	if err := os.MkdirAll(filepath.Join(external, "shared"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, filepath.Join(fixture.configHome, "overrides")); err != nil {
		t.Fatal(err)
	}
	if _, err := BuildPlan(fixture.options(false)); err == nil ||
		!strings.Contains(err.Error(), "unsafe configuration directory") {
		t.Fatalf("live symlink ancestor was accepted: %v", err)
	}
}

func TestVersionedConfigSyncRecoveryDoesNotOverwriteExternalChange(t *testing.T) {
	configHome := filepath.Join(testkit.TempDir(t), "config")
	if err := ensureConfigurationRoot(configHome); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(configHome, "config.env")
	writeSyncTestFile(t, target, "DEV_UID=2299\n", 0o600)
	tx := transaction{
		SchemaVersion: 1, ID: "1-bbbbbbbbbbbbbbbb", Phase: "applying",
		PlanDigest: strings.Repeat("a", 64), NewManifestDigest: strings.Repeat("b", 64),
		Applied: 0, Entries: []transactionEntry{{
			Path: "config.env", Action: "add", Existed: false,
			AfterDigest: digestBytes([]byte("DEV_UID=2233\n")), AfterMode: 0o600,
		}},
	}
	if err := writeTransaction(configHome, tx); err != nil {
		t.Fatal(err)
	}
	if err := Recover(configHome); err == nil ||
		!strings.Contains(err.Error(), "refusing to overwrite") {
		t.Fatalf("recovery overwrote an external edit or returned the wrong error: %v", err)
	}
	assertSyncTestFile(t, target, "DEV_UID=2299\n", 0o600)
	if _, err := os.Lstat(TransactionPath(configHome)); err != nil {
		t.Fatalf("failed recovery discarded its journal: %v", err)
	}
}

func TestEnsureHostIDRepairsLegacyConfigurationRootMode(t *testing.T) {
	configHome := filepath.Join(testkit.TempDir(t), "config")
	if err := os.MkdirAll(configHome, 0o775); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(configHome, 0o775); err != nil {
		t.Fatal(err)
	}
	hostID, err := EnsureHostID(configHome, map[string]string{"SUBYARD_HOST_ID": "owner-a"})
	if err != nil || hostID != "owner-a" {
		t.Fatalf("HostID bootstrap failed: hostID=%q err=%v", hostID, err)
	}
	info, err := os.Stat(configHome)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("configuration root mode = %o, want 0700", info.Mode().Perm())
	}
	if resolved, pending, err := ResolveHostID(configHome, nil); err != nil || pending || resolved != "owner-a" {
		t.Fatalf("persisted HostID did not resolve: hostID=%q pending=%v err=%v",
			resolved, pending, err)
	}
}

func TestHostIDRenameUpdatesIdentityAndManifestAtomically(t *testing.T) {
	configHome := testkit.TempDir(t)
	writeSyncTestFile(t, HostIDPath(configHome), "owner-a\n", 0o600)
	manifest := Manifest{
		SchemaVersion: manifestSchema, Generation: 3,
		SourceID: strings.Repeat("a", 64), SourceCommit: strings.Repeat("b", 40),
		HostID: "owner-a", SourceSchema: sourceSchema, SourceDigest: strings.Repeat("c", 64),
	}
	payload, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	writeSyncTestFile(t, ManifestPath(configHome), string(append(payload, '\n')), 0o600)

	plan, err := PrepareHostIDRename(configHome, "owner-b")
	if err != nil {
		t.Fatal(err)
	}
	if plan.OldHostID != "owner-a" || plan.NewHostID != "owner-b" || !plan.ManifestChanged {
		t.Fatalf("unexpected rename plan: %#v", plan)
	}
	if err := ApplyHostIDRename(plan); err != nil {
		t.Fatal(err)
	}
	assertSyncTestFile(t, HostIDPath(configHome), "owner-b\n", 0o600)
	updated, err := readManifest(configHome)
	if err != nil {
		t.Fatal(err)
	}
	if updated.HostID != "owner-b" || updated.Generation != 3 || updated.SourceDigest != manifest.SourceDigest {
		t.Fatalf("manifest migration changed unrelated state: %#v", updated)
	}
	if err := ApplyHostIDRename(plan); !errors.Is(err, ErrPlanStale) {
		t.Fatalf("stale rename plan was accepted: %v", err)
	}
}

func TestHostIDRenameRejectsUnsafeAndNoopNames(t *testing.T) {
	configHome := testkit.TempDir(t)
	writeSyncTestFile(t, HostIDPath(configHome), "owner-a\n", 0o600)
	for _, candidate := range []string{"owner-a", "", "../owner-b", "owner/b"} {
		if _, err := PrepareHostIDRename(configHome, candidate); err == nil {
			t.Fatalf("rename candidate %q was accepted", candidate)
		}
	}
	assertSyncTestFile(t, HostIDPath(configHome), "owner-a\n", 0o600)
}

func TestHostIDRenameRecoveryUsesHostIDAsCommitPoint(t *testing.T) {
	for _, test := range []struct {
		name         string
		published    bool
		wantHostID   string
		wantManifest string
	}{
		{name: "rollback before identity publish", wantHostID: "owner-a", wantManifest: "owner-a"},
		{name: "finish after identity publish", published: true, wantHostID: "owner-b", wantManifest: "owner-b"},
	} {
		t.Run(test.name, func(t *testing.T) {
			configHome := testkit.TempDir(t)
			writeSyncTestFile(t, HostIDPath(configHome), "owner-a\n", 0o600)
			manifest := Manifest{
				SchemaVersion: manifestSchema, Generation: 2,
				SourceID: strings.Repeat("a", 64), SourceCommit: strings.Repeat("b", 40),
				HostID: "owner-a", SourceSchema: sourceSchema, SourceDigest: strings.Repeat("c", 64),
			}
			payload, err := json.MarshalIndent(manifest, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			writeSyncTestFile(t, ManifestPath(configHome), string(append(payload, '\n')), 0o600)
			plan, err := PrepareHostIDRename(configHome, "owner-b")
			if err != nil {
				t.Fatal(err)
			}
			journal := hostIDRenameJournal{
				SchemaVersion: hostIDRenameSchema, OldHostID: plan.OldHostID, NewHostID: plan.NewHostID,
				HostIDDigest: plan.hostIDDigest, ManifestDigest: plan.manifestDigest,
				ManifestWasPresent: true, ManifestBefore: plan.manifestBefore, ManifestAfter: plan.manifestAfter,
			}
			if err := writeHostIDRenameJournal(configHome, journal); err != nil {
				t.Fatal(err)
			}
			writeSyncTestFile(t, ManifestPath(configHome), string(plan.manifestAfter), 0o600)
			if test.published {
				writeSyncTestFile(t, HostIDPath(configHome), "owner-b\n", 0o600)
			}
			if err := recoverHostIDRename(configHome); err != nil {
				t.Fatal(err)
			}
			resolved, pending, err := ResolveHostID(configHome, nil)
			if err != nil || pending || resolved != test.wantHostID {
				t.Fatalf("identity recovery = %q pending=%v err=%v", resolved, pending, err)
			}
			updated, err := readManifest(configHome)
			if err != nil || updated.HostID != test.wantManifest {
				t.Fatalf("manifest recovery = %#v err=%v", updated, err)
			}
			if _, err := os.Lstat(HostIDRenameTransactionPath(configHome)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("rename journal survived recovery: %v", err)
			}
		})
	}
}

func TestVersionedConfigSyncRecoveryRollsBackUnpublishedHostID(t *testing.T) {
	configHome := filepath.Join(testkit.TempDir(t), "config")
	if err := ensureConfigurationRoot(configHome); err != nil {
		t.Fatal(err)
	}
	writeSyncTestFile(t, HostIDPath(configHome), "owner-a\n", 0o600)
	tx := transaction{
		SchemaVersion: 1, ID: "1-cccccccccccccccc", Phase: "applying",
		PlanDigest: strings.Repeat("a", 64), NewManifestDigest: strings.Repeat("b", 64),
		HostID: "owner-a", InitializeHostID: true,
	}
	if err := ensureDirectory(
		configHome, filepath.Join(configHome, ".sync", "transactions", tx.ID), 0o700,
	); err != nil {
		t.Fatal(err)
	}
	if err := writeTransaction(configHome, tx); err != nil {
		t.Fatal(err)
	}
	if err := Recover(configHome); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(HostIDPath(configHome)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unpublished host ID survived rollback: %v", err)
	}
}

func TestPublicSourceManifestSchemaMatchesRuntime(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	root := filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
	content, err := os.ReadFile(filepath.Join(root, "config", "subyard-config.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		AdditionalProperties bool `json:"additionalProperties"`
		Properties           struct {
			SchemaVersion struct {
				Const int `json:"const"`
			} `json:"schemaVersion"`
			Policy struct {
				MaxProperties int `json:"maxProperties"`
			} `json:"policy"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(content, &schema); err != nil {
		t.Fatal(err)
	}
	if schema.AdditionalProperties || schema.Properties.SchemaVersion.Const != sourceSchema ||
		schema.Properties.Policy.MaxProperties != 0 {
		t.Fatalf("public source schema drifted from runtime: %#v", schema)
	}
}

func TestVersionedConfigSyncUsesOperationLocalProfileCatalog(t *testing.T) {
	repositoryRoot := testkit.TempDir(t)
	profilePath := filepath.Join(repositoryRoot, "config", "profiles", "fixture", "profile.json")
	writeSyncTestFile(t, profilePath, `{
  "schema_version": 1,
  "settings": [{
    "name": "FIXTURE_PORT",
    "type": "port",
    "scopes": ["host", "command"],
    "application": "yard-init",
    "minimum": 1,
    "maximum": 65535,
    "syncable": true
  }]
}
`, 0o600)
	catalog, err := config.LoadCatalog(repositoryRoot)
	if err != nil {
		t.Fatal(err)
	}

	fixture := newSyncFixture(t, "owner-a")
	fixture.root = repositoryRoot
	fixture.writeSource("hosts/owner-a/config.env", "FIXTURE_PORT=2345\n")
	fixture.commit("profile setting")

	snapshot, err := readSource(fixture.options(false), fixture.hostID, catalog)
	if err != nil {
		t.Fatal(err)
	}
	applications := snapshot.files[gitSettingsPath("config.env")].Applications
	if len(applications) != 1 || applications[0] != config.SettingYardInit {
		t.Fatalf("profile setting applications = %v, want [%s]", applications, config.SettingYardInit)
	}
	environment := candidateEnvironment(map[string]string{
		"FIXTURE_PORT": "2345", "UNRELATED": "kept",
	}, fixture.configHome, catalog)
	if _, exists := environment["FIXTURE_PORT"]; exists || environment["UNRELATED"] != "kept" {
		t.Fatalf("candidate environment did not remove catalog settings: %v", environment)
	}

	fixture.writeSource("hosts/owner-a/config.env", "FIXTURE_PORT=invalid\n")
	fixture.commit("invalid profile setting")
	if _, err := readSource(fixture.options(false), fixture.hostID, catalog); err == nil ||
		!strings.Contains(err.Error(), "hosts/owner-a/config.env:1: FIXTURE_PORT") ||
		!strings.Contains(err.Error(), "invalid port value") {
		t.Fatalf("invalid profile setting error = %v", err)
	}
}

type syncFixture struct {
	t            *testing.T
	root         string
	source       string
	configHome   string
	operatorHome string
	hostID       string
	configDir    string
	fileSettings []config.FileSettingMapping
}

func newSyncFixture(t *testing.T, hostID string) *syncFixture {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	root := filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
	base := testkit.TempDir(t)
	// A shipped fixture template supplies distinct transport defaults without
	// creating a local yard definition. Source-only deletion remains covered.
	fixtureConfig := filepath.Join(base, "config")
	if err := os.MkdirAll(filepath.Join(fixtureConfig, "yards", "profiles"), 0o700); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(root, "config"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() == "profiles" {
			// Package resolution rejects symlinks below the selected config root.
			sourceProfiles := filepath.Join(root, "config", "profiles")
			fixtureProfiles := filepath.Join(fixtureConfig, "profiles")
			if err := os.CopyFS(fixtureProfiles, os.DirFS(sourceProfiles)); err != nil {
				t.Fatal(err)
			}
			// CopyFS applies the umask; restore exact source modes for preset checks.
			if err := filepath.WalkDir(sourceProfiles, func(path string, entry os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				info, err := entry.Info()
				if err != nil {
					return err
				}
				relative, err := filepath.Rel(sourceProfiles, path)
				if err != nil {
					return err
				}
				return os.Chmod(filepath.Join(fixtureProfiles, relative), info.Mode().Perm())
			}); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if entry.Name() != "yards" {
			if err := os.Symlink(filepath.Join(root, "config", entry.Name()), filepath.Join(fixtureConfig, entry.Name())); err != nil {
				t.Fatal(err)
			}
		}
	}
	templates, err := os.ReadDir(filepath.Join(root, "config", "yards", "profiles"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range templates {
		if err := os.Symlink(filepath.Join(root, "config", "yards", "profiles", entry.Name()), filepath.Join(fixtureConfig, "yards", "profiles", entry.Name())); err != nil {
			t.Fatal(err)
		}
	}
	writeSyncTestFile(t, filepath.Join(fixtureConfig, "yards", "profiles", "sync-fixture.env"), "SSH_PORT=2234\n", 0o600)
	source := filepath.Join(base, "source")
	if err := os.MkdirAll(source, 0o700); err != nil {
		t.Fatal(err)
	}
	runSyncGit(t, source, "init", "-q")
	writeSyncTestFile(t, filepath.Join(source, "subyard-config.json"),
		"{\n  \"schemaVersion\": 1\n}\n", 0o600)
	operatorHome := filepath.Join(base, "home")
	configHome := filepath.Join(operatorHome, ".config", "subyard")
	environment := map[string]string{
		"SUBYARD_CONFIG_HOME": configHome,
		"SUBYARD_HOME":        filepath.Join(operatorHome, ".subyard"),
		"SUBYARD_HOST_ID":     hostID,
	}
	loaded, err := config.Load(config.LoadOptions{
		RepositoryRoot: root, OperatorHome: operatorHome,
		Environment: environment,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &syncFixture{
		t: t, root: root, source: source, configHome: configHome,
		operatorHome: operatorHome, hostID: hostID, configDir: fixtureConfig,
		fileSettings: config.SyncableFileMappings(loaded),
	}
}

func (fixture *syncFixture) writeSource(relative, content string) {
	fixture.t.Helper()
	if strings.Contains(relative, "/yards/") && filepath.Base(relative) == "config.env" && strings.Contains(content, "DEV_UID=") && !strings.Contains(content, "YARD_TEMPLATE=") {
		content += "YARD_TEMPLATE=sync-fixture\n"
	}
	writeSyncTestFile(fixture.t, filepath.Join(fixture.source, relative), content, 0o600)
}

func (fixture *syncFixture) commit(message string) {
	fixture.t.Helper()
	runSyncGit(fixture.t, fixture.source, "add", "-A")
	runSyncGit(fixture.t, fixture.source,
		"-c", "user.name=Subyard Test", "-c", "user.email=test@invalid",
		"commit", "-q", "-m", message)
}

func (fixture *syncFixture) options(adopt bool) Options {
	return Options{
		SourceRoot: fixture.source, ConfigHome: fixture.configHome,
		RepositoryRoot: fixture.root, OperatorHome: fixture.operatorHome,
		Environment: map[string]string{
			"SUBYARD_CONFIG_HOME": fixture.configHome,
			"SUBYARD_CONFIG_DIR":  fixture.configDir,
			"SUBYARD_HOME":        filepath.Join(fixture.operatorHome, ".subyard"),
			"SUBYARD_HOST_ID":     fixture.hostID,
		},
		FileSettings: fixture.fileSettings, Adopt: adopt,
	}
}

func runSyncGit(t *testing.T, directory string, arguments ...string) {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", directory}, arguments...)...)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(arguments, " "), err, output)
	}
}

func writeSyncTestFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, path, []byte(content), mode)
}

func assertSyncTestFile(t *testing.T, path, expected string, mode os.FileMode) {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(content), "YARD_TEMPLATE=sync-fixture\n") && !strings.Contains(expected, "YARD_TEMPLATE=") {
		expected += "YARD_TEMPLATE=sync-fixture\n"
	}
	if string(content) != expected {
		t.Fatalf("%s content=%q want=%q", path, content, expected)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != mode {
		t.Fatalf("%s mode=%04o want=%04o", path, info.Mode().Perm(), mode)
	}
}

func TestVersionedConfigSyncDefaultYardAssets(t *testing.T) {
	fixture := newSyncFixture(t, "owner-a")
	relative := "yards/default/overrides/agents/codex/rules/repo.rules"
	fixture.writeSource("hosts/owner-a/"+relative, "default rules\n")
	fixture.commit("default yard file override")
	plan, err := BuildPlan(fixture.options(false))
	if err != nil {
		t.Fatal(err)
	}
	if err := Apply(plan); err != nil {
		t.Fatal(err)
	}
	assertSyncTestFile(t, filepath.Join(fixture.configHome, config.GitSettingsRelativePath, relative), "default rules\n", 0o644)
	if _, err := os.Stat(filepath.Join(fixture.configHome, config.GitSettingsRelativePath, "yards/default/config.env")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("asset-only default created scalar settings: %v", err)
	}
}

func TestHostIDDiagnosticsDoNotRenderInvalidIdentity(t *testing.T) {
	root := testkit.TempDir(t)
	path := HostIDPath(root)
	testkit.WriteFile(t, path, []byte("SECRET_HOST_ID\n\x1b[31m"), 0600)
	_, _, err := ResolveHostID(root, nil)
	diagnostic, ok := config.OwnerSourceDiagnostic(err)
	if !ok || !strings.Contains(diagnostic, "invalid owner host ID") || strings.Contains(diagnostic, "SECRET_HOST_ID") || strings.Contains(err.Error(), "SECRET_HOST_ID") {
		t.Fatal(diagnostic, err)
	}
	testkit.WriteFile(t, path, []byte("owner\n"), 0644)
	if hostID, _, err := ResolveHostID(root, nil); err != nil || hostID != "owner" {
		t.Fatalf("readable host ID was not repaired: %q %v", hostID, err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("host ID mode = %v (%v)", info.Mode(), err)
	}
	// Another hard link keeps a broader host ID from being repaired.
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(path, path+".alias"); err != nil {
		t.Fatal(err)
	}
	_, _, err = ResolveHostID(root, nil)
	diagnostic, ok = config.OwnerSourceDiagnostic(err)
	if !ok || !strings.Contains(diagnostic, "observed mode=0644, required no group or other access") {
		t.Fatal(diagnostic, err)
	}
}

func TestSourceExecutableDiagnosticEscapesPathAndOmitsContents(t *testing.T) {
	root := testkit.TempDir(t)
	path := filepath.Join(root, "tool\n\x1b.sh")
	testkit.WriteFile(t, path, []byte("SECRET_CONTENT"), 0620)
	content, err := readSourceFile(root, path, 1024)
	diagnostic, ok := config.OwnerSourceDiagnostic(err)
	if len(content) != 0 || !ok || !strings.Contains(diagnostic, "mode=0620") || !strings.Contains(diagnostic, "mask=0022") || strings.ContainsAny(diagnostic, "\n\x1b") || strings.Contains(diagnostic, "SECRET_CONTENT") || strings.Contains(err.Error(), root) {
		t.Fatal(diagnostic, err)
	}
	_, err = readSourceFile(root, filepath.Join(root, "missing"), 1024)
	var pathError *os.PathError
	if !errors.Is(err, os.ErrNotExist) || !errors.As(err, &pathError) {
		t.Fatal("source read cause lost", err)
	}
	ancestor := filepath.Join(root, "link")
	if err := os.Symlink(root, ancestor); err != nil {
		t.Fatal(err)
	}
	_, err = readSourceFile(root, filepath.Join(ancestor, "asset"), 1024)
	diagnostic, ok = config.OwnerSourceDiagnostic(err)
	if !ok || !strings.Contains(diagnostic, "non-directory or symlink ancestor") || !strings.Contains(diagnostic, "required type=directory") || !strings.Contains(diagnostic, "asset") || strings.Contains(err.Error(), root) {
		t.Fatal("source ancestor facts or provenance lost", diagnostic, err)
	}
}

// A persisted profile-only assignment in versioned configuration is synced as
// is: the loader ignores and reports it, so sync never refuses it.
func TestVersionedConfigSyncKeepsIgnoredProfileOnlyAssignments(t *testing.T) {
	fixture := newSyncFixture(t, "owner-a")
	fixture.writeSource("hosts/owner-a/config.env", "DEV_UID=2233\nYARD_DEVICES=gpu\n")
	fixture.commit("legacy device")
	plan, err := BuildPlan(fixture.options(false))
	if err != nil {
		t.Fatalf("sync refused an ignored profile-only assignment: %v", err)
	}
	if err := Apply(plan); err != nil {
		t.Fatal(err)
	}
	assertSyncTestFile(t, filepath.Join(fixture.configHome, config.GitSettingsRelativePath, "config.env"), "DEV_UID=2233\nYARD_DEVICES=gpu\n", 0o600)

	// Source syntax applies to ignored settings too.
	failing := newSyncFixture(t, "owner-a")
	failing.writeSource("hosts/owner-a/config.env", "DEV_UID=2233\nYARD_DEVICES=\"${LIMITS_MEMORY:?required}\"\n")
	failing.commit("failing legacy device")
	_, err = BuildPlan(failing.options(false))
	var source *config.SourceError
	if !errors.As(err, &source) || source.Path != "hosts/owner-a/config.env" || source.Line != 2 ||
		!strings.Contains(source.Reason, "only literal values") || strings.Contains(err.Error(), "LIMITS_MEMORY") {
		t.Fatalf("sync did not safely identify the nonliteral setting: %v", err)
	}
}

// Effective cross-setting checks run only on yards whose Git inputs were all
// read; refused Git inputs never turn upstream values into spurious refusals.
func TestVersionedConfigSyncUnexpectedSourcePathKeepsEffectiveChecks(t *testing.T) {
	const crossSetting = "require YARD_KIND=vm"
	const unexpected = "source entry: unexpected source path"
	for _, test := range []struct{ stray, refusal string }{
		{"shared/notes.txt", "shared source: " + unexpected},
		{"shared/overrides/notes.txt", "shared source: overrides: " + unexpected},
		{"hosts/owner-a/notes.txt", `owner host "owner-a": ` + unexpected},
		{"hosts/owner-a/yards/demo/notes.txt", "yard demo: " + unexpected},
		{"hosts/owner-a/yards/demo/overrides/notes.txt", "yard demo overrides: " + unexpected},
	} {
		t.Run(test.stray, func(t *testing.T) {
			fixture := newSyncFixture(t, "owner-a")
			fixture.writeSource("shared/config.env", "E2E_VM_CPU=2\n")
			fixture.writeSource("hosts/owner-a/yards/demo/config.env", "DEV_UID=2233\nDEV_SUDO=yes\n")
			fixture.commit("demo yard")
			plan, err := BuildPlan(fixture.options(true))
			if err != nil {
				t.Fatal(err)
			}
			if err := Apply(plan); err != nil {
				t.Fatal(err)
			}
			fixture.writeSource(test.stray, "note\n")
			fixture.commit("stray path")
			// The local VM setting conflicts with the non-VM demo yard read from Git.
			writeSyncTestFile(t, filepath.Join(fixture.configHome, "yards/demo/config.env"), "VM_PIN_IPV4=1\n", 0o600)
			_, err = BuildPlan(fixture.options(false))
			if err == nil {
				t.Fatal("unexpected source path was accepted")
			}
			for _, text := range []string{test.refusal, crossSetting} {
				if !strings.Contains(err.Error(), text) {
					t.Fatalf("missing %q in %v", text, err)
				}
			}
		})
	}
}

// One override tree reports every independent asset refusal.
func TestVersionedConfigSyncReportsEveryOverrideAssetRefusal(t *testing.T) {
	fixture := newSyncFixture(t, "owner-a")
	fixture.writeSource("hosts/owner-a/config.env", "")
	fixture.writeSource("hosts/owner-a/overrides/agents/future/notes.txt", "api_key=\"must-not-be-versioned either\"\n")
	fixture.writeSource("hosts/owner-a/overrides/agents/codex/config.toml", "api_key=\"must-not-be-versioned\"\n")
	fixture.commit("two asset refusals")
	_, err := BuildPlan(fixture.options(false))
	if err == nil {
		t.Fatal("refused override assets were accepted")
	}
	for _, text := range []string{
		"future/notes.txt appears to contain secret material",
		`owner host "owner-a" overrides: codex/config.toml`,
		"secret material",
	} {
		if !strings.Contains(err.Error(), text) {
			t.Fatalf("missing %q in %v", text, err)
		}
	}
}

func TestVersionedConfigSyncSkipsEffectiveChecksForUnreadGitInputs(t *testing.T) {
	const vmYard = "DEV_UID=2233\nYARD_KIND=vm\nDEV_SUDO=no\n"
	const spurious = "require YARD_KIND=vm"
	for _, test := range []struct {
		name         string
		shared, yard string
		change       func(*syncFixture)
		want         []string
		invalidLocal bool
	}{
		{"refused yard file", "", vmYard, func(f *syncFixture) {
			f.writeSource("hosts/owner-a/yards/demo/config.env", "DEV_UID=2233\nYARD_KIND=vm\nDEV_SUDO=invalid\n")
			f.commit("invalid yard")
		}, []string{"hosts/owner-a/yards/demo/config.env:3: DEV_SUDO"}, false},
		{"refused shared file", "E2E_VM_CPU=2\n", vmYard, func(f *syncFixture) {
			f.writeSource("shared/config.env", "E2E_VM_CPU=invalid\n")
			f.commit("invalid shared")
		}, []string{"shared/config.env:1: E2E_VM_CPU"}, true},
		{"refused yard asset", "", vmYard, func(f *syncFixture) {
			f.writeSource("hosts/owner-a/yards/demo/overrides/agents/codex/config.toml", "api_key=\"must-not-be-versioned\"\n")
			f.commit("secret yard asset")
		}, []string{"yard demo overrides: codex/config.toml", "secret material"}, false},
		{"dirty checkout", "", vmYard, func(f *syncFixture) {
			f.writeSource("hosts/owner-a/yards/demo/config.env", vmYard+"GIT_USER_NAME=Jane\n")
		}, []string{"changes in managed paths"}, true},
		{"unreadable owner subtree", "", vmYard, func(f *syncFixture) {
			runSyncGit(t, f.source, "rm", "-q", "-r", "hosts/owner-a")
			f.writeSource("hosts/owner-a", "not a directory\n")
			f.commit("replace owner subtree")
		}, []string{`owner host "owner-a"`}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newSyncFixture(t, "owner-a")
			if test.shared != "" {
				fixture.writeSource("shared/config.env", test.shared)
			}
			fixture.writeSource("hosts/owner-a/yards/demo/config.env", test.yard)
			fixture.commit("vm yard")
			plan, err := BuildPlan(fixture.options(true))
			if err != nil {
				t.Fatal(err)
			}
			if err := Apply(plan); err != nil {
				t.Fatal(err)
			}
			// The local VM setting is valid only together with YARD_KIND=vm from Git.
			writeSyncTestFile(t, filepath.Join(fixture.configHome, "yards/demo/config.env"), "VM_PIN_IPV4=1\n", 0o600)
			if _, err := BuildPlan(fixture.options(false)); err != nil {
				t.Fatalf("baseline candidate: %v", err)
			}
			test.change(fixture)
			want := test.want
			if test.invalidLocal {
				// Per-file checks of local inputs still run.
				writeSyncTestFile(t, filepath.Join(fixture.configHome, "yards/default/config.env"), "SSH_PORT=invalid\n", 0o600)
				want = append(want, "yards/default/config.env:1: SSH_PORT")
			}
			_, err = BuildPlan(fixture.options(false))
			if err == nil || strings.Contains(err.Error(), spurious) {
				t.Fatalf("refusal = %v", err)
			}
			for _, text := range want {
				if !strings.Contains(err.Error(), text) {
					t.Fatalf("missing %q in %v", text, err)
				}
			}
		})
	}
}

func TestEnsureHostIDFollowsSymlinkedConfigurationRoot(t *testing.T) {
	target := filepath.Join(testkit.TempDir(t), "elsewhere")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o755); err != nil {
		t.Fatal(err)
	}
	configHome := filepath.Join(testkit.TempDir(t), "config")
	if err := os.Symlink(target, configHome); err != nil {
		t.Fatal(err)
	}
	hostID, err := EnsureHostID(configHome, map[string]string{"SUBYARD_HOST_ID": "owner-a"})
	if err != nil || hostID != "owner-a" {
		t.Fatalf("symlinked configuration root: hostID=%q err=%v", hostID, err)
	}
	if info, err := os.Stat(target); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("link target not repaired: %v %v", info, err)
	}
	if content, err := os.ReadFile(filepath.Join(target, "host-id")); err != nil || string(content) != "owner-a\n" {
		t.Fatalf("host-id not written through the link: %q %v", content, err)
	}
}

func recoverHostIDRename(configHome string) error {
	plan, pending, err := AssessHostIDRenameRecovery(configHome)
	if err != nil || !pending {
		return err
	}
	return RecoverHostIDRenameExact(plan)
}
