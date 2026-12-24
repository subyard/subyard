package hostruntime

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Subyard/Subyard/internal/testkit"
)

func TestNetworkManagerUserReadIgnoresTheCallersConfigTag(t *testing.T) {
	root := testkit.TempDir(t)
	binary := filepath.Join(root, "NetworkManager")
	testkit.WriteFile(t, binary, []byte("#!/bin/sh\nprintf '%s' \"${NM_CONFIG_ENABLE_TAG-unset}\"\n"), 0o700)
	t.Setenv("NM_CONFIG_ENABLE_TAG", "hides-an-override")
	output, err := NetworkManagerUserReader{Root: root, Binary: binary}.Read(context.Background())
	if err != nil || string(output) != "unset" {
		t.Fatalf("output=%q err=%v", output, err)
	}
}
