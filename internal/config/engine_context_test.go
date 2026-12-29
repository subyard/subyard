package config

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/testkit"
)

// A setting that a command cannot set must survive a second load of the same
// engine process, and must not follow it to another yard.
func TestSettingWithoutCommandScopeStaysWithItsYard(t *testing.T) {
	root := syntheticResourceRoot(t)
	profile := filepath.Join(root, "config/profiles/closing")
	writeFixture(t, filepath.Join(profile, "profile.json"), `{"schema_version":1,"settings":[{"name":"FIXTURE_ACCESS","type":"string","enum":["open","closed"],"scopes":["shipped","yard"],"application":"yard-init","default":"open"}]}`)
	home := testkit.TempDir(t)
	configHome := filepath.Join(home, "settings")
	writeFixture(t, filepath.Join(configHome, "yards/closed/config.env"), "FIXTURE_ACCESS=closed\n")
	writeFixture(t, filepath.Join(configHome, "yards/open/config.env"), "DEV_SUDO=no\n")
	load := func(yard string, environment map[string]string) (Loaded, error) {
		environment["SUBYARD_CONFIG_HOME"] = configHome
		return Load(LoadOptions{RepositoryRoot: root, OperatorHome: home, YardName: yard, Environment: environment})
	}
	for _, loadedBefore := range []string{"", "1"} { // a child process, the same process
		for yard, value := range map[string]string{"open": "open", "closed": "closed"} {
			for _, inherited := range []string{"open", "closed"} {
				loaded, err := load(yard, map[string]string{"SUBYARD_ENGINE_CONTEXT": "1", "SUBYARD_CONFIG_LOADED": loadedBefore, "FIXTURE_ACCESS": inherited})
				if err != nil || loaded.Environment["FIXTURE_ACCESS"] != value {
					t.Fatalf("%s after %s: %q %v", yard, inherited, loaded.Environment["FIXTURE_ACCESS"], err)
				}
			}
		}
	}
	if _, err := load("open", map[string]string{"FIXTURE_ACCESS": "closed"}); err == nil || !strings.Contains(err.Error(), "not allowed in command scope") {
		t.Fatalf("a command override was not refused: %v", err)
	}
}
