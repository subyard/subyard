package settings

import (
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

func TestContentDifferenceKeepsSensitiveValuesOutOfRows(t *testing.T) {
	for _, test := range []struct {
		name             string
		file, desiredSet bool
		before, after    string
		kind             domain.ConfigurationDifferenceKind
	}{
		{"removed scalar", false, false, "installed-digest", "", domain.ConfigurationSensitive},
		{"removed file", true, false, "installed-digest", "", domain.ConfigurationSensitive},
		{"changed scalar", false, true, "installed-digest", "desired-digest", domain.ConfigurationSensitive},
		{"unreadable file", true, true, "installed-digest", "", domain.ConfigurationContentUnknown},
	} {
		t.Run(test.name, func(t *testing.T) {
			row := contentDifference(domain.ConfigurationDifference{
				Name: "SECRET", Installed: "private-before", Desired: "private-after", InstalledSet: true, DesiredSet: test.desiredSet,
			}, config.SettingDefinition{Sensitive: true}, test.file, test.before, test.after)
			if row.Kind != test.kind || row.Installed != "" || row.Desired != "" {
				t.Fatalf("sensitive row: %#v", row)
			}
			if test.kind == domain.ConfigurationSensitive && row.Value() != "changed" {
				t.Fatalf("known sensitive difference = %q", row.Value())
			}
		})
	}
}
