package hostruntime

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// NetworkManagerActive reports whether NetworkManager runs on this host. Outside
// yard start, a start then reads its settings as root.
func NetworkManagerActive(ctx context.Context, environment []string) (bool, error) {
	check := exec.CommandContext(ctx, "systemctl", "is-active", "NetworkManager")
	check.Env = environment
	output, checkErr := check.Output()
	state := strings.TrimSpace(string(output))
	switch state {
	case "inactive", "failed", "unknown":
		return false, nil
	case "active", "activating", "reloading", "deactivating":
		return true, nil
	case "":
		if checkErr != nil {
			return false, fmt.Errorf("inspect NetworkManager before host network check: %w", checkErr)
		}
		return false, errors.New("inspect NetworkManager before host network check: empty service state")
	default:
		return false, fmt.Errorf("inspect NetworkManager before host network check: unexpected state %q", state)
	}
}
