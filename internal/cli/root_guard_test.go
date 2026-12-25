package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/safefs"
	"github.com/Subyard/Subyard/internal/shellquote"
)

// rootGuardLog records calls of the root command that no test set up.
var rootGuardLog string

// guardRootCommand puts a refusing root command first on PATH for the whole test
// binary, so no test reaches the real one. A test's own fake comes before it.
func guardRootCommand() (cleanup func(), err error) {
	directory, err := os.MkdirTemp("", "subyard-root-guard-")
	if err != nil {
		return nil, err
	}
	rootGuardLog = filepath.Join(directory, "calls")
	script := "#!/bin/sh\nprintf '%s\\n' \"$HOME: sudo $*\" >> " + shellquote.Word(rootGuardLog) + "\nexit 1\n"
	if err := safefs.WriteFile(filepath.Join(directory, "sudo"), []byte(script), safefs.Options{Mode: 0o700}); err != nil {
		return nil, err
	}
	return func() { _ = os.RemoveAll(directory) }, os.Setenv("PATH", directory+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// failOnRootCalls fails t when its fixture's CLI called the root command without a fake.
func failOnRootCalls(t *testing.T, home string) {
	calls, _ := os.ReadFile(rootGuardLog)
	for _, call := range strings.Split(string(calls), "\n") {
		if strings.HasPrefix(call, home+": ") {
			t.Errorf("unexpected root call (set up withCommands or effectiveUID): %s", call)
		}
	}
}
