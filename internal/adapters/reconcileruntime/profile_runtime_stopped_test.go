package reconcileruntime

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
)

// A runtime that observes stopped yards may disclose the work of their next
// init or report nothing (kept deferred); any other state from a stopped yard
// is refused, and a runtime without
// the declaration is deferred without running.
func TestStoppedYardRuntimeObservationIsDeferredDisclosureOnly(t *testing.T) {
	for _, test := range []struct {
		name, declaration, output string
		want                      ports.RuntimeObservation
		ran, valid                bool
	}{
		{"not declared", "", `{"state":"stale"}`, ports.RuntimeObservation{State: ports.RuntimeStateDeferred}, false, true},
		{"disclosure", `,"observes_stopped":true`, `{"state":"deferred","consequence":"its access waits for its next init"}`,
			ports.RuntimeObservation{State: ports.RuntimeStateDeferred, Consequence: "its access waits for its next init"}, true, true},
		{"nothing to disclose", `,"observes_stopped":true`, `{"state":"absent"}`, ports.RuntimeObservation{State: ports.RuntimeStateDeferred}, true, true},
		{"not deferred", `,"observes_stopped":true`, `{"state":"stale","desired":"` + strings.Repeat("b", 64) + `"}`, ports.RuntimeObservation{}, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := testkit.TempDir(t)
			marker := filepath.Join(root, "ran")
			runtime := profileRuntimeFixtureAt(t, root, "#!/bin/sh\n: > "+marker+"\nprintf '%s' '"+test.output+"'\n")
			profileJSON := filepath.Join(root, "config", "profiles", "synthetic", "profile.json")
			testkit.WriteFile(t, profileJSON, []byte(`{"schema_version":1,"runtime":{"activation_id":"synthetic-runtime","handler":"runtime.sh"`+test.declaration+`}}`), 0o600)
			runtime.Incus = &testkit.Incus{Instances: map[string]ports.InstanceInfo{"subyard/yard": {Status: "Stopped"}}}
			observation, err := runtime.ObserveProfileRuntime(context.Background(), "synthetic-runtime")
			_, statErr := os.Stat(marker)
			if (statErr == nil) != test.ran || (err == nil) != test.valid || (test.valid && observation != test.want) {
				t.Fatalf("observation = %#v, %v (ran %v)", observation, err, statErr == nil)
			}
		})
	}
}

// A deferred runtime that discloses next-init work reports that work, not a
// stopped yard: its yard may be running.
func TestDeferredRuntimeReportNamesDisclosedWork(t *testing.T) {
	var output bytes.Buffer
	runtime := Runtime{Stderr: &output}
	runtime.reportProfileRuntimeDeferred("sample-runtime", ports.RuntimeObservation{State: ports.RuntimeStateDeferred, Consequence: "loses pool access"})
	if got := output.String(); got != "  [ .. ] Profile runtime sample-runtime: loses pool access\n" {
		t.Fatalf("disclosure report = %q", got)
	}
	output.Reset()
	runtime.reportProfileRuntimeDeferred("sample-runtime", ports.RuntimeObservation{State: ports.RuntimeStateDeferred})
	if !strings.Contains(output.String(), "deferred while the yard is stopped") {
		t.Fatalf("stopped report = %q", output.String())
	}
}
