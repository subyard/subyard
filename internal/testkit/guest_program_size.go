package testkit

import (
	"fmt"
	"testing"
)

const guestArgLimit = 128 * 1024

// CheckGuestCommandSize measures program operands in a recorded guest command.
func CheckGuestCommandSize(t testing.TB, command []string, positions ...int) {
	t.Helper()
	for _, index := range positions {
		if index >= len(command) || command[index] == "" {
			t.Fatalf("guest command has no program at argv[%d]", index)
		}
		CheckGuestProgramSize(t, fmt.Sprintf("%s argv[%d]", t.Name(), index), command[index])
	}
}

// CheckGuestProgramSize counts bytes in the completed argument, including the
// terminating NUL that Linux counts against MAX_ARG_STRLEN on 4 KiB pages.
func CheckGuestProgramSize(t testing.TB, name, program string) {
	t.Helper()
	const threshold = guestArgLimit / 2
	size := len(program) + 1
	if size > 1 {
		t.Logf("%s: %d bytes", name, size-1)
	}
	if size > threshold {
		t.Errorf("%s is %d bytes including NUL, above the %d-byte guest argument threshold. Move the program or embedded data to stdin, or compress the program.", name, size, threshold)
	}
}
