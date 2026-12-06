package credentialruntime

import (
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/credential"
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
