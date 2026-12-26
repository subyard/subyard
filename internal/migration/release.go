package migration

// ReleaseOptions carries the release context shared by CLI admission and migrations.
type ReleaseOptions struct {
	RuntimeRoot string
	ConfigHome  string
	DataHome    string
}
