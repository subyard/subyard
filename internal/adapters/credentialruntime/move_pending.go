package credentialruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// pendingMove is the authority's private record of the assignment a move
// replaced, kept until that holder applied the new one. It lives outside the
// synced ledger, so peers never see it. A rerun of the move reads it to reach
// the previous holder again.
type pendingMove struct {
	CredentialID string `json:"credentialId"`
	// Epoch is the assignment epoch the move publishes.
	Epoch    int64  `json:"epoch"`
	Previous string `json:"previous"`
}

func (runtime *Runtime) pendingMovePath(credentialID string) string {
	return filepath.Join(runtime.config.Root, "moves", credentialID+".json")
}

// readPendingMove returns the pending move of credentialID, if any.
func (runtime *Runtime) readPendingMove(credentialID string) (pendingMove, bool, error) {
	var entry pendingMove
	path := runtime.pendingMovePath(credentialID)
	if err := readProtectedJSON(path, &entry); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return pendingMove{}, false, nil
		}
		return pendingMove{}, false, fmt.Errorf("pending move record %s: %w", path, err)
	}
	if _, _, err := splitAssignment(entry.Previous); err != nil || entry.CredentialID != credentialID || entry.Epoch < 1 {
		return pendingMove{}, false, fmt.Errorf("pending move record %s is invalid", path)
	}
	return entry, true, nil
}

func (runtime *Runtime) writePendingMove(entry pendingMove) error {
	payload, err := json.MarshalIndent(entry, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(runtime.pendingMovePath(entry.CredentialID), append(payload, '\n'), 0o600)
}

// finishPendingMove removes the pending move of credentialID for epoch once
// its previous holder applied the assignment; a newer move keeps its own.
// The move already succeeded, and a leftover record only makes a rerun reach
// that holder again, so a failure here is a warning.
func (runtime *Runtime) finishPendingMove(ctx context.Context, credentialID string, epoch int64) {
	if err := runtime.withLock(ctx, func() error {
		entry, found, err := runtime.readPendingMove(credentialID)
		if err != nil || !found || entry.Epoch != epoch {
			return err
		}
		return os.Remove(runtime.pendingMovePath(credentialID))
	}); err != nil {
		fmt.Fprintf(runtime.config.Stderr, "  [warn] pending move record was not removed: %v\n", err)
	}
}
