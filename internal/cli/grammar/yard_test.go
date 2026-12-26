package grammar

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/command"
)

func shippedManifest(t *testing.T) command.Manifest {
	t.Helper()
	file, err := os.Open(filepath.Join("..", "..", "..", "config", "commands.registry"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	manifest, err := command.Parse(file)
	if err != nil {
		t.Fatal(err)
	}
	return manifest
}

// The yard selector after a command equals the leading form, and an argument
// of an inner program, a value or a command's own option is never taken for it.
func TestYardAfterCommand(t *testing.T) {
	manifest := shippedManifest(t)
	for _, test := range []struct{ line, yard, rest string }{
		{"status -Y work", "work", "status"},
		{"status --yard work --all", "work", "status --all"},
		{"teardown --yes --yard=owner/work --keep-data", "owner/work", "teardown --yes --keep-data"},
		{"-Y work status", "work", "status"},
		{"-Y work status -Y work", "work", "status"},
		{"@work stop --yard=work", "work", "stop"},
		{"-Y work -Y work stop", "work", "stop"},
		{"uninstall -Y work", "work", "uninstall"},
		{"status --yard=", "default", "status"},
		{"version -Y work", "work", "version"},
		{"config -Y work show SSH_PORT", "work", "config show SSH_PORT"},
		{"config show SSH_PORT -Y work", "work", "config show SSH_PORT"},
		{"update --channel stable -Y work", "work", "update --channel stable"},
		// Inner programs.
		{"shell app -Y work -- tool -Y inner --yard x", "work", "shell app -- tool -Y inner --yard x"},
		{"shell -- tool -Y inner", "default", "shell -- tool -Y inner"},
		{"usage -Y inner", "default", "usage -Y inner"},
		{"usage daily --yard=inner", "default", "usage daily --yard=inner"},
		{"emu -Y work run tool -Y inner", "work", "emu run tool -Y inner"},
		{"emu --yes run -Y inner", "default", "emu --yes run -Y inner"},
		{"emu --session-wire view -Y inner", "default", "emu --session-wire view -Y inner"},
		// Values.
		{"logs -n -Y work", "default", "logs -n -Y work"},
		{"config sync push -m -Y --yard=work", "work", "config sync push -m -Y"},
		{"config sync push --message --yard=x", "default", "config sync push --message --yard=x"},
		{"sync . --name=-Y -Y work", "work", "sync . --name=-Y"},
		{"config set A -Y --scope yard", "default", "config set A -Y --scope yard"},
		{"config set A --yard=x B 1 --yard=work --scope yard", "work", "config set A --yard=x B 1 --scope yard"},
		{"config -y set --scope yard -Y work A 1", "work", "config -y set --scope yard A 1"},
		{"config repair-alias A -Y --local", "default", "config repair-alias A -Y --local"},
		// An undeclared option may take a value: the command refuses the rest.
		{"teardown --bogus -Y work", "default", "teardown --bogus -Y work"},
		{"init --config-consent-fd -Y", "default", "init --config-consent-fd -Y"},
		// Own selections and internal commands.
		{"service install x --yard work", "default", "service install x --yard work"},
		{"test-vms logs -Y work", "default", "test-vms logs -Y work"},
		{"remote add x host --yard work", "default", "remote add x host --yard work"},
		{"rpc --stdio -Y work", "default", "rpc --stdio -Y work"},
		{"svc emu -Y work status", "default", "svc emu -Y work status"},
		{"_state -Y work", "default", "_state -Y work"},
		// Refused.
		{line: "-Y work status -Y home"},
		{line: "status -Y work --yard=home"},
		{line: "@work teardown -Y home"},
		{line: "-Y work -Y home status"},
		{line: "status -Y"},
		{line: "shell -Y -- tool"},
	} {
		globals, err := ParseGlobals(strings.Fields(test.line), "")
		if err == nil {
			definition, _ := manifest.Lookup(globals.Rest[0])
			err = globals.TakeYard(definition)
		}
		if refused := test.yard == ""; refused || err != nil {
			if !refused || err == nil {
				t.Errorf("%s: %+v, %v", test.line, globals, err)
			}
			continue
		}
		selected := test.yard != "default" || slices.Contains(strings.Fields(test.line), "--yard=")
		if got := strings.Join(globals.Rest, " "); globals.Yard != test.yard || got != test.rest || globals.Explicit != selected {
			t.Errorf("%s: yard %q explicit %t rest %q, want %q %q", test.line, globals.Yard, globals.Explicit, got, test.yard, test.rest)
		}
	}
}

// The commands without the trailing selector follow from their definitions.
func TestYardAfterCommandExceptions(t *testing.T) {
	var without []string
	for _, definition := range shippedManifest(t).Commands() {
		if definition.Visibility == command.VisibilityPublic && !YardAfterCommand(definition) {
			without = append(without, definition.Name)
		}
	}
	if !slices.Equal(without, []string{"usage", "service", "test-vms"}) {
		t.Fatalf("public commands without a trailing yard selector: %v", without)
	}
}
