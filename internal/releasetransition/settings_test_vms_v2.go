package releasetransition

type settingsV2BeforeValue struct {
	Setting string `json:"setting"`
	Present bool   `json:"present"`
	Value   string `json:"value,omitempty"`
}

func affectedSettingsV2ID(name string) bool {
	return name == "YARD_TEMPLATE" || name == "NESTED_E2E_VMS"
}
