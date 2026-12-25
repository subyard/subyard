package config

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
)

// LocalBatchAssignment carries the facts established for one occurrence. A
// writable setting can have an unavailable replacement, including ambiguity.
type LocalBatchAssignment struct {
	PersistentAssignment
	Writable, Valid bool
}

type localBatch struct {
	*knownSettings
	path               string
	scope              SettingScope
	baseline           *PersistentFileSnapshot
	assignments        []LocalBatchAssignment
	replacements       []PersistentAssignment
	valid              map[string]bool
	templateRefusal    error
	assignmentRefusals []error
}

// CheckLocalBatchConstraints evaluates the proposed inputs for one yard in
// resolver order. Assignment findings are returned at their argument indices.
func (settings Catalog) CheckLocalBatchConstraints(options LoadOptions, scope SettingScope, path string, baseline *PersistentFileSnapshot, assignments []LocalBatchAssignment) ([]error, error) {
	batch := &localBatch{knownSettings: newKnownSettings(settings), scope: scope, path: path, baseline: baseline, assignments: assignments,
		valid: map[string]bool{}, assignmentRefusals: make([]error, len(assignments))}
	for _, assignment := range assignments {
		if !assignment.Writable {
			continue
		}
		if _, present := batch.valid[assignment.Name]; !present {
			batch.replacements = append(batch.replacements, assignment.PersistentAssignment)
		}
		batch.valid[assignment.Name] = assignment.Valid
	}
	configDir := options.Environment["SUBYARD_CONFIG_DIR"]
	if configDir == "" {
		configDir = filepath.Join(options.RepositoryRoot, "config")
	}
	for index, assignment := range assignments {
		if assignment.Writable && assignment.Name == "YARD_TEMPLATE" && assignment.Value != "" && domain.SafeName(assignment.Value) {
			_, err := yardTemplateFile(configDir, options.YardName, assignment.Value, path)
			batch.assignmentRefusals[index] = assignedTemplateRefusal(err)
		}
	}
	tracker := newSettingTracker(settings)
	tracker.batch, tracker.known = batch, batch.knownSettings
	_, values, err := load(options, tracker)
	return batch.assignmentRefusals, domain.CollectRefusals(err, batch.checkDependencies(options, tracker, values))
}

// Check known persistent inputs even when the draft cannot reach prospective
// binding. The final prospective inspection also binds their snapshots.
func (batch *localBatch) checkDependencies(options LoadOptions, tracker *settingTracker, values environment) error {
	home := options.Environment["SUBYARD_CONFIG_HOME"]
	seen := map[string]bool{}
	var refusals []error
	check := func(path string) {
		if path == batch.path || seen[path] {
			return
		}
		if relative, err := filepath.Rel(home, path); err != nil || !filepath.IsLocal(relative) || relative == "." {
			return
		}
		seen[path] = true
		if info, err := os.Stat(path); err == nil && info.IsDir() {
			return
		}
		_, err := ReadPersistentFileSnapshot(home, path)
		if !errors.Is(err, os.ErrNotExist) {
			refusals = append(refusals, err)
		}
	}
	configDir := options.Environment["SUBYARD_CONFIG_DIR"]
	traces := tracker.traces(values)
	mappings := SyncableFileMappings(Loaded{Catalog: batch.catalog, Settings: traces,
		Context: domain.Context{Paths: domain.RuntimePaths{ConfigDir: configDir}}})
	for _, setting := range traces {
		for _, resolution := range setting.Resolutions {
			check(resolution.Path)
		}
	}
	for _, layer := range tracker.configurationLayers() {
		switch layer.Role {
		case "scalar settings", "Git scalar settings", "shipped profile":
			check(layer.Path)
		case "file settings", "Git file settings":
			for _, mapping := range mappings {
				check(filepath.Join(layer.Path, filepath.FromSlash(mapping.Relative)))
			}
		}
	}
	for _, path := range tracker.assetValidationInputs {
		check(path)
	}
	for _, path := range LocalYardSettingsCandidates(filepath.Join(home, "yards"), options.YardName) {
		check(path)
	}
	check(YardResetMarkerPath(home, options.YardName))
	check(filepath.Join(home, SourceRecordRelativePath))
	return domain.CollectRefusals(refusals...)
}

func (tracker *settingTracker) applyScalarSource(path, source string, values environment, scope SettingScope, syncable bool, observe assignmentObserver, ignore ignoredObserver) error {
	reader, err := tracker.openScalarSource(path, source, values, scope)
	if err != nil {
		tracker.known.setUnread(scope)
		return err
	}
	defer reader.Close()
	return tracker.catalog.evaluateScalarSource(reader, path, values, scope, syncable, observe, ignore, tracker.batch, tracker.known)
}

func (tracker *settingTracker) openScalarSource(path, source string, values environment, scope SettingScope) (io.ReadCloser, error) {
	batch := tracker.batch
	if batch == nil && scope == ScopeHost && path == filepath.Join(values["SUBYARD_CONFIG_HOME"], "config.env") && source == path && len(tracker.fileOverrides) == 0 {
		plan, err := tracker.catalog.PlanDeadAssignments(values["SUBYARD_CONFIG_HOME"], values["SUBYARD_CONFIG_DIR"], tracker.prospectiveFiles)
		// Only an exact protected observation can relax literal parsing. If
		// proof fails, retain the ordinary loader and its existing refusals.
		if err == nil && len(plan.Removed) != 0 {
			tracker.dead = append(tracker.dead, plan.Removed...)
			return io.NopCloser(bytes.NewReader(plan.Preview())), nil
		}
	}
	if read := tracker.prospectiveReader(); batch == nil && read != nil {
		payload, err := read(source)
		if err != nil {
			return nil, sourceAccessError(path, "scalar settings", err)
		}
		return io.NopCloser(bytes.NewReader(payload)), nil
	}
	if batch == nil || path != batch.path {
		file, err := os.Open(source)
		if err != nil {
			return nil, sourceAccessError(path, "scalar settings", err)
		}
		return file, nil
	}
	if batch.baseline != nil {
		return io.NopCloser(bytes.NewReader(batch.baseline.Content)), nil
	}
	// A protected snapshot can fail for a readable target, such as a
	// hard-linked file. Open it without following links or waiting on a FIFO.
	root := values["SUBYARD_CONFIG_HOME"]
	relative, err := filepath.Rel(root, path)
	if err != nil {
		return nil, err
	}
	file, exists, err := openPersistentFileAt(root, relative)
	if err != nil {
		return nil, sourceAccessError(path, "scalar settings", err)
	}
	if !exists {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	info, err := file.Stat()
	if err != nil {
		err = sourceAccessError(path, "scalar settings", err)
	} else if !info.Mode().IsRegular() {
		err = sourceError(path, 0, "", "scalar settings", "target must be a regular file", nil)
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func (batch *localBatch) applyTarget(reader io.Reader, values environment, observe, discard assignmentObserver, policy discardPolicy) error {
	content, err := io.ReadAll(io.LimitReader(reader, (8<<20)+1))
	if err != nil {
		return sourceAccessError(batch.path, "scalar settings", err)
	}
	if len(content) > 8<<20 {
		return sourceError(batch.path, 0, "", "scalar settings", "target exceeds its size bound", nil)
	}
	records, err := persistentEditRecords(batch.path, content, batch.replacements, false)
	if err != nil {
		return err
	}
	line := 1
	for _, record := range records {
		if record.replacement != nil {
			valid := batch.valid[record.name]
			policy.known.setAvailable(record.name, valid)
			if valid {
				values[record.name] = record.replacement.Value
			} else {
				delete(values, record.name)
			}
			observe(record.name, values[record.name], line)
			line += 1 + strings.Count(record.replacement.Value, "\n")
			continue
		}
		if record.name != "" {
			applyLiteralAssignment(record.name, record.value, line, values, observe, policy, discard)
		}
		line += strings.Count(record.raw, "\n")
		if !strings.HasSuffix(record.raw, "\n") {
			line++
		}
	}
	return nil
}

// assignedTemplateRefusal leaves out the yard file: the refused template comes
// from an assignment that is not written there yet.
func assignedTemplateRefusal(err error) error {
	if refused := (*yardTemplateError)(nil); errors.As(err, &refused) {
		return refused.refusal
	}
	return err
}

func (batch *localBatch) checkConstraints(options LoadOptions, root, configDir, yard string, values environment, tracker *settingTracker, defaults, normalization settingLayerID, prior []error) error {
	refusals := append(slices.Clone(prior), normalizeAgentAssetPaths(values, tracker))
	templateRefusal := batch.templateRefusal
	for index, assignment := range batch.assignments {
		if !assignment.Writable {
			continue
		}
		switch assignment.Name {
		case "YARD_TEMPLATE":
			batch.assignmentRefusals[index] = domain.CollectRefusals(batch.assignmentRefusals[index], assignedTemplateRefusal(templateRefusal))
			templateRefusal = nil
		case "CODING_TOOL_INTEGRATIONS":
			requested := strings.Fields(assignment.Value)
			names := checkUnknownIntegrations(values, requested, batch.catalog.RetiredIntegration, batch.integrationMetadataKnown)
			batch.assignmentRefusals[index] = names
			if batch.available("ALLOWS_CODING_TOOLS") && codingToolsForbidden(values) &&
				len(requested) != 0 && batch.scope == ScopeYard {
				refusals = append(refusals, domain.NewConfigRefusal(domain.ConfigRoleForbidsCodingTools))
			}
			_, err := walkIntegrationDependencies(values, requested, nil, batch.knownSettings)
			refusals = append(refusals, refusalCauses(err)...)
		case ProfileListSetting, ProfileAddSetting:
			// Only eligibility decides about a shared or host addition.
			checked := assignment.Name == ProfileListSetting || batch.scope == ScopeYard
			if checked && (!assignment.Valid || values[assignment.Name] != assignment.Value) {
				authored := cloneEnvironment(values)
				profiles := slices.DeleteFunc(strings.Fields(assignment.Value), func(name string) bool { return !domain.SafeName(name) })
				authored[ProfileListSetting] = strings.Join(profiles, " ")
				refusals = append(refusals, checkProfileConstraints(configDir, yard, authored, batch.available, true))
			}
		}
	}
	refusals = append(refusals, templateRefusal)
	_, effective := tracker.checkEffective(options, root, configDir, yard, values, defaults, normalization)
	return domain.CollectRefusals(append(refusals, effective...)...)
}
