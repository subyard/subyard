package credentialruntime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/credential"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestExclusiveConsumersAcceptAnAssignmentByStableYardID(t *testing.T) {
	const yardID = "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"
	runtime := credentialFixture(t)
	identity := installCredentialIdentity(t, runtime)
	runtime.config.ContextID = yardID
	head := credentialMetadata("host-fixture-000000000001-aaaaaaaa", identity.ActorID, 1)
	head.Exclusive, head.AuthorityHost, head.AssignmentEpoch = true, identity.ActorID, 1
	for assignment, reason := range map[string]string{
		identity.ActorID + "/" + yardID:                            "authority-local",
		runtime.currentYardID():                                    "authority-local",
		identity.ActorID + "/1c9d8e7f-2a3b-4c5d-8e9f-0a1b2c3d4e5f": "not-assigned",
		identity.ActorID + "/another":                              "not-assigned",
	} {
		head.AssignedYard = assignment
		decision, err := credential.CheckExclusiveAccess(head, identity.ActorID, runtime.currentAssignment(head), false, 0, time.Now().Unix(), time.Hour)
		if err != nil || decision.Reason != reason {
			t.Errorf("%s: %+v, %v", assignment, decision, err)
		}
	}
}

// After a rollback from the release that assigns exclusive credentials by
// stable yard ID, moving one to the yard it is assigned to resumes instead of
// stopping its consumer and publishing another epoch, and a call to the
// assigned yard addresses it by name.
func TestMoveTreatsAnAssignmentByThisYardsIDAsThisYard(t *testing.T) {
	const yardID = "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"
	runtime := credentialFixture(t)
	identity := installCredentialIdentity(t, runtime)
	runtime.config.Context, runtime.config.ContextID = "work", yardID
	head := credentialMetadata("host-fixture-000000000001-aaaaaaaa", identity.ActorID, 1)
	head.Exclusive, head.AuthorityHost = true, identity.ActorID
	head.AssignedYard, head.AssignmentEpoch = identity.ActorID+"/"+yardID, 1
	writeCredentialRecord(t, runtime, sharedLedger, head)
	plan, err := runtime.planMove(context.Background(), head.CredentialID, "work")
	if err != nil {
		t.Fatal(err)
	}
	if !plan.resume || plan.targetAssignment != runtime.currentYardID() {
		t.Fatalf("a move to the assigned yard is a handoff: %+v", plan)
	}

	log := filepath.Join(testkit.TempDir(t), "calls")
	dispatcher := filepath.Join(runtime.config.RepositoryRoot, "dispatcher")
	writeCredentialFile(t, dispatcher, "#!/bin/sh\nprintf '%s\\n' \"$*\" >>"+log+"\n", 0o700)
	runtime.config.Dispatcher = dispatcher
	if err := runtime.stopAssignedConsumer(context.Background(), head.AssignedYard, "fixture-env", "demo"); err != nil {
		t.Fatal(err)
	}
	calls, err := os.ReadFile(log)
	if err != nil || !strings.HasPrefix(string(calls), "-Y work _keys-exchange stop-consumer ") {
		t.Fatalf("calls = %q, %v", calls, err)
	}
}
