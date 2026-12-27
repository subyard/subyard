package cli

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/rpc"
)

// A refused load is printed by many commands. Its own text must keep every
// refusal and hide values and absolute paths, whichever command prints it.
func TestRefusedLoadTextIsSafeAtEveryBoundary(t *testing.T) {
	const badShift, broadBase = "yards/named/config.env:1: SHIFT_MODE (local scalar settings): invalid value; must be one of shift, acl", "host base is too broad"
	fixture := sessionFixture(t)
	named := filepath.Join(fixture.ConfigHome, "yards", "named", "config.env")
	fixture.Write(named, "SHIFT_MODE=SENTINEL\nHOST_BASE=/home\nRESTRICTED_DISK_PATHS=/home\n")
	check := func(t *testing.T, text string, want ...string) {
		t.Helper()
		for _, refusal := range want {
			if !strings.Contains(text, refusal) {
				t.Errorf("missing %q: %s", refusal, text)
			}
		}
		for _, private := range []string{"SENTINEL", fixture.Root, "/home"} {
			if strings.Contains(text, private) {
				t.Errorf("printed %q: %s", private, text)
			}
		}
	}
	for _, arguments := range []string{"config status --all-local", "check --host"} {
		t.Run(arguments, func(t *testing.T) {
			result := fixture.Run(Options{Incus: sessionIncus("Running")}, strings.Fields(arguments)...)
			if result.Code == 0 {
				t.Error("the command accepted a refused yard")
			}
			check(t, result.Stderr, badShift, broadBase)
		})
	}
	program := fixture.New(Options{})
	t.Run("rpc", func(t *testing.T) {
		_, err := program.loadContext("named")
		fault := operationRPCError(rpc.CodePlanFailed, fmt.Errorf("prepare: %w", err))
		check(t, fault.Message, badShift, broadBase)
		check(t, string(fault.Data), broadBase)
		if data := decodeErrorData(t, fault); len(data.Refusals) != 2 || data.Refusals[0].Code != config.SourceInvalidCode ||
			!slices.Equal(data.Refusals[0].Names, []string{"SHIFT_MODE"}) || data.Refusals[0].Text != "SHIFT_MODE: invalid value; must be one of shift, acl" || data.Incomplete {
			t.Errorf("typed refusals = %+v", data)
		}
	})
	t.Run("rpc without a setting", func(t *testing.T) {
		broken := filepath.Join(fixture.ConfigHome, "yards", "broken", "config.env")
		fixture.Write(broken, "SENTINEL text\n")
		_, err := program.loadContext("broken")
		fault := operationRPCError(rpc.CodePlanFailed, err)
		check(t, string(fault.Data), "scalar settings: only variable assignments are allowed")
		if data := decodeErrorData(t, fault); len(data.Refusals) != 1 || data.Refusals[0].Names != nil || data.Incomplete {
			t.Errorf("typed refusals = %+v", data)
		}
		// The terminal of a remote client still names the owner's file and line.
		if text, lines, _ := ownerErrorReport(fault); !strings.Contains(text, "yards/broken/config.env:1 ") || lines != nil {
			t.Errorf("owner error = %q %q", text, lines)
		}
	})
	t.Run("rpc with an unknown name", func(t *testing.T) {
		fixture.Write(filepath.Join(fixture.ConfigHome, "yards", "broken", "config.env"), "MY_SECRET_x=1\n")
		_, err := program.loadContext("broken")
		fault := operationRPCError(rpc.CodePlanFailed, err)
		check(t, fault.Message, "MY_SECRET_x")
		check(t, string(fault.Data), "an unknown setting appears to contain secret material")
		if data := decodeErrorData(t, fault); strings.Contains(string(fault.Data), "MY_SECRET_x") || len(data.Refusals) != 1 || data.Refusals[0].Names != nil {
			t.Errorf("typed refusals = %+v", data)
		}
	})
	t.Run("unknown yard", func(t *testing.T) {
		_, _, err := program.loadInitContext("missing", true, []string{"--configs"})
		if !errors.Is(err, config.ErrUnknownYard) || err.Error() != `unknown yard "missing"` {
			t.Errorf("init = %v", err)
		}
		_, _, sources, err := program.discoverReleaseContext("missing", fixture.ConfigHome)
		if !errors.Is(err, config.ErrUnknownYard) || sources != nil {
			t.Errorf("release discovery = %v, sources %v", err, sources)
		}
	})
	t.Run("retired template", func(t *testing.T) {
		fixture.Write(named, "YARD_TEMPLATE=e2e-vms\n")
		_, err := program.loadContext("named")
		if !config.IsRetiredYardTemplate(err) {
			t.Fatalf("load = %v", err)
		}
		check(t, err.Error(), `retired in "yards/named/config.env"`)
	})
}
