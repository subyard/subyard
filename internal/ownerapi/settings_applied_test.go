package ownerapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

// No shipped setting is sensitive, so the projection is checked without a yard.
func TestSettingsAppliedNamesASensitiveDifferenceWithoutItsValues(t *testing.T) {
	definitions := map[string]config.SettingDefinition{
		"TOKEN": {Name: "TOKEN", Kind: config.SettingScalar, Sensitive: true}, "TOOL": {Name: "TOOL", Kind: config.SettingScalar, Type: config.SettingAbsolutePath}}
	result, err := Service{}.SettingsApplied(context.Background(), []string{"default"}, nil, func(context.Context, string) YardComparison {
		return YardComparison{State: AppliedCompared, Lookup: func(name string) (config.SettingDefinition, bool) {
			definition, ok := definitions[name]
			return definition, ok
		},
			Diagnostic: domain.YardConfigurationDiagnostic{Differences: []domain.ConfigurationDifference{
				{Name: "TOKEN", Installed: "hidden-1", Desired: "hidden-2", InstalledSet: true, DesiredSet: true},
				{Name: "TOOL", Installed: "/hidden/3", Desired: "/hidden/4", InstalledSet: true, DesiredSet: true},
			}}}
	})
	payload, _ := json.Marshal(result)
	if err != nil || strings.Contains(string(payload), "hidden") || len(result.Yards[0].Differences) != 2 || len(result.Yards[0].Unknown) != 0 {
		t.Fatalf("result=%s err=%v", payload, err)
	}
}
