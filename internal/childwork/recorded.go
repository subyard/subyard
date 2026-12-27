package childwork

import (
	"io"
	"os"
	"os/exec"
	"sync"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// Recorded is an output of a command that keeps a copy of what is written to it.
type Recorded struct {
	Output io.Writer
	Copy   io.Writer
}

func (recorded *Recorded) Write(value []byte) (int, error) {
	_, _ = recorded.Copy.Write(value)
	return recorded.Output.Write(value)
}

// Unrecorded is the output behind stream, for a child that must get the terminal itself.
func Unrecorded(stream io.Writer) io.Writer {
	if recorded, ok := stream.(*Recorded); ok {
		return recorded.Output
	}
	return stream
}

// record connects the recorded standard error of a script, and its standard output if
// that is the same one, through a pipe of our own: that of exec.Cmd would keep Wait
// until every process the script left running has ended. A terminal stays the standard
// output, since programs base their progress and colours on it. The keeper holds the
// read end too, so that a script can still write, and finish its cleanup, after this
// process was killed.
func record(command *exec.Cmd) (started, finished func(), err error) {
	recorded, ok := command.Stderr.(*Recorded)
	if !ok {
		return func() {}, func() {}, nil
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	output := Unrecorded(command.Stdout)
	if file, ok := output.(*os.File); command.Stdout == command.Stderr && !(ok && term.IsTerminal(int(file.Fd()))) {
		output = writer
	}
	command.Stdout, command.Stderr = output, writer

	release, descriptor := Hold(reader), int(reader.Fd())
	var mu sync.Mutex
	open, buffer := true, make([]byte, 32<<10)
	// pass hands on what the pipe holds now. A failing output must not stop the
	// script or its record.
	pass := func() (count int, more bool) {
		mu.Lock()
		defer mu.Unlock()
		if open && readable(descriptor, 0) {
			count, _ = reader.Read(buffer)
			_, _ = recorded.Write(buffer[:count])
			open = count > 0
		}
		return count, open
	}
	go func() { // Until the last process that has the pipe ends.
		for more := true; more; _, more = pass() {
			readable(descriptor, -1)
		}
		release()
		_ = reader.Close()
	}()
	return func() { _ = writer.Close() }, func() {
		release()
		// What the script wrote is in the pipe, which holds no more than this.
		for left := 64 << 10; left > 0; {
			count, _ := pass()
			if count == 0 {
				return
			}
			left -= count
		}
	}, nil
}

// readable reports that reading would not block, also at the end of the file.
func readable(descriptor, milliseconds int) bool {
	for {
		count, err := unix.Poll([]unix.PollFd{{Fd: int32(descriptor), Events: unix.POLLIN}}, milliseconds)
		if err != unix.EINTR {
			return count > 0
		}
	}
}
