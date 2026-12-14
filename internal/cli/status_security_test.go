package cli

import (
	"bytes"
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Subyard/Subyard/internal/adapters/statusruntime"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

// The status summary and `yard security` run one check, network audit
// included: status shows FAIL exactly when the command exits 1.
func TestStatusSecurityMatchesSecurityCommand(t *testing.T) {
	for _, test := range []struct {
		name       string
		unreadable bool
		exitCode   int
	}{
		{name: "network audit fails", unreadable: true, exitCode: 1},
		{name: "converged policy", exitCode: 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newFixture(t)
			policy, _ := yardnetwork.Decode(nil)
			var host yardnetwork.Host = &networkCLIHost{policy: policy, ready: true}
			if test.unreadable {
				host = unreadablePolicyHost{&networkCLIHost{policy: policy, ready: true}}
			}
			// Keys outside the synthetic checkout leave the network audit the only failure.
			environment := append(slices.Clone(fixture.Environment), "SUBYARD_KEYS_ROOT="+filepath.Join(testkit.TempDir(t), "keys"))
			var stdout, stderr bytes.Buffer
			program := fixture.New(Options{Incus: &testkit.Incus{}, Environment: environment,
				NetworkPolicy: &yardnetwork.Service{Host: host, Lock: testNetworkPolicyLock{}}, Stdout: &stdout, Stderr: &stderr})
			loaded, err := program.loadContext("default")
			if err != nil {
				t.Fatal(err)
			}
			if code := program.runSecurity(context.Background(), loaded, []string{"--quiet"}); code != test.exitCode {
				t.Fatalf("security exit=%d stderr=%q", code, stderr.String())
			}
			facts, err := program.localStatusFacts(loaded, nil).ReadStatusFacts(context.Background(), loaded.Context, false)
			if err != nil {
				t.Fatal(err)
			}
			if (facts.Security == "FAIL") != (test.exitCode == 1) {
				t.Fatalf("status security %q disagrees with security exit %d", facts.Security, test.exitCode)
			}
		})
	}
}

// Local status repair hints name the selected yard, so they run against it.
func TestStatusRepairHintsCarryTheYardSelector(t *testing.T) {
	fixture := newFixture(t)
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards/demo/config.env"), "SSH_PORT=2233\n")
	program := fixture.New(Options{Program: "yard", Incus: &testkit.Incus{}})
	for yard, want := range map[string]string{"default": "yard", "demo": "yard -Y demo"} {
		loaded, err := program.loadContext(yard)
		if err != nil {
			t.Fatal(err)
		}
		runtime, ok := program.localStatusFacts(loaded, nil).(statusruntime.Runtime)
		if !ok || runtime.Program != want {
			t.Fatalf("yard %s status hints use %q, want %q", yard, runtime.Program, want)
		}
	}
}
