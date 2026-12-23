package projects

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/owners"
	"github.com/Subyard/Subyard/internal/clientprojects"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/state"
)

// YardSSH reaches a yard through its existing SSH alias.
type YardSSH interface {
	// Configuration is what the SSH client resolves the alias to.
	Configuration(ctx context.Context, alias string) ([]byte, error)
	// Identity is the hostname, the user and the workspace marker of the machine
	// behind the alias, one to a line. It refuses an unknown host key.
	Identity(ctx context.Context, alias string) ([]byte, error)
}

// YardProbe refuses a yard that its route does not reach.
type YardProbe func(ctx context.Context, route domain.Context, yard domain.OwnerYard) error

// ClientExport is every project of one yard as a desktop client declares it,
// with the owner facts and the route it was made from.
type ClientExport struct {
	clientprojects.Export
	route domain.Context
	yard  domain.OwnerYard
}

// PrepareClientExport reads the selected yard and probes its connection.
func (service Service) PrepareClientExport(ctx context.Context, base config.Loaded, selector string, probe YardProbe) (ClientExport, error) {
	export, err := service.selectClientProjects(ctx, base, selector)
	if err != nil {
		return ClientExport{}, err
	}
	return export, probe(ctx, export.route, export.yard)
}

// RecheckClientExport refuses a prepared export whose owner or route changed,
// so it cannot silently publish paths for another yard.
func (service Service) RecheckClientExport(ctx context.Context, base config.Loaded, selector string, probe YardProbe, export ClientExport) error {
	current, err := service.selectClientProjects(ctx, base, selector)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(export.Export, current.Export) || export.route.SSHHost != current.route.SSHHost ||
		!reflect.DeepEqual(export.yard, current.yard) {
		return fmt.Errorf("%w: selected yard inventory or SSH route changed; retry the export", domain.ErrPlanStale)
	}
	return probe(ctx, current.route, current.yard)
}

func (service Service) fetchClientOwner(ctx context.Context, base config.Loaded, connection ownerinventory.Connection) (domain.OwnerInventory, error) {
	store := ownerinventory.Connections{Root: filepath.Join(base.Context.Paths.DataHome, "owner-inventory")}
	client, err := store.TrustedSSHClientReadOnly(connection, service.Owners.SSH())
	if err != nil {
		return domain.OwnerInventory{}, err
	}
	// Fetch checks the exact registered identity; export never adopts a rename.
	return client.Fetch(ctx, connection.HostID)
}

func (service Service) clientLocalInventory(ctx context.Context, loaded config.Loaded) (domain.OwnerInventory, error) {
	return (application.OwnerInventoryBuilder{Source: owners.Source{
		Service: service.Owners, Loaded: loaded, ReadOnly: true, Selected: &loaded.Context,
	}, Clock: service.Owners.Clock}).Read(ctx)
}

// selectClientProjects resolves exactly one current yard, never the listing's
// special default/all scope. Canonical and registered aliases fetch only their owner.
func (service Service) selectClientProjects(ctx context.Context, base config.Loaded, selector string) (ClientExport, error) {
	var inventory domain.OwnerInventory
	var selected config.Loaded
	var err error
	localID, _, err := configsync.ResolveHostID(base.Context.Paths.ConfigHome, base.Environment)
	if err != nil {
		return ClientExport{}, err
	}
	connections, err := (ownerinventory.Connections{Root: filepath.Join(base.Context.Paths.DataHome, "owner-inventory")}).ListReadOnly()
	if err != nil {
		return ClientExport{}, err
	}
	hostID, yardName, canonical := strings.Cut(selector, "/")
	if canonical {
		if !domain.SafeID(hostID) || !domain.SafeName(yardName) || strings.Contains(yardName, "/") {
			return ClientExport{}, fmt.Errorf("invalid yard selector %q; use <HostID>/<yard>", selector)
		}
		if hostID == localID {
			selected, err = service.Owners.LoadYard(yardName, base)
			if err == nil && selected.Context.AccessKind != domain.AccessLocal {
				err = errors.New("canonical local yard resolves to a remote registration")
			}
			if err == nil {
				inventory, err = service.clientLocalInventory(ctx, selected)
			}
		} else {
			found := false
			for _, connection := range connections {
				if connection.HostID == hostID {
					found = true
					inventory, err = service.fetchClientOwner(ctx, base, connection)
					break
				}
			}
			if !found {
				err = fmt.Errorf("OwnerHost %q has no registered connection", hostID)
			}
			selected = base
		}
	} else {
		selected, err = service.Owners.LoadYard(selector, base)
		if err == nil && selected.Context.AccessKind == domain.AccessRemote {
			yardName = selected.Context.OwnerYardName
			if yardName == "" {
				yardName = "default"
			}
			found := false
			for _, connection := range connections {
				if connection.Destination == selected.Context.OwnerEndpoint {
					found = true
					hostID = connection.HostID
					inventory, err = service.fetchClientOwner(ctx, base, connection)
					break
				}
			}
			if !found {
				err = errors.New("remote yard has no registered trusted owner; prepare its connection separately")
			}
		} else if err == nil {
			hostID, yardName = localID, selected.Context.YardName
			inventory, err = service.clientLocalInventory(ctx, selected)
			// Bare named selectors retain ordinary ambiguity checks. Failed unrelated
			// owners are ignored unless their registered routes share this yard name.
			if err == nil && selector != "default" && selector != "" {
				matches := []owners.Result{{Inventory: inventory}}
				for _, connection := range connections {
					remote, fetchErr := service.fetchClientOwner(ctx, base, connection)
					if fetchErr == nil {
						matches = append(matches, owners.Result{Inventory: remote})
					} else if _, known := connection.Yards[yardName]; known {
						matches = append(matches, owners.Result{Inventory: domain.OwnerInventory{HostID: connection.HostID, Yards: []domain.OwnerYard{{Name: yardName}}}, Err: fetchErr})
					}
				}
				_, _, err = owners.SelectYards(matches, yardName)
			}
		}
	}
	if err != nil {
		return ClientExport{}, fmt.Errorf("read selected yard %q: %w", selector, err)
	}
	var yard domain.OwnerYard
	found := false
	for _, candidate := range inventory.Yards {
		if candidate.Name == yardName {
			yard, found = candidate, true
			// The owner's periodic check changes no path or route the export publishes.
			yard.Readiness = nil
			break
		}
	}
	if !found {
		return ClientExport{}, fmt.Errorf("yard %s/%s was not found in fresh owner inventory", hostID, yardName)
	}
	if !strings.EqualFold(yard.State, "running") {
		return ClientExport{}, fmt.Errorf("yard %s/%s is %s; start it separately before exporting", hostID, yardName, yard.State)
	}
	_, route, err := service.Owners.YardRouteReadOnly(ctx, selected, hostID, yardName)
	if err != nil {
		return ClientExport{}, err
	}
	export := clientprojects.Export{HostID: hostID, Yard: yardName, SSHHost: route.SSHHost, Projects: []clientprojects.Project{}}
	for _, project := range yard.Projects {
		export.Projects = append(export.Projects, clientprojects.Project{Name: project.Name, Path: state.YardPath(project.ProjectID)})
	}
	slices.SortFunc(export.Projects, func(a, b clientprojects.Project) int { return strings.Compare(a.Path, b.Path) })
	return ClientExport{Export: export, route: route, yard: yard}, nil
}

// ProbeYard refuses a yard whose existing SSH alias does not reach it.
func ProbeYard(ctx context.Context, ssh YardSSH, route domain.Context, yard domain.OwnerYard) error {
	if !domain.SafeSSHTarget(route.SSHHost) {
		return errors.New("selected yard has no safe existing SSH alias")
	}
	configuration, err := ssh.Configuration(ctx, route.SSHHost)
	if err != nil {
		return fmt.Errorf("resolve existing yard SSH alias %s: %w", route.SSHHost, err)
	}
	values := map[string]string{}
	for _, line := range strings.Split(string(configuration), "\n") {
		key, value, ok := strings.Cut(line, " ")
		if ok {
			values[key] = strings.TrimSpace(value)
		}
	}
	if values["hostname"] == "" || values["hostname"] == route.SSHHost ||
		values["port"] != strconv.Itoa(yard.SSHPort) || values["user"] != yard.DevUser {
		return fmt.Errorf("SSH alias %s does not resolve to the selected yard's existing L1 connection; prepare it separately", route.SSHHost)
	}
	output, err := ssh.Identity(ctx, route.SSHHost)
	if err != nil {
		return fmt.Errorf("existing L1 SSH connection %s is unavailable: %w", route.SSHHost, err)
	}
	want := yard.Instance + "\n" + yard.DevUser + "\nsubyard-workspaces"
	if strings.TrimSpace(string(output)) != want {
		return fmt.Errorf("SSH alias %s does not reach the selected L1 yard %s as %s", route.SSHHost, yard.Instance, yard.DevUser)
	}
	return nil
}
