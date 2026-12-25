package grammar

import (
	"reflect"
	"strings"
	"testing"
)

func TestProjectParsersRejectEmptyExplicitName(t *testing.T) {
	if _, err := ParseProjectImport([]string{"--name="}); err == nil {
		t.Fatal("import accepted an empty explicit project name")
	}
	if _, err := ParseProjectClone(
		[]string{"https://example.invalid/demo.git", "--name="},
	); err == nil {
		t.Fatal("clone accepted an empty explicit project name")
	}
}

func TestParseProfileLevelFlags(t *testing.T) {
	for _, tc := range []struct {
		arguments string
		want      Profile
	}{
		{"enable sample", Profile{Verb: "enable", ID: "sample", Scope: "yard"}},
		{"disable sample --scope yard --local", Profile{Verb: "disable", ID: "sample", Scope: "yard"}},
		{"enable --scope host sample", Profile{Verb: "enable", ID: "sample", Scope: "host"}},
		{"disable sample --scope shared --git", Profile{Verb: "disable", ID: "sample", Scope: "shared", Git: true}},
		{arguments: "enable sample --local --git"},
		{arguments: "enable sample --scope"},
		{arguments: "enable sample --scope command"},
		{arguments: "enable sample --scope host --scope host"},
		{arguments: "list --scope host"},
		{"setup sample --field a=1 --field b=x=y", Profile{Verb: "setup", ID: "sample", Scope: "yard", Fields: []string{"a=1", "b=x=y"}}},
		{arguments: "setup sample --local"},
		{arguments: "setup sample --field"},
		{arguments: "setup sample --field value"},
		{arguments: "enable sample --field a=1"},
		{arguments: "status sample --git"},
	} {
		got, err := ParseProfile(strings.Fields(tc.arguments))
		if refused := tc.want.Verb == ""; refused != (err != nil) || !refused && !reflect.DeepEqual(got, tc.want) {
			t.Errorf("profile %s = %+v, %v", tc.arguments, got, err)
		}
	}
}
