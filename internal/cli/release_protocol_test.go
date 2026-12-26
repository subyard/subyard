package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestReleaseTransitionRejectsUnknownProtocolBeforeAuthorization(t *testing.T) {
	// A version mismatch must be rejected before touching the authorization
	// channel. Released launchers cannot recover by speaking a newer schema.
	if os.Getenv("SUBYARD_TEST_UNKNOWN_PROTOCOL_CHILD") != "1" {
		grant, err := os.CreateTemp(testkit.TempDir(t), "grant")
		if err != nil {
			t.Fatal(err)
		}
		defer grant.Close()
		if _, err := grant.WriteString("\x00\n"); err != nil {
			t.Fatal(err)
		}
		if _, err := grant.Seek(0, 0); err != nil {
			t.Fatal(err)
		}
		child := exec.Command(os.Args[0], "-test.run=^TestReleaseTransitionRejectsUnknownProtocolBeforeAuthorization$")
		child.Env = append(os.Environ(), "SUBYARD_TEST_UNKNOWN_PROTOCOL_CHILD=1", "SUBYARD_RELEASE_TRANSITION_GRANT_FD=3")
		child.ExtraFiles = []*os.File{grant}
		if output, err := child.CombinedOutput(); err != nil {
			t.Fatalf("unknown protocol process guard: %v\n%s", err, output)
		}
		return
	}
	fixture := newFixture(t, withWorkingDir(""))
	root, environment := fixture.Root, fixture.Environment
	var stderr bytes.Buffer
	program := fixture.New(Options{
		RepositoryRoot: root, Environment: environment,
		Stdin:  strings.NewReader(`{"schemaVersion":2,"mode":"inspect"}`),
		Stdout: &bytes.Buffer{}, Stderr: &stderr,
	})
	if code := program.runReleaseTransition(context.Background(), nil); code != 2 {
		t.Fatalf("unsupported protocol exit = %d, stderr = %q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "request is invalid") ||
		strings.Contains(stderr.String(), "authorization") {
		t.Fatalf("unsupported protocol reached authorization handling: %s", stderr.String())
	}
}

// A controller of another release reads these answers, so their bytes are frozen.
func TestReleaseTransitionCapabilityAnswersAreFrozen(t *testing.T) {
	fixture := newFixture(t, withWorkingDir(""))
	writeRuntimeProfileFixture(t, fixture.Root)
	for mode, want := range map[string]string{
		`"capabilities"`:                            `{"schemaVersion":2,"activationReconciliationOwned":false,"capabilities":{"contract":"activation-only-replacement-v1","processSchema":2,"journalSchema":2,"receiptSchema":1}}`,
		`"lifecycle-capabilities"`:                  `{"schemaVersion":2,"activationReconciliationOwned":false,"capabilities":{"contract":"activation-only-replacement-v2","processSchema":2,"journalSchema":2,"receiptSchema":2}}`,
		`"rollback-source-activation-capabilities"`: `{"schemaVersion":2,"activationReconciliationOwned":false,"capabilities":{"contract":"rollback-source-activation-v1","processSchema":2,"journalSchema":2,"receiptSchema":0}}`,
		`"runtime-activation-capabilities"`:         `{"schemaVersion":2,"activationReconciliationOwned":false,"activationOwners":["core-guest-runtime","host-network-guard","host-power","installation-runtime-v1","key-tools-runtime","legacy-settings","renamed-settings","retired-leftovers","sample-runtime","test-vm-broker","yard-ids"]}`,
	} {
		var stdout, stderr bytes.Buffer
		program := fixture.New(Options{RepositoryRoot: fixture.Root, Environment: fixture.Environment,
			Stdin: strings.NewReader(`{"schemaVersion":2,"mode":` + mode + `}`), Stdout: &stdout, Stderr: &stderr})
		if code := program.runReleaseTransition(context.Background(), nil); code != 0 || stdout.String() != want+"\n" || stderr.Len() != 0 {
			t.Errorf("%s: code=%d stdout=%s stderr=%s", mode, code, stdout.String(), stderr.String())
		}
	}
}

func operationContextProtocolRequest(t *testing.T, home string) string {
	t.Helper()
	payload, err := json.Marshal(releasetransition.ProcessRequest{
		SchemaVersion: 1, Mode: releasetransition.ProcessInspect,
		RuntimeRoot: filepath.Join(home, "runtime"), ConfigHome: filepath.Join(home, "config"),
		Yard: "default", Target: "release-next", Direction: releasetransition.DirectionActivateTarget,
		ArtifactDigest: releasetransition.Fingerprint(strings.Repeat("a", 64)),
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(payload)
}
