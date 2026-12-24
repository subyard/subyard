package config

import (
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
)

// SourceCheck is the result of loading one yard's configuration sources.
type SourceCheck struct {
	Yard   string
	Loaded Loaded
	Err    error
}

// CheckSources loads the sources of each named yard and keeps every failure.
// With localOnly it leaves out the yards that load as remote.
func CheckSources(options LoadOptions, names []string, localOnly bool) []SourceCheck {
	checks := make([]SourceCheck, 0, len(names))
	for _, name := range names {
		options.YardName = name
		loaded, err := Load(options)
		if err == nil && localOnly && loaded.Context.AccessKind != domain.AccessLocal {
			continue
		}
		checks = append(checks, SourceCheck{Yard: name, Loaded: loaded, Err: err})
	}
	return checks
}

// SourceRetry is the repair that config validate prints for one failure.
func SourceRetry(home, yard string, err error) string {
	retry := SourceAliasRepairRetry(home, yard, err)
	if next := Diagnose(home, err).Next; retry == "" && len(next) != 0 {
		retry = strings.Join(next, "; ")
	}
	if retry == "" {
		retry = "restore the identified source or use its supported schema migration, then run config validate"
	}
	return retry
}

// SourceNext is the next step for a client that cannot see the source: it
// names no path or value. It is the exact alias repair when one applies, and
// otherwise the command that prints the full reason on the owner.
func SourceNext(home, yard string, err error) string {
	if retry := SourceAliasRepairRetry(home, yard, err); strings.Contains(retry, "config repair-alias") {
		return retry
	}
	command := "run yard -Y " + yard + " config validate on the owner to see the full reason"
	var names []string
	for _, source := range sourceErrors(err) {
		if name := recognizedSettingKey(Catalog{}, source.Key); name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	if len(names) == 1 {
		return "check the setting " + names[0] + "; " + command
	}
	return command
}
