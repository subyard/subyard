package childwork

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/term"
)

// NotifyContext is cancelled by an interrupt, a termination request or a closed
// terminal. The same signal again hurries the work that is stopping. A different
// one does not: a nested engine gets the terminal's interrupt and its parent's
// termination request for one keypress.
func NotifyContext(parent context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	signals := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) {
		signals = append(signals, syscall.SIGHUP)
	}
	caught := make(chan os.Signal, 8)
	signal.Notify(caught, signals...)
	go func() {
		seen := map[os.Signal]bool{}
		for received := range caught {
			if seen[received] {
				Hurry()
			}
			seen[received] = true
			cancel()
		}
	}()
	return ctx, func() {
		signal.Stop(caught)
		close(caught)
		cancel()
	}
}

func isTerminal(file *os.File) bool { return term.IsTerminal(int(file.Fd())) }
