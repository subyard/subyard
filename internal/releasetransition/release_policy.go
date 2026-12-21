package releasetransition

// ReleaseStateChanging is the transient refusal of a gate that met an owner
// writer: a retry may pass.
const ReleaseStateChanging = "release state is changing; retry"
