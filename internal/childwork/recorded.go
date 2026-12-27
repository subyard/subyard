package childwork

import (
	"io"
	"os"
	"os/exec"
	"time"

	"golang.org/x/term"
)

// recordWait bounds the wait for output of a process that a finished script left running.
const recordWait = 2 * time.Second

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

// keepTerminal leaves a child its terminal as standard output, on which programs base
// their progress and colours. Only its standard error is then recorded.
func keepTerminal(command *exec.Cmd) {
	if output, ok := Unrecorded(command.Stdout).(*os.File); ok && term.IsTerminal(int(output.Fd())) {
		command.Stdout = output
	}
}

// record connects a script's recorded outputs through pipes of our own: those of
// exec.Cmd would keep Wait until every process the script left running has ended.
// The keeper holds the read ends too, so that a script can still write, and finish
// its cleanup, after this process was killed.
func record(command *exec.Cmd) (started, finished func(), err error) {
	var writers []*os.File
	var releases []func()
	var copies []chan struct{}
	started = func() {
		for _, writer := range writers {
			_ = writer.Close()
		}
	}
	finished = func() {
		for _, release := range releases {
			release()
		}
		timeout := time.After(recordWait)
		for _, done := range copies {
			select {
			case <-done:
			case <-timeout:
				return // The copy goes on for the process that was left.
			}
		}
	}
	keepTerminal(command)
	pipes := map[*Recorded]*os.File{}
	for _, stream := range []*io.Writer{&command.Stdout, &command.Stderr} {
		recorded, ok := (*stream).(*Recorded)
		if !ok {
			continue
		}
		if pipes[recorded] == nil {
			reader, writer, err := os.Pipe()
			if err != nil {
				started()
				finished()
				return nil, nil, err
			}
			done := make(chan struct{})
			pipes[recorded] = writer
			release := Hold(reader)
			writers, releases, copies = append(writers, writer), append(releases, release), append(copies, done)
			go func() {
				defer close(done)
				defer reader.Close()
				defer release()
				_, _ = io.Copy(recorded, reader)
			}()
		}
		*stream = pipes[recorded]
	}
	return started, finished, nil
}
