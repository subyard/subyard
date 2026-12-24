package credentialmeta

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/credential"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/testkit"
)

const testSigningPublic = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA fixture"

func writeKeysFile(t *testing.T, path, payload string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, path, []byte(payload), 0o600)
}

func writeStatement(t *testing.T, path, actor, ageRecipient, seed string) {
	t.Helper()
	payload, err := credential.CanonicalPQStatement(credential.PQStatement{
		SchemaVersion: 1, Kind: credential.PQStatementKind, ActorID: actor, AgeRecipient: ageRecipient,
		SigningPublic: testSigningPublic, PQRecipient: testkit.SyntheticPQRecipient(seed),
	})
	if err != nil {
		t.Fatal(err)
	}
	writeKeysFile(t, path, string(payload))
	writeKeysFile(t, path+".sig", "signature")
}

func writeIdentity(t *testing.T, root, ageRecipient string) {
	t.Helper()
	writeKeysFile(t, filepath.Join(root, "identity.json"), fmt.Sprintf(
		`{"schemaVersion":1,"actorId":"host-self","identityScope":"host","ageRecipient":%q,"signingPublic":%q}`, ageRecipient, testSigningPublic))
}

func TestStatusIdentifiesThisHostAndItsPeers(t *testing.T) {
	root := testkit.TempDir(t)
	reader := Reader{Root: root}
	status, err := reader.ReadCredentialStatus(t.Context())
	if err != nil || status.Self != nil {
		t.Fatalf("a store without identity: self=%v err=%v", status.Self, err)
	}

	writeIdentity(t, root, "age1self")
	for index, failure := range []string{"", credential.SyncErrorUnreachable + ": private detail"} {
		name := fmt.Sprintf("peer-%d", index)
		writeKeysFile(t, filepath.Join(root, "peers", name+".json"), fmt.Sprintf(
			`{"schemaVersion":1,"name":%q,"actorId":"host-%s","ageRecipient":"age1%s","signingPublic":%q,`+
				`"transport":"ssh","dest":"operator@%s.example","remoteYard":"","manualOnly":false,"trusted":true}`,
			name, name, name[:4], testSigningPublic, name))
		writeKeysFile(t, filepath.Join(root, "state", name+".json"), fmt.Sprintf(
			`{"peer":%q,"lastAttempt":2,"lastSuccess":1,"error":%q,"lastHead":"","consecutiveFailures":0,"nextRetry":0}`, name, failure))
	}
	writeStatement(t, reader.PQStatementPath("host-peer-0"), "host-peer-0", "age1peer", "peer")

	status, err = reader.ReadCredentialStatus(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	fingerprint, err := credential.SigningFingerprint(testSigningPublic)
	if err != nil {
		t.Fatal(err)
	}
	wantSelf := domain.CredentialKeys{ActorID: "host-self", SigningFingerprint: fingerprint, AgeFingerprint: credential.AgeFingerprint("age1self"), PQ: "pending"}
	if status.Self == nil || *status.Self != wantSelf {
		t.Fatalf("self = %+v, want %+v", status.Self, wantSelf)
	}
	first, second := status.Peers[0], status.Peers[1]
	if first.ActorID != "host-peer-0" || first.PQ != "yes" || first.ErrorClass != "" || first.Destination != "operator@peer-0.example" {
		t.Fatalf("healthy peer = %+v", first)
	}
	if second.PQ != "no" || second.ErrorClass != "unreachable" || !second.Failed {
		t.Fatalf("failed peer = %+v", second)
	}
	payload, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"age1", "ssh-ed25519", "private detail", "operator@"} {
		if strings.Contains(string(payload), forbidden) {
			t.Errorf("credential status exposes %q: %s", forbidden, payload)
		}
	}
}

func TestStatusReportsPostQuantumStatesOfTheOwnKey(t *testing.T) {
	root := testkit.TempDir(t)
	reader := Reader{Root: root}
	writeIdentity(t, root, "age1self")
	pq := func(want string) {
		t.Helper()
		if keys := reader.ownKeys(); keys == nil || keys.PQ != want {
			t.Fatalf("own keys = %+v, want pq %q", keys, want)
		}
	}
	pq("pending")
	statement := reader.PQStatementPath("host-self")
	writeStatement(t, statement, "host-self", "age1self", "self")
	pq("blocked")
	writeKeysFile(t, filepath.Join(root, "identity", "age-pq.txt"), "fixture")
	pq("yes")
	writeStatement(t, reader.PQEvidencePath("host-self"), "host-self", "age1self", "other")
	pq("conflict")
	writeKeysFile(t, statement, "not a statement")
	writeKeysFile(t, reader.PQEvidencePath("host-self"), "not a statement")
	pq("unknown")
}
