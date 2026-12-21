package application

import (
	"fmt"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
)

// SingleInstallationRefusal refuses a first installation on a host whose Incus
// already holds projects of another Subyard installation. An installation that
// owns one of the projects is not new, so its re-runs pass. Projects without
// any recorded owner predate the markers and name no installation. Roots are
// compared after canonical resolves them on both sides; refusals print the
// recorded markers. userName resolves a UID to a login name, or returns "".
func SingleInstallationRefusal(self ports.InstallationOwner, projects []ports.InstallationProject, canonical, userName func(string) string) error {
	resolve := func(owner ports.InstallationOwner) ports.InstallationOwner {
		for _, path := range []*string{&owner.DataHome, &owner.ConfigHome} {
			if *path != "" {
				*path = canonical(*path)
			}
		}
		return owner
	}
	self = resolve(self)
	foreign := map[ports.InstallationOwner][]string{}
	for _, project := range projects {
		if project.Owner == (ports.InstallationOwner{}) {
			continue
		}
		if sameInstallation(self, resolve(project.Owner)) {
			return nil
		}
		foreign[project.Owner] = append(foreign[project.Owner], project.Project)
	}
	refusals := []error{}
	for owner, names := range foreign {
		slices.Sort(names)
		refusals = append(refusals, foreignInstallationRefusal(owner, names, userName))
	}
	return domain.CollectRefusals(refusals...)
}

func foreignInstallationRefusal(owner ports.InstallationOwner, projects []string, userName func(string) string) error {
	teardown := []string{}
	if owner.DataHome != "" {
		teardown = append(teardown, "SUBYARD_HOME="+domain.ShellWord(owner.DataHome))
	}
	if owner.ConfigHome != "" {
		teardown = append(teardown, "SUBYARD_CONFIG_HOME="+domain.ShellWord(owner.ConfigHome))
	}
	teardown = append(teardown, "yard teardown --full")
	deletes := []string{}
	for _, project := range projects {
		deletes = append(deletes, "incus project delete "+domain.ShellWord(project))
	}
	return fmt.Errorf(
		"another Subyard installation uses this host's Incus: %s; projects %s. Subyard supports one installation per host: use that installation, or remove it first; as its user run: %s. If it no longer exists, remove the instances, images, profiles and volumes in each listed project, then run: %s",
		describeInstallationOwner(owner, userName), strings.Join(projects, ", "), strings.Join(teardown, " "), strings.Join(deletes, "; "))
}

// Old projects can lack a marker; only recorded values are compared, and a
// match needs at least one recorded root: a UID alone names no installation.
func sameInstallation(self, owner ports.InstallationOwner) bool {
	return (owner.DataHome != "" || owner.ConfigHome != "") &&
		(owner.UID == "" || owner.UID == self.UID) &&
		(owner.DataHome == "" || owner.DataHome == self.DataHome) &&
		(owner.ConfigHome == "" || owner.ConfigHome == self.ConfigHome)
}

func describeInstallationOwner(owner ports.InstallationOwner, userName func(string) string) string {
	parts := []string{}
	if owner.UID != "" {
		if name := userName(owner.UID); name != "" {
			parts = append(parts, fmt.Sprintf("user %s (uid %s)", name, owner.UID))
		} else {
			parts = append(parts, "uid "+owner.UID)
		}
	}
	if owner.DataHome != "" {
		parts = append(parts, "data home "+owner.DataHome)
	}
	if owner.ConfigHome != "" {
		parts = append(parts, "config home "+owner.ConfigHome)
	}
	return strings.Join(parts, ", ")
}
