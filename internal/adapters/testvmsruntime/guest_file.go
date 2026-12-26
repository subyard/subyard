package testvmsruntime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"syscall"
)

// Check the byte count because a disconnected stdin stream can look like EOF.
const guestFileScript = `
destination=$1
size=$2
owner=$3
mode=$4
if [ "$5" = yes ]; then
  umask 022
  mkdir -p -- "${destination%/*}"
fi
temporary=
trap 'if [ -n "$temporary" ]; then rm -f -- "$temporary" || :; fi' EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM
temporary=$(mktemp -- "$destination.new.XXXXXXXX")
cat > "$temporary"
if [ "$(stat -c %s -- "$temporary")" != "$size" ]; then
  printf 'incomplete guest file transfer: %s\n' "$destination" >&2
  exit 1
fi
chown -- "$owner" "$temporary"
chmod -- "$mode" "$temporary"
sync -- "$temporary"
mv -fT -- "$temporary" "$destination"
`

func streamGuestFile(ctx context.Context, runner CommandRunner, incus, project, instance string,
	environment []string, source, destination, owner, mode, createParents string,
) error {
	input, err := os.Open(source)
	if err != nil {
		return fmt.Errorf("failed to open source file %q: %w", source, err)
	}
	defer input.Close()
	info, err := input.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("source file %q is not a regular file", source)
	}
	// The recipe goes into a fresh builder, so an unspecified owner comes
	// from the source. Profile uploads can retain an existing guest owner.
	if owner == "" {
		stat := info.Sys().(*syscall.Stat_t)
		owner = fmt.Sprintf("%d:%d", stat.Uid, stat.Gid)
	}
	if mode == "" {
		mode = fmt.Sprintf("%04o", info.Mode().Perm())
	}
	_, _, err = runner.Run(ctx, incus, []string{
		"exec", instance, "--project", project, "--mode=non-interactive", "--",
		"sh", "-eu", "-c", guestFileScript, "subyard-install-file",
		destination, strconv.FormatInt(info.Size(), 10), owner, mode, createParents,
	}, environment, input)
	if err != nil {
		var command *CommandError
		if errors.As(err, &command) {
			// Keep the native diagnostic and status without rendering the script.
			failure := *command
			failure.Args = nil
			err = &failure
		}
		return fmt.Errorf("staging %s into %s: %w", destination, instance, err)
	}
	return nil
}
