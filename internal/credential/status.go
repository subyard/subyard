package credential

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"

	"golang.org/x/crypto/ssh"
)

// Fixed texts of the errors a peer sync records. SyncErrorClass recognizes
// them, because the recorded text itself is not public.
const (
	SyncErrorUnreachable       = "SSH connection failed"
	SyncErrorLedgerBusy        = "credential ledger is busy"
	SyncErrorDeliveryPending   = "delivery pending: the peer was busy; the next sync retries"
	SyncErrorUnverifiedHistory = "has a commit without an allowed SSH signature"
)

// SyncErrorClass classifies the recorded error of the last sync; no error has
// no class.
func SyncErrorClass(message string) string {
	switch {
	case message == "":
		return ""
	case strings.Contains(message, SyncErrorUnreachable):
		return "unreachable"
	case strings.Contains(message, SyncErrorLedgerBusy), strings.Contains(message, SyncErrorDeliveryPending):
		return "busy"
	case strings.Contains(message, SyncErrorUnverifiedHistory):
		return "unverified-history"
	default:
		return "other"
	}
}

// SigningFingerprint is the OpenSSH SHA-256 fingerprint of a public signing key.
func SigningFingerprint(public string) (string, error) {
	key, _, _, rest, err := ssh.ParseAuthorizedKey([]byte(public))
	if err != nil || len(bytes.TrimSpace(rest)) != 0 {
		return "", errors.New("peer signing key is invalid")
	}
	return ssh.FingerprintSHA256(key), nil
}

// AgeFingerprint names an age recipient by type and SHA-256, since a
// post-quantum recipient is too long to show.
func AgeFingerprint(recipient string) string {
	kind := "x25519"
	if IsPQRecipient(recipient) {
		kind = "pq"
	}
	digest := sha256.Sum256([]byte(recipient))
	return kind + ":SHA256:" + base64.RawStdEncoding.EncodeToString(digest[:])
}
