package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/testkit"
)

const portCollision = "WEB_PREVIEW_HOST_PORT collides with SSH_PORT; choose another port"

type refusalCase struct {
	name        string
	yard        string
	files       map[string]string // below the config home
	environment map[string]string
	want        []string // every refusal, in the reported order
}

func refusalFixtureRoot(t *testing.T) string {
	t.Helper()
	root := integrationCatalogFixture(t, `{"schema_version":1,"command":"sample","settings":[
{"name":"SAMPLE_BASE_PORT","type":"port","scopes":["shipped","host","yard","command"],"application":"yard-init","minimum":1024,"maximum":65535,"optional":true},
{"name":"SAMPLE_PORT","type":"port","scopes":["shipped","host","yard","command"],"application":"yard-init","minimum":1024,"maximum":65535,"optional":true,"host_listener":true,"default_from":{"setting":"SAMPLE_BASE_PORT","offset":1}}]}`)
	for name, scope := range map[string]string{"broken": "unknown", "healthy": "shared"} {
		setting := strings.ToUpper(name) + "_PORT"
		writeCatalogProfile(t, root, name, `{"schema_version":1,"settings":[{"name":"`+setting+`","type":"port","scopes":["shipped","host","yard","command"],"application":"next-command","minimum":1,"maximum":65535,"optional":true,"host_listener":true}]}`)
		testkit.WriteFile(t, filepath.Join(root, "config", "profiles", name, "profile.conf"), []byte("PROVISION_SCOPE="+scope+"\n"), 0o644)
	}
	core := filepath.Join(root, "config", "subyard.env")
	content, err := os.ReadFile(core)
	if err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, core, append(content, "SAMPLE_BASE_PORT=5000\n"...), 0o600)
	templates := filepath.Join(root, "config", "yards", "profiles")
	if err := os.MkdirAll(templates, 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(templates, "closed.env"), []byte("ALLOWS_HOST_ACCESS=false\n"), 0o600)
	return root
}

func checkRefusals(t *testing.T, cases []refusalCase) {
	t.Helper()
	root := refusalFixtureRoot(t)
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			home := testkit.TempDir(t)
			configHome := filepath.Join(home, ".config", "subyard")
			for path, content := range test.files {
				path = filepath.Join(configHome, path)
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				testkit.WriteFile(t, path, []byte(content), 0o600)
			}
			loaded, err := Load(LoadOptions{RepositoryRoot: root, OperatorHome: home, YardName: test.yard, Environment: test.environment})
			if err == nil {
				t.Fatal("invalid configuration loaded")
			}
			if loaded.Context.YardName != "" || loaded.Environment != nil {
				t.Error("a refused load returned a context")
			}
			if got := strings.Join(Diagnose(configHome, err).Refusals, "\n"); got != strings.Join(test.want, "\n") {
				t.Errorf("refusals:\n%s\nwant:\n%s", got, strings.Join(test.want, "\n"))
			}
		})
	}
}

func TestLoadReportsStagesPastARefusal(t *testing.T) {
	collision := map[string]string{"config.env": "SSH_PORT=2300\nWEB_PREVIEW_HOST_PORT=2300\n"}
	checkRefusals(t, []refusalCase{
		{name: "context refusal keeps the port checks", files: collision,
			environment: map[string]string{"HOST_BASE": "/srv/a", "RESTRICTED_DISK_PATHS": "/srv/b"},
			want:        []string{"HOST_BASE must equal RESTRICTED_DISK_PATHS", portCollision}},
		{name: "refused override leaves its own setting unchecked", files: collision,
			environment: map[string]string{"YARD_KIND": "bogus", "VM_CPU_WEIGHT": "1000"},
			want:        []string{portCollision, "configuration: YARD_KIND (command override): invalid value; must be one of container, vm"}},
		{name: "refused override does not fall back to the lower layer", files: collision,
			environment: map[string]string{"SSH_PORT": "bogus"},
			want:        []string{"configuration: SSH_PORT (command override): invalid port value; must be in range 1..65535"}},
		{name: "unknown integration leaves only integration listeners unchecked", files: collision,
			environment: map[string]string{"CODING_TOOL_INTEGRATIONS": "sample missing", "SAMPLE_PORT": "2300"},
			want:        []string{portCollision, "unknown integration"}},
		{name: "refused profile leaves only its listeners unchecked", files: collision,
			environment: map[string]string{"ENVIRONMENT_PROFILES": "broken healthy", "BROKEN_PORT": "2300", "HEALTHY_PORT": "2300"},
			want: []string{"SSH_PORT collides with HEALTHY_PORT; choose another port", "WEB_PREVIEW_HOST_PORT collides with HEALTHY_PORT; choose another port",
				portCollision, `profile "broken" has an unsupported PROVISION_SCOPE`}},
		{name: "profile refusals are reported beside an earlier one",
			environment: map[string]string{"ENVIRONMENT_PROFILES": "broken", "DEV_UID": "bogus"},
			want:        []string{"configuration: DEV_UID (command override): invalid integer value; must be in range 0..2147483647", `profile "broken" has an unsupported PROVISION_SCOPE`}},
		{name: "underivable port keeps the other collisions", files: collision,
			environment: map[string]string{"SAMPLE_BASE_PORT": ""},
			want:        []string{portCollision, "derived port SAMPLE_PORT has invalid source"}},
	})
}
