package releasetransition

// UpdateAnchorVersion is the oldest installed release a direct update accepts
// and the rollback floor.
const UpdateAnchorVersion = "0.28.0"

// ReleaseStateChanging is the transient refusal of a gate that met an owner
// writer: a retry may pass.
const ReleaseStateChanging = "release state is changing; retry"
