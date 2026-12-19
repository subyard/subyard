package command

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestRepositoryManifest(t *testing.T) {
	root := repositoryRoot(t)
	file, err := os.Open(filepath.Join(root, "config", "commands.registry"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	manifest, err := Parse(file)
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.PublicNames()) < 20 {
		t.Fatalf("unexpected public command count: %d", len(manifest.PublicNames()))
	}
	setup, ok := manifest.Lookup("setup")
	if !ok || setup.Name != "init" || setup.Effect != EffectMutate || setup.Confirmation != ConfirmationDynamic {
		t.Fatalf("setup alias mismatch: %#v", setup)
	}
	list, ok := manifest.Lookup("list")
	if !ok || list.Effect != EffectRead || list.Confirmation != ConfirmationNever || list.Remote != RemoteLocal {
		t.Fatalf("list contract mismatch: %#v", list)
	}
	for _, definition := range manifest.Commands() {
		if definition.Confirmation == Confirmation("required") {
			t.Errorf("command %q uses legacy required confirmation", definition.Name)
		}
	}
}

func TestManifestRejectsDuplicatesAndTraversal(t *testing.T) {
	rows := []string{
		"one|same|@status||local|read|never|public|x|simple|one|first|--help|",
		"two|same|@space||local|read|never|public|x|simple|two|second|--help|",
	}
	if _, err := Parse(strings.NewReader(strings.Join(rows, "\n"))); err == nil {
		t.Fatal("duplicate alias was accepted")
	}
	for _, handler := range []string{"../escape.sh", "one.sh", "@future"} {
		if _, err := Parse(strings.NewReader("one||" + handler + "||local|read|never|public|x|simple|one|first||\n")); err == nil {
			t.Fatalf("handler %q outside the family grammar was accepted", handler)
		}
	}
	if _, err := Parse(strings.NewReader("one||@status||local|read|sometimes|public|x|simple|one|first||\n")); err == nil {
		t.Fatal("unknown confirmation policy was accepted")
	}
	if _, err := Parse(strings.NewReader("one||@status||local|mutate|required|hidden|x|simple|one|first||\n")); err == nil {
		t.Fatal("legacy required confirmation policy was accepted")
	}
}

func FuzzParseDoesNotPanic(fuzz *testing.F) {
	fuzz.Add("one||@status||local|read|never|public|section|simple|one|summary||\n")
	fuzz.Add("malformed")
	fuzz.Fuzz(func(t *testing.T, value string) {
		_, _ = Parse(strings.NewReader(value))
	})
}

func repositoryRoot(t *testing.T) string {
	t.Helper()
	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve test source")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(source), "..", ".."))
}

func TestManifestExportsOwnNestedDeclarations(t *testing.T) {
	manifest, err := Parse(strings.NewReader("one|alias|@status||local|read|never|public|x|simple|one|first|--help|show\n"))
	if err != nil {
		t.Fatal(err)
	}
	command, _ := manifest.Lookup("alias")
	command.Aliases[0] = "foreign"
	command.Options[0] = "--foreign"
	command.Verbs[0] = "foreign"
	commands := manifest.Commands()
	commands[0].Aliases[0] = "other"
	commands[0].Options[0] = "--other"
	commands[0].Verbs[0] = "other"
	again, found := manifest.Lookup("alias")
	if !found || again.Aliases[0] != "alias" || again.Options[0] != "--help" || again.Verbs[0] != "show" {
		t.Fatal("caller changed retained manifest")
	}
}
