package cli

import (
	"context"
	"fmt"
	"io"
	"sort"

	"github.com/Subyard/Subyard/internal/application/owners"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/ports"
)

// owners serves the owner inventories with this invocation's ports.
func (cli *CLI) owners() owners.Service {
	return owners.Service{
		Clock:    cli.options.Clock,
		Routes:   cli.ownerRoutes,
		LoadYard: cli.loadInventoryLoaded,
		Remotes:  func(loaded config.Loaded) ports.RemoteControl { return cli.remoteControl(loaded, 0) },
		SSH:      func() ownerinventory.SSH { return cli.native().OwnerSSH() },
		AdmitWrite: func(ctx context.Context, loaded config.Loaded) (func(), error) {
			return cli.admitOwnerWrite(ctx, loaded)
		},
		Incus: func() ports.IncusReader {
			incusPort, _ := cli.statusPorts()
			return incusPort
		},
		LocalAddresses:  cli.localAddresses,
		YardID:          localYardID,
		YardRole:        cli.serviceRuntimeRole,
		ServedReadiness: cli.servedYardReadiness,
		ExplicitYard:    func(name string) bool { return cli.yardExplicit() && cli.selectedYard() == name },
		Aliases:         cli.aliasRegistrations,
		WarnAdoption:    cli.warnAdoption,
		WarnSkippedYard: func(name, reason string) {
			fmt.Fprintf(cli.options.Stderr,
				"Warning: skipping yard %q until its registration is migrated:\n%s\n", name, reason)
		},
	}
}

const projectListOwnerWidth = 20

// compactProjectListOwner bounds an already validated ASCII HostID for the
// human project table. Identity-bearing outputs keep the original value.
func compactProjectListOwner(value string) string {
	if len(value) <= projectListOwnerWidth {
		return value
	}
	return value[:projectListOwnerWidth-len("...")] + "..."
}

func printProjectListRow(writer io.Writer, name, mode, target, owner, yard string) {
	fmt.Fprintf(writer, "%-24s %-6s %-10s %-20s %s\n",
		name, mode, target, compactProjectListOwner(owner), yard)
}

func printOwnerCompletions(output io.Writer, results []owners.Result, kind string) {
	yardCounts := make(map[string]int)
	projectCounts := make(map[string]int)
	for _, result := range results {
		for _, yard := range result.Inventory.Yards {
			yardCounts[yard.Name]++
			for _, project := range yard.Projects {
				projectCounts[domain.ProjectNameKey(project.Name)]++
			}
		}
	}
	values := make(map[string]struct{})
	for _, result := range results {
		for _, yard := range result.Inventory.Yards {
			if kind == "yards" {
				values[result.Inventory.HostID+"/"+yard.Name] = struct{}{}
				if yardCounts[yard.Name] == 1 {
					values[yard.Name] = struct{}{}
				}
				continue
			}
			for _, project := range yard.Projects {
				values[owners.ProjectSelector(
					project.Name, yard.Name, result.Inventory.HostID,
				)] = struct{}{}
				if projectCounts[domain.ProjectNameKey(project.Name)] == 1 {
					values[project.Name] = struct{}{}
				}
			}
		}
	}
	sorted := make([]string, 0, len(values))
	for value := range values {
		sorted = append(sorted, value)
	}
	sort.Strings(sorted)
	for _, value := range sorted {
		fmt.Fprintln(output, value)
	}
}
