package incusclient

import (
	"context"
	"sort"

	"github.com/Subyard/Subyard/internal/ports"
)

// InstallationProjects lists every project that carries the Subyard
// installation marker with its recorded owner. It reads markers only, so a
// malformed foreign context cannot hide the owner it names.
func (client *Client) InstallationProjects(ctx context.Context) ([]ports.InstallationProject, error) {
	if client.LocalInstallationAbsent() {
		return []ports.InstallationProject{}, nil
	}
	server, err := client.reconcileServer(ctx)
	if err != nil {
		return nil, err
	}
	projects, err := server.GetProjects()
	if err != nil {
		return nil, normalizeError("read installation projects", err)
	}
	result := []ports.InstallationProject{}
	for _, project := range projects {
		values := project.Config
		if values["user.subyard.installation"] == "" {
			continue
		}
		result = append(result, ports.InstallationProject{Project: project.Name, Owner: ports.InstallationOwner{
			UID: values["user.subyard.operator_uid"], DataHome: values["user.subyard.data_home"], ConfigHome: values["user.subyard.config_home"],
		}})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Project < result[j].Project })
	return result, nil
}
