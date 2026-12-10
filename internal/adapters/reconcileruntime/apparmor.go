package reconcileruntime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func (runtime Runtime) incusAppArmorDisabled(ctx context.Context) (bool, error) {
	unknown := func(err error) (bool, error) {
		return false, fmt.Errorf("Incus AppArmor capability unknown: %w; check incus.service and retry init", err)
	}
	systemctl, err := runtime.executableFromPath("systemctl")
	if err != nil {
		return unknown(errors.New("systemctl is unavailable"))
	}
	command := exec.CommandContext(ctx, systemctl, "show", "incus.service", "-p", "Environment", "--value")
	command.Env = runtime.Environment
	output, err := command.Output()
	if err != nil {
		if ctx.Err() != nil {
			return unknown(ctx.Err())
		}
		// Neither stdout nor stderr is safe to include: both can contain environment values.
		return unknown(errors.New("systemctl show failed"))
	}
	disabled, err := parseIncusAppArmor(strings.TrimRight(string(output), "\n"))
	if err != nil {
		return unknown(err)
	}
	return disabled, nil
}

// systemctl serializes Environment as shell-quoted assignments. Decode without
// evaluation so a flag-shaped substring in another value cannot become a flag.
// This observes the loaded Environment= property, not the daemon's full process
// environment. Compatibility provisioning completes reload/restart before init.
func parseIncusAppArmor(output string) (bool, error) {
	invalid := errors.New("invalid or ambiguous systemctl Environment output")
	if strings.ContainsAny(output, "\x00\x01\r\n") {
		return false, invalid
	}
	seen, disabled := false, false
	for i := 0; i < len(output); {
		if output[i] == ' ' || output[i] == '\t' {
			i++
			continue
		}
		var token strings.Builder
		var quote byte
		for ; i < len(output); i++ {
			c := output[i]
			if quote == 0 && (c == ' ' || c == '\t') {
				break
			}
			if c == '\\' && quote != '\'' {
				i++
				if i == len(output) {
					return false, invalid
				}
				// systemctl escapes only these bytes inside double quotes. Never
				// turn a malformed value such as "fa\lse" into the token "false".
				if quote == '"' && !strings.ContainsRune("\\\"$`", rune(output[i])) {
					return false, invalid
				}
				token.WriteByte(output[i])
			} else if quote != 0 && c == quote {
				quote = 0
			} else if quote == 0 && (c == '\'' || c == '"') {
				quote = c
			} else {
				token.WriteByte(c)
			}
		}
		name, value, assignment := strings.Cut(token.String(), "=")
		if quote != 0 || !assignment || name == "" {
			return false, invalid
		}
		for index, c := range name {
			if !(c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || index > 0 && c >= '0' && c <= '9') {
				return false, invalid
			}
		}
		if name == "INCUS_SECURITY_APPARMOR" {
			if seen || (value != "true" && value != "false") {
				return false, invalid
			}
			seen, disabled = true, value == "false"
		}
	}
	return disabled, nil
}

// dockerAppArmorMaskSource is the source the Docker AppArmor mask binds: /dev/null, as earlier
// releases expect, except on a host inside a user namespace (an unprivileged container), which
// cannot bind that device node read-only into the yard and binds an empty data-root file instead.
func (runtime Runtime) dockerAppArmorMaskSource() (string, error) {
	nested, err := runtime.hostUsesUserNamespace()
	if err != nil {
		return "", err
	}
	if !nested {
		return "/dev/null", nil
	}
	return filepath.Join(runtime.Yard.Paths.DataHome, "docker-apparmor-disabled"), nil
}

func (runtime Runtime) hostUsesUserNamespace() (bool, error) {
	root := runtime.ProcRoot
	if root == "" {
		root = "/proc"
	}
	uidMap, err := os.ReadFile(filepath.Join(root, "self", "uid_map"))
	if err != nil {
		return false, fmt.Errorf("read the host user namespace map: %w", err)
	}
	return strings.Join(strings.Fields(string(uidMap)), " ") != "0 0 4294967295", nil
}
