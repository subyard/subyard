package grammar

import "testing"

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
