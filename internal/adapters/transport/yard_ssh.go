package transport

import (
	"context"
	"time"
)

// YardSSH reaches a yard's L1 connection through its existing SSH alias.
type YardSSH struct{ Env []string }

func (ssh YardSSH) Configuration(ctx context.Context, alias string) ([]byte, error) {
	return Process{Program: "ssh", Arguments: []string{"-G", alias},
		Env: ssh.Env, Timeout: 5 * time.Second, MaxBytes: 1 << 20}.Call(ctx, "", nil)
}

func (ssh YardSSH) Identity(ctx context.Context, alias string) ([]byte, error) {
	// The trust gate verifies existing pins for the entire proxy chain and refuses
	// unknown keys. No project directory discovery or per-project RPC is needed.
	return Process{Program: "ssh", SSHTarget: alias,
		Arguments: []string{"-T", "-o", "BatchMode=yes", "-o", "ConnectTimeout=3", "-o", "ForwardAgent=no", "-o", "ClearAllForwardings=yes", alias, "--", "hostname; id -un; test -d /srv/workspaces && printf 'subyard-workspaces\\n'"},
		Env:       ssh.Env, Timeout: 10 * time.Second, MaxBytes: 4096}.Call(ctx, "", nil)
}
