package config

import (
	"maps"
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
{"name":"SAMPLE_PORT","type":"port","scopes":["shipped","host","yard","command"],"application":"yard-init","minimum":1024,"maximum":65535,"optional":true,"host_listener":true,"default_from":{"setting":"SAMPLE_BASE_PORT","offset":1}},
{"name":"SAMPLE_NEXT_PORT","type":"port","scopes":["shipped","host","yard","command"],"application":"yard-init","minimum":1024,"maximum":65535,"optional":true,"default_from":{"setting":"SAMPLE_PORT","offset":1}}]}`)
	for name, scope := range map[string]string{"broken": "unknown", "healthy": "shared"} {
		setting := strings.ToUpper(name) + "_PORT"
		writeCatalogProfile(t, root, name, `{"schema_version":1,"settings":[{"name":"`+setting+`","type":"port","scopes":["shipped","host","yard","command"],"application":"next-command","minimum":1,"maximum":65535,"optional":true,"host_listener":true}]}`)
		testkit.WriteFile(t, filepath.Join(root, "config", "profiles", name, "profile.conf"), []byte("PROVISION_SCOPE="+scope+"\n"), 0o644)
	}
	writeCatalogProfile(t, root, "gated", `{"schema_version":1,"disabled_when":{"SHIFT_MODE":"acl"},"settings":[{"name":"GATED_PORT","type":"port","scopes":["shipped","command"],"application":"next-command","minimum":1,"maximum":65535,"optional":true,"host_listener":true}]}`)
	core := filepath.Join(root, "config", "subyard.env")
	content, err := os.ReadFile(core)
	if err != nil {
		t.Fatal(err)
	}
	defaults := strings.NewReplacer("\nHOST_BASE=$SUBYARD_HOME/host\nRESTRICTED_DISK_PATHS=$SUBYARD_HOME/host\n",
		"\n: \"${HOST_BASE:=${RESTRICTED_DISK_PATHS:-$SUBYARD_HOME/host}}\"\n: \"${RESTRICTED_DISK_PATHS:=$SUBYARD_HOME/host}\"\n").Replace(string(content))
	if defaults == string(content) {
		t.Fatal("the fixture has no path defaults")
	}
	testkit.WriteFile(t, core, []byte(defaults+"SAMPLE_BASE_PORT=5000\n"), 0o600)
	testkit.WriteFile(t, filepath.Join(root, "config", "agents.env"), []byte("HOST_LINKS=\"${HOST_LINKS:-}\"\nAGENT_sample_PERSIST=\"link:target\"\n"+
		"AGENT_sample_CONFIG=\"$SUBYARD_CONFIG_DIR/agents/sample/config\"\nAGENT_sample_RULES=\"$SUBYARD_CONFIG_DIR/agents/sample/rules\"\n"), 0o600)
	for _, name := range []string{"config", "rules"} {
		testkit.WriteFile(t, filepath.Join(root, "config", "agents", "sample", name), nil, 0o600)
	}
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
			environment := map[string]string{} // nil would read the process environment
			maps.Copy(environment, test.environment)
			loaded, err := Load(LoadOptions{RepositoryRoot: root, OperatorHome: home, YardName: test.yard, Environment: environment})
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
	const refusedDisk = "configuration: RESTRICTED_DISK_PATHS (command override): invalid path value"
	const refusedTemplate = "configuration: YARD_TEMPLATE (command override): invalid name value"
	collision := map[string]string{"config.env": "SSH_PORT=2300\nWEB_PREVIEW_HOST_PORT=2300\n"}
	yardFile := func(content string) map[string]string {
		return map[string]string{"config.env": collision["config.env"], "yards/work/config.env": content}
	}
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
		{name: "a profile whose policy setting is refused has no listeners",
			environment: map[string]string{"ENVIRONMENT_PROFILES": "gated", "GATED_PORT": "2300", "SSH_PORT": "2300", "SHIFT_MODE": "bogus"},
			want:        []string{"configuration: SHIFT_MODE (command override): invalid value; must be one of shift, acl"}},
		{name: "a port derived from an unknown port is unknown",
			environment: map[string]string{"SAMPLE_BASE_PORT": "bogus"},
			want:        []string{"configuration: SAMPLE_BASE_PORT (command override): invalid port value; must be in range 1024..65535"}},
		{name: "a default expanded from a refused override is unknown", files: collision,
			environment: map[string]string{"RESTRICTED_DISK_PATHS": `bo gus;\!`},
			want:        []string{portCollision, refusedDisk}},
		{name: "a file replaces a default expanded from a refused override", files: map[string]string{"config.env": "HOST_BASE=/home\n"},
			environment: map[string]string{"RESTRICTED_DISK_PATHS": `bo gus;\!`},
			want:        []string{refusedDisk, "host base is too broad"}},
		{name: "a refused template override selects no template", files: collision,
			environment: map[string]string{"YARD_TEMPLATE": "bo gus!", "RESTRICTED_DISK_PATHS": `bo gus;\!`},
			want:        []string{portCollision, refusedDisk, refusedTemplate}},
		{name: "nor for a yard whose file selects none", yard: "work", files: yardFile("SHIFT_MODE=acl\n"),
			environment: map[string]string{"YARD_TEMPLATE": "bo gus!"},
			want:        []string{portCollision, refusedTemplate}},
		{name: "a template refused in the yard file still stops the load", yard: "work", files: yardFile("YARD_TEMPLATE=missing\n"),
			environment: map[string]string{"YARD_TEMPLATE": "bo gus!"},
			want:        []string{refusedTemplate, `unknown YARD_TEMPLATE in "yards/work/config.env"`}},
		{name: "underivable port keeps the other collisions", files: collision,
			environment: map[string]string{"SAMPLE_BASE_PORT": ""},
			want:        []string{portCollision, "derived port SAMPLE_PORT has invalid source"}},
	})
}

func TestLoadReportsTheRestOfARefusedSource(t *testing.T) {
	const (
		ports     = "SSH_PORT=2300\nWEB_PREVIEW_HOST_PORT=2300\n"
		mismatch  = "HOST_BASE must equal RESTRICTED_DISK_PATHS"
		expansion = " (local scalar settings): settings files accept only literal values. Replace the parameter expansion or setting reference with its value"
		garbage   = " (local scalar settings): only variable assignments are allowed"
		badShift  = ": SHIFT_MODE (local scalar settings): invalid value; must be one of shift, acl"
		badPort   = ": SSH_PORT (local scalar settings): invalid port value; must be in range 1..65535"
		yard      = "yards/default/config.env"
		shared    = "overrides/shared/config.env"
	)
	checkRefusals(t, []refusalCase{
		{name: "the other lines of the file still apply", files: map[string]string{"config.env": "SHIFT_MODE=bogus\n" + ports},
			want: []string{"config.env:1" + badShift, portCollision}},
		{name: "a refused line does not fall back to the lower layer", files: map[string]string{"config.env": ports, yard: "SSH_PORT=bogus\n"},
			want: []string{yard + ":1" + badPort}},
		{name: "a higher layer replaces a refused line", files: map[string]string{"config.env": "SSH_PORT=bogus\nWEB_PREVIEW_HOST_PORT=2300\n", yard: "SSH_PORT=2300\n"},
			want: []string{"config.env:1" + badPort, portCollision}},
		{name: "a line that does not parse names its setting", files: map[string]string{"config.env": "SSH_PORT=2300\nWEB_PREVIEW_HOST_PORT=${SSH_PORT}\nHOST_BASE=/srv/a\nRESTRICTED_DISK_PATHS=/srv/b\n"},
			want: []string{"config.env:2: WEB_PREVIEW_HOST_PORT" + expansion, mismatch}},
		{name: "two spellings that disagree leave the setting unknown", files: map[string]string{"config.env": ports + "YARD_KIND=vm\nINSTANCE_TYPE=container\n", yard: "VM_CPU_WEIGHT=1000\n"},
			want: []string{"config.env:4: YARD_KIND (local scalar settings): conflicting legacy and canonical settings", portCollision}},
		{name: "a refused line of an ignored name changes nothing", files: map[string]string{"config.env": "SUBYARD_HOME=${NAME}\nENVIRONMENT_PROFILES=fixture\n", "../../.subyard/resource-endpoints/state.json": "{broken\n"},
			want: []string{"config.env:1" + expansion, "cannot read saved endpoint for fixture.fixture from resource-endpoints/state.json in SUBYARD_HOME"}},
		{name: "an endpoint keyed by yard ID names an unusable identity", files: map[string]string{"config.env": "ENVIRONMENT_PROFILES=fixture\n", "../../.subyard/resource-endpoints/state.json": `{"schema":2,"allocations":[]}`, "yards/default/identity.json/directory": ""},
			want: []string{"cannot read saved endpoint for fixture.fixture from yards/default/identity.json"}},
		{name: "a line without a name can hide any setting of the file", files: map[string]string{"config.env": ports, yard: "garbage\n"},
			want: []string{yard + ":1" + garbage}},
		{name: "a layer above an unread file is known", files: map[string]string{yard: "garbage\n"},
			environment: map[string]string{"SSH_PORT": "2300", "WEB_PREVIEW_HOST_PORT": "2300"},
			want:        []string{yard + ":1" + garbage}},
		{name: "an unterminated quote can hide the following lines", files: map[string]string{"config.env": ports, yard: "SHIFT_MODE='acl\nSSH_PORT=2301\n"},
			want: []string{yard + ":1: SHIFT_MODE (local scalar settings): unterminated quoted assignment"}},
		{name: "it does so beside a refused line", files: map[string]string{"config.env": ports, yard: "DEV_UID=bogus\nHOST_BASE=${NAME}\nSHIFT_MODE='acl\nSSH_PORT=2301\n"},
			want: []string{yard + ":1: DEV_UID (local scalar settings): invalid integer value; must be in range 0..2147483647", yard + ":2: HOST_BASE" + expansion,
				yard + ":3: SHIFT_MODE (local scalar settings): unterminated quoted assignment"}},
		{name: "a quoted expansion can hide the lines it joins", files: map[string]string{"config.env": ports, yard: "SHIFT_MODE=\"${NAME}\nSSH_PORT=2301\"\n"},
			want: []string{yard + ":1: SHIFT_MODE" + expansion}},
		{name: "a misplaced quote can hide the lines it joins", files: map[string]string{"config.env": ports, yard: "SHIFT_MODE='acl\nSSH_PORT='2301\n"},
			want: []string{yard + ":1: SHIFT_MODE (local scalar settings): invalid value; must be one of shift, acl"}},
		{name: "an unreadable file can set any setting of its scope", files: map[string]string{".sync/settings/config.env": ports, "config.env/directory": "", yard: "HOST_BASE=/srv/a\nRESTRICTED_DISK_PATHS=/srv/b\n"},
			want: []string{"config.env (local configuration source): must be a regular non-symlink file", mismatch}},
		{name: "every unusable file override is reported", files: map[string]string{"overrides/host/agents/sample/config/directory": "", "overrides/host/agents/sample/rules/directory": ""},
			want: []string{"overrides/host/agents/sample/config: AGENT_sample_CONFIG (local file settings): must be a regular non-symlink file",
				"overrides/host/agents/sample/rules: AGENT_sample_RULES (local file settings): must be a regular non-symlink file"}},
		{name: "an unusable file override hides the source below it", files: map[string]string{"config.env": "AGENT_sample_CONFIG=/nonexistent/config\n", "yards/default/overrides/agents/sample/config/directory": ""},
			want: []string{"yards/default/overrides/agents/sample/config: AGENT_sample_CONFIG (local file settings): must be a regular non-symlink file"}},
		{name: "a refused removal could have dropped any profile", files: map[string]string{shared: "ENVIRONMENT_PROFILES_ADD=broken\n", "config.env": "ENVIRONMENT_PROFILES_REMOVE=${LIST}\n" + ports, yard: "ENVIRONMENT_PROFILES_REMOVE=healthy\n"},
			want: []string{"config.env:1: ENVIRONMENT_PROFILES_REMOVE" + expansion, portCollision}},
		{name: "an unread selection leaves the derived links unknown", yard: "work",
			files: map[string]string{".sync/settings/overrides/shared/config.env": "CODING_TOOL_INTEGRATIONS=sample\n", shared: "garbage\n", "yards/work/config.env": "YARD_TEMPLATE=closed\nHOST_MOUNTS=cache:/mnt/cache:rw:0755\n"},
			want:  []string{shared + ":1" + garbage, "selected yard role forbids non-empty HOST_MOUNTS"}},
		{name: "a refused yard line keeps the template", yard: "work",
			files: map[string]string{"yards/work/config.env": "YARD_TEMPLATE=closed\nSHIFT_MODE=bogus\nHOST_MOUNTS=cache:/mnt/cache:rw:0755\n"},
			want:  []string{"yards/work/config.env:2" + badShift, "selected yard role forbids non-empty HOST_MOUNTS"}},
		{name: "an unknown template names its file, not its value", yard: "work", files: map[string]string{"yards/work/config.env": "YARD_TEMPLATE=missing\n"},
			want: []string{`unknown YARD_TEMPLATE in "yards/work/config.env"`}},
		{name: "an unknown template stops the load after the sources", yard: "work",
			files: map[string]string{"config.env": "SHIFT_MODE=bogus\n" + ports, "yards/work/config.env": "YARD_TEMPLATE=${NAME}\n"},
			want:  []string{"config.env:1" + badShift, "yards/work/config.env:1: YARD_TEMPLATE" + expansion}},
	})
}
