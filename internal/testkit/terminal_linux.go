package testkit

import (
	"os"
	"testing"

	"github.com/Subyard/Subyard/internal/pty"
)

// OpenTerminal returns both ends of a new pseudo-terminal.
func OpenTerminal(t testing.TB) (master, terminal *os.File) {
	t.Helper()
	master, terminal, err := pty.Open()
	if err != nil {
		t.Skip("no pseudo-terminal:", err)
	}
	t.Cleanup(func() { _ = master.Close() })
	t.Cleanup(func() { _ = terminal.Close() })
	return master, terminal
}
