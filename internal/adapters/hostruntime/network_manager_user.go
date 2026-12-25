package hostruntime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/Subyard/Subyard/internal/domain"
)

// NetworkManagerUserReader reads NetworkManager's effective configuration without root.
// Without access NetworkManager skips a directory, the old main file and a link into a closed
// directory silently and still succeeds, so every visible source is opened first.
// The internal file under /var/lib/NetworkManager is closed to users even as to its existence;
// only a root read covers it.
type NetworkManagerUserReader struct {
	Root   string // holds the configuration directories; empty means /
	Binary string // empty means the host's NetworkManager
}

// Read returns the configuration, or an error that names every closed source.
func (reader NetworkManagerUserReader) Read(ctx context.Context) ([]byte, error) {
	if err := reader.closedSources(); err != nil {
		return nil, err
	}
	binary := reader.Binary
	if binary == "" {
		var ok bool
		if binary, ok = (NetworkGuard{}).lookup("NetworkManager"); !ok {
			return nil, errors.New("NetworkManager is active but its binary is unavailable")
		}
	}
	command := exec.CommandContext(ctx, binary, "--print-config")
	// The tag turns drop-ins on or off for this process only, not for the service.
	command.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool {
		return strings.HasPrefix(entry, "NM_CONFIG_ENABLE_TAG=")
	})
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil {
		return nil, fmt.Errorf("cannot read NetworkManager's settings without root: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	// NetworkManager also skips silently what was closed since the check above.
	if err := reader.closedSources(); err != nil {
		return nil, err
	}
	return output, nil
}

func (reader NetworkManagerUserReader) closedSources() error {
	var closed []error
	for _, directory := range []string{"usr/lib", "run", "etc"} {
		closed = append(closed, closedConfigDirectory(filepath.Join("/", reader.Root, directory, "NetworkManager/conf.d"))...)
	}
	for _, name := range []string{"nm-system-settings.conf", "NetworkManager.conf"} {
		closed = append(closed, closedConfigFile(filepath.Join("/", reader.Root, "etc/NetworkManager", name)))
	}
	if err := domain.CollectRefusals(closed...); err != nil {
		return fmt.Errorf("cannot read NetworkManager's settings without root: %w", err)
	}
	return nil
}

func closedConfigDirectory(path string) []error {
	entries, err := os.ReadDir(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return []error{err}
	}
	var closed []error
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".conf") {
			closed = append(closed, closedConfigFile(filepath.Join(path, entry.Name())))
		}
	}
	return closed
}

// closedConfigFile opens through links, as NetworkManager does, and never blocks on a FIFO.
// An absent file, or a link to one, is absent for root too.
func closedConfigFile(path string) error {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	if _, err := file.Read(make([]byte, 1)); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}
