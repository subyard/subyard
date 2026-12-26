package settings

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/Subyard/Subyard/internal/application/hosts"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/releasetransition"
)

// RepairRequest names desired values for settings of one local source: legacy
// aliases become canonical, or a selection becomes smaller.
type RepairRequest struct {
	Scope     config.SettingScope
	Choices   []Choice
	Selection bool
}

// Choice is one explicit desired value.
type Choice struct{ Name, Value string }

// RepairRefusal is a complete refusal of a source repair. Usage marks an
// invalid invocation; Next carries the cause that has next steps, if any.
type RepairRefusal struct {
	Text  string
	Usage bool
	Next  error
}

func (refusal RepairRefusal) Error() string { return refusal.Text }

// SourceRepair is one assessed rewrite of a local source, bound to the
// installed release history it must not touch.
type SourceRepair struct {
	Loaded      config.Loaded
	Changed     bool
	Consequence string

	service            *Service
	label              string
	runtime            hosts.SourceInspector
	runtimeRoot        string
	configDir, tooling string
	admission          string
	owner              hosts.OwnerWrite
	prospective        *Prospective
	home, path         string
	baseline           config.PersistentFileSnapshot
	content            []byte
}

func (repair *SourceRepair) Close() {
	if repair.prospective != nil {
		repair.prospective.Close()
	}
	_ = repair.runtime.Close()
}

// PlanSourceRepair assesses a repair without the ordinary load, which the
// current sources may not pass. Its refusals carry their complete text.
func (service *Service) PlanSourceRepair(ctx context.Context, yard string, request RepairRequest) (_ *SourceRepair, err error) {
	label := "config repair-alias"
	if request.Selection {
		label = "config reduce-selection"
	}
	if !domain.SafeName(yard) {
		return nil, RepairRefusal{Text: label + " requires a plain local yard name", Usage: true}
	}
	values := service.SourceEnvironment()
	runtime := service.OpenInspector()
	repair := &SourceRepair{service: service, runtime: runtime, label: label}
	defer func() {
		if err != nil {
			repair.Close()
		}
	}()
	runtimeRoot, releaseHome, available, optionsErr := service.Installation()
	if optionsErr != nil || !available {
		return nil, RepairRefusal{Text: label + " requires verified installed release metadata"}
	}
	if request.Selection {
		if refusal := service.inPlaceSelectionRefusal(ctx, yard, releaseHome, request); refusal != "" {
			return nil, RepairRefusal{Text: label + ": " + refusal}
		}
	}
	shipped, toolingBinding, err := runtime.InspectSourceTooling(ctx, runtimeRoot, service.RepositoryRoot)
	if err != nil {
		return nil, RepairRefusal{Text: label + ": " + err.Error()}
	}
	if selected := values["SUBYARD_CONFIG_DIR"]; selected != "" && filepath.Clean(selected) != shipped {
		return nil, RepairRefusal{Text: label + " requires the sealed executing candidate's shipped configuration assets", Usage: true}
	}
	values["SUBYARD_CONFIG_DIR"] = shipped
	configHome, err := config.ResolveConfigHome(values["SUBYARD_OPERATOR_HOME"], values)
	if err != nil {
		return nil, RepairRefusal{Text: label + ": local configuration root is unavailable"}
	}
	loaded := config.Loaded{Context: domain.Context{YardName: yard, Paths: domain.RuntimePaths{ConfigHome: configHome}}}
	path, err := ScalarPath(loaded, request.Scope)
	if err != nil {
		return nil, RepairRefusal{Text: label + ": explicit local scope is required", Usage: true}
	}
	baseline, err := config.ReadPersistentFileSnapshot(configHome, path)
	if err != nil || !baseline.Exists && !request.Selection {
		return nil, RepairRefusal{Text: label + ": selected local scalar source is unavailable or unsafe"}
	}
	var content []byte
	if request.Selection {
		content, err = service.SelectionContent(yard, path, baseline.Content, request)
	} else {
		content, err = service.AliasContent(path, baseline.Content, request)
	}
	if err != nil {
		return nil, RepairRefusal{Text: label + ": " + (ProspectiveError{configHome, err}).Error(), Next: ProspectiveError{configHome, err}}
	}
	file, err := os.CreateTemp("/tmp", "subyard-alias-repair-*") //nolint:forbidigo // scratch draft, never published
	if err != nil {
		return nil, RepairRefusal{Text: label + ": retained draft is unavailable"}
	}
	draft := file.Name()
	defer os.Remove(draft)
	err = file.Chmod(0o600)
	if err == nil {
		_, err = file.Write(content)
	}
	closeErr := file.Close()
	if err == nil {
		err = closeErr
	}
	if err == nil {
		loaded, err = config.Load(config.LoadOptions{RepositoryRoot: service.RepositoryRoot, OperatorHome: values["SUBYARD_OPERATOR_HOME"], YardName: yard, Environment: values, FileOverrides: map[string]string{path: draft}})
	}
	if err != nil {
		return nil, RepairRefusal{Text: label + ": " + (ProspectiveError{configHome, err}).Error(), Next: ProspectiveError{configHome, err}}
	}
	if loaded.Context.AccessKind != domain.AccessLocal {
		return nil, RepairRefusal{Text: label + " must run on the local source owner", Usage: true}
	}
	owner, err := service.CaptureOwner(loaded)
	if err != nil {
		return nil, RepairRefusal{Text: label + ": owner admission unavailable"}
	}
	action := ""
	if request.Selection {
		action = "selection-repair"
	}
	prospective, err := service.PrepareProspective(loaded, Request{Action: action, Scope: request.Scope, Name: request.Choices[0].Name}, path, config.PersistentFileSnapshot{Exists: true, Content: content})
	if err != nil {
		return nil, RepairRefusal{Text: label + ": " + err.Error()}
	}
	repair.prospective = prospective
	before, err := service.InspectAdmission(ctx, runtime)
	if err != nil {
		return nil, RepairRefusal{Text: label + ": " + err.Error()}
	}
	if request.Selection && (before.Metadata.Journal == nil || before.Metadata.Journal.Checkpoint != releasetransition.JournalReconciling) {
		return nil, RepairRefusal{Text: "selection source repair requires an interrupted activation-only transaction"}
	}
	var keys []string
	for _, choice := range request.Choices {
		keys = append(keys, choice.Name)
	}
	consequence := fmt.Sprintf("Canonicalize explicitly selected %s settings in %s scope; preserve release history.", strings.Join(keys, ", "), request.Scope)
	if request.Selection {
		consequence = fmt.Sprintf("Store reduced %s selection in local %s settings; preserve interrupted release history. Review a fresh activation recovery plan with yard migrate.", strings.Join(keys, ", "), request.Scope)
	}
	repair.Loaded, repair.Changed, repair.Consequence = loaded, !bytes.Equal(baseline.Content, content), consequence
	repair.runtimeRoot, repair.configDir, repair.tooling, repair.admission = runtimeRoot, shipped, toolingBinding, before.Binding
	repair.owner, repair.home, repair.path, repair.baseline, repair.content = owner, configHome, path, baseline, content
	return repair, nil
}

// Apply writes the approved source under the owner and release locks.
func (repair *SourceRepair) Apply(ctx context.Context) error {
	releaseOwner, err := repair.owner(ctx)
	if err != nil {
		return fmt.Errorf("%s: %w", repair.label, err)
	}
	defer releaseOwner()
	home := repair.home
	store, _ := releasetransition.NewPOSIXV2Store(home)
	unlock, err := store.Lock()
	if err != nil {
		return errors.New(repair.label + ": protected release lock is unavailable")
	}
	defer unlock()
	guard := func() error {
		configDir, currentTooling, err := repair.runtime.InspectSourceTooling(ctx, repair.runtimeRoot, repair.service.RepositoryRoot)
		if err != nil || configDir != repair.configDir || currentTooling != repair.tooling {
			return domain.ErrPlanStale
		}
		after, err := repair.service.InspectAdmission(ctx, repair.runtime)
		if err != nil || repair.admission != after.Binding {
			return domain.ErrPlanStale
		}
		return repair.prospective.CheckLocked(true)
	}
	if repair.Changed {
		err = config.WritePersistentFileIfUnchanged(home, repair.path, repair.baseline, repair.content, guard)
	} else {
		var release func()
		release, err = config.LockRoot(home, false)
		if err == nil {
			current, readErr := config.ReadPersistentFileSnapshot(home, repair.path)
			err = readErr
			if err == nil && (!SameSnapshot(current, repair.baseline) || current.Identity != repair.baseline.Identity) {
				err = domain.ErrPlanStale
			}
			if err == nil {
				err = guard()
			}
			release()
		}
	}
	if err == nil {
		err = repair.prospective.Verify()
	}
	if errors.Is(err, config.ErrPersistentTargetStale) {
		err = domain.ErrPlanStale
	}
	if err != nil {
		return fmt.Errorf("%s: %w", repair.label, err)
	}
	return nil
}

// SourceEnvironment is the command environment without settings, so that a load
// reads only the configured sources.
func (service *Service) SourceEnvironment() map[string]string {
	values := map[string]string{}
	for name, value := range service.Environment {
		if _, setting := service.Catalog.LookupSetting(name); setting || service.Catalog.IsLegacySetting(name) {
			continue
		}
		values[name] = value
	}
	if values["SUBYARD_OPERATOR_HOME"] == "" {
		values["SUBYARD_OPERATOR_HOME"] = values["HOME"]
	}
	for _, name := range []string{"SUBYARD_CONFIG_HOME", "SUBYARD_CONFIG_DIR", "SUBYARD_HOME"} {
		if value := service.Environment[name]; value != "" {
			values[name] = value
		}
	}
	delete(values, "SUBYARD_YARD")
	return values
}

func (service *Service) CheckPersistentSelection() error {
	// Additions and removals are never temporary overrides: the command scope refuses them.
	for _, key := range []string{"CODING_TOOL_INTEGRATIONS", "AGENTS", "ENVIRONMENT_PROFILES", "YARD_PROFILES"} {
		if _, present := service.Environment[key]; present {
			return errors.New("selection source repair requires persistent selection; remove temporary selection overrides")
		}
	}
	return nil
}

func (service *Service) LoadSources(yard string) (config.Loaded, error) {
	values := service.SourceEnvironment()
	return config.Load(config.LoadOptions{Catalog: &service.Catalog, RepositoryRoot: service.RepositoryRoot,
		OperatorHome: values["SUBYARD_OPERATOR_HOME"], YardName: yard, Environment: values})
}

func (service *Service) AliasContent(path string, content []byte, request RepairRequest) ([]byte, error) {
	assignments, err := config.ParsePersistentAssignments(path, content)
	if err != nil {
		return nil, err
	}
	draft := bytes.Clone(content)
	for _, choice := range request.Choices {
		definition, err := service.Catalog.ValidateSettingName(request.Scope, choice.Name, false)
		if err != nil || definition.Sensitive || len(definition.Aliases) == 0 {
			return nil, errors.New("requested alias family is not supported in this local scope")
		}
		if err := service.Catalog.ValidateSetting(request.Scope, choice.Name, choice.Value, false); err != nil {
			return nil, errors.New("explicit desired value does not satisfy the selected setting schema")
		}
		legacy, canonicalExact := false, false
		for _, assignment := range assignments {
			if assignment.Name != choice.Name && !slices.Contains(definition.Aliases, assignment.Name) {
				continue
			}
			if assignment.Name != choice.Name {
				legacy = true
			} else if assignment.Value == choice.Value {
				canonicalExact = true
			}
		}
		if !legacy {
			if !canonicalExact {
				return nil, errors.New("actual repair requires a related literal legacy alias; canonical-only inputs permit exact desired repetition only")
			}
			for _, assignment := range assignments {
				if assignment.Name == choice.Name && assignment.Value != choice.Value {
					return nil, errors.New("canonical-only repair cannot change an existing desired value")
				}
			}
			continue
		}
		draft, err = service.Catalog.EditPersistentAssignmentContent(path, draft, choice.Name, &choice.Value)
		if err != nil {
			return nil, err
		}
	}
	return draft, nil
}

func (service *Service) SelectionContent(yard, path string, content []byte, request RepairRequest) ([]byte, error) {
	loaded, err := service.LoadSources(yard)
	if err != nil {
		return nil, err
	}
	choice := request.Choices[0]
	if err := service.Catalog.ValidateSetting(request.Scope, choice.Name, choice.Value, false); err != nil {
		return nil, err
	}
	if choice.Name == config.ProfileAddSetting || choice.Name == config.ProfileRemoveSetting {
		// The prospective check compares the effective sets of every affected yard.
		return service.Catalog.EditPersistentAssignmentContent(path, content, choice.Name, &choice.Value)
	}
	selected := loaded.Integrations.Requested
	if choice.Name == config.ProfileListSetting {
		selected = append(slices.Clone(loaded.EnvironmentProfiles.Requested), loaded.EnvironmentProfiles.Effective...)
	}
	requested := strings.Fields(choice.Value)
	for _, id := range requested {
		if !slices.Contains(selected, id) {
			return nil, errors.New("activation source repair may only reduce persistent selection")
		}
	}
	if choice.Name == "CODING_TOOL_INTEGRATIONS" {
		selection, err := config.ResolveIntegrationSelection(loaded.Environment, requested)
		if err != nil {
			return nil, err
		}
		for _, removed := range selected {
			if !slices.Contains(requested, removed) && slices.Contains(selection.Effective, removed) {
				return nil, fmt.Errorf("cannot disable %s: required by %s", removed, strings.Join(selection.DependencyReasons[removed], ", "))
			}
		}
	}
	return service.Catalog.EditPersistentAssignmentContent(path, content, choice.Name, &choice.Value)
}

// inPlaceSelectionRefusal refuses a selection reduction while an
// unfinished repair of the active release holds the journal. That repair
// applies the installed selection yard init recorded, so a desired source
// change cannot release its failing owner. It names the real exits.
func (service *Service) inPlaceSelectionRefusal(ctx context.Context, yard, configHome string, request RepairRequest) string {
	store, err := releasetransition.NewPOSIXV2Store(configHome)
	if err != nil {
		return ""
	}
	snapshot, err := store.ReadCurrentJournal()
	if err != nil || !snapshot.Exists {
		return ""
	}
	journal, err := releasetransition.ParseJournal(snapshot.Payload)
	if err != nil || journal.Checkpoint == releasetransition.JournalComplete || journal.Releases.From != journal.Releases.Target {
		return ""
	}
	name := request.Choices[0].Name
	installed := "unavailable"
	if loaded, err := service.LoadInstalled(ctx, yard, configHome); err == nil {
		installed = strconv.Quote(loaded.Environment[name])
	}
	return fmt.Sprintf("the unfinished repair of active release %s applies the installed %s=%s that yard init recorded, not this source; "+
		"fix the failing component and run yard migrate. A component that declares a yard failure scope instead completes the repair "+
		"and waits for yard -Y %s init; fix the failing component there and run that init",
		journal.Goal.Target, name, installed, yard)
}
