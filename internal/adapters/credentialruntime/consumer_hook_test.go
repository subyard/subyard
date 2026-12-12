package credentialruntime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestConsumerStopHandlerFailsClosed(t *testing.T) {
	for _, item := range []struct{ name, body string }{
		{"exit", "exit 1"},
		{"oversized", "head -c 65537 /dev/zero"},
		{"cancel", "sleep 30 & wait"},
	} {
		t.Run(item.name, func(t *testing.T) {
			runtime := credentialFixture(t)
			path := filepath.Join(runtime.config.RepositoryRoot, "config", "profiles", "mapping", "stop.sh")
			writeCredentialFile(t, path, "#!/bin/sh\n"+item.body+"\n", 0o700)
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			if err := runtime.runConsumerStopHandler(ctx, "fixture-env", "demo"); err == nil {
				t.Fatal("unverified stop succeeded")
			}
		})
	}
	runtime := credentialFixture(t)
	if err := runtime.runConsumerStopHandler(context.Background(), "fixture-env", "demo"); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct{ consumer, zone string }{{"none", "demo"}, {"missing", "demo"}, {"fixture-env", "../outside"}} {
		if _, err := runtime.consumerStopHandler(item.consumer, item.zone); err == nil {
			t.Fatalf("unsafe stop handler selected: %+v", item)
		}
	}
	path := filepath.Join(runtime.config.RepositoryRoot, "config", "profiles", "mapping", "stop.sh")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/bin/true", path); err != nil {
		t.Fatal(err)
	}
	if err := runtime.runConsumerStopHandler(context.Background(), "fixture-env", "demo"); err == nil {
		t.Fatal("replaced symlink hook executed")
	}
}

func TestDynamicConsumerDetectionRejectsNestedOrEmptyZones(t *testing.T) {
	runtime := credentialFixture(t)
	for _, path := range []string{"mapped/.env", "mapped/nested/demo.env", "mapped/../outside.env"} {
		if consumer := runtime.detectConsumer(filepath.Join(runtime.config.ConsumerRoot, path)); consumer != "none" {
			t.Fatalf("detected unsafe consumer %s for %s", consumer, path)
		}
	}
}

func TestMoveRejectsUnverifiedStopBeforePublishing(t *testing.T) {
	runtime := credentialFixture(t)
	identity := installCredentialIdentity(t, runtime)
	head := credentialMetadata("host-fixture-000000000001-aaaaaaaa", identity.ActorID, 1)
	head.Exclusive, head.AuthorityHost = true, identity.ActorID
	head.AssignedYard, head.AssignmentEpoch = runtime.currentYardID(), 1
	writeCredentialRecord(t, runtime, sharedLedger, head)
	dispatcher := filepath.Join(runtime.config.RepositoryRoot, "dispatcher")
	writeCredentialFile(t, dispatcher, "#!/bin/sh\nexit 1\n", 0o700)
	runtime.config.Dispatcher = dispatcher
	runtime.config.Resolve = func(context.Context, string) (Target, error) {
		return Target{Name: "other", Transport: "local"}, nil
	}
	plan, err := runtime.planMove(context.Background(), head.CredentialID, "other")
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.executeMove(context.Background(), plan); err == nil {
		t.Fatal("unverified old consumer permitted handoff")
	}
	_, current, err := runtime.singleHead(context.Background(), head.CredentialID)
	if err != nil || current.RevisionID != head.RevisionID || current.AssignedYard != head.AssignedYard || current.AssignmentEpoch != head.AssignmentEpoch {
		t.Fatalf("failed stop changed assignment: head=%+v err=%v", current, err)
	}
}

func TestMoveSerializesPeerSyncWithLedgerWriters(t *testing.T) {
	ctx := t.Context()
	runtime, self := pqLedgerFixture(t)
	old := pqPeer(t, runtime, "host-old", true)
	target := pqPeer(t, runtime, "host-target", true)
	head, err := runtime.publish(ctx, sharedLedger, revisionSpec{
		Label: "fixture", Kind: "token", Zone: "demo", Consumer: "fixture-env", State: "active",
		RecipientActors: []string{self.identity.ActorID, old.identity.ActorID, target.identity.ActorID},
		Exclusive:       true, Syncable: true, AuthorityHost: self.identity.ActorID,
		AssignedYard: old.identity.ActorID + "/old", AssignmentEpoch: 1,
	}, []byte("fixture\n"))
	if err != nil {
		t.Fatal(err)
	}
	// The fake peers advertise the fixture's bare Git store. During each
	// sync, a separate process tries to write there under the host ledger lock.
	writePath := filepath.Join(runtime.sharedBare, "concurrent-write")
	attempts := filepath.Join(runtime.config.Root, "write-attempts")
	runtime.config.TargetEnvironment = append(runtime.config.TargetEnvironment,
		"PATH="+os.Getenv("PATH"), "FIXTURE_BARE="+runtime.sharedBare,
		"FIXTURE_LOCK="+runtime.lockFile, "FIXTURE_WRITE="+writePath, "FIXTURE_ATTEMPTS="+attempts)
	runtime.config.Dispatcher = filepath.Join(runtime.config.RepositoryRoot, "dispatcher")
	writeCredentialFile(t, runtime.config.Dispatcher, `#!/bin/sh
set -eu
case "$4" in
    yard-id|stop-consumer|refresh) ;;
    bare-path) printf '%s\n' "$FIXTURE_BARE" ;;
    pq-statements) printf '%s\n' '{"schemaVersion":1,"statements":[]}' ;;
    pq-statements-import)
        status=0
        flock -n -E 42 "$FIXTURE_LOCK" touch "$FIXTURE_WRITE" || status=$?
        printf '%s %s\n' "$2" "$status" >>"$FIXTURE_ATTEMPTS"
        ;;
    *) exit 2 ;;
esac
`, 0o700)
	for _, phase := range []string{"handoff", "resume"} {
		move, err := runtime.Prepare(ctx, "", []string{"move", head.CredentialID, "@target"})
		if err != nil {
			t.Fatalf("prepare %s: %v", phase, err)
		}
		if err := move.Execute(ctx); err != nil {
			t.Fatalf("execute %s: %v", phase, err)
		}
	}
	if got, err := os.ReadFile(attempts); err != nil || string(got) != "old 42\ntarget 42\ntarget 42\n" {
		t.Fatalf("concurrent ledger writers should find each sync locked, got %q (%v)", got, err)
	}
	if _, err := os.Stat(writePath); !os.IsNotExist(err) {
		t.Fatalf("concurrent writer changed the ledger during move sync: %v", err)
	}
}

func TestConsumerStopHandlerIgnoresAmbientShellStartupCode(t *testing.T) {
	runtime := credentialFixture(t)
	path := filepath.Join(runtime.config.RepositoryRoot, "config", "profiles", "mapping", "stop.sh")
	writeCredentialFile(t, path, "#!/usr/bin/env bash\nexit 0\n", 0o700)
	startup := filepath.Join(runtime.config.RepositoryRoot, "startup.sh")
	writeCredentialFile(t, startup, "exit 1\n", 0o700)
	runtime.config.TargetEnvironment = []string{"PATH=/usr/bin:/bin", "BASH_ENV=" + startup}
	if err := runtime.runConsumerStopHandler(context.Background(), "fixture-env", "demo"); err != nil {
		t.Fatalf("ambient shell startup code replaced the shipped handler: %v", err)
	}
}

// A yard rename publishes the next assignment revision before its commit
// point, so a payload that cannot be decrypted refuses before it.
func TestAssignedToYardPreflightsTheRenameRevision(t *testing.T) {
	runtime := credentialFixture(t)
	identity := installCredentialIdentity(t, runtime)
	head := credentialMetadata("host-fixture-000000000001-aaaaaaaa", identity.ActorID, 1)
	head.Exclusive, head.AuthorityHost = true, identity.ActorID
	head.AssignedYard, head.AssignmentEpoch = runtime.currentYardID(), 1
	writeCredentialRecord(t, runtime, sharedLedger, head)
	_, yard, _ := strings.Cut(head.AssignedYard, "/")
	assigned, err := runtime.AssignedToYard(context.Background(), yard)
	if err != nil || len(assigned) != 1 || !strings.Contains(assigned[0].Refusal, "cannot be decrypted") {
		t.Fatalf("assigned = %+v, %v", assigned, err)
	}
}
