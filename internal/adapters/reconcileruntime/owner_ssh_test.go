package reconcileruntime

import (
	"context"
	"encoding/json"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/testkit"
)

// hermeticOwnerSSHD points route detection at a fixture sshd configuration.
func hermeticOwnerSSHD(t *testing.T, config string) {
	t.Helper()
	root := testkit.TempDir(t)
	path := filepath.Join(root, "sshd_config")
	testkit.WriteFile(t, path, []byte(config), 0o644)
	previous := ownerSSHDConfig
	ownerSSHDConfig = path
	t.Cleanup(func() { ownerSSHDConfig = previous })
}

func TestOwnerSSHDPortReadsConfigAndDropIns(t *testing.T) {
	root := testkit.TempDir(t)
	config := filepath.Join(root, "sshd_config")
	dropIn := filepath.Join(root, "sshd_config.d", "port.conf")
	if err := os.Mkdir(filepath.Dir(dropIn), 0o700); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, config, dropIn string
		want                 int
	}{
		{"none", "# Port 2200\nPermitRootLogin no\n", "", 0},
		{"custom", "Port 2200\n", "", 2200},
		{"standard first", "Port 2200\nPort=22\n", "", 22},
		{"drop-in", "", "Port 2022\n", 2022},
		{"match ends listeners", "Match User x\n    Port 2200\n", "", 0},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			testkit.WriteFile(t, config, []byte(test.config), 0o644)
			testkit.WriteFile(t, dropIn, []byte(test.dropIn), 0o644)
			if got := ownerSSHDPort(config); got != test.want {
				t.Fatalf("port = %d, want %d", got, test.want)
			}
		})
	}
}

func TestOwnerSSHEndpointSettingsWinAndInvalidHostIsReported(t *testing.T) {
	hermeticOwnerSSHD(t, "Port 2200\n")
	current, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	runtime := Runtime{Environment: []string{"OWNER_SSH_HOST=owner.example", "OWNER_SSH_PORT=2201", "SSH_HOST=yard-demo"}}
	payload, err := runtime.ownerSSHEndpoint(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var route ownerSSHRoute
	if err := json.Unmarshal(payload, &route); err != nil {
		t.Fatal(err)
	}
	want := ownerSSHRoute{Version: 1, Host: "owner.example", Port: 2201, User: current.Username, Home: current.HomeDir, Alias: "yard-demo"}
	if route != want {
		t.Fatalf("route = %+v", route)
	}
	runtime.Environment = []string{"OWNER_SSH_HOST=owner example"}
	if _, err := runtime.ownerSSHEndpoint(context.Background()); err == nil || !strings.Contains(err.Error(), `"owner example"`) {
		t.Fatalf("invalid host error = %v", err)
	}
	runtime.Environment = []string{"OWNER_SSH_HOST=owner.example"}
	payload, _ = runtime.ownerSSHEndpoint(context.Background())
	if json.Unmarshal(payload, &route) != nil || route.Port != 2200 {
		t.Fatalf("configured sshd port not used: %s", payload)
	}
}
