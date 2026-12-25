package credential

import (
	"strings"
	"testing"
)

func TestSyncErrorClassNeverRepeatsTheText(t *testing.T) {
	for message, want := range map[string]string{
		"": "",
		SyncErrorUnreachable + ": Connection timed out":             "unreachable",
		"peer: " + SyncErrorLedgerBusy:                              "busy",
		SyncErrorDeliveryPending:                                    "busy",
		"peer commit 0123456789 " + SyncErrorUnverifiedHistory:      "unverified-history",
		"private remote failure must-not-escape":                    "other",
		"ssh: connect to host build.example port 22: No route here": "other",
	} {
		if got := SyncErrorClass(message); got != want {
			t.Errorf("SyncErrorClass(%q) = %q, want %q", message, got, want)
		}
	}
}

func TestKeyFingerprintsNameOnlyPublicDigests(t *testing.T) {
	if _, err := SigningFingerprint("ssh-ed25519 not-a-key"); err == nil {
		t.Fatal("an unparsable signing key has a fingerprint")
	}
	classic, pq := AgeFingerprint("age1fixture"), AgeFingerprint("age1pq1fixture")
	if !strings.HasPrefix(classic, "x25519:SHA256:") || !strings.HasPrefix(pq, "pq:SHA256:") {
		t.Fatalf("fingerprints do not name the key type: %s %s", classic, pq)
	}
	if strings.Contains(classic+pq, "fixture") {
		t.Fatal("a fingerprint repeats the recipient")
	}
}
