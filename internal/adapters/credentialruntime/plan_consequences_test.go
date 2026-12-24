package credentialruntime

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
)

func TestUntrustPlanCountsRekeyedCredentialsAndNamesOtherPeers(t *testing.T) {
	runtime := credentialFixture(t)
	installCredentialIdentity(t, runtime)
	for _, name := range []string{"alpha", "beta"} {
		if _, err := runtime.storePeer(name, credentialPeerIdentity("host-"+name), "local", "", "", true); err != nil {
			t.Fatal(err)
		}
	}
	write := func(id, revision string, counter int64, recipients ...string) {
		metadata := credentialMetadata(revision, "host-fixture", counter)
		metadata.CredentialID = "cred-" + strings.Repeat(id, 32)
		metadata.RecipientActors = recipients
		writeCredentialRecord(t, runtime, sharedLedger, metadata)
	}
	write("1", "host-fixture-000000000001-aaaaaaaa", 1, "host-alpha", "host-fixture")
	write("2", "host-fixture-000000000002-aaaaaaaa", 2, "host-beta", "host-fixture")
	write("3", "host-fixture-000000000003-aaaaaaaa", 3, "host-alpha", "host-fixture")
	write("3", "host-fixture-000000000004-aaaaaaaa", 4, "host-alpha", "host-fixture")

	prepared, err := runtime.Prepare(t.Context(), "", []string{"untrust", "@alpha"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"re-encrypt 1 shared credential(s) without that recipient",
		"1 credential(s) with unresolved heads keep that recipient until keys resolve",
		`still trusted on peer "beta" if enrolled there: run keys untrust there for actor host-alpha`,
	} {
		if !slices.Contains(prepared.Consequences, want) {
			t.Errorf("the plan lacks %q: %q", want, prepared.Consequences)
		}
	}

	if _, err := runtime.storePeer("gamma", credentialPeerIdentity("host-gamma"), "local", "", "", true); err != nil {
		t.Fatal(err)
	}
	if err := prepared.Execute(t.Context()); !errors.Is(err, domain.ErrPlanStale) {
		t.Fatalf("a peer added after the plan was accepted: %v", err)
	}
	if _, err := runtime.peer("alpha"); err != nil {
		t.Fatalf("the refused untrust changed the peer: %v", err)
	}
}

func TestResolvePlanNamesSupersededHeads(t *testing.T) {
	runtime := credentialFixture(t)
	installCredentialIdentity(t, runtime)
	left := credentialMetadata("actor-a-000000000001-aaaaaaaa", "actor-a", 1)
	right := credentialMetadata("actor-b-000000000001-bbbbbbbb", "actor-b", 1)
	writeCredentialRecord(t, runtime, sharedLedger, left)
	writeCredentialRecord(t, runtime, sharedLedger, right)
	prepared, err := runtime.Prepare(t.Context(), "", []string{"resolve", left.CredentialID, "--choose", left.RevisionID})
	if err != nil {
		t.Fatal(err)
	}
	if want := "supersede head " + right.RevisionID + " written by actor-b"; !slices.Contains(prepared.Consequences, want) {
		t.Fatalf("the plan lacks %q: %q", want, prepared.Consequences)
	}
	if slices.ContainsFunc(prepared.Consequences, func(line string) bool {
		return strings.HasPrefix(line, "supersede head "+left.RevisionID)
	}) {
		t.Fatalf("the plan supersedes the chosen head: %q", prepared.Consequences)
	}
}
