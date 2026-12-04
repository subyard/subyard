package reconcileruntime

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// ownerSSHEndpointPath publishes how an operator who can already SSH to the owner
// reaches this yard: the owner address and setup account, and the yard alias on the owner.
// In-yard tools use it to print commands; it grants no access by itself.
const ownerSSHEndpointPath = "/etc/subyard/ssh.json"

const ownerSSHEndpointCheck = `f=` + ownerSSHEndpointPath + `
[ ! -L "$f" ] && [ -f "$f" ] && [ "$(stat -c %a:%u:%g "$f")" = 644:0:0 ] && cat "$f"`

// ownerSSHDConfig is the owner's sshd configuration; tests replace it.
var ownerSSHDConfig = "/etc/ssh/sshd_config"

var ownerSSHHostPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.:-]*$`)

type ownerSSHRoute struct {
	Version int    `json:"version"`
	Host    string `json:"host,omitempty"`
	Port    int    `json:"port"`
	User    string `json:"user"`
	Home    string `json:"home"`
	Alias   string `json:"alias"`
}

func (runtime Runtime) ownerSSHEndpoint(ctx context.Context) ([]byte, error) {
	operator, err := runtime.operatorIdentity()
	if err != nil {
		return nil, err
	}
	alias := runtime.Yard.SSHHost
	if alias == "" {
		alias = runtime.environmentDefault("SSH_HOST", "yard")
	}
	// The alias, its transport key and the share sockets belong to the setup account.
	route := ownerSSHRoute{Version: 1, User: operator.Username, Home: operator.HomeDir, Alias: alias}
	// An explicit host such as the operator's own name for the owner wins over detection.
	if host := runtime.environmentValue("OWNER_SSH_HOST"); host != "" {
		if !ownerSSHHostPattern.MatchString(host) {
			return nil, fmt.Errorf("OWNER_SSH_HOST %q must be a host name or IP address", host)
		}
		route.Host = host
	} else if host := runtime.previewHost(ctx); host != "127.0.0.1" {
		route.Host = host
	}
	route.Port = 22
	if raw := runtime.environmentValue("OWNER_SSH_PORT"); raw != "" {
		if route.Port, err = strconv.Atoi(raw); err != nil || route.Port < 1 || route.Port > 65535 {
			return nil, fmt.Errorf("OWNER_SSH_PORT %q must be a port from 1 to 65535", raw)
		}
	} else if port := ownerSSHDPort(ownerSSHDConfig); port != 0 {
		route.Port = port
	}
	payload, _ := json.Marshal(route)
	return append(payload, '\n'), nil
}

// ownerSSHDPort reads Port lines from the sshd configuration and its drop-ins:
// 22 when listed, otherwise the first one, or 0 when none is declared.
func ownerSSHDPort(config string) int {
	paths := []string{config}
	dropIns, _ := filepath.Glob(filepath.Join(filepath.Dir(config), "sshd_config.d", "*.conf"))
	var ports []int
	for _, path := range append(paths, dropIns...) {
		file, err := os.Open(path)
		if err != nil {
			continue
		}
		scanner := bufio.NewScanner(file)
		for scanner.Scan() {
			fields := strings.Fields(strings.ReplaceAll(scanner.Text(), "=", " "))
			if len(fields) < 2 {
				continue
			}
			if strings.EqualFold(fields[0], "match") {
				break // Port is not valid inside Match blocks.
			}
			if port, err := strconv.Atoi(fields[1]); strings.EqualFold(fields[0], "port") && err == nil && port > 0 && port < 65536 {
				ports = append(ports, port)
			}
		}
		file.Close()
	}
	for _, port := range ports {
		if port == 22 {
			return 22
		}
	}
	if len(ports) != 0 {
		return ports[0]
	}
	return 0
}
