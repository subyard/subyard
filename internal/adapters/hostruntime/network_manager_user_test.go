package hostruntime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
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

func TestNetworkManagerUserReadRefusesDirectoryClosedDuringTheRead(t *testing.T) {
	root := testkit.TempDir(t)
	directory := filepath.Join(root, "run/NetworkManager/conf.d")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(directory, 0o700) })
	binary := filepath.Join(root, "NetworkManager")
	testkit.WriteFile(t, binary, []byte("#!/bin/sh\nchmod 000 '"+directory+"'\n"), 0o700)
	if _, err := (NetworkManagerUserReader{Root: root, Binary: binary}).Read(context.Background()); err == nil || !strings.Contains(err.Error(), directory) {
		t.Fatalf("closed directory accepted: %v", err)
	}
}
