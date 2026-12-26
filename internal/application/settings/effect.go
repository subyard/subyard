package settings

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

// WithEffect adds to a plan line when the authored settings take effect.
// All requests of one plan share a scope. A long batch gets shorter text, so
// that the line stays within the bound of a plan step.
func (service *Service) WithEffect(consequence string, loaded config.Loaded, requests []Request) string {
	names := map[config.SettingApplication][]string{}
	for _, request := range requests {
		if definition, ok := loaded.Catalog.LookupSetting(request.Name); ok {
			names[definition.Application] = append(names[definition.Application], request.Name)
		}
	}
	yards := loaded.Context.YardName
	if requests[0].Scope != config.ScopeYard && !slices.ContainsFunc(requests, func(request Request) bool {
		return request.Name != config.ProfileAddSetting && request.Name != config.ProfileRemoveSetting
	}) {
		yards = "default" // other yards do not take these from the shared and host levels
	} else if requests[0].Scope != config.ScopeYard && len(names[config.SettingConfigApply])+len(names[config.SettingYardInit]) != 0 {
		if service.effectYards == "" {
			local, complete := service.LocalYards(loaded)
			service.effectYards = strings.Join(slices.Sorted(maps.Keys(local)), ", ")
			if !complete {
				service.effectYards = "each local yard"
			} else if len(local) > maxEffectYards {
				service.effectYards = fmt.Sprintf("each of %d local yards", len(local))
			}
		}
		yards = service.effectYards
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
