package tests

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestAndroidShippedSettings(t *testing.T) {
	root := filepath.Clean(filepath.Join("..", "..", "..", ".."))
	catalog, err := config.LoadCatalog(root)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"ADB_CONSOLE_EMULATOR_PORT": "5554", "ADB_EMULATOR_PORT": "5555", "ADB_PROXY_PORT": "15555"} {
		definition, ok := catalog.LookupSetting(name)
		if !ok || !definition.HasDefault || definition.Default != want || definition.Application != config.SettingNextCommand {
			t.Fatalf("%s = %#v", name, definition)
		}
	}
}

// The emulator renderer is a typed per-yard field. The profile passes its
// effective value through; its own fallback matches the shipped default.
func TestAndroidEmulatorGPUIsATypedPerYardField(t *testing.T) {
	root := filepath.Clean(filepath.Join("..", "..", "..", ".."))
	catalog, err := config.LoadCatalog(root)
	if err != nil {
		t.Fatal(err)
	}
	definition, ok := catalog.LookupSetting("EMULATOR_GPU")
	if !ok || !definition.HasDefault || definition.Default != "software-gles" || definition.Application != config.SettingYardInit ||
		strings.Join(definition.Enum, " ") != "software-gles software host" || definition.Owner != "profile:android" {
		t.Fatalf("EMULATOR_GPU = %#v", definition)
	}
	scopes := []string{}
	for _, scope := range definition.Scopes {
		scopes = append(scopes, string(scope))
	}
	if !slices.Contains(scopes, "yard") || !slices.Contains(scopes, "host") {
		t.Fatalf("EMULATOR_GPU scopes = %v", scopes)
	}
	path := filepath.Join("..", "profile.conf")
	source, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"", "software-gles", "software", "host"} {
		base := map[string]string{}
		if value != "" {
			base["EMULATOR_GPU"] = value
		}
		values, err := config.EvaluateAssignments(strings.NewReader(string(source)), path, base)
		if err != nil {
			t.Fatal(err)
		}
		want := value
		if want == "" {
			want = definition.Default
		}
		if values["EMULATOR_GPU"] != want || values["YARD_DEVICES"] != "kvm" {
			t.Fatalf("EMULATOR_GPU=%q evaluates to %q devices=%q", value, values["EMULATOR_GPU"], values["YARD_DEVICES"])
		}
	}
}

// The pool size is a typed setting; its value in each scope reaches the provision
// hook, and values outside 1..32 are refused where they are written.
func TestAndroidEmulatorPoolSizeReachesProvisionFromEveryScope(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", "..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := profile.ResolvePackage(root, "android")
	if err != nil {
		t.Fatal(err)
	}
	load := func(t *testing.T, scopes map[string]string) (config.Loaded, error) {
		home := testkit.TempDir(t)
		configHome := filepath.Join(home, "config")
		environment := map[string]string{"SUBYARD_CONFIG_HOME": configHome}
		settings := map[string]string{"host": "", "yard": "ENVIRONMENT_PROFILES=android\n"}
		for scope, value := range scopes {
			if scope == "command" {
				environment["EMULATOR_POOL_SIZE"] = value
			} else {
				settings[scope] += "EMULATOR_POOL_SIZE=" + value + "\n"
			}
		}
		for scope, path := range map[string]string{"host": "config.env", "yard": "yards/default/config.env"} {
			path = filepath.Join(configHome, path)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			testkit.WriteFile(t, path, []byte(settings[scope]), 0o600)
		}
		return config.Load(config.LoadOptions{RepositoryRoot: root, OperatorHome: home, Environment: environment})
	}
	for _, test := range []struct {
		name, want string
		scopes     map[string]string
	}{
		{"shipped", "2", nil},
		{"host", "3", map[string]string{"host": "3"}},
		{"yard over host", "32", map[string]string{"host": "3", "yard": "32"}},
		{"command over yard", "1", map[string]string{"host": "3", "yard": "32", "command": "1"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			loaded, err := load(t, test.scopes)
			if err != nil {
				t.Fatal(err)
			}
			binding, err := config.ProfileProvisionBinding(pkg, loaded.Environment)
			if err != nil {
				t.Fatal(err)
			}
			if trace := loaded.Settings["EMULATOR_POOL_SIZE"]; trace.EffectiveValue != test.want ||
				binding.Environment["EMULATOR_POOL_SIZE"] != test.want {
				t.Fatalf("effective=%q hook=%q want=%q", trace.EffectiveValue, binding.Environment["EMULATOR_POOL_SIZE"], test.want)
			}
		})
	}
	for _, value := range []string{"0", "33", "-1", "two", "2.5"} {
		for _, scope := range []string{"host", "yard", "command"} {
			t.Run("refused/"+scope+"/"+value, func(t *testing.T) {
				_, err := load(t, map[string]string{scope: value})
				if err == nil || !strings.Contains(err.Error(), "EMULATOR_POOL_SIZE") || !strings.Contains(err.Error(), "1..32") {
					t.Fatalf("%s %q: %v", scope, value, err)
				}
			})
		}
	}
}

// The Gradle retention is typed like the pool size, whose test covers the scopes.
func TestAndroidGradleRetentionReachesProvision(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", "..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := profile.ResolvePackage(root, "android")
	if err != nil {
		t.Fatal(err)
	}
	for value, want := range map[string]string{"": "3", "1": "1", "365": "365", "0": "", "366": "", "3d": ""} {
		environment := map[string]string{"SUBYARD_CONFIG_HOME": testkit.TempDir(t), "ENVIRONMENT_PROFILES": "android"}
		if value != "" {
			environment["GRADLE_CACHE_RETENTION_DAYS"] = value
		}
		loaded, err := config.Load(config.LoadOptions{RepositoryRoot: root, OperatorHome: testkit.TempDir(t), Environment: environment})
		if want == "" {
			if err == nil || !strings.Contains(err.Error(), "GRADLE_CACHE_RETENTION_DAYS") || !strings.Contains(err.Error(), "1..365") {
				t.Fatalf("%q: %v", value, err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		binding, err := config.ProfileProvisionBinding(pkg, loaded.Environment)
		if err != nil {
			t.Fatal(err)
		}
		if got := binding.Environment["GRADLE_CACHE_RETENTION_DAYS"]; got != want {
			t.Fatalf("%q reaches the hook as %q", value, got)
		}
	}
}

func TestAndroidJDKPathsFollowConfiguredMajor(t *testing.T) {
	path := filepath.Join("..", "profile.conf")
	source, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	values, err := config.EvaluateAssignments(strings.NewReader(strings.ReplaceAll(string(source), "JDK_VERSION=17", "JDK_VERSION=21")), path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if values["JAVA_HOME"] != "/opt/jdk-21" {
		t.Fatalf("JAVA_HOME = %q", values["JAVA_HOME"])
	}
	if !strings.Contains(":"+values["PATH"]+":", ":/opt/jdk-21/bin:") {
		t.Fatalf("PATH = %q", values["PATH"])
	}
	if !strings.Contains(" "+values["ENV_MOUNTS"]+" ", " /opt/jdk-21:/opt/jdk-21:ro ") {
		t.Fatalf("ENV_MOUNTS = %q", values["ENV_MOUNTS"])
	}
}
