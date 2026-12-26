package settings

import (
	"context"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

// Changing the authority or endpoint of a public resource must not strand its
// old route. Its existing SHUTDOWN contract proves closure without mutation.
func (service *Service) checkResourceChange(ctx context.Context, loaded config.Loaded, request Request) error {
	level := request.Name == config.ProfileAddSetting || request.Name == config.ProfileRemoveSetting
	if request.Scope != config.ScopeYard && !level {
		return nil
	}
	var value *string
	if request.Action != "unset" {
		value = &request.Value
	}
	resources := service.Resources()
	selected := strings.Fields(loaded.Environment["ENVIRONMENT_PROFILES"])
	for _, definition := range resources.Registry.Definitions() {
		proxy := definition.Proxy
		if proxy == nil || !proxy.IsOwnerIPv4Ingress() ||
			!slices.Contains(selected, definition.Profile) {
			continue
		}
		affected := false
		switch request.Name {
		case config.ProfileListSetting, config.ProfileAddSetting, config.ProfileRemoveSetting:
			affected = !loaded.ProfileSelectedWith(request.Scope, request.Git, request.Name, value, definition.Profile)
		case "YARD_TEMPLATE":
			affected = request.Action == "unset" || request.Value != loaded.Environment[request.Name]
		default:
			affected = (request.Name == proxy.AdvertiseHostSetting || request.Name == proxy.HostPortSetting ||
				request.Name == proxy.OwnerInterfaceSetting) &&
				(request.Action == "unset" || request.Value != loaded.Environment[request.Name])
		}
		if !affected {
			continue
		}
		output, err := resources.Prepare(ctx, resources.ShutdownContext(ctx, loaded, definition, definition.Shutdown), definition, []string{definition.Shutdown})
		if err != nil {
			return resourceRefusal(domain.ConfigResourceShutdownUnverified, request.Name, definition.Command, definition.Shutdown)
		}
		assessment, err := resources.Registry.AssessPrepareResult(resources.Actions, definition.Command, definition.Shutdown, output)
		if err != nil {
			return err
		}
		if assessment.Changed {
			return resourceRefusal(domain.ConfigResourceIngressEnabled, definition.Command, definition.Shutdown, request.Name)
		}
	}
	return nil
}

// checkResourceChanges reports every selected change that a running
// owner ingress resource refuses.
func (service *Service) checkResourceChanges(ctx context.Context, loaded config.Loaded, requests []Request) error {
	var refusals []error
	for _, request := range requests {
		refusals = append(refusals, service.checkResourceChange(ctx, loaded, request))
	}
	return domain.CollectRefusals(refusals...)
}

// resourceRefusal types an ingress refusal over a setting name and shipped
// command words, in template order; any other text stays unclassified.
func resourceRefusal(code domain.ConfigRefusalCode, words ...string) error {
	names := make([]domain.ConfigName, len(words))
	for index, word := range words {
		name, ok := domain.ConfigSettingName(word)
		if !ok {
			name, ok = domain.ConfigCommandName(word)
		}
		if !ok {
			return domain.UnclassifiedConfigRefusal(code, words...)
		}
		names[index] = name
	}
	return domain.NewConfigRefusal(code, names...)
}
