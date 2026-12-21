package application

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
)

// SingleInstallationRefusal refuses a first installation on a host whose Incus
// already holds projects of another Subyard installation. An installation that
// owns one of the projects is not new, so its re-runs pass. Projects without
// any recorded owner predate the markers and name no installation. userName
// resolves a UID to a login name, or returns "".
func SingleInstallationRefusal(self ports.InstallationOwner, projects []ports.InstallationProject, userName func(string) string) error {
	self = cleanInstallationOwner(self)
	foreign := map[ports.InstallationOwner][]string{}
	for _, project := range projects {
		owner := cleanInstallationOwner(project.Owner)
		if owner == (ports.InstallationOwner{}) {
			continue
		}
		if sameInstallation(self, owner) {
			return nil
		}
		foreign[owner] = append(foreign[owner], project.Project)
	}
	refusals := []error{}
	for owner, names := range foreign {
		slices.Sort(names)
		refusals = append(refusals, fmt.Errorf(
			"another Subyard installation uses this host's Incus: %s; projects %s. Subyard supports one installation per host: use that installation, or remove it first with 'yard teardown --full' run as its user; if it no longer exists, delete these Incus projects",
			describeInstallationOwner(owner, userName), strings.Join(names, ", ")))
	}
	return domain.CollectRefusals(refusals...)
}

func cleanInstallationOwner(owner ports.InstallationOwner) ports.InstallationOwner {
	for _, path := range []*string{&owner.DataHome, &owner.ConfigHome} {
		if *path != "" {
			*path = filepath.Clean(*path)
		}
	}
	return owner
}

// Old projects can lack a marker; only recorded values are compared.
func sameInstallation(self, owner ports.InstallationOwner) bool {
	return (owner.UID == "" || owner.UID == self.UID) &&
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
