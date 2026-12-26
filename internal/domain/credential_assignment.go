package domain

import "errors"

// CredentialYardAssignment is one exclusive credential assigned to a yard of this host.
type CredentialYardAssignment struct {
	CredentialID string
	Epoch        int64
	// Refusal explains why a yard rename cannot move it; empty when it can.
	Refusal string
}

// ErrValueRejected means that a credential read from standard input is not one
// its consumer accepts. Nothing was stored.
var ErrValueRejected = errors.New("the credential was refused and nothing was stored")
