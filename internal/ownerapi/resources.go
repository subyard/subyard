package ownerapi

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerroute"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/resource"
)

type ResourceList struct {
	SchemaVersion int        `json:"schemaVersion"`
	YardName      string     `json:"yardName"`
	Running       bool       `json:"running"`
	Resources     []Resource `json:"resources"`
}

// Resource is one resource of a shipped profile in the session's yard. State
// is absent unless the resource is selected and supported there.
type Resource struct {
	Profile     string              `json:"profile"`
	Name        string              `json:"name"`
	Command     string              `json:"command"`
	Title       string              `json:"title"`
	Selected    bool                `json:"selected"`
	Unsupported []ResourceRefusal   `json:"unsupported,omitempty"`
	State       string              `json:"state,omitempty"`
	BringUp     string              `json:"bringUp"`
	Shutdown    string              `json:"shutdown"`
	Plannable   []string            `json:"plannable"`
	Client      *ResourceClientData `json:"client,omitempty"`
}

type ResourceRefusal struct {
	Code string `json:"code"`
	Text string `json:"text"`
}

// ResourceClientData is what an application on another computer needs to connect.
type ResourceClientData struct {
	Kind     string            `json:"kind"`
	Name     string            `json:"name,omitempty"`
	Endpoint *ResourceEndpoint `json:"endpoint,omitempty"`
	Verb     string            `json:"verb,omitempty"`
}

type ResourceEndpoint struct {
	Host  string `json:"host"`
	Port  int    `json:"port"`
	Route string `json:"route"`
}

// ErrInstanceUnreadable means that Incus did not answer about the yard.
var ErrInstanceUnreadable = errors.New("the yard instance could not be read")

// ResourceList describes every shipped resource from the descriptors, the
// configuration and its is-up probe; it returns no text a guest wrote.
func (service Service) ResourceList(ctx context.Context) (ResourceList, error) {
	loaded := service.Loaded
	yard := loaded.Context
	result := ResourceList{SchemaVersion: 1, YardName: yard.YardName, Resources: []Resource{}}
	instance, err := service.Instances.Instance(ctx, yard.IncusProject, yard.YardInstanceName)
	if err != nil && !errors.Is(err, ports.ErrInstanceNotFound) {
		return result, ErrInstanceUnreadable
	}
	result.Running = err == nil && strings.EqualFold(instance.Status, "running")
	selected := strings.Fields(loaded.Environment["ENVIRONMENT_PROFILES"])
	for _, definition := range service.Resources.Definitions() {
		entry := Resource{Profile: definition.Profile, Name: definition.Name, Command: definition.Command, Title: definition.Title,
			Selected: slices.Contains(selected, definition.Profile), BringUp: definition.BringUp, Shutdown: definition.Shutdown,
			Plannable: []string{}, Client: service.resourceClient(definition)}
		if len(definition.Kinds) != 0 && !slices.Contains(definition.Kinds, yard.YardKind) {
			entry.Unsupported = append(entry.Unsupported, ResourceRefusal{Code: "yard-kind", Text: "This app does not run in a yard of this kind."})
		}
		restrictions, err := config.EnvironmentProfileRestrictions(yard.Paths.ConfigDir, yard.YardName, loaded.Environment, loaded.Catalog, definition.Profile)
		if err != nil {
			return result, &Error{Code: codeProfileCatalogInvalid, Message: "shipped profile eligibility is invalid"}
		}
		for _, restriction := range restrictions {
			entry.Unsupported = append(entry.Unsupported, ResourceRefusal(restriction))
		}
		if len(entry.Unsupported) == 0 {
			for _, verb := range definition.PlanVerbs {
				// Only a bootstrap bring-up selects its profile itself.
				if (entry.Selected || definition.Bootstrap && verb == definition.BringUp) && service.Plannable(definition.Command, verb) {
					entry.Plannable = append(entry.Plannable, verb)
				}
			}
			if entry.Selected {
				entry.State = "unknown"
				if result.Running {
					entry.State = service.ResourceState(ctx, definition, instance)
				}
			}
		}
		result.Resources = append(result.Resources, entry)
	}
	return result, ctx.Err()
}

func (service Service) resourceClient(definition resource.Definition) *ResourceClientData {
	if definition.Client == nil {
		return nil
	}
	client := &ResourceClientData{Kind: definition.Client.Kind}
	switch client.Kind {
	case resource.ClientSSHMachine:
		paths := service.Loaded.Context.Paths
		if hostID, _, err := configsync.ResolveHostID(paths.ConfigHome, service.Environment); err == nil {
			if name, valid := domain.ClientMachineName(domain.YardRef{HostID: hostID, YardName: service.Loaded.Context.YardName}, definition.Client.NameLimit); valid {
				client.Name = name
			}
		}
	case resource.ClientPairingLink:
		client.Endpoint, client.Verb = PrivateEndpoint(service.Loaded.Environment, *definition.Proxy), definition.Client.Verb
	}
	return client
}

// PrivateEndpoint is the assigned private endpoint of a resource proxy, or nil
// when its settings are not assigned or its address policy refuses them. A name
// is not resolved: bring-up refuses one that is not the owner's tailnet address.
func PrivateEndpoint(environment map[string]string, proxy resource.ProxyContract) *ResourceEndpoint {
	host, text := environment[proxy.AdvertiseHostSetting], environment[proxy.HostPortSetting]
	port, err := strconv.Atoi(text)
	if err != nil || port < 1 || port > 65535 || strconv.Itoa(port) != text {
		return nil
	}
	_, notAddress := netip.ParseAddr(host)
	switch {
	case proxy.IsOwnerIPv4Ingress():
		return nil
	case host == "127.0.0.1" || strings.EqualFold(host, "localhost"):
		if proxy.AddressPolicy != resource.ProxyAddressLoopbackOrTailscale {
			return nil
		}
		return &ResourceEndpoint{Host: host, Port: port, Route: "loopback"}
	case ownerroute.TailscaleAddress(host) || notAddress != nil && ownerroute.SafeHost(host):
		return &ResourceEndpoint{Host: host, Port: port, Route: "tailscale"}
	}
	return nil
}
