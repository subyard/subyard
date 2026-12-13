package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardstate"
)

// yardStateFixture is a registered default yard with a stable ID, a data home
// and one stopped instance.
func yardStateFixture(t *testing.T) (*cliFixture, string, *testkit.Incus) {
	t.Helper()
	fixture := newFixture(t)
	id := writeTestYardID(t, fixture.ConfigHome, "default")
	if err := os.MkdirAll(fixture.DataHome, 0o700); err != nil {
		t.Fatal(err)
	}
	incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"subyard/yard": {
		Name: "yard", Project: "subyard", Type: domain.YardContainer, Status: "Stopped",
		Config: map[string]string{"volatile.uuid": "uuid-1"}, Devices: map[string]map[string]string{},
	}}}
	return fixture, id, incus
}

func runYardStateCLI(t *testing.T, fixture *cliFixture, incus *testkit.Incus, arguments ...string) string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{Program: "yard", Arguments: arguments, Incus: incus, Executor: incus, Stdout: &stdout, Stderr: &stderr})
	program.Run(context.Background())
	return stdout.String()
}

// Detailed status writes the records it observed through to the snapshot.
// The refresh worker leaves a current snapshot and observes an outdated one.
func TestYardStateWriteThroughAndRefreshWorker(t *testing.T) {
	fixture, id, incus := yardStateFixture(t)
	store := yardstate.Store{Root: filepath.Join(fixture.DataHome, yardstate.Directory)}
	runYardStateCLI(t, fixture, incus, "-Y", "default", "status")
	written := store.Read(id)
	if written == nil || written.Inputs.Instance != "uuid-1" || written.Inputs.Running || written.Inputs.Engine != Version ||
		len(written.Records) != 1 || written.Records[0].Source != yardstate.SourceSecurity {
		t.Fatalf("detailed status wrote %+v", written)
	}
	runYardStateCLI(t, fixture, incus, yardStateRefreshCommand)
	if again := store.Read(id); again == nil || !again.ObservedAt.Equal(written.ObservedAt) {
		t.Fatalf("the worker probed a current snapshot: %+v", again)
	}
	instance := incus.Instances["subyard/yard"]
	instance.Config = map[string]string{"volatile.uuid": "uuid-2"}
	incus.Instances["subyard/yard"] = instance
	runYardStateCLI(t, fixture, incus, yardStateRefreshCommand)
	if refreshed := store.Read(id); refreshed == nil || refreshed.Inputs.Instance != "uuid-2" {
		t.Fatalf("the worker kept an outdated snapshot: %+v", refreshed)
	}
}
