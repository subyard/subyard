package credentialruntime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/testkit"
)

func retiredConsumerFixture(t *testing.T) *Runtime {
	t.Helper()
	configured := credentialFixture(t).config
	testkit.WriteFile(t, filepath.Join(configured.RepositoryRoot, "config/retired-components.json"),
		[]byte(`{"schema_version":1,"components":[{"kind":"profile","id":"removed-profile","consumers":[{"id":"old-env","zone":"*","path":"old/{zone}.env","format":"file"}]}]}`), 0o644)
	runtime, err := New(configured)
	if err != nil {
		t.Fatal(err)
	}
	return runtime
}

// A ledger keeps credentials of a removed profile's consumer, and peers with an
// older release still write them. They must not stop work on other credentials,
// write no new plaintext, and take their old file along when they are deleted.
func TestRetiredConsumerKeepsStoredCredentialsManageable(t *testing.T) {
	runtime := retiredConsumerFixture(t)
	identity := installCredentialIdentity(t, runtime)
	head := credentialMetadata("host-fixture-000000000001-aaaaaaaa", identity.ActorID, 1)
	head.Consumer, head.Zone = "old-env", "demo"
	writeCredentialRecord(t, runtime, sharedLedger, head)
	old := filepath.Join(runtime.config.ConsumerRoot, "old", "demo.env")
	writeCredentialFile(t, old, "stored\n", 0o600)

	ctx := context.Background()
	prepared, err := runtime.prepareMaterialize(ctx, nil)
	if err != nil || prepared.Changed || len(prepared.Steps) != 0 {
		t.Fatalf("active credential of a removed consumer: %+v %v", prepared, err)
	}
	if err := runtime.materializeAll(ctx, "", false); err != nil {
		t.Fatal(err)
	}
	if content, err := os.ReadFile(old); err != nil || string(content) != "stored\n" {
		t.Fatalf("materialize touched the old file: %q %v", content, err)
	}
	if refusal := runtime.moveRefusal(ctx, sharedLedger, domain.CredentialMetadata{Consumer: "old-env", Zone: "demo"}, "actor"); strings.Contains(refusal, "consumer") {
		t.Fatalf("a yard rename is refused: %s", refusal)
	}
	if _, err := runtime.prepareAdd(ctx, []string{"label", "--consumer", "old-env", "--zone", "demo"}); err == nil || !strings.Contains(err.Error(), "was removed from Subyard") {
		t.Fatalf("new credential for a removed consumer: %v", err)
	}
	if consumer := runtime.detectConsumer(old); consumer != "none" {
		t.Fatalf("import detects the removed consumer %s", consumer)
	}

	deleted := credentialMetadata("host-fixture-000000000002-bbbbbbbb", identity.ActorID, 2)
	deleted.Consumer, deleted.Zone, deleted.State, deleted.Parents = head.Consumer, head.Zone, "tombstone", []string{head.RevisionID}
	writeCredentialRecord(t, runtime, sharedLedger, deleted)
	if prepared, err = runtime.prepareMaterialize(ctx, nil); err != nil || !prepared.Changed {
		t.Fatalf("the deleted credential's file stays: %+v %v", prepared, err)
	}
	if err := runtime.materializeAll(ctx, "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(old); !os.IsNotExist(err) {
		t.Fatalf("the deleted credential kept its file: %v", err)
	}
}

// The file goes when the credential is assigned to another yard, whoever its
// authority is, and stays untouched on the assigned yard.
func TestRetiredConsumerFileFollowsTheAssignment(t *testing.T) {
	ctx := context.Background()
	for _, authority := range []string{"", "host-unknown"} {
		for _, yard := range []string{"", "another"} {
			t.Run(authority+"/"+yard, func(t *testing.T) {
				runtime := retiredConsumerFixture(t)
				identity := installCredentialIdentity(t, runtime)
				actor := firstNonEmpty(authority, identity.ActorID)
				head := credentialMetadata(actor+"-000000000001-aaaaaaaa", actor, 1)
				head.Consumer, head.Zone = "old-env", "demo"
				head.Exclusive, head.AuthorityHost, head.AssignmentEpoch = true, head.ActorID, 1
				head.AssignedYard = runtime.currentYardID()
				if yard != "" {
					head.AssignedYard = identity.ActorID + "/" + yard
				}
				writeCredentialRecord(t, runtime, sharedLedger, head)
				old := filepath.Join(runtime.config.ConsumerRoot, "old", "demo.env")
				writeCredentialFile(t, old, "stored\n", 0o600)

				prepared, err := runtime.prepareMaterialize(ctx, nil)
				if err != nil || prepared.Changed != (yard != "") {
					t.Fatalf("plan: %+v %v", prepared, err)
				}
				if yard != "" && (len(prepared.Steps) != 1 || prepared.Steps[0].Desired != "mapped consumer absent") {
					t.Fatalf("the plan does not say that the file goes: %+v", prepared.Steps)
				}
				if err := runtime.materializeAll(ctx, "", false); err != nil {
					t.Fatal(err)
				}
				content, err := os.ReadFile(old)
				if yard == "" && (err != nil || string(content) != "stored\n") {
					t.Fatalf("materialize touched the file of the assigned yard: %q %v", content, err)
				}
				if yard != "" && !os.IsNotExist(err) {
					t.Fatalf("another yard's credential kept its file here: %v", err)
				}
				if prepared, err = runtime.prepareMaterialize(ctx, nil); err != nil || prepared.Changed {
					t.Fatalf("second plan: %+v %v", prepared, err)
				}
			})
		}
	}
}

// Nothing can stop the user of a removed profile's credential, so it does not
// move; the refusal names a way out that works.
func TestRetiredConsumerMoveNamesTheWayOut(t *testing.T) {
	ctx := context.Background()
	runtime, _ := pqLedgerFixture(t)
	runtime.config.Dispatcher = "/bin/true"
	value := valueFile(t, "TOKEN=old\n")
	runKeys(t, runtime, "add", "old", "--file", value, "--consumer", "fixture-env", "--zone", "demo", "--exclusive")
	old := credentialByLabel(t, runtime, sharedLedger, "old")
	file, err := runtime.ConsumerPath("fixture-env", "demo")
	if err != nil {
		t.Fatal(err)
	}
	writeCredentialFile(t, file, "TOKEN=old\n", 0o600)

	runtime.retiredConsumers, runtime.consumers = runtime.consumers, nil
	runtime.retiredOwners = map[string]string{"fixture-env": "removed-profile"}
	runtime.config.Resolve = func(context.Context, string) (Target, error) {
		return Target{Name: "other", Transport: "local"}, nil
	}
	_, moveErr := runtime.planMove(ctx, old, "other")
	_, peerErr := runtime.Prepare(ctx, "_exchange", []string{"stop-consumer", "fixture-env", "demo"})
	if peerErr == nil {
		t.Fatal("a peer stopped the consumer of a removed profile")
	}
	for _, err := range []error{moveErr, peerErr} {
		if err == nil || !strings.Contains(err.Error(), "removed removed-profile profile") || !strings.Contains(err.Error(), "--consumer none") {
			t.Fatalf("refusal: %v", err)
		}
	}

	runKeys(t, runtime, "add", "new", "--file", file, "--consumer", "none", "--zone", "demo")
	runKeys(t, runtime, "delete", old)
	if _, err := os.Lstat(file); !os.IsNotExist(err) {
		t.Fatalf("the deleted credential kept its file: %v", err)
	}
	head, _ := soleHead(t, runtime, sharedLedger, credentialByLabel(t, runtime, sharedLedger, "new"))
	expectValue(t, runtime, sharedLedger, head, "TOKEN=old\n")
}
