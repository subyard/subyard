package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
)

func TestPublicIngressResourceMustBeDownBeforeConfigDropsOrChangesIt(t *testing.T) {
	for _, protocol := range []string{"udp", "tcp"} {
		for _, test := range []struct {
			name, setting, value string
			enabled              bool
			wantCode             int
			shared               string // additions of the shared level, which reach yard default
			scope                string
		}{
			{"selected profile in use", "ENVIRONMENT_PROFILES", "", true, 1, "", "yard"},
			{"endpoint in use", "RESOURCE_RELAY_PORT", "42001", true, 1, "", "yard"},
			{"selected profile closed", "ENVIRONMENT_PROFILES", "", false, 0, "", "yard"},
			{"endpoint closed", "RESOURCE_RELAY_PORT", "42001", false, 0, "", "yard"},
			{"removal in use", "ENVIRONMENT_PROFILES_REMOVE", "sample", true, 1, "", "yard"},
			{"removal closed", "ENVIRONMENT_PROFILES_REMOVE", "sample", false, 0, "", "yard"},
			{"shared addition dropped in use", "ENVIRONMENT_PROFILES_ADD", "other", true, 1, "sample", "shared"},
			{"shared addition dropped closed", "ENVIRONMENT_PROFILES_ADD", "other", false, 0, "sample", "shared"},
			{"shared addition kept in use", "ENVIRONMENT_PROFILES_ADD", "other sample", true, 0, "sample", "shared"},
			{"shared removal in use", "ENVIRONMENT_PROFILES_REMOVE", "sample", true, 1, "sample", "shared"},
		} {
			t.Run(protocol+"/"+test.name, func(t *testing.T) {
				cliFixture := newFixture(t)
				root, environment := cliFixture.Root, cliFixture.Environment
				yard, selection := "private", "ENVIRONMENT_PROFILES=sample\n"
				if test.shared != "" {
					yard, selection = "default", ""
				}
				yardFile := filepath.Join(root, "state", "yards", yard, "config.env")
				if err := os.MkdirAll(filepath.Dir(yardFile), 0o700); err != nil {
					t.Fatal(err)
				}
				original := "YARD_KIND=vm\n" + selection + "RESOURCE_RELAY_PORT=42000\n"
				writeCLIFile(t, yardFile, original, 0o600)
				if test.shared != "" {
					yardFile = filepath.Join(root, "state", "overrides", "shared", "config.env")
					original = "ENVIRONMENT_PROFILES_ADD='" + test.shared + "'\n"
					writeProfileTestFile(t, yardFile, []byte(original), 0o600)
					writeProvisionProfile(t, root, "other")
				}
				resourceDir := filepath.Join(root, "config", "profiles", "sample", "resources")
				if err := os.MkdirAll(filepath.Join(resourceDir, "relay"), 0o700); err != nil {
					t.Fatal(err)
				}
				writeCLIFile(t, filepath.Join(resourceDir, "relay.res"), fmt.Sprintf(`
COMMAND=relay
HANDLER=resources/relay/handler.sh
TITLE="Sample relay"
PROXY="sample-relay RESOURCE_RELAY_IPV4 RESOURCE_RELAY_PORT RESOURCE_RELAY_INTERFACE %s:guest:41999 owner-metadata-v1 owner-ipv4-%s"
ACTION="up up public-ingress-change reversible"
ACTION="down down public-ingress-change reversible"
BRINGUP=up
SHUTDOWN=down
`, protocol, protocol), 0o600)
				writeCLIFile(t, filepath.Join(resourceDir, "relay", "handler.sh"), `#!/bin/sh
set -eu
if [ "${SUBYARD_RESOURCE_MODE:-}" = apply ]; then
  : >"$SUBYARD_REPOSITORY_ROOT/relay-applied"
  exit 70
fi
[ "$1" = down ] || exit 2
changed=false
[ ! -e "$SUBYARD_REPOSITORY_ROOT/relay-enabled" ] || changed=true
printf '{"schema":"yard.resource-action-assessment.v1","action":"down","changed":%s,"consequences":["close sample relay"]}\n' "$changed"
`, 0o700)
				if test.enabled {
					writeCLIFile(t, filepath.Join(root, "relay-enabled"), "synthetic\n", 0o600)
				}
				var stdout, stderr bytes.Buffer
				program := cliFixture.New(Options{RepositoryRoot: root, Program: "yard", Environment: append(environment, "SUBYARD_OPERATION_ID=config-relay"),
					WorkingDir: root, Stdout: &stdout, Stderr: &stderr})
				loaded, err := program.loadContext(yard)
				if err != nil {
					t.Fatal(err)
				}
				code := admitPreparedFixture(program).runConfigAuthoring(context.Background(), loaded, "set",
					[]string{test.setting, test.value, "--scope", test.scope}, true)
				if code != test.wantCode {
					t.Fatalf("config code=%d, want=%d; stderr=%s", code, test.wantCode, stderr.String())
				}
				content, err := os.ReadFile(yardFile)
				if err != nil {
					t.Fatal(err)
				}
				if test.wantCode != 0 && string(content) != original {
					t.Fatalf("active ingress config changed: %q", content)
				}
				if test.wantCode == 0 {
					settings, err := config.ReadAssignments(yardFile)
					if err != nil || settings[test.setting] != test.value {
						t.Fatalf("closed ingress config was not updated: %q, %v", content, err)
					}
				}
				if _, err := os.Stat(filepath.Join(root, "relay-applied")); !os.IsNotExist(err) {
					t.Fatalf("config change ran resource apply: %v", err)
				}
			})
		}
	}
}
