// Package installation inspects a whole Subyard installation without changing
// it: its configuration, installed release, host and local state.
package installation

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/yards"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/state"
)

// HostCheck is the preflight of this host.
type HostCheck interface {
	// Observe reports the findings of an installation, not of a new yard.
	Observe(context.Context) []domain.Inspected
	// Report returns the observed findings, met requirements included and
	// without host paths.
	Report(context.Context) ([]domain.HostFinding, error)
	// Preflight writes its findings and returns domain.ErrHostNotReady for a
	// hard requirement that is not met.
	Preflight(context.Context) error
}

// CredentialStore is the credential store of the inspected yard.
type CredentialStore interface {
	InspectInitialization() (missing []string, err error)
	PartialIdentity() (string, error)
	InspectPQIdentity(context.Context) ([]string, error)
	PQIdentityPending() (bool, error)
}

// ConfigPathRefusal is one refusal of the managed configuration tree.
type ConfigPathRefusal struct {
	// Path is empty for a refusal of the tree as a whole.
	Path string
	// Unread: the path could not be read; otherwise its permissions are refused.
	Unread bool
	// Repair is the command that restores the permissions, if one can.
	Repair string
	Err    error
}

// Check inspects the installation.
type Check struct {
	// Configuration is judged from its persisted sources, as config validate
	// does; host and state readers see the command environment.
	Sources, Command map[string]string
	// LoadYard loads a registered yard under the check's held lock.
	LoadYard func(name string, environment map[string]string) (config.Loaded, error)
	// YardRefusal explains a yard configuration that does not load.
	YardRefusal func(home, name string, err error) (message, next string)
	// LegacyInputs lists the legacy configuration that awaits import.
	LegacyInputs func(configHome, dataHome string) ([]string, error)
	ConfigTree   func(home string) []ConfigPathRefusal
	// CleanupJournals lists the interrupted hard cleanups.
	CleanupJournals func(dataHome string) ([]string, error)
	// Release finds the installed release and returns its inspection.
	Release     func() (func(context.Context) []domain.Inspected, error)
	Host        func(yard domain.Context, yards []domain.Context, environment map[string]string) HostCheck
	Credentials func(config.Loaded) (CredentialStore, error)
}

// lockWait bounds the wait for a configuration writer.
const lockWait = 2 * time.Second

// DataHome is the data root that values name.
func DataHome(values map[string]string) string {
	if home := values["SUBYARD_HOME"]; home != "" {
		return home
	}
	return filepath.Join(values["SUBYARD_OPERATOR_HOME"], ".subyard")
}

// Sections returns the fixed config, release, host and state
// sections. A section skips only the findings that depend on a failed read.
// Yard configuration and the release inspection are read under a shared
// configuration lock that the check never waits for beyond lockWait.
func (check Check) Sections(ctx context.Context) []application.InspectionSection {
	var configuration, release, host, local []domain.Inspected
	sources, command := check.Sources, check.Command
	data := DataHome(sources)
	home, err := config.ResolveConfigHome(sources["SUBYARD_OPERATOR_HOME"], sources)
	var unlock func()
	// Readers of loaded yards are deferred when the configuration is unavailable.
	deferred := func(cause string) {
		message := "deferred by config." + cause
		release = []domain.Inspected{{Key: "config", State: domain.InspectedDeferred, Resource: "release", Message: message}}
		host = []domain.Inspected{{Key: "credentials.config", State: domain.InspectedDeferred, Resource: "credentials", Message: message}}
		local = []domain.Inspected{{Key: "stores.projects.config", State: domain.InspectedDeferred, Resource: "projects", Message: message}}
	}
	if err != nil {
		configuration = domain.InspectionRead("root.read", "config", err)
		deferred("root.read")
	} else {
		lockCtx, cancel := context.WithTimeout(ctx, lockWait)
		unlock, err = config.ObserveRoot(lockCtx, home)
		cancel()
		if errors.Is(err, config.ErrConfigRootBusy) {
			configuration = append(configuration, domain.Inspected{Key: "root.lock", State: domain.InspectedBlocked, Resource: home,
				Message: "a configuration writer holds " + home, Next: "retry yard check after the configuration change finishes"})
		} else {
			configuration = append(configuration, domain.InspectionRead("root.lock", home, err)...)
		}
		if err != nil {
			unlock = nil
			deferred("root.lock")
		}
	}
	var names []string
	var loaded, effective []config.Loaded
	if home != "" {
		names, err = config.LocalBatchYardNames(home)
		configuration = append(configuration, domain.InspectionRead("registrations.read", "config", err)...)
	}
	if unlock != nil {
		for _, name := range names {
			yard, err := check.LoadYard(name, sources)
			if err != nil {
				message, next := check.YardRefusal(home, name, err)
				configuration = append(configuration, domain.Inspected{Key: "schema." + domain.InspectionName(name), State: domain.InspectedBlocked, Resource: name,
					Message: message, Next: next})
				continue
			}
			if yard.Context.AccessKind != domain.AccessLocal {
				continue
			}
			loaded = append(loaded, yard)
			if yard, err = check.LoadYard(name, command); err != nil {
				host = append(host, domain.Inspected{Key: "environment." + domain.InspectionName(name), State: domain.InspectedUnknown, Resource: name,
					Message: "yard " + name + " is unavailable with the command environment: " + err.Error()})
				continue
			}
			effective = append(effective, yard)
		}
		release = check.inspectRelease(ctx)
		unlock()
	}
	if home != "" {
		configuration = append(configuration, check.inspectConfigurationSources(home, data, loaded)...)
	}
	host = append(host, check.inspectHost(ctx, effective)...)
	local = append(local, check.inspectLocalState(ctx, home, data, names, effective)...)
	return []application.InspectionSection{{ID: "config", Items: configuration}, {ID: "release", Items: release}, {ID: "host", Items: host}, {ID: "state", Items: local}}
}

func (check Check) inspectConfigurationSources(home, data string, loaded []config.Loaded) []domain.Inspected {
	var result []domain.Inspected
	seen := map[string]bool{}
	for _, yard := range loaded {
		for _, assignment := range append(yard.IgnoredAssignments(), yard.RetiredAssignments()...) {
			// The setting in its source is the resource; removing another line keeps the key.
			relative, _ := filepath.Rel(home, assignment.Path)
			key := "sources.ignored." + domain.InspectionName(assignment.Scope+"."+relative+"."+assignment.Name)
			if !seen[key] {
				seen[key] = true
				result = append(result, domain.Inspected{Key: key, State: domain.InspectedNotice, Resource: assignment.Path, Message: assignment.String(), Next: assignment.Repair()})
			}
		}
		for _, assignment := range yard.DeprecatedAssignments() {
			if assignment.Command() {
				continue
			}
			relative, _ := filepath.Rel(home, assignment.Path)
			key := "sources.deprecated." + domain.InspectionName(assignment.Scope+"."+relative+"."+assignment.Name)
			if !seen[key] {
				seen[key] = true
				result = append(result, domain.Inspected{Key: key, State: domain.InspectedNotice, Resource: assignment.Path, Message: assignment.String(), Next: assignment.Repair()})
			}
		}
	}
	legacy, err := check.LegacyInputs(home, data)
	result = append(result, domain.InspectionRead("sources.legacy.read", home, err)...)
	for _, relative := range legacy {
		resource := relative
		if !strings.HasPrefix(relative, "legacy-data:") {
			resource = filepath.Join(home, relative)
		}
		result = append(result, domain.Inspected{Key: "sources.legacy." + domain.InspectionName(relative), State: domain.InspectedNotice, Resource: resource,
			Message: "legacy configuration input awaits review or import", Next: "yard config status"})
	}
	permissions := map[string]int{}
	for _, refusal := range check.ConfigTree(home) {
		key, state, resource, next := "permissions.root", domain.InspectedBlocked, home, ""
		var path *os.PathError
		switch {
		case refusal.Path != "" && refusal.Unread:
			// A mode repair cannot restore a failed read.
			key, state, resource = configPathKey(home, refusal.Path)+".read", domain.InspectedUnknown, refusal.Path
		case refusal.Path != "":
			key, resource = configPathKey(home, refusal.Path), refusal.Path
			if next = refusal.Repair; next != "" {
				state = domain.InspectedDrift
			}
		case errors.As(refusal.Err, &path):
			key, state = "permissions.root.read", domain.InspectedUnknown
		}
		if index, found := permissions[key]; found {
			result[index].Message += "; " + refusal.Err.Error()
			continue
		}
		permissions[key] = len(result)
		result = append(result, domain.Inspected{Key: key, State: state, Resource: resource, Message: refusal.Err.Error(), Next: next})
	}
	for _, conflict := range []struct {
		key  string
		err  error
		next string
	}{
		{"conflicts.targets", config.NativeTargetCollisions(loaded, nil, ""), ""},
		{"conflicts.listeners", config.HostListenerCollisions(loaded), "set distinct host listener ports at yard scope"},
	} {
		if conflict.err != nil {
			result = append(result, domain.Inspected{Key: conflict.key, State: domain.InspectedBlocked, Resource: "config", Message: conflict.err.Error(), Next: conflict.next})
		}
	}
	return result
}

// configPathKey keys a managed config path by its name below home.
func configPathKey(home, path string) string {
	relative, err := filepath.Rel(home, path)
	if err != nil || relative == "." {
		return "permissions.root"
	}
	return "permissions." + domain.InspectionName(relative)
}

// inspectRelease is migrate --check's inspection without its output,
// bounded like the status release readiness.
func (check Check) inspectRelease(ctx context.Context) []domain.Inspected {
	inspect, err := check.Release()
	if err != nil {
		return []domain.Inspected{{Key: "metadata.read", State: domain.InspectedUnknown, Resource: "release", Message: err.Error(), Next: "yard migrate --check"}}
	}
	bounded, cancel := context.WithTimeout(ctx, profile.ReadinessTimeout)
	defer cancel()
	result := inspect(bounded)
	if bounded.Err() != nil && ctx.Err() == nil {
		return []domain.Inspected{{Key: "read", State: domain.InspectedUnknown, Resource: "release",
			Message: fmt.Sprintf("installed release inspection did not finish within %s", profile.ReadinessTimeout), Next: "yard migrate --check"}}
	}
	return result
}

// inspectHost keys the host observation of the default yard, or of the first
// local yard, and that yard's credential store initialization.
func (check Check) inspectHost(ctx context.Context, loaded []config.Loaded) []domain.Inspected {
	var base config.Loaded
	var yards []domain.Context
	for _, yard := range loaded {
		if base.Context.YardName == "" || yard.Context.YardName == "default" {
			base = yard
		}
		yards = append(yards, yard.Context)
	}
	bounded, cancel := context.WithTimeout(ctx, profile.ReadinessTimeout)
	defer cancel()
	result := check.Host(base.Context, yards, base.Environment).Observe(bounded)
	if base.Context.YardName == "" {
		return result
	}
	credentials, err := check.Credentials(base)
	var missing []string
	partial := ""
	if err == nil {
		missing, err = credentials.InspectInitialization()
	}
	if err == nil && len(missing) != 0 {
		partial, err = credentials.PartialIdentity()
	}
	result = append(result, domain.InspectionRead("credentials.read", "credentials", err)...)
	if err == nil && len(missing) != 0 {
		finding := domain.Inspected{Key: "credentials.initialization", State: domain.InspectedDrift, Resource: "credentials", Installed: "incomplete", Desired: "initialized",
			Message: "credential store initialization is incomplete: " + strings.Join(missing, ", ") + " absent or not of the expected type", Next: "yard init"}
		if partial != "" {
			// yard init refuses to replace an existing identity.
			finding.State, finding.Resource, finding.Next = domain.InspectedBlocked, partial, ""
			finding.Message += "; yard init refuses the existing partial identity " + partial + ": restore the complete identity from a backup"
		}
		result = append(result, finding)
	}
	if err == nil && len(missing) == 0 {
		problems, pqErr := credentials.InspectPQIdentity(bounded)
		result = append(result, domain.InspectionRead("credentials.pq-identity.read", "credentials", pqErr)...)
		for index, problem := range problems {
			result = append(result, domain.Inspected{Key: fmt.Sprintf("credentials.pq-identity.%d", index), State: domain.InspectedBlocked,
				Resource: "credentials", Message: problem})
		}
		pending, pendingErr := credentials.PQIdentityPending()
		result = append(result, domain.InspectionRead("credentials.pq-identity.pending.read", "credentials", pendingErr)...)
		if pending {
			result = append(result, domain.Inspected{Key: "credentials.pq-identity.pending", State: domain.InspectedDrift, Resource: "credentials",
				Installed: "classic", Desired: "post-quantum", Message: "this host has no signed post-quantum age identity yet; post-quantum credential records are unreadable here until its next credential write or sync, or yard init", Next: "yard init"})
		}
	}
	return result
}

// inspectLocalState reads the recovery journals that block later commands,
// duplicate yard registrations and every local yard's project store.
func (check Check) inspectLocalState(ctx context.Context, home, data string, names []string, loaded []config.Loaded) []domain.Inspected {
	var result []domain.Inspected
	pending := func(key, resource, message, next string) {
		result = append(result, domain.Inspected{Key: key, State: domain.InspectedBlocked, Resource: resource, Message: message, Next: next})
	}
	if home != "" {
		_, renaming, err := configsync.AssessHostIDRenameRecovery(home)
		result = append(result, domain.InspectionRead("journals.host-rename.read", "config", err)...)
		if renaming {
			pending("journals.host-rename", home, "host identity rename recovery is pending", "retry the interrupted yard host rename command")
		}
	}
	if home != "" {
		result = append(result, yards.InspectRename(home)...)
	}
	if !filepath.IsAbs(data) {
		return append(result, domain.Inspected{Key: "data.read", State: domain.InspectedUnknown, Resource: data, Message: "the data root is not an absolute path"})
	}
	journals, err := (ownerinventory.Connections{Root: filepath.Join(data, "owner-inventory")}).InspectPendingRecovery()
	result = append(result, domain.InspectionRead("journals.owner-inventory.read", "owner-inventory", err)...)
	for _, name := range journals {
		pending("journals.owner-inventory."+domain.InspectionName(name), filepath.Join(data, "owner-inventory", name), "owner inventory recovery is pending", "retry the interrupted owner operation")
	}
	journals, err = check.CleanupJournals(data)
	result = append(result, domain.InspectionRead("journals.cleanup.read", "cleanup", err)...)
	for _, name := range journals {
		pending("journals.cleanup."+domain.InspectionName(name), filepath.Join(data, "cleanup", name, "journal.json"), "hard cleanup recovery is pending", "resume the interrupted yard cleanup --hard command")
	}
	for _, name := range names {
		if name == "default" || home == "" {
			continue
		}
		if _, err := os.Lstat(filepath.Join(home, "yards", name, "config.env")); err != nil {
			continue
		}
		repair, err := config.PlanYardRegistrationRepair(home, name)
		result = append(result, domain.InspectionRead("registrations."+domain.InspectionName(name)+".read", name, err)...)
		if err == nil && repair.Changed() {
			result = append(result, domain.Inspected{Key: "registrations." + domain.InspectionName(name), State: domain.InspectedDrift, Resource: repair.FlatPath,
				Installed: "flat and nested", Desired: "nested", Message: "a flat registration shadows the nested registration", Next: "yard config repair-registration " + name})
		}
	}
	for _, yard := range loaded {
		store, err := state.NewFileStore(yard.Context.Paths.StateDir)
		if err == nil {
			_, err = store.ListReadOnly(ctx)
		}
		result = append(result, domain.InspectionRead("stores.projects."+domain.InspectionName(yard.Context.YardName), yard.Context.Paths.StateDir, err)...)
	}
	return result
}
