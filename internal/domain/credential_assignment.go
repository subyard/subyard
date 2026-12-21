package domain

// CredentialYardAssignment is one exclusive credential assigned to a yard of this host.
type CredentialYardAssignment struct {
	CredentialID string
	Epoch        int64
	// Refusal explains why a yard rename cannot move it; empty when it can.
	Refusal string
}
