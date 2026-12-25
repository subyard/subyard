package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/testkit"
)

func profileTestLevel(scope SettingScope, git bool, assignments ...string) ProfileLevel {
	level := ProfileLevel{Scope: scope, Role: "scalar settings", saved: true, git: git, Path: "/" + string(scope), Values: map[string]string{}}
	if git {
		level.Role, level.Path = "Git scalar settings", "/git/"+string(scope)
	}
	for _, assignment := range assignments {
		name, value, _ := strings.Cut(assignment, "=")
		level.Values[map[string]string{"list": ProfileListSetting, "add": ProfileAddSetting, "remove": ProfileRemoveSetting}[name]] = value
	}
	return level
}

// plannedProfileList plans a full list above every loaded level.
func plannedProfileList(loaded Loaded, profiles []string) (Loaded, error) {
	return loaded.withProfileLevels(append(slices.Clone(loaded.EnvironmentProfiles.Levels),
		ProfileLevel{Scope: ScopeYard, Values: map[string]string{ProfileListSetting: strings.Join(profiles, " ")}}))
}

func TestProfileLevelsFoldInPrecedenceOrder(t *testing.T) {
	shared := func(values ...string) ProfileLevel { return profileTestLevel(ScopeShared, true, values...) }
	host := func(values ...string) ProfileLevel { return profileTestLevel(ScopeHost, false, values...) }
	yard := func(values ...string) ProfileLevel { return profileTestLevel(ScopeYard, false, values...) }
	template := ProfileLevel{Scope: ScopeYard, Role: "shipped profile", Values: map[string]string{ProfileListSetting: "preset"}}
	for _, tc := range []struct {
		name, yard                string
		levels                    []ProfileLevel
		want, requested, authored string
		present                   bool
	}{
		{name: "defaults", want: "base peer"},
		{name: "shared addition keeps defaults", levels: []ProfileLevel{shared("add=extra")}, want: "base peer extra", requested: "extra"},
		{name: "host removes a shared addition", levels: []ProfileLevel{shared("add=extra"), host("remove=extra")}, want: "base peer"},
		{name: "yard restores what the host removed", levels: []ProfileLevel{host("remove=base"), yard("add=base")}, want: "peer base", requested: "base", authored: "base"},
		{name: "yard removes a default", levels: []ProfileLevel{yard("remove=base")}, want: "peer"},
		{name: "removal wins within one level", levels: []ProfileLevel{yard("add=extra", "remove=extra base")}, want: "peer"},
		{name: "own list resets lower levels", levels: []ProfileLevel{shared("add=extra", "remove=peer"), yard("list=own peer")}, want: "own peer", requested: "own peer", authored: "own peer", present: true},
		{name: "empty own list resets to nothing", levels: []ProfileLevel{shared("add=extra"), yard("list=")}, present: true},
		{name: "a list takes its own level and the higher ones", levels: []ProfileLevel{host("list=own other", "add=extra"), yard("remove=other")}, want: "own extra", requested: "own extra", authored: "own", present: true},
		{name: "shared and host do not reach another yard", yard: "named", levels: []ProfileLevel{template, shared("add=extra", "remove=preset"), host("add=more")}, want: "preset", requested: "preset", authored: "preset", present: true},
		{name: "another yard adds to its template", yard: "named", levels: []ProfileLevel{template, yard("add=extra")}, want: "preset extra", requested: "preset extra", authored: "preset extra", present: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name, defaults := tc.yard, []string(nil)
			if name == "" {
				name, defaults = "default", []string{"base", "peer"}
			}
			fold := foldProfileLevels(name, defaults, tc.levels)
			got := []string{strings.Join(fold.names, " "), strings.Join(fold.requested(), " "), strings.Join(fold.authored(), " ")}
			if !slices.Equal(got, []string{tc.want, tc.requested, tc.authored}) || fold.present != tc.present {
				t.Fatalf("fold = %q present=%t, want %q", got, fold.present, []string{tc.want, tc.requested, tc.authored})
			}
			for profile, steps := range fold.steps {
				last := steps[len(steps)-1].Action
				if selects := last != ProfileExcluded && last != ProfileRemoved; selects != slices.Contains(fold.names, profile) {
					t.Fatalf("last step of %s = %#v does not explain the set %v", profile, steps, fold.names)
				}
			}
		})
	}
}

// profileLevelsFixture ships two default profiles and one optional one.
func profileLevelsFixture(t *testing.T, yard string, files map[string]string) (Loaded, error) {
	t.Helper()
	root := testkit.TempDir(t)
	home := filepath.Join(root, "home")
	write := func(path, content string, mode os.FileMode) {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, path, []byte(content), mode)
	}
	for _, name := range []string{"base", "peer"} {
		write(filepath.Join(root, "config/profiles", name, "profile.json"), `{"schema_version":1,"default_yards":["default"]}`, 0o644)
	}
	for _, name := range []string{"extra", "more"} {
		write(filepath.Join(root, "config/profiles", name, "profile.conf"), "", 0o644)
	}
	write(filepath.Join(root, "config/profiles/service/profile.conf"), "PROVISION_SCOPE=dedicated\n", 0o644)
	for path, content := range files {
		write(filepath.Join(home, "config", path), content, 0o600)
	}
	if yard != "default" {
		write(filepath.Join(home, "config/yards", yard, "config.env"), files["yards/"+yard+"/config.env"], 0o600)
	}
	return Load(LoadOptions{RepositoryRoot: root, OperatorHome: home, YardName: yard, Environment: profileSelectionTestEnvironment(home)})
}

const (
	sharedProfileSettings = "overrides/shared/config.env"
	yardProfileSettings   = "yards/default/config.env"
)

func TestLoadedProfileLevelsExplainAndDoNotLeakIntoTheEnvironment(t *testing.T) {
	loaded, err := profileLevelsFixture(t, "default", map[string]string{
		GitSettingsRelativePath + "/" + sharedProfileSettings: "ENVIRONMENT_PROFILES_ADD='extra newer'\n",
		"config.env":        "ENVIRONMENT_PROFILES_REMOVE=base\n",
		yardProfileSettings: "ENVIRONMENT_PROFILES_REMOVE=absent\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded.Environment[ProfileListSetting]; got != "peer extra" {
		t.Fatalf("effective = %q", got)
	}
	for _, name := range []string{ProfileAddSetting, ProfileRemoveSetting} {
		if _, leaked := loaded.Environment[name]; leaked {
			t.Fatalf("%s reaches hooks although the effective list already applies it", name)
		}
	}
	if trace := loaded.Settings[ProfileRemoveSetting]; trace.EffectiveValue != "base absent" || trace.Merge != "union" {
		t.Fatalf("removal trace = %#v", trace)
	}
	ignored := loaded.IgnoredAssignments()
	if len(ignored) != 1 || ignored[0].Name != ProfileAddSetting || ignored[0].Unknown != UnknownProfileInput || !ignored[0].Git {
		t.Fatalf("unknown addition = %#v", ignored)
	}
	if text := loaded.EnvironmentProfileSelectionExplanation(); !strings.Contains(text, "additions [extra]") || !strings.Contains(text, "removed [base]") || strings.Contains(text, "newer") {
		t.Fatalf("explanation = %q", text)
	}
}

// A shared addition that a host cannot take must not stop its configuration
// from loading; the same name written for the yard itself is refused.
func TestProfileAdditionPlacementIsRefusedOnlyForTheYardItself(t *testing.T) {
	loaded, err := profileLevelsFixture(t, "default", map[string]string{sharedProfileSettings: "ENVIRONMENT_PROFILES_ADD=service\n"})
	if err != nil || slices.Contains(loaded.EnvironmentProfiles.Effective, "service") {
		t.Fatalf("shared addition = %v, %v", loaded.EnvironmentProfiles.Effective, err)
	}
	if _, err := profileLevelsFixture(t, "default", map[string]string{yardProfileSettings: "ENVIRONMENT_PROFILES_ADD=service\n"}); err == nil {
		t.Fatal("yard addition of a dedicated profile was accepted")
	}
}

func TestPlanProfileEdit(t *testing.T) {
	for _, tc := range []struct {
		name, yard, content, shared string
		scope                       SettingScope
		profile                     string
		enable                      bool
		want, refusal               string
	}{
		{name: "enable adds", scope: ScopeYard, profile: "extra", enable: true, want: "ENVIRONMENT_PROFILES_ADD=extra"},
		{name: "enable of a default writes nothing", scope: ScopeYard, profile: "base", enable: true},
		{name: "disable of a default removes", scope: ScopeYard, profile: "base", want: "ENVIRONMENT_PROFILES_REMOVE=base"},
		{name: "enable undoes a removal", content: "ENVIRONMENT_PROFILES_REMOVE='base peer'\n", scope: ScopeYard, profile: "base", enable: true, want: "ENVIRONMENT_PROFILES_REMOVE=peer"},
		{name: "disable undoes an addition", content: "ENVIRONMENT_PROFILES_ADD=extra\n", scope: ScopeYard, profile: "extra", want: "unset ENVIRONMENT_PROFILES_ADD="},
		{name: "the last undone removal is unset", content: "ENVIRONMENT_PROFILES_REMOVE=base\n", scope: ScopeYard, profile: "base", enable: true, want: "unset ENVIRONMENT_PROFILES_REMOVE="},
		{name: "own list becomes empty", content: "ENVIRONMENT_PROFILES=base\n", scope: ScopeYard, profile: "base", want: "ENVIRONMENT_PROFILES="},
		{name: "enable below a level that already selects", content: "ENVIRONMENT_PROFILES_ADD=extra\n", scope: ScopeShared, profile: "extra", enable: true, want: "ENVIRONMENT_PROFILES_ADD=extra"},
		{name: "own list hides a shared disable", content: "ENVIRONMENT_PROFILES=base\n", scope: ScopeShared, profile: "peer", refusal: "drop the full list with yard -Y default config unset ENVIRONMENT_PROFILES --scope yard --local"},
		{name: "own list hides a shared enable of its own name", content: "ENVIRONMENT_PROFILES='base extra'\n", scope: ScopeShared, profile: "extra", enable: true, refusal: "config set ENVIRONMENT_PROFILES_ADD 'extra' --scope yard --local && yard"},
		{name: "disable of a shared addition", shared: "ENVIRONMENT_PROFILES_ADD=extra\n", scope: ScopeYard, profile: "extra", want: "ENVIRONMENT_PROFILES_REMOVE=extra"},
		{name: "own list gains the name", content: "ENVIRONMENT_PROFILES=base\n", scope: ScopeYard, profile: "extra", enable: true, want: "ENVIRONMENT_PROFILES=base extra"},
		{name: "own list loses the name", content: "ENVIRONMENT_PROFILES='base extra'\n", scope: ScopeYard, profile: "base", want: "ENVIRONMENT_PROFILES=extra"},
		{name: "shared scope", scope: ScopeShared, profile: "extra", enable: true, want: "ENVIRONMENT_PROFILES_ADD=extra"},
		{name: "own list hides a shared change", content: "ENVIRONMENT_PROFILES=base\n", scope: ScopeShared, profile: "extra", enable: true, refusal: "yard -Y default config unset ENVIRONMENT_PROFILES --scope yard --local"},
		{name: "a higher removal hides a shared change", content: "ENVIRONMENT_PROFILES_REMOVE=extra\n", scope: ScopeShared, profile: "extra", enable: true, refusal: "ENVIRONMENT_PROFILES_REMOVE"},
		{name: "shared scope of another yard", yard: "named", scope: ScopeShared, profile: "extra", enable: true, refusal: "only to yard default"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			yard := tc.yard
			if yard == "" {
				yard = "default"
			}
			loaded, err := profileLevelsFixture(t, yard, map[string]string{sharedProfileSettings: tc.shared, "yards/" + yard + "/config.env": tc.content})
			if err != nil {
				t.Fatal(err)
			}
			edit, err := loaded.PlanProfileEdit(tc.scope, false, tc.profile, tc.enable)
			if tc.refusal != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refusal) {
					t.Fatalf("refusal = %v, want %q", err, tc.refusal)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, assignment := range edit.Assignments {
				prefix := map[bool]string{true: "unset "}[assignment.Unset]
				got = append(got, prefix+assignment.Name+"="+assignment.Value)
			}
			if strings.Join(got, "; ") != tc.want || slices.Contains(edit.Loaded.EnvironmentProfiles.Effective, tc.profile) != tc.enable {
				t.Fatalf("edit = %q effective %v, want %q", got, edit.Loaded.EnvironmentProfiles.Effective, tc.want)
			}
		})
	}
}

// Following the printed commands in order drops the list and no profile.
func TestProfileListRemovalKeepsEveryProfile(t *testing.T) {
	const gitYard = GitSettingsRelativePath + "/" + yardProfileSettings
	for _, tc := range []struct {
		name     string
		files    map[string]string
		commands int
		want     string
	}{
		{"nothing is lost", map[string]string{yardProfileSettings: "ENVIRONMENT_PROFILES='base peer'\n"}, 1, "base peer"},
		{"own names are saved first", map[string]string{yardProfileSettings: "ENVIRONMENT_PROFILES='extra base peer'\n"}, 2, "base extra peer"},
		{"a name this release does not know is kept", map[string]string{yardProfileSettings: "ENVIRONMENT_PROFILES='newer extra base peer'\n"}, 2, "base extra peer"},
		{"saved additions are repeated", map[string]string{yardProfileSettings: "ENVIRONMENT_PROFILES='extra base peer'\nENVIRONMENT_PROFILES_ADD=more\n"}, 2, "base extra more peer"},
		{"a shared removal does not drop a listed default", map[string]string{sharedProfileSettings: "ENVIRONMENT_PROFILES_REMOVE=base\n", yardProfileSettings: "ENVIRONMENT_PROFILES='base peer'\n"}, 2, "base peer"},
		{"host list", map[string]string{"config.env": "ENVIRONMENT_PROFILES='extra base peer'\n", yardProfileSettings: "ENVIRONMENT_PROFILES_ADD=more\n"}, 2, "base extra more peer"},
		{"Git list", map[string]string{gitYard: "ENVIRONMENT_PROFILES='extra base peer'\n"}, 2, "base extra peer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			effective := func() (Loaded, string) {
				loaded, err := profileLevelsFixture(t, "default", tc.files)
				if err != nil {
					t.Fatal(err)
				}
				return loaded, strings.Join(slices.Sorted(slices.Values(loaded.EnvironmentProfiles.Effective)), " ")
			}
			loaded, before := effective()
			unknown := loaded.EnvironmentProfiles.Unknown
			step, commands := loaded.ProfileListRemoval()
			if before != tc.want || len(commands) != tc.commands || step.Setting != ProfileListSetting {
				t.Fatalf("effective %q, step %#v, commands %q", before, step, commands)
			}
			for _, command := range commands {
				// Other hosts that share the list must receive the additions too.
				if !strings.HasSuffix(command, " "+storageFlag(tc.files[gitYard] != "")) {
					t.Fatalf("%q changes other storage than the list's", command)
				}
				words := strings.Fields(strings.SplitN(command, "'", 2)[0])
				value, setting := strings.Split(command+"''", "'")[1], words[5]
				scope := strings.Fields(command[strings.Index(command, "--scope"):])
				path := map[string]string{"yard": yardProfileSettings, "host": "config.env"}[scope[1]]
				if scope[2] == "--git" {
					path = GitSettingsRelativePath + "/" + path
				}
				assignment := &value
				if words[4] == "unset" {
					assignment = nil
				}
				content, err := EditPersistentAssignmentContent(path, []byte(tc.files[path]), setting, assignment)
				if err != nil {
					t.Fatal(err)
				}
				tc.files[path] = string(content)
				if _, after := effective(); after != tc.want {
					t.Fatalf("%q left profiles %q, want %q", command, after, tc.want)
				}
			}
			if loaded, _ := effective(); loaded.EnvironmentProfiles.Present || !slices.Equal(loaded.EnvironmentProfiles.Unknown, unknown) {
				t.Fatalf("list present=%t, unknown names %q, want %q", loaded.EnvironmentProfiles.Present, loaded.EnvironmentProfiles.Unknown, unknown)
			}
		})
	}
}

// The list of another yard hides no shared or host profile settings.
func TestProfileListRemovalIsOnlyForYardDefault(t *testing.T) {
	for _, path := range []string{"yards/named/config.env", "config.env"} {
		loaded, err := profileLevelsFixture(t, "named", map[string]string{path: "ENVIRONMENT_PROFILES='extra'\n"})
		if err != nil || !loaded.EnvironmentProfiles.Present {
			t.Fatalf("list in %s: present=%t, %v", path, loaded.EnvironmentProfiles.Present, err)
		}
		if _, commands := loaded.ProfileListRemoval(); len(commands) != 0 {
			t.Errorf("list in %s of another yard prints %q", path, commands)
		}
	}
}

func TestProfileRemovalAssignmentEditsTheYardsOwnList(t *testing.T) {
	for _, tc := range []struct{ host, yard, want string }{
		{"", "ENVIRONMENT_PROFILES='base extra peer'\n", "ENVIRONMENT_PROFILES=base peer"},
		{"", "ENVIRONMENT_PROFILES='extra'\n", "ENVIRONMENT_PROFILES="},
		{"", "ENVIRONMENT_PROFILES='base'\nENVIRONMENT_PROFILES_ADD='extra'\n", "ENVIRONMENT_PROFILES_REMOVE=extra"},
		{"ENVIRONMENT_PROFILES='base extra'\n", "ENVIRONMENT_PROFILES_REMOVE='peer'\n", "ENVIRONMENT_PROFILES_REMOVE=peer extra"},
	} {
		files := map[string]string{"config.env": tc.host, yardProfileSettings: tc.yard}
		loaded, err := profileLevelsFixture(t, "default", files)
		if err != nil {
			t.Fatal(err)
		}
		edit := loaded.ProfileRemovalAssignment("extra")
		if got := edit.Name + "=" + edit.Value; got != tc.want {
			t.Errorf("removal beside host %q and yard %q = %q, want %q", tc.host, tc.yard, got, tc.want)
		}
	}
}
