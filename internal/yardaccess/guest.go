package yardaccess

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
)

// The scripts for a developer's files run as the developer, never as root:
// whatever the guest puts in place of a path, they reach only what the
// developer can reach anyway.
const (
	exitLink = 40 + iota
	exitForeign
	exitAbsent
	exitChanged

	// A directory without search permission hides its files, which is not
	// the same as having none.
	locateDir = `
home="$(getent passwd "$(id -u)" | cut -d: -f6)"
dir="$home/.ssh"
[ -x "$home" ] || exit 41
if [ -L "$dir" ]; then exit 40; fi
if [ -e "$dir" ]; then { [ -d "$dir" ] && [ -O "$dir" ] && [ -x "$dir" ]; } || exit 41; fi
`
	locate = locateDir + `
file="$dir/authorized_keys"
if [ -L "$file" ]; then exit 40; fi
if [ -e "$file" ]; then { [ -f "$file" ] && [ -O "$file" ]; } || exit 41; fi
`
	readScript = locate + `
[ -e "$file" ] || exit 42
head -c "$1" -- "$file"`

	// The new contents replace the file in one rename, so an interruption
	// leaves the old file. The fixed temporary name is reused by the next run.
	writeScript = locate + `
umask 077
[ -d "$dir" ] || mkdir -- "$dir"
` + replaceFile
	replaceFile = `next="$dir/.$(basename -- "$file").subyard-access"
sum() { sha256sum < "$1" | cut -d" " -f1; }
rm -f -- "$next"
trap 'rm -f -- "$next"' EXIT
set -C
cat > "$next"
[ "$(sum "$next")" = "$2" ]
now=absent
[ ! -e "$file" ] || now="$(sum "$file")"
[ "$now" = "$1" ] || exit 43
mv -fT -- "$next" "$file"`
)

// runAs runs a script in the yard as user, or as root without one.
func runAs(ctx context.Context, executor ports.InstanceExecutor, yard domain.Context, user string, stdin []byte, script string, arguments ...string) (ports.InstanceExecResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	command := append([]string{"sh", "-eu", "-c", script, "sh"}, arguments...)
	if user != "" {
		command = append([]string{"/usr/sbin/runuser", "-u", user, "--"}, command...)
	}
	return executor.Exec(ctx, yard.IncusProject, yard.YardInstanceName, ports.InstanceExecRequest{
		Command: command, Stdin: stdin, MaxOutput: maxFileBytes + 1,
	})
}

func run(ctx context.Context, executor ports.InstanceExecutor, yard domain.Context, stdin []byte, script string, arguments ...string) ([]byte, error) {
	result, err := runAs(ctx, executor, yard, yard.DevUser, stdin, script, arguments...)
	switch result.ExitCode {
	case 0:
		if err != nil {
			return nil, fmt.Errorf("manage authorized_keys in the yard: %w", err)
		}
		return result.Stdout, nil
	case exitLink:
		return nil, errors.New("the yard's ~/.ssh or authorized_keys is a symbolic link, which is not followed; replace it with the file itself")
	case exitForeign:
		return nil, errors.New("the yard's ~/.ssh or authorized_keys is not a plain directory and file that the developer account owns and can open")
	case exitChanged:
		return nil, domain.ErrPlanStale
	}
	return nil, fmt.Errorf("manage authorized_keys in the yard: %w", &ports.GuestExitError{Code: result.ExitCode})
}

// Read returns the yard's current file; a missing one is empty.
func Read(ctx context.Context, executor ports.InstanceExecutor, yard domain.Context) (File, error) {
	contents, err := run(ctx, executor, yard, nil, readScript, strconv.Itoa(maxFileBytes+1))
	var exit *ports.GuestExitError
	if errors.As(err, &exit) && exit.Code == exitAbsent {
		return File{}, nil
	}
	if err != nil {
		return File{}, err
	}
	if len(contents) > maxFileBytes {
		return File{}, errors.New("the yard's authorized_keys is larger than 256 KiB; remove what does not belong there")
	}
	return File{contents: contents, present: true}, nil
}

// Write replaces the file with the planned contents, unless it changed since it was read.
func (file File) Write(ctx context.Context, executor ports.InstanceExecutor, yard domain.Context, change Change) error {
	if !change.Changed {
		return nil
	}
	if len(change.next) > maxFileBytes {
		return errors.New("the yard's authorized_keys would become larger than 256 KiB; remove what does not belong there")
	}
	_, err := run(ctx, executor, yard, change.next, writeScript, file.digest(), digest(change.next))
	return err
}
