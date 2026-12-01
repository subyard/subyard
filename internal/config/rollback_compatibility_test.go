package config

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/blang/semver/v4"
)

func TestStrictRollbackSettings(t *testing.T) {
	fixture := newProfileOnlyFixture(t)
	fixture.write(t, filepath.Join(fixture.configHome, "config.env"), "CODING_TOOL_GIT_APPROVAL=off\nDEV_SUDO=1\nFUTURE_SETTING=\n")
	fixture.write(t, filepath.Join(fixture.configHome, "overrides/shared/config.env"), "DEV_SUDO=0\n")
	fixture.write(t, filepath.Join(fixture.configHome, "yards/default/config.env"), "BWRAP_APPARMOR=off\nDEV_SUDO=prompt\n")
	loaded, err := fixture.load("default", map[string]string{"FUTURE_COMMAND": "ignored"})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ version, want string }{
		{"0.28.0", "BWRAP_APPARMOR CODING_TOOL_GIT_APPROVAL DEV_SUDO:shared DEV_SUDO:yard FUTURE_SETTING"},
		{"0.28.1", "BWRAP_APPARMOR CODING_TOOL_GIT_APPROVAL DEV_SUDO:shared DEV_SUDO:yard FUTURE_SETTING"},
		{"0.29.0", "BWRAP_APPARMOR DEV_SUDO:shared DEV_SUDO:yard FUTURE_SETTING"},
		{"0.30.0", "BWRAP_APPARMOR DEV_SUDO:shared DEV_SUDO:yard FUTURE_SETTING"},
		{"0.31.0", "FUTURE_SETTING"},
		{"0.32.0", "FUTURE_SETTING"},
	} {
		t.Run(test.version, func(t *testing.T) {
			var got []string
			for _, assignment := range loaded.RollbackAssignments(semver.MustParse(test.version)) {
				name := assignment.Name
				if name == "DEV_SUDO" {
					name += ":" + assignment.Scope
				}
				got = append(got, name)
			}
			slices.Sort(got)
			if strings.Join(got, " ") != test.want {
				t.Fatalf("findings = %v, want %s", got, test.want)
			}
		})
	}
}

func TestRollbackAssignmentRemoval(t *testing.T) {
	catalog := Catalog{}
	for _, test := range []struct {
		name, setting, want     string
		git, authored, commands bool
	}{
		{"local", "DEV_SUDO", "yard -Y box config unset DEV_SUDO --scope yard --local", false, true, true},
		{"git", "DEV_SUDO", "yard -Y box config unset DEV_SUDO --scope yard --git", true, true, true},
		{"unauthored", "DEV_SUDO", `remove the assignment from "/config.env" at line 2`, false, false, true},
		{"pending", "DEV_SUDO", `remove the assignment from "/config.env" at line 2`, false, true, false},
		{"retired", "CODEX_VERSION", `remove the assignment from "/config.env" at line 2`, false, true, true},
		{"unknown", "FUTURE_SETTING", `remove the assignment from "/config.env" at line 2`, false, true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			assignment := IgnoredAssignment{Yard: "box", Name: test.setting, Scope: "yard", Path: "/config.env", Line: 2,
				Unknown: UnknownSettingInput, Git: test.git, authored: test.authored}
			if got := assignment.Removal(catalog, test.commands); got != test.want || assignment.Repair() != "" {
				t.Fatalf("removal = %q, ordinary repair = %q", got, assignment.Repair())
			}
		})
	}
}
