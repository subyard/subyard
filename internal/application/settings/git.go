// Package settings owns the desired configuration of a host: its Git source, the
// yards it configures, and the changes a command applies to both.
package settings

import (
	"context"
	"io"
	"strings"
)

// Native are the host programs that configuration commands run.
type Native struct {
	Git Git
}

// Git runs the Git commands of the configuration source.
type Git interface {
	// Run returns the whole output of one command. Its error is that of the
	// process; stderr holds what Git said.
	Run(context.Context, GitCommand) (stdout, stderr []byte, err error)
	// Share starts one SSH connection per endpoint of the remotes, for the
	// commands that carry it; nil leaves each command its own.
	Share(ctx context.Context, directory string, environment map[string]string, stderr io.Writer, remotes []GitRemote) GitConnection
}

// GitCommand is one Git command.
type GitCommand struct {
	// Directory is where Git starts; empty is the directory of this process.
	Directory   string
	Arguments   []string
	Environment map[string]string
	// Detached runs Git without the terminal: SSH asks there even without an
	// askpass program.
	Detached bool
	// Connection is the shared SSH connection, if any.
	Connection GitConnection
}

// GitRemote is one effective Git URL and the remote program Git runs on it.
type GitRemote struct{ URL, Program string }

// GitConnection is SSH shared by the commands that carry it, until closed.
type GitConnection interface{ Close() }

// GitSCPStyle reports a remote in the HOST:PATH form of SSH.
func GitSCPStyle(value string) bool {
	colon := strings.IndexByte(value, ':')
	slash := strings.IndexByte(value, '/')
	if colon <= 0 || slash >= 0 && slash < colon {
		return false
	}
	host := value[:colon]
	if strings.ContainsAny(host, `\ `) {
		return false
	}
	if at := strings.IndexByte(host, '@'); at >= 0 {
		user := host[:at]
		host = host[at+1:]
		if user == "" || strings.Contains(user, ":") {
			return false
		}
	}
	return host != ""
}
