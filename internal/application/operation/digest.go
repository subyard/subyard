// Package operation is the lifecycle of one prepared operation, shared by the
// CLI and RPC: a plan is prepared and sealed, confirmation grants execution
// authority once, execution consumes it, and close releases what preparation
// held. An exact plan binds the confirmed plan to its digest and lifetime.
package operation

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// StateDigest is the digest of a JSON-encodable binding.
func StateDigest(value any) string {
	payload, err := json.Marshal(value)
	if err != nil {
		panic("operation binding must be JSON encodable")
	}
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:])
}
