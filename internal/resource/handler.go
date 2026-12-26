package resource

import (
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
)

// HandlerCall is one run of a resource handler.
type HandlerCall struct {
	Path        string
	Arguments   []string
	Directory   string
	Environment []string
	// Stdin is read only by a session.
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	// OwnerLock lends the admitted installation barrier to the handler.
	OwnerLock *os.File
	// Output is where the handler returns a link instead of its standard output.
	Output *os.File
}

// HandlerExit is the failure of a handler that ran. Code is its exit status,
// negative without one.
type HandlerExit struct {
	Code  int
	Cause error
}

func (exit *HandlerExit) Error() string { return exit.Cause.Error() }
func (exit *HandlerExit) Unwrap() error { return exit.Cause }

// CheckHandler refuses a handler that is not an executable regular file.
func CheckHandler(path string) error {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("resource handler is unavailable: %s", path)
	}
	return nil
}

// EnvironmentList is environment as a process takes it, in stable order.
func EnvironmentList(environment map[string]string) []string {
	list := make([]string, 0, len(environment))
	for _, name := range slices.Sorted(maps.Keys(environment)) {
		list = append(list, name+"="+environment[name])
	}
	return list
}
