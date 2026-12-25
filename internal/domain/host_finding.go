package domain

// HostFinding is one keyed fact of the host preflight. Level is ok, warn, fail
// or pending: missing now, and init resolves it.
type HostFinding struct {
	Key     string `json:"key"`
	Section string `json:"section"`
	Level   string `json:"level"`
	Text    string `json:"text"`
}
