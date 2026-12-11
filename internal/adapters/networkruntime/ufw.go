package networkruntime

import (
	"os"
	"strings"
)

// UFWActive reports whether UFW is enabled on this host. ufw.conf is
// world-readable, so a check needs no root.
func UFWActive() bool { return ufwActiveAt("/etc/ufw/ufw.conf") }

func ufwActiveAt(path string) bool {
	content, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(content), "\n") {
		key, value, found := strings.Cut(strings.TrimSpace(line), "=")
		if found && key == "ENABLED" && strings.EqualFold(strings.Trim(value, "\"' "), "yes") {
			return true
		}
	}
	return false
}
