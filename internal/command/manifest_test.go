package command

import (
	"slices"
	"strings"
	"testing"
)

// The registry is a pipe-delimited line per command, and a name or alias
// selects exactly one command.
func TestTableIsWellFormed(t *testing.T) {
	token := func(value string) bool {
		return value != "" && !strings.ContainsFunc(value, func(char rune) bool {
			return !strings.ContainsRune("abcdefghijklmnopqrstuvwxyz0123456789_-", char)
		})
	}
	seen := map[string]bool{}
	for _, definition := range Shipped().Commands() {
		for _, name := range append([]string{definition.Name}, definition.Aliases...) {
			if !token(name) || seen[name] {
				t.Errorf("command or alias %q is malformed or declared twice", name)
			}
			seen[name] = true
		}
		row := definition.Row()
		fields := strings.Split(row, "|")
		if len(fields) != 14 || strings.ContainsAny(row, "\n\r") || !token(definition.Section) || !token(definition.Completion) {
			t.Errorf("malformed registry row %q", row)
			continue
		}
		for _, required := range []int{2, 4, 5, 6, 7, 10, 11} {
			if fields[required] == "" {
				t.Errorf("%s: registry field %d is empty", definition.Name, required+1)
			}
		}
		for _, option := range slices.Concat(definition.Options, definition.Unlisted) {
			if !strings.HasPrefix(option, "-") {
				t.Errorf("%s: option %q has no leading dash", definition.Name, option)
			}
		}
		for _, value := range definition.Values {
			if !slices.Contains(definition.Options, value) && !slices.Contains(definition.Unlisted, value) {
				t.Errorf("%s: value option %q is not an option", definition.Name, value)
			}
		}
		for _, option := range definition.Unlisted {
			if slices.Contains(definition.Options, option) {
				t.Errorf("%s: %q is both listed and unlisted", definition.Name, option)
			}
		}
		for _, verb := range definition.Readers {
			if !slices.Contains(definition.Verbs, verb) {
				t.Errorf("%s: reader %q is not a verb", definition.Name, verb)
			}
		}
	}
}

// Every family's Traits are internally consistent, and each has its token.
func TestFamiliesAreClosed(t *testing.T) {
	for _, family := range Families() {
		traits := family.Traits()
		if family.String() == "" {
			t.Errorf("family %d has no token", family)
		}
		if (traits.Subject == SubjectElsewhere) != (traits.GateElsewhere != "") {
			t.Errorf("%s: subject elsewhere without its owner", family)
		}
		if traits.Subject == SubjectElsewhere && traits.Prepared() {
			t.Errorf("%s: a prepared family cannot be admitted elsewhere", family)
		}
	}
}

func TestManifestExportsOwnNestedDeclarations(t *testing.T) {
	setup, _ := Shipped().Lookup("setup")
	setup.Aliases[0], setup.Options[0], setup.Values[0] = "foreign", "--foreign", "--foreign"
	commands := Shipped().Commands()
	network := slices.IndexFunc(commands, func(definition Definition) bool { return definition.Name == "network" })
	commands[network].Verbs[0], commands[network].Readers[0] = "foreign", "foreign"
	again, found := Shipped().Lookup("setup")
	if !found || again.Name != "init" || again.Aliases[0] != "setup" || again.Options[0] == "--foreign" || again.Values[0] == "--foreign" || !VerbReads("network", "status") {
		t.Fatal("caller changed the command table")
	}
}
