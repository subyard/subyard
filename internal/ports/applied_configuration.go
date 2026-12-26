package ports

// AppliedIntegrationConfiguration is what the last successful init of a yard
// committed: its selected integrations, their settings and the evidence of
// their content.
type AppliedIntegrationConfiguration struct {
	Selected    []string
	Settings    map[string]string
	Installed   bool
	Identity    map[string]string
	Diagnostics *IntegrationDiagnosticEvidence
}

// IntegrationDiagnosticEvidence proves installed content by keyed digests.
type IntegrationDiagnosticEvidence struct {
	Key     string                               `json:"key"`
	Digests map[string]string                    `json:"digests"`
	Files   map[string]IntegrationDiagnosticFile `json:"files,omitempty"`
}

type IntegrationDiagnosticFile struct {
	Path   string `json:"path"`
	Digest string `json:"digest"`
}
