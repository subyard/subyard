package cli

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

// maxEffectYards bounds the yards that one plan line names.
const maxEffectYards = 8

// withConfigEffect adds to a plan line when the authored settings take effect.
// All requests of one plan share a scope. A long batch gets shorter text, so
// that the line stays within the bound of a plan step.
func (cli *CLI) withConfigEffect(consequence string, loaded config.Loaded, requests []configAuthoringRequest) string {
	names := map[config.SettingApplication][]string{}
	for _, request := range requests {
		if definition, ok := loaded.Catalog.LookupSetting(request.name); ok {
			names[definition.Application] = append(names[definition.Application], request.name)
		}
	}
	yards := loaded.Context.YardName
	if requests[0].scope != config.ScopeYard && !slices.ContainsFunc(requests, func(request configAuthoringRequest) bool {
		return request.name != config.ProfileAddSetting && request.name != config.ProfileRemoveSetting
	}) {
		yards = "default" // other yards do not take these from the shared and host levels
	} else if requests[0].scope != config.ScopeYard && len(names[config.SettingConfigApply])+len(names[config.SettingYardInit]) != 0 {
		local, complete := cli.configSyncLocalYards(loaded)
		yards = strings.Join(slices.Sorted(maps.Keys(local)), ", ")
		if !complete {
			yards = "each local yard"
		} else if len(local) > maxEffectYards {
			yards = fmt.Sprintf("each of %d local yards", len(local))
		}
	}
	var named, short []string
	for _, effect := range []struct {
		application config.SettingApplication
		when, of    string
	}{
		{config.SettingNextCommand, "with the next command", ""},
		{config.SettingConfigApply, "after yard config apply", " of " + yards},
		{config.SettingYardInit, "after yard init", " of " + yards + "; until then a running yard keeps the old value"},
	} {
		group := names[effect.application]
		if len(group) == 0 {
			continue
		}
		verb := " takes effect "
		if len(group) > 1 {
			verb = " take effect "
		}
		named = append(named, strings.Join(group, ", ")+verb+effect.when+effect.of)
		short = append(short, effect.when)
	}
	for _, effect := range []string{strings.Join(named, "; "), "takes effect " + strings.Join(short, " or ")} {
		if full := consequence + "; " + effect; len(named) != 0 && len(full) <= domain.MaxOperationStepTextBytes {
			return full
		}
	}
	return consequence
}
