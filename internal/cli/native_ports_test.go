package cli

import (
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/wiring"
)

func init() { defaultNativePorts = wiring.Native{} }

func TestNewRequiresNativePorts(t *testing.T) {
	native := defaultNativePorts
	defaultNativePorts = nil
	defer func() { defaultNativePorts = native }()
	if _, err := New(Options{RepositoryRoot: "../.."}); err == nil || !strings.Contains(err.Error(), "native ports are required") {
		t.Fatalf("New without native ports = %v", err)
	}
}
