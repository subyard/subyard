package reconcileruntime

import (
	"maps"
	"os"
	"path/filepath"

	"github.com/Subyard/Subyard/internal/config"
)

var inheritedReleaseRoot = config.InheritedReleaseRoot

func shippedReleasePath(path string) (string, bool) { return config.ShippedReleasePath(path) }

// Applied snapshots record shipped integration sources under the root of the
// capturing release. That root may be an ephemeral process handle or a
// release that is later pruned. A shipped source follows the reading release
// when the current value is that release's own copy of the same shipped file;
// operator-authored paths stay exact even when shaped like a release path.
// A process handle names no file once its process exits and is never an
// operator path, so it also follows the reading release's copy of that shipped
// file when the current value is unset or awaits init; without that copy the
// capture stays exact.
func (runtime Runtime) relocateAppliedShippedSources(catalog config.Catalog, settings map[string]string) map[string]string {
	if settings == nil {
		return nil
	}
	relocated := maps.Clone(settings)
	for name, applied := range settings {
		definition, ok := catalog.LookupSetting(name)
		if !ok || definition.Type != config.SettingRegularFilePath {
			continue
		}
		current := runtime.environmentValue(name)
		if current == applied || runtime.RepositoryRoot == "" {
			continue
		}
		appliedPath, appliedShipped := shippedReleasePath(applied)
		if !appliedShipped {
			continue
		}
		release := filepath.Join(runtime.RepositoryRoot, appliedPath)
		if current != "" && filepath.Clean(current) == release {
			relocated[name] = current
		} else if inheritedReleaseRoot.MatchString(filepath.Clean(applied)) && shippedRegularFile(release) {
			relocated[name] = release
		}
	}
	runtime.followRelocatedHooks(catalog, settings, relocated)
	return relocated
}

// followRelocatedHooks keeps the probed names of a package with its hook. A
// shipped hook read from this release publishes the command and check this
// release declares; a record of an earlier release may name ones it no longer
// publishes. A name that the operator still sets to the recorded value stays
// while the operator's own hook is this shipped one; with another hook pending,
// the name belongs to that hook. A recorded name with a different value pending
// also takes the declared one until init: the record cannot tell an earlier
// default from an override, and only declared names are sure to converge.
func (runtime Runtime) followRelocatedHooks(catalog config.Catalog, settings, relocated map[string]string) {
	for _, owner := range catalog.Integrations() {
		prefix := "AGENT_" + owner.Name
		hook := relocated[prefix+"_PROVISION"]
		if owner.Provision == "" || hook == settings[prefix+"_PROVISION"] || filepath.Clean(hook) != filepath.Join(owner.Root, owner.Provision) {
			continue
		}
		sameHook := filepath.Clean(runtime.environmentValue(prefix+"_PROVISION")) == filepath.Clean(hook)
		for name, declared := range map[string]string{prefix + "_COMMAND": owner.Command, prefix + "_CHECK": owner.Check} {
			if applied := settings[name]; sameHook && applied != "" && applied == runtime.environmentValue(name) {
				continue
			}
			if declared == "" {
				delete(relocated, name)
			} else {
				relocated[name] = declared
			}
		}
	}
}

func shippedRegularFile(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}
