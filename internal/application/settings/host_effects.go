package settings

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/application/yards"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
)

// yardStateTimeout bounds the one read of all yard states while a pull is planned.
const yardStateTimeout = 3 * time.Second

// hostEffects are what a sync means for each local yard. The plan lines and
// the next actions after the sync are both written from them.
type hostEffects struct {
	program      string
	yards        []yardEffect
	files        bool // every yard gets the changed agent config files
	materialized bool // the sync itself refreshes the reached yards
}

type yardEffect struct {
	loaded         config.Loaded
	name           string
	state          string // running, stopped, absent or unknown; empty when not read
	reason         string // why the yard or its present settings cannot be assessed
	refused        string // why its agent config files are not replaced
	renamed        string // the name that the source gives this yard
	files, changed bool   // agent config files are reached, and differ in the yard
	init           string // why yard init is needed
	next           []string
	added, removed []string // profiles
}

// hostEffects compares each local yard's settings before and after the sync.
// Synced files other than settings feed config apply only, so every need for
// yard init is a changed effective setting or a new yard.
func (service *Service) hostEffects(execution *SyncPlan, loaded config.Loaded) (*hostEffects, error) {
	plan := execution.Approved
	candidates, err := plan.CandidateConfigs()
	if err != nil {
		return nil, err
	}
	present, err := config.YardNames(loaded.Context.Paths.ConfigHome)
	if err != nil {
		return nil, err
	}
	old, renamed := map[string]string{}, map[string]bool{}
	for _, rename := range plan.PendingRenames() {
		old[rename.Old], renamed[rename.New] = rename.New, true
	}
	all, names := consumerScope(plan)
	host := &hostEffects{program: service.Program, files: all, materialized: execution.consumers != nil}
	for _, after := range candidates {
		yard := yardEffect{loaded: after, name: after.Context.YardName}
		// Init under the new name would create a second yard.
		if after.Context.AccessKind == domain.AccessRemote || renamed[yard.name] {
			continue
		}
		yard.renamed, yard.files = old[yard.name], all || names[yard.name]
		if !slices.Contains(present, yard.name) {
			yard.init = "its settings are new on this host"
		} else if before, err := service.LoadSources(yard.name); err != nil {
			yard.reason = service.Finding(err, yard.name, "configuration", "config status", "inspect", loaded.Context.Paths.ConfigHome).Error()
		} else {
			yard.compare(before, after)
		}
		// A recorded change is already in the files, so no comparison shows it.
		for _, change := range plan.Changes {
			name, scoped := PathYard(change.Path)
			if yard.init == "" && strings.HasPrefix(change.Action, "record-") && slices.Contains(change.Applications, config.SettingYardInit) && (!scoped || name == yard.name) {
				yard.init = "settings were already in " + strings.TrimPrefix(change.Path, config.GitSettingsRelativePath+"/")
			}
		}
		host.yards = append(host.yards, yard)
		delete(old, yard.name)
	}
	// Without settings of its own, the old name has no candidate.
	for _, name := range slices.Sorted(maps.Keys(old)) {
		host.yards = append(host.yards, yardEffect{name: name, renamed: old[name]})
	}
	return host, nil
}

func (yard *yardEffect) compare(before, after config.Loaded) {
	names := maps.Clone(before.Settings)
	maps.Copy(names, after.Settings)
	var init []string
	for _, name := range slices.Sorted(maps.Keys(names)) {
		if before.Settings[name].EffectiveValue == after.Settings[name].EffectiveValue {
			continue
		}
		switch names[name].Application {
		case config.SettingYardInit:
			init = append(init, name)
		case config.SettingNextCommand:
			yard.next = append(yard.next, name)
		}
	}
	if len(init) != 0 {
		yard.init = "changed settings: " + boundedNames(init)
	}
	missing := func(from, in config.Loaded) []string {
		return slices.DeleteFunc(slices.Clone(from.EnvironmentProfiles.Effective), func(name string) bool {
			return slices.Contains(in.EnvironmentProfiles.Effective, name)
		})
	}
	yard.added, yard.removed = missing(after, before), missing(before, after)
}

// observe adds what the yards are now: one bounded read for all of them, and
// the assessments of the yards that the pull refreshes.
func (service *Service) observe(ctx context.Context, host *hostEffects, consumers *syncConsumers) {
	bounded, cancel := context.WithTimeout(ctx, yardStateTimeout)
	defer cancel()
	incus, _ := service.Guests()
	instances, err := incus.ListInstances(bounded)
	for index := range host.yards {
		yard := &host.yards[index]
		context := yard.loaded.Context
		found := slices.IndexFunc(instances, func(instance ports.InstanceInfo) bool {
			return instance.Project == context.IncusProject && instance.Name == context.YardInstanceName
		})
		var failure error
		switch {
		case err != nil && !errors.Is(err, os.ErrNotExist):
			failure = err
		case found < 0:
			yard.state = "absent"
		default:
			failure = domain.NativeYardTargetOwnership(context, yards.LocalID(context), instances[found].Config)
			yard.state = "stopped"
			if strings.EqualFold(instances[found].Status, "running") {
				yard.state = "running"
			}
		}
		if failure != nil {
			yard.reason = failure.Error()
			yard.state = "unknown"
		}
		if consumers == nil {
			continue
		}
		for _, assessment := range consumers.execution.Approved {
			if assessment.Target.Name != yard.name {
				continue
			}
			yard.changed = assessment.Changed
			if assessment.Refusal != nil {
				yard.refused = assessment.Refusal.Error()
			}
		}
	}
}

// steps are the statements of the plan. They change nothing and are not read
// again: a yard that starts or stops before the sync does not make the plan stale.
func (host *hostEffects) steps() []domain.OperationStep {
	var steps []domain.OperationStep
	add := func(id, target, text string) {
		text = StepText(strings.Join(strings.Fields(text), " "), domain.MaxOperationStepTextBytes)
		steps = append(steps, domain.OperationStep{ID: id, Target: target, Observed: text, Desired: text, Decision: domain.StepSkip,
			Verify: "none", Consequence: "describe what this pull means for the yard"})
	}
	for _, yard := range host.yards {
		add("config.yard."+yard.name, "local yard "+yard.name, yard.statement(host))
		if yard.init != "" && yard.state != "absent" {
			add("config.init."+yard.name, "local yard "+yard.name, "yard init is needed ("+yard.init+"); this pull does not run it; run "+yard.command(domain.VerbInit))
		}
	}
	return steps
}

func (yard yardEffect) statement(host *hostEffects) string {
	if yard.renamed != "" {
		return "renamed to " + yard.renamed + " in the shared settings; run " + yard.rename(host)
	}
	var parts []string
	if yard.reason != "" {
		yard.state = "unknown"
		parts = append(parts, "cannot be assessed: "+StepText(yard.reason, 200))
	}
	switch {
	case yard.state == "absent":
		parts = append(parts, "the yard does not exist on this host yet; "+yard.command(domain.VerbInit)+" creates it")
	case yard.refused != "":
		parts = append(parts, "its agent config files are not replaced: "+StepText(yard.refused, 200))
	case yard.files && (yard.state == "stopped" || !host.materialized):
		parts = append(parts, "this pull does not refresh its agent config files; run "+yard.apply())
	case yard.changed:
		parts = append(parts, "its agent config files are refreshed; nothing restarts")
	case yard.files:
		parts = append(parts, "its agent config files are already up to date")
	}
	parts = append(parts, yard.profiles("")...)
	if len(yard.next) != 0 {
		parts = append(parts, "new values apply with the next command: "+boundedNames(yard.next))
	}
	if len(parts) == 0 && yard.init != "" {
		parts = append(parts, "changes only after yard init")
	} else if len(parts) == 0 {
		parts = append(parts, "nothing changes here")
	}
	return yard.state + "; " + strings.Join(parts, "; ")
}

func (yard yardEffect) command(verb domain.Verb) string {
	return domain.RenderAction(domain.Action{Verb: verb, Yard: yard.name})
}

func (yard yardEffect) rename(host *hostEffects) string {
	return fmt.Sprintf("%s -Y %s rename %s", host.program, yard.name, yard.renamed)
}

// apply brings the agent config files up to date later. Starting a yard does not write them.
func (yard yardEffect) apply() string {
	if yard.state == "stopped" {
		return yard.command(domain.VerbStart) + ", then " + yard.command(domain.VerbConfigApply)
	}
	return yard.command(domain.VerbConfigApply)
}

// profiles names the profiles that a sync, which installs nothing, selects or drops.
func (yard yardEffect) profiles(place string) (lines []string) {
	if len(yard.added) != 0 {
		lines = append(lines, fmt.Sprintf("newly selected profiles%s: %s; not installed yet, a toolchain also needs yard -Y %s provision PROFILE", place, boundedNames(yard.added), yard.name))
	}
	if len(yard.removed) != 0 {
		lines = append(lines, fmt.Sprintf("no longer selected profiles%s: %s", place, boundedNames(yard.removed)))
	}
	return lines
}

// writeNextActions lists after the sync what is left to do for its changes.
func (host *hostEffects) writeNextActions(output io.Writer) {
	var renames, applies, inits, profiles []string
	next := ""
	if host.files && !host.materialized {
		applies = append(applies, "config apply: "+host.program+" config apply --all-local")
	}
	for _, yard := range host.yards {
		if yard.renamed != "" {
			renames = append(renames, "yard rename: "+yard.rename(host)+" (the source renamed the yard's settings)")
		}
		if yard.files && (host.materialized && yard.state == "stopped" || !host.materialized && !host.files) {
			applies = append(applies, "config apply: "+yard.apply())
		}
		if yard.init != "" {
			inits = append(inits, "yard init: "+yard.command(domain.VerbInit))
		}
		if len(yard.next) != 0 {
			next = "next command: effective automatically"
		}
		profiles = append(profiles, yard.profiles(" in yard "+yard.name)...)
	}
	lines := renames
	if next != "" {
		lines = append(lines, next)
	}
	if lines = slices.Concat(lines, applies, inits, profiles); len(lines) != 0 {
		fmt.Fprintf(output, "Next actions\n  %s\n", strings.Join(lines, "\n  "))
	}
}

func boundedNames(names []string) string {
	if rest := len(names) - maxEffectYards; rest > 0 {
		return fmt.Sprintf("%s and %d more", strings.Join(names[:maxEffectYards], ", "), rest)
	}
	return strings.Join(names, ", ")
}

// StepText cuts a text to the bound of a plan line.
func StepText(text string, limit int) string {
	if len(text) > limit {
		text = strings.ToValidUTF8(text[:limit], "")
	}
	return strings.TrimSpace(text)
}

// fitSteps keeps the steps that a plan has room for and counts the others.
func fitSteps(steps []domain.OperationStep, room int, id, what string) []domain.OperationStep {
	if len(steps) <= room {
		return steps
	}
	if room <= 0 {
		return nil
	}
	rest := fmt.Sprintf("%d more %s are not listed", len(steps)-room+1, what)
	return append(slices.Clone(steps[:room-1]), domain.OperationStep{ID: id, Target: what, Observed: rest, Desired: rest,
		Decision: domain.StepSkip, Verify: "none", Consequence: rest})
}
