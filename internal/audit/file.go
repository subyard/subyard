package audit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/safefs"
)

const defaultMaximum = int64(1024 * 1024)
const retainedAuditGenerations = 5

var (
	credentialURL = regexp.MustCompile(
		`(://[^/:@[:space:]]+:)[^/@[:space:]]+@|(://)[^/:@[:space:]]+@`,
	)
	urlQueryValue = regexp.MustCompile(
		`([?&][^=&#[:space:]]+=)[^&#[:space:]]+`,
	)
	urlFragment = regexp.MustCompile(`(#[^[:space:]]*)`)
)

type Invocation struct {
	Home        string
	Command     string
	Arguments   []string
	WorkingDir  string
	Yard        string
	Remote      string
	OperationID string
	Side        string
	Maximum     int64
	Now         time.Time
	PID         int
	BeforeWrite func(context.Context) (func(), bool, error)
}

type OperationLog struct {
	Home        string
	WorkingDir  string
	Yard        string
	Remote      string
	Maximum     int64
	BeforeWrite func(context.Context) (func(), bool, error)
}

func (sink OperationLog) WriteAudit(ctx context.Context, event domain.OperationEvent) error {
	return WriteInvocation(ctx, Invocation{
		Home: sink.Home, Command: event.Kind, WorkingDir: sink.WorkingDir,
		Yard: sink.Yard, Remote: sink.Remote, Maximum: sink.Maximum,
		OperationID: event.OperationID, Now: event.At, BeforeWrite: sink.BeforeWrite,
	})
}

// recordGrace is how long the record of a cancelled command still waits for a lock.
const recordGrace = 250 * time.Millisecond

// RecordContext bounds the locks a record waits for: it ends shortly after ctx,
// so an interrupted command stops waiting for another one, yet leaves its record
// when the lock is free.
func RecordContext(ctx context.Context) (context.Context, context.CancelFunc) {
	wait, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(recordGrace, cancel) })
	return wait, func() { stop(); cancel() }
}

// WriteInvocation appends an invocation. Its waits follow RecordContext.
func WriteInvocation(ctx context.Context, invocation Invocation) error {
	ctx, cancel := RecordContext(ctx)
	defer cancel()
	return writeInvocation(ctx, invocation, false)
}

// TryWriteInvocation appends an invocation without waiting for the log lock.
func TryWriteInvocation(ctx context.Context, invocation Invocation) error {
	return writeInvocation(ctx, invocation, true)
}

func writeInvocation(ctx context.Context, invocation Invocation, nonblocking bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if invocation.Home == "" {
		return nil
	}
	if invocation.BeforeWrite != nil {
		release, write, err := invocation.BeforeWrite(ctx)
		if err != nil {
			return err
		}
		if !write {
			return nil
		}
		defer release()
	}
	directory := filepath.Join(invocation.Home, "logs")
	if err := safefs.AdmitDir(directory, 0o700); err != nil {
		return err
	}
	if nonblocking {
		info, err := os.Lstat(directory)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("audit directory is unavailable: %s", directory)
		}
	} else if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(directory, 0o700); err != nil {
		return err
	}
	lock, err := safefs.OpenLock(filepath.Join(directory, ".yard.lock"), 0o600)
	if err != nil {
		return err
	}
	defer lock.Release()
	if nonblocking {
		err = lock.TryAcquireExclusive()
	} else {
		err = lock.Acquire(ctx, false, 0)
	}
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	path := filepath.Join(directory, "yard.log")
	maximum := invocation.Maximum
	if maximum <= 0 {
		maximum = defaultMaximum
	}
	info, err := os.Lstat(path)
	if err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing symbolic link audit log %s", path)
	}
	if err == nil && info.Size() >= maximum {
		if err := rotateAuditFiles(path); err != nil {
			return err
		}
	}
	// O_NOFOLLOW keeps a link created after the check from receiving the entry.
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()
	now := invocation.Now
	if now.IsZero() {
		now = time.Now()
	}
	pid := invocation.PID
	if pid == 0 {
		pid = os.Getpid()
	}
	side := invocation.Side
	if side == "" {
		side = detectSide()
	}
	fields := ""
	if invocation.Yard != "" && invocation.Yard != "default" {
		fields += " yard=" + cleanField(invocation.Yard)
	}
	if invocation.Remote != "" {
		fields += " remote=" + cleanField(invocation.Remote)
	}
	if invocation.OperationID != "" {
		fields += " op=" + cleanField(invocation.OperationID)
	}
	message := redactArguments(append([]string{invocation.Command}, invocation.Arguments...))
	_, err = fmt.Fprintf(file, "%s pid=%d cwd=%s where=%s%s -- %s\n",
		now.UTC().Format(time.RFC3339), pid, cleanField(invocation.WorkingDir), side, fields, message)
	return err
}

func rotateAuditFiles(path string) error {
	for generation := retainedAuditGenerations; generation >= 1; generation-- {
		source := path
		if generation > 1 {
			source = path + "." + strconv.Itoa(generation-1)
		}
		destination := path + "." + strconv.Itoa(generation)
		if err := os.Rename(source, destination); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func ReadAuditLines(home string, limit int) ([]string, error) {
	if home == "" {
		return nil, errors.New("audit home is required")
	}
	if limit < 1 {
		return nil, errors.New("audit line limit must be positive")
	}
	directory := filepath.Join(home, "logs")
	lines := make([]string, 0, limit)
	for generation := retainedAuditGenerations; generation >= 0; generation-- {
		name := "yard.log"
		if generation > 0 {
			name += "." + strconv.Itoa(generation)
		}
		path := filepath.Join(directory, name)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("audit log is not a regular file")
		}
		payload, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		for _, line := range strings.Split(strings.TrimSuffix(string(payload), "\n"), "\n") {
			if line != "" {
				lines = append(lines, line)
			}
		}
	}
	if len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	return lines, nil
}

func redactArguments(arguments []string) string {
	redacted := make([]string, 0, len(arguments))
	sshAgent := len(arguments) > 0 && arguments[0] == "ssh-agent"
	keyValue := false
	for _, argument := range arguments {
		if sshAgent && keyValue {
			redacted = append(redacted, "***")
			keyValue = false
			continue
		}
		if sshAgent && argument == "--key" {
			keyValue = true
		}
		if sshAgent && strings.HasPrefix(argument, "--key=") {
			argument = "--key=***"
		}
		if argument == "--" {
			redacted = append(redacted, "--", "***")
			break
		}
		argument = strings.ReplaceAll(argument, "\n", "\\n")
		argument = strings.ReplaceAll(argument, "\r", "\\r")
		argument = credentialURL.ReplaceAllString(argument, `${1}${2}***@`)
		argument = urlQueryValue.ReplaceAllString(argument, `${1}***`)
		argument = urlFragment.ReplaceAllString(argument, `#***`)
		redacted = append(redacted, argument)
	}
	return strings.Join(redacted, " ")
}

func cleanField(value string) string {
	value = strings.ReplaceAll(value, "\n", "\\n")
	value = strings.ReplaceAll(value, "\r", "\\r")
	value = strings.ReplaceAll(value, " ", "\\x20")
	return value
}

func detectSide() string {
	if value := os.Getenv("SUBYARD_SIDE"); value == "host" || value == "yard" {
		return value
	}
	if data, err := os.ReadFile("/run/systemd/container"); err == nil && strings.TrimSpace(string(data)) != "" {
		return "yard"
	}
	return "host"
}

func MaximumFrom(value string) int64 {
	maximum, err := strconv.ParseInt(value, 10, 64)
	if err != nil || maximum <= 0 {
		return defaultMaximum
	}
	return maximum
}
