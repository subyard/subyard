package cli

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
)

// One pull says for each local yard what it means there, in the plan and in
// the next actions. Yards: default runs, idle is stopped, missing was never
// created, far is on another host.
func TestConfigSyncPullDescribesEachLocalYard(t *testing.T) {
	agents := map[string]string{"shared/overrides/agents/codex/config.toml": "model = \"shared\"\n"}
	for name, test := range map[string]struct {
		files  map[string]string
		env    string
		moved  [2]string
		incus  error
		apply  bool
		code   int
		want   []string
		absent []string
	}{
		"files and settings": {
			files: map[string]string{"shared/overrides/agents/codex/config.toml": "model = \"shared\"\n", "shared/config.env": "DEV_SUDO=no\nE2E_VM_CPU=3\n"},
			want: []string{
				"config.sync.receive.0: commit ", "config.sync.received-setting.",
				"config.yard.default: local yard default: running; this pull does not refresh its agent config files; run yard -Y default config apply; new values apply with the next command: E2E_VM_CPU",
				"config.yard.idle: local yard idle: stopped; this pull does not refresh its agent config files; run yard -Y idle start, then yard -Y idle config apply",
				"config.yard.missing: local yard missing: absent; the yard does not exist on this host yet; yard -Y missing init creates it",
				"config.init.default: local yard default: yard init is needed (changed settings: DEV_SUDO); this pull does not run it; run yard -Y default init",
				"\n  config apply: yard config apply --all-local\n", "\n  yard init: yard -Y default init\n",
			},
			// A local value of idle overrides the shared one.
			absent: []string{"config.init.idle", "-Y idle init"},
		},
		"nothing here": {
			files:  map[string]string{"hosts/owner-b/config.env": "DEV_UID=2400\n"},
			want:   []string{"local yard default: running; nothing changes here\n", "local yard idle: stopped; nothing changes here\n"},
			absent: []string{"config.init.", "Next actions"},
		},
		"new yard": {
			files: map[string]string{"hosts/owner-a/yards/fresh/config.env": "DEV_SUDO=no\n"},
			want: []string{"config.yard.fresh: local yard fresh: absent; the yard does not exist on this host yet; yard -Y fresh init creates it",
				"\n  yard init: yard -Y fresh init\n"},
			absent: []string{"config.init.fresh"},
		},
		"renamed yard": {
			moved: [2]string{"hosts/owner-a/yards/shared", "hosts/owner-a/yards/better"},
			want: []string{"config.yard.shared: local yard shared: renamed to better in the shared settings; run yard -Y shared rename better",
				"\n  yard rename: yard -Y shared rename better "},
			absent: []string{"config.yard.better", "-Y better init"},
		},
		"retired setting name in the environment": {
			files: map[string]string{"hosts/owner-b/config.env": "DEV_UID=2400\n"}, env: "AGENTS=codex",
			want: []string{"local yard default: running; nothing changes here\n"}, absent: []string{"config.init.", "Next actions"},
		},
		"Incus fails": {
			files:  map[string]string{"shared/config.env": "DEV_SUDO=no\n"},
			incus:  errors.New("Incus is stopped"),
			want:   []string{"local yard default: unknown; cannot be assessed: Incus is stopped", "config.init.default: ", "\n  yard init: yard -Y default init\n"},
			absent: []string{"nothing changes here"},
		},
		"apply with one refused yard": {
			files: agents, apply: true, code: 1,
			want: []string{
				"config.yard.default: local yard default: running; its agent config files are refreshed; nothing restarts",
				"config.yard.busy: local yard busy: running; its agent config files are not replaced: yard busy materialized config: ",
				"config.yard.idle: local yard idle: stopped; this pull does not refresh its agent config files; run yard -Y idle start, then yard -Y idle config apply",
				"the settings are published on this host; retry its yards with yard config apply --all-local",
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture, _, checkout, publisher := receiveSource(t)
			yards := map[string]string{"default": "SSH_PORT=2299\n", "idle": "SSH_PORT=3331\nDEV_SUDO=yes\n", "missing": "SSH_PORT=3332\nDEV_SUDO=yes\n",
				"far": "ACCESS_KIND=remote\nOWNER_ENDPOINT=owner.example\nOWNER_YARD_NAME=default\n"}
			if test.apply {
				yards["busy"] = "SSH_PORT=3333\n"
			}
			for yard, content := range yards {
				writeConfigCommandFile(t, filepath.Join(fixture.ConfigHome, "yards", yard, "config.env"), content)
			}
			if test.env != "" {
				fixture.Environment = append(fixture.Environment, test.env)
			}
			fake := &testkit.Incus{Instances: map[string]ports.InstanceInfo{}, Err: test.incus}
			executor, applier := symlinkedSettingsExecutor{}, &recordingConfigApplier{}
			for yard, status := range map[string]string{"default": "Running", "idle": "Stopped", "busy": "Running"} {
				if yards[yard] == "" {
					continue
				}
				context := loadConfigCommandContext(t, fixture.Root, fixture.Environment, yard).Context
				fake.Instances[context.IncusProject+"/"+context.YardInstanceName] = ports.InstanceInfo{Name: context.YardInstanceName, Project: context.IncusProject,
					Status: status, Config: map[string]string{"volatile.uuid": yard}}
				if yard == "busy" {
					executor.instance = context.YardInstanceName
				}
			}
			run := func(arguments ...string) (int, string) {
				var output strings.Builder
				program := fixture.New(Options{Arguments: append(arguments, "--yes"), Incus: fake, Executor: executor, Config: applier, Stdout: &output, Stderr: &output})
				return program.Run(context.Background()), output.String()
			}
			if test.moved[0] != "" {
				receivePublish(t, publisher, "add a yard", map[string]string{test.moved[0] + "/config.env": "DEV_SUDO=no\n"})
				if code, output := run("config", "sync", "pull"); code != 0 {
					t.Fatalf("first pull: %d\n%s", code, output)
				}
				writeConfigCommandFile(t, filepath.Join(fixture.ConfigHome, "yards/shared/projects/state"), "kept\n")
				runConfigSyncGit(t, publisher, "mv", test.moved[0], test.moved[1])
			}
			if test.files["hosts/owner-a/yards/fresh/config.env"] != "" { // what an earlier yard of that name left behind
				writeConfigCommandFile(t, filepath.Join(fixture.ConfigHome, "yards/fresh/projects/state"), "kept\n")
			}
			receivePublish(t, publisher, "shared change", test.files)
			arguments := []string{"config", "sync", "pull"}
			if test.apply {
				arguments = append(arguments, "--apply")
			}
			code, output := run(arguments...)
			if code != test.code {
				t.Errorf("exit = %d, want %d", code, test.code)
			}
			for _, want := range test.want {
				if !strings.Contains(output, want) {
					t.Errorf("missing %q", want)
				}
			}
			for _, absent := range append(test.absent, "config.yard.far", "-Y far") {
				if strings.Contains(output, absent) {
					t.Errorf("unexpected %q", absent)
				}
			}
			if test.apply && !slices.Contains(applier.yards, "default") {
				t.Errorf("the refused yard stopped the others: refreshed %v", applier.yards)
			}
			if t.Failed() {
				t.Log(output)
			}
			if receiveHead(t, checkout) != receiveHead(t, publisher) {
				t.Error("the received settings are not published")
			}
		})
	}
}
